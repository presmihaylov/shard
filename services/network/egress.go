package network

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/netstack"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/pkg/tunnel"
)

// EgressSource says what every fronted sandbox compiles to; nil is no policy and no secret anywhere. A *HeldChains error comes with every chain.
type EgressSource interface {
	Chains(ctx context.Context) ([]Chain, error)
}

// HeldChains is a compile that held some sandboxes on their last good chain or a closed one; the chains that come with it are whole.
type HeldChains struct {
	// Errs is why each held sandbox did not compile, by id.
	Errs map[string]error
}

func (h *HeldChains) Error() string {
	ids := slices.Sorted(maps.Keys(h.Errs))
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("sandbox %s: %v", id, h.Errs[id]))
	}

	return strings.Join(parts, "; ")
}

// splitHeld keeps the chains of a held compile, which are whole, and drops those of a compile that failed outright.
func splitHeld(chains []Chain, err error) ([]Chain, *HeldChains, error) {
	var held *HeldChains
	if errors.As(err, &held) {
		return chains, held, nil
	}
	if err != nil {
		return nil, nil, err
	}

	return chains, nil, nil
}

// heldFor narrows an apply's error to one sandbox: a held compile fails only the sandbox it held.
func heldFor(err error, id string) error {
	var held *HeldChains
	if !errors.As(err, &held) {
		return err
	}
	if cause, found := held.Errs[id]; found {
		return fmt.Errorf("compile the egress policy of sandbox %s: %w", id, cause)
	}

	return nil
}

// heldReported is what ReapplyAll answers for an apply that held some sandboxes; a nil report keeps the error.
func heldReported(err error, report func(format string, v ...any)) error {
	var held *HeldChains
	if !errors.As(err, &held) || report == nil {
		return err
	}
	// shard ruled log-and-continue (SHARD-335): a held sandbox gets a closed chain; one sandbox must not block the rest.
	report("egress: held %v", held)

	return nil
}

// Chain is the egress of one fronted sandbox, keyed by its address: its web ports go to the proxy, and when
// Policy is set the rules run in order over the rest and what none matches is dropped.
type Chain struct {
	// ID is the sandbox's, which keys the names its own lookups resolved.
	ID      string
	Address netip.Addr
	Policy  bool
	Rules   []Compiled
	// SSH is the servers the sandbox holds a key for, whose connections go to the ssh proxy.
	SSH []SSHTarget
	// SSHOnly is a sandbox with a key and neither a policy nor a secret, so its web ports go straight out.
	SSHOnly bool
	// VPN is the ranges behind the sandbox's VPNs: TCP there goes to the tunnel's forwarder, and nothing else of it leaves.
	VPN []netip.Prefix
}

// SSHTarget is one server's address and port: the name a sandbox resolves, or an address when Host is empty.
type SSHTarget struct {
	Host string
	Addr netip.Addr
	Port int
}

// web says the chain's web ports go to the proxy.
func (c Chain) web() bool { return !c.SSHOnly }

// resolves says the chain's lookups go to shard's resolver whatever nameserver the guest asks: a name rule and a named server both match through the answers.
func (c Chain) resolves() bool { return c.Policy || len(c.SSH) != 0 }

// Compiled is one rule with its addresses as prefixes, or a name rule's name. Protocol empty is every protocol.
type Compiled struct {
	// ID names the rule in the log line the chain writes when it drops a packet.
	ID string
	// Sum rides with ID on that line, because ID is only a place in the order and a later policy can put another rule there.
	Sum      string
	Action   models.Action
	Protocol string
	Ports    []int
	Prefixes []netip.Prefix
	// Host is a name rule's pattern, matched through the names the sandbox resolved; Suffix makes it the apex and every name under it.
	Host   string
	Suffix bool
}

// privateRanges is the floor under every policy: the host's networks and what a cloud puts one hop away.
var privateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "127.0.0.0/8", "100.64.0.0/10"}

// Groups is what a group destination names. The private ranges are the floor, not a group.
var Groups = map[string][]netip.Prefix{
	"any": {netip.MustParsePrefix("0.0.0.0/0")},
	// dns names no prefix of its own: it asks for the implied rule, which holds the nameservers.
	"dns": nil,
}

// Private is the floor's ranges, for the proxy's own check of a resolved address.
var Private = mustPrefixes(privateRanges)

func mustPrefixes(cidrs []string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		prefixes = append(prefixes, netip.MustParsePrefix(cidr))
	}

	return prefixes
}

// ruleset is the whole host policy in two tables replaced in one transaction: inet judges routed traffic, bridge judges frames between sandbox ports.
func (s *Service) ruleset(chains []Chain, leases []netip.Addr, sets namedSets, now time.Time) string {
	var b strings.Builder

	fmt.Fprintf(&b, "table %[1]s %[2]s\ndelete table %[1]s %[2]s\n", tableFamily, tableName)
	fmt.Fprintf(&b, "table %[1]s %[2]s\ndelete table %[1]s %[2]s\n\n", bridgeFamily, tableName)

	fmt.Fprintf(&b, "table %s %s {\n", tableFamily, tableName)

	writeSets(&b, sets, now)

	// A sandbox address only ever arrives over the bridge, so one claimed on another interface is forged and dropped before the resolver or the proxy attributes it.
	fmt.Fprintf(&b, "\tchain spoof {\n\t\ttype filter hook prerouting priority raw; policy accept;\n")
	fmt.Fprintf(&b, "\t\tiifname != %q ip saddr %s ip saddr != %s drop\n\t}\n\n", s.cfg.Bridge, s.cfg.Subnet, s.gateway)

	fmt.Fprintf(&b, "\tchain postrouting {\n\t\ttype nat hook postrouting priority srcnat; policy accept;\n")
	fmt.Fprintf(&b, "\t\tip saddr %s oifname != %q masquerade\n\t}\n\n", s.cfg.Subnet, s.cfg.Bridge)

	vpnPort := s.vpnPort.Load()
	// A fronted sandbox's web ports land on the proxy, which is the one thing on the host a sandbox may reach.
	fmt.Fprintf(&b, "\tchain prerouting {\n\t\ttype nat hook prerouting priority dstnat; policy accept;\n")
	for _, chain := range chains {
		if len(chain.VPN) != 0 {
			fmt.Fprintf(&b, "\t\tiifname %q ip saddr %s ip daddr != %s ip daddr { %s } meta l4proto tcp dnat ip to %s:%d\n", s.cfg.Bridge, chain.Address, s.cfg.Subnet, prefixList(chain.VPN), s.gateway, cmp.Or(vpnPort, tunnel.Port))
		}
		s.writeSSHRedirects(&b, chain)
		if chain.web() {
			fmt.Fprintf(&b, "\t\tiifname %q ip saddr %s tcp dport 80 dnat ip to %s:%d\n", s.cfg.Bridge, chain.Address, s.gateway, proxy.PlainPort)
			fmt.Fprintf(&b, "\t\tiifname %q ip saddr %s tcp dport 443 dnat ip to %s:%d\n", s.cfg.Bridge, chain.Address, s.gateway, proxy.TLSPort)
		}
		if !chain.resolves() {
			continue
		}
		// A policy attached after the create finds a resolv.conf that still names a public resolver, so :53 is caught.
		fmt.Fprintf(&b, "\t\tiifname %q ip saddr %s udp dport %d dnat ip to %s:%d\n", s.cfg.Bridge, chain.Address, dns.Port, s.gateway, dns.Port)
		fmt.Fprintf(&b, "\t\tiifname %q ip saddr %s tcp dport %d dnat ip to %s:%d\n", s.cfg.Bridge, chain.Address, dns.Port, s.gateway, dns.Port)
	}
	b.WriteString("\t}\n\n")

	fmt.Fprintf(&b, "\tchain input {\n\t\ttype filter hook input priority filter; policy accept;\n")
	fmt.Fprintf(&b, "\t\tiifname %q ct state established,related accept\n", s.cfg.Bridge)
	for _, chain := range chains {
		if chain.web() {
			s.writeProxied(&b, chain, fmt.Sprintf("{ %d, %d }", proxy.PlainPort, proxy.TLSPort), proxy.MaxSourceConns)
		}
		if len(chain.SSH) != 0 {
			s.writeProxied(&b, chain, strconv.Itoa(sshproxy.Port), sshproxy.MaxSourceConns)
		}
		// Without it the turned connections are dropped, which is right while nothing listens for them.
		if len(chain.VPN) != 0 && vpnPort != 0 {
			s.writeProxied(&b, chain, strconv.Itoa(int(vpnPort)), tunnel.MaxSourceConns)
		}
	}
	// Every sandbox may ask the resolver, so one whose policy was detached keeps resolving; the resolver judges by source.
	fmt.Fprintf(&b, "\t\tiifname %q ip daddr %s udp dport %d accept\n", s.cfg.Bridge, s.gateway, dns.Port)
	fmt.Fprintf(&b, "\t\tiifname %q ip daddr %s tcp dport %d accept\n", s.cfg.Bridge, s.gateway, dns.Port)
	// The guest reaching the host's own address is a drop like any other, so it says so in the log too, under its own sandbox's limit.
	for _, address := range leases {
		fmt.Fprintf(&b, "\t\tiifname %q ip saddr %s %s\n", s.cfg.Bridge, address, logStatement(RuleLocal))
	}
	fmt.Fprintf(&b, "\t\tiifname %q drop\n\t}\n\n", s.cfg.Bridge)

	// The hook keeps policy accept, so a table the host also filters in is not overridden: every drop is explicit.
	fmt.Fprintf(&b, "\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n")
	// Nothing dials into a sandbox: a new flow toward the bridge is dropped before the policy is asked.
	fmt.Fprintf(&b, "\t\tiifname %[1]q ct state established,related accept\n\t\toifname %[1]q ct state new drop\n\t\tiifname %[1]q jump egress\n\t}\n\n", s.cfg.Bridge)

	// The private floor comes before the chains, so no rule of a policy opens it.
	fmt.Fprintf(&b, "\tchain egress {\n")
	fmt.Fprintf(&b, "\t\toifname %q drop\n", s.cfg.Bridge)
	// Every match below is v4 only, so a v6 packet would fall out of this chain and be forwarded.
	fmt.Fprintf(&b, "\t\tmeta nfproto ipv6 %s\n", logStatement(RuleIPv6))
	fmt.Fprintf(&b, "\t\tmeta nfproto ipv6 drop\n")
	// A range the host opened may hold one behind a VPN, and what is meant for the VPN never leaves by the host.
	for _, chain := range chains {
		if len(chain.VPN) != 0 {
			fmt.Fprintf(&b, "\t\tip saddr %[1]s ip daddr { %[2]s } %[3]s\n\t\tip saddr %[1]s ip daddr { %[2]s } drop\n", chain.Address, prefixList(chain.VPN), logStatement(RulePrivate))
		}
	}
	s.writePrivateJumps(&b, chains)
	// Each sandbox logs under its own limit, so one probing the floor never silences another's records (SHARD-628).
	for _, address := range leases {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr { %s } %s\n", address, strings.Join(privateRanges, ", "), logStatement(RulePrivate))
	}
	fmt.Fprintf(&b, "\t\tip daddr { %s } drop\n", strings.Join(privateRanges, ", "))
	// A routed packet arrives from the bridge, never from the port, so the address is what picks the chain.
	for _, chain := range chains {
		if !chain.Policy {
			continue
		}
		fmt.Fprintf(&b, "\t\tip saddr %s jump %s\n", chain.Address, chainName(s.hostInterface(chain.Address)))
	}
	b.WriteString("\t}\n")

	for _, chain := range chains {
		if chain.Policy {
			s.writePolicyChain(&b, chain)
		}
		if chain.Policy && len(s.cfg.Floor.Opened) != 0 {
			s.writePrivateChain(&b, chain)
		}
	}

	b.WriteString("}\n\n")

	fmt.Fprintf(&b, "table %s %s {\n", bridgeFamily, tableName)

	// One sandbox never reaches another; the port prefix is core meta, as meta ibrname needs nft_meta_bridge, which AL2023 kernels lack.
	fmt.Fprintf(&b, "\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n\t\tiifname %q drop\n\t}\n\n", hostInterfacePrefix+"*")

	// Every leased port is pinned to its address, in IP and in ARP, so no sandbox can send as another.
	fmt.Fprintf(&b, "\tchain prerouting {\n\t\ttype filter hook prerouting priority filter; policy accept;\n")
	for _, address := range leases {
		// The anti-spoof pair pins v4 and ARP only, so v6 dies at the port it came in on, named by that port.
		fmt.Fprintf(&b, "\t\tiifname %[1]q ether type ip6 %[2]s\n", s.hostInterface(address), logStatement(RuleIPv6))
		// nft reads a VLAN-tagged frame's type as 8021q, so the pins below miss it, and the host strips a VID 0 tag and takes the frame.
		fmt.Fprintf(&b, "\t\tiifname %[1]q ether type != { ip, arp } drop\n", s.hostInterface(address))
		fmt.Fprintf(&b, "\t\tiifname %[1]q ether type ip ip saddr != %[2]s drop\n", s.hostInterface(address), address)
		fmt.Fprintf(&b, "\t\tiifname %[1]q arp saddr ip != %[2]s drop\n", s.hostInterface(address), address)
	}
	b.WriteString("\t}\n}\n")

	return b.String()
}

// writeProxied lets one sandbox reach a proxy's ports, up to its share.
func (s *Service) writeProxied(b *strings.Builder, chain Chain, ports string, most int) {
	proxied := fmt.Sprintf("iifname %q ip saddr %s ip daddr %s tcp dport %s", s.cfg.Bridge, chain.Address, s.gateway, ports)
	// Each rule counts only its own sandbox's connections, so one sandbox past its share never refuses another (SHARD-350).
	over := fmt.Sprintf("%s ct count over %d", proxied, most)
	fmt.Fprintf(b, "\t\t%s %s\n\t\t%s drop\n\t\t%s accept\n", over, logStatement(RuleLimit), over, proxied)
}

// writeSSHRedirects turns the sandbox's connections to each server it holds a key for to the ssh proxy, and no other connection.
func (s *Service) writeSSHRedirects(b *strings.Builder, chain Chain) {
	for i, target := range chain.SSH {
		match := target.Addr.String()
		if target.Host != "" {
			match = "@" + sshSetName(s.hostInterface(chain.Address), i)
		}
		fmt.Fprintf(b, "\t\tiifname %q ip saddr %s ip daddr %s tcp dport %d dnat ip to %s:%d\n", s.cfg.Bridge, chain.Address, match, target.Port, s.gateway, sshproxy.Port)
	}
}

// nftLine is where nft names the line of its stdin it refused.
var nftLine = regexp.MustCompile(`/dev/stdin:(\d+):`)

// refused says when the line nft refused is in the bridge table, the one part of the ruleset a kernel without nf_tables bridge support cannot load.
func refused(err error, ruleset string) error {
	match := nftLine.FindStringSubmatch(err.Error())
	if match == nil {
		return err
	}
	line, convErr := strconv.Atoi(match[1])
	if convErr != nil {
		return errors.Join(err, fmt.Errorf("read the line nft refused: %w", convErr))
	}
	if !bridgeLine(ruleset, line) {
		return err
	}

	return fmt.Errorf("the kernel refused a rule of the bridge table that keeps sandboxes apart: it lacks nf_tables bridge support (CONFIG_NF_TABLES_BRIDGE) or a module that rule needs: %w", err)
}

// bridgeLine reports whether line n of the ruleset, counted from 1, belongs to the bridge family.
func bridgeLine(ruleset string, n int) bool {
	lines := strings.Split(ruleset, "\n")
	if n < 1 || n > len(lines) {
		return false
	}

	header := fmt.Sprintf("table %s %s", bridgeFamily, tableName)
	if strings.HasPrefix(lines[n-1], header) || strings.HasPrefix(lines[n-1], "delete "+header) {
		return true
	}
	start := slices.Index(lines, header+" {")

	return start >= 0 && n-1 > start
}

func chainName(host string) string { return "egress_" + host }

func privateChainName(host string) string { return "private_" + host }

func prefixList(prefixes []netip.Prefix) string {
	cidrs := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		cidrs = append(cidrs, prefix.String())
	}

	return strings.Join(cidrs, ", ")
}

// writePolicyChain is one sandbox's policy: the address of a refused name, its rules in order, then the logged default drop.
func (s *Service) writePolicyChain(b *strings.Builder, chain Chain) {
	fmt.Fprintf(b, "\n\tchain %s {\n", chainName(s.hostInterface(chain.Address)))
	// A name the resolver refused fails at once on a port the proxy does not take, before any rule, as an allow any would send it out to hang.
	fmt.Fprintf(b, "\t\tip daddr %s %s\n", dns.Refused, logStatement(RuleRefused))
	fmt.Fprintf(b, "\t\tip daddr %s meta l4proto tcp reject with tcp reset\n", dns.Refused)
	fmt.Fprintf(b, "\t\tip daddr %s reject with icmp port-unreachable\n", dns.Refused)
	for _, rule := range chain.Rules {
		for _, line := range render(rule, s.hostInterface(chain.Address)) {
			fmt.Fprintf(b, "\t\t%s\n", line)
		}
	}
	fmt.Fprintf(b, "\t\t%s\n\t\tdrop\n\t}\n", logStatement(RuleDefault))
}

// writePrivateJumps sends an opened range to the sandbox's own private chain before the floor, which still drops it for a sandbox with no policy.
func (s *Service) writePrivateJumps(b *strings.Builder, chains []Chain) {
	opened := prefixList(s.cfg.Floor.Opened)
	if opened == "" {
		return
	}
	for _, chain := range chains {
		if !chain.Policy {
			continue
		}
		fmt.Fprintf(b, "\t\tip saddr %s ip daddr { %s } jump %s\n", chain.Address, opened, privateChainName(s.hostInterface(chain.Address)))
	}
}

// writePrivateChain is the same policy for a destination the host opened: an allow counts only through a prefix that names private space, and what none allows drops as private.
func (s *Service) writePrivateChain(b *strings.Builder, chain Chain) {
	fmt.Fprintf(b, "\n\tchain %s {\n", privateChainName(s.hostInterface(chain.Address)))
	for _, rule := range chain.Rules {
		for _, line := range render(rule.reachingPrivate(), s.hostInterface(chain.Address)) {
			fmt.Fprintf(b, "\t\t%s\n", line)
		}
	}
	fmt.Fprintf(b, "\t\t%s\n\t\tdrop\n\t}\n", logStatement(RulePrivate))
}

// reachingPrivate narrows an allow to the prefixes that name private space, so any, 0.0.0.0/0 or a name never opens a range the host opened; a deny keeps all of its own.
func (rule Compiled) reachingPrivate() Compiled {
	if rule.Action != models.ActionAllow {
		return rule
	}
	rule.Host, rule.Suffix = "", false
	rule.Prefixes = slices.DeleteFunc(slices.Clone(rule.Prefixes), func(p netip.Prefix) bool { return !NamesPrivate(p) })

	return rule
}

// render is one nft rule, and two when it drops: the verdict ends the packet, so the log goes on its own
// rule before it. A rule that resolved to no prefix matches nothing, and nft refuses an empty set, so it
// is left out and the chain's own drop says what happens to what it named.
func render(rule Compiled, host string) []string {
	if rule.Host != "" {
		return renderNamed(rule, setName(host, rule), sharedName(host, rule))
	}
	if len(rule.Prefixes) == 0 {
		return []string{"# no address"}
	}

	var parts []string

	parts = append(parts, fmt.Sprintf("ip daddr { %s }", prefixList(rule.Prefixes)))

	if rule.Protocol != "" {
		parts = append(parts, "meta l4proto "+rule.Protocol)
	}
	if len(rule.Ports) != 0 {
		parts = append(parts, fmt.Sprintf("%s dport { %s }", rule.Protocol, portList(rule.Ports)))
	}

	match := strings.Join(parts, " ")
	if rule.Action == models.ActionAllow {
		return []string{match + " accept"}
	}

	return []string{match + " " + logLine("rule="+rule.ID+" sum="+rule.Sum), match + " drop"}
}

// The ids a decision carries when no rule of the policy decided it.
const (
	RulePrivate = "private"
	RuleDefault = "default"
	RuleLocal   = "local"
	RuleNone    = "none"
	RuleMissing = "missing"
	RuleResolve = "resolve"
	RuleIPv6    = "ipv6"
	// RuleRefused is a connection to the address the resolver gives a name the policy refuses, on a port the proxy does not take.
	RuleRefused = "refused"
	// RuleCertificate is the proxy's second record of an allowed request it never sent, because the upstream failed the certificate check.
	RuleCertificate = "certificate"
	// RuleTunnel is a connection the policy allows whose VPN is down or could not reach the far side.
	RuleTunnel = "tunnel"
	// RuleStack is a VM host's drop: the frames end in the daemon, so nothing a policy allows leaves except through the proxy.
	RuleStack = "stack"
	// RuleUnapplied is the judge's drop before the first apply, and RuleLimit a new flow or proxy connection past the sandbox's share.
	RuleUnapplied = "unapplied"
	RuleLimit     = netstack.RuleLimit
	// RuleRedirect is the stack's drop of a fronted sandbox's 80 or 443 that its connection tracking kept off the proxy.
	RuleRedirect = netstack.RuleRedirect
)

// LogPrefix starts every line the chains write into the kernel ring, so shard logs can pick them out.
const LogPrefix = "shard-egress"

// logStatement writes one line into the kernel ring and names the rule that wrote it. The ring is shared and
// short, so a probe storm must not fill it: each statement carries its own limit.
func logStatement(id string) string {
	return logLine("rule=" + id)
}

func logLine(fields string) string {
	return fmt.Sprintf("limit rate 2/second burst 10 packets log prefix %q", LogPrefix+" "+fields+" ")
}
