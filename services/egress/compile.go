package egress

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/sshkey"
)

// Records is the part of the sandbox repository the compiler reads.
type Records interface {
	List() ([]models.Sandbox, error)
}

// Resolver turns a name into addresses; the default asks the sandbox nameservers, so host and guest agree.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Service compiles every sandbox's policy into the chains the network service renders.
type Service struct {
	policies *Store
	records  Records
	resolver Resolver
	// gateway is where shard's resolver listens: the one DNS destination a policy sandbox may reach.
	gateway netip.Addr
	local   network.Local
	floor   network.Floor
	keys    SSHKeys
	vpns    VPNs
}

// VPNs reads what is behind each VPN now.
type VPNs interface {
	Routes(name string) []netip.Prefix
}

// SSHKeys reads the servers a key is allowed on.
type SSHKeys interface {
	Get(name string) (models.SSHKey, error)
}

// New wires a compiler over the stores. A nil resolver resolves through the nameservers.
func New(policies *Store, records Records, gateway netip.Addr, nameservers []netip.Addr, resolver Resolver) *Service {
	if resolver == nil {
		resolver = ResolveThrough(onDNSPort(nameservers))
	}

	return &Service{policies: policies, records: records, resolver: resolver, gateway: gateway}
}

// WithFloor opens to the proxy the private ranges the host opened, which a policy rule must still name.
func (s *Service) WithFloor(floor network.Floor) *Service {
	s.floor = floor

	return s
}

// WithSSHKeys compiles the servers of each sandbox's ssh keys into its chain.
func (s *Service) WithSSHKeys(keys SSHKeys) *Service {
	s.keys = keys

	return s
}

// WithVPNs compiles the ranges behind each sandbox's VPNs into its chain.
func (s *Service) WithVPNs(vpns VPNs) *Service {
	s.vpns = vpns

	return s
}

// behind is every range behind the sandbox's VPNs, folded, as nft refuses overlapping intervals in one set.
func (s *Service) behind(sb models.Sandbox) []netip.Prefix {
	if s.vpns == nil {
		return nil
	}
	var routes []netip.Prefix
	for _, name := range sb.VPNs {
		routes = append(routes, s.vpns.Routes(name)...)
	}

	return network.Fold(routes)
}

func onDNSPort(nameservers []netip.Addr) []netip.AddrPort {
	addrs := make([]netip.AddrPort, 0, len(nameservers))
	for _, ns := range nameservers {
		addrs = append(addrs, netip.AddrPortFrom(ns, 53))
	}

	return addrs
}

// Effective is what the host enforces for one sandbox: the policy's own rules, and the DNS they need. The record names the policy.
type Effective struct {
	// Missing is set when the record names a policy the store no longer holds: then everything is dropped.
	Missing bool            `json:"missing,omitempty"`
	Rules   []EffectiveRule `json:"rules"`
}

// EffectiveRule is one rule and, when the policy did not write it, what did.
type EffectiveRule struct {
	models.Rule
	// ID is the rule's place in the effective order, so the proxy and the host name the same rule in a log.
	ID      string `json:"id"`
	Implied string `json:"implied,omitempty" enum:"dns,dns-rule" doc:"Set on a rule the policy did not write: dns when a name rule opened DNS, dns-rule when a dns rule did."`
}

// Effective reads what the host enforces for the sandbox. A sandbox with no policy has no rules and reaches
// the internet and nothing private.
func (s *Service) Effective(sb models.Sandbox) (Effective, error) {
	if sb.Policy == "" {
		return Effective{}, nil
	}

	policy, err := s.policies.Get(sb.Policy)
	if errors.Is(err, ErrNotFound) {
		return Effective{Missing: true}, nil
	}
	if err != nil {
		return Effective{}, err
	}

	var rules []EffectiveRule
	// A dns rule and a name rule open the same door, and the operator should read which one did it.
	implied := "dns"
	for _, rule := range policy.Rules {
		if rule.Destination.Kind == models.DestinationGroup && rule.Destination.Value == GroupDNS {
			implied = "dns-rule"
		}
		rules = append(rules, EffectiveRule{Rule: rule})
	}

	// A name is no use to a guest that cannot resolve it, so a policy that names one opens DNS to shard's resolver.
	if OpensDNS(policy) {
		var dns []EffectiveRule
		for _, proto := range []string{"udp", "tcp"} {
			dns = append(dns, EffectiveRule{
				Rule: models.Rule{
					Action:      models.ActionAllow,
					Destination: models.Destination{Kind: models.DestinationCIDR, Value: s.gateway.String()},
					Protocol:    proto,
					Ports:       []int{53},
				},
				Implied: implied,
			})
		}
		rules = append(dns, rules...)
	}

	for i := range rules {
		rules[i].ID = strconv.Itoa(i + 1)
	}

	return Effective{Rules: rules}, nil
}

// Fronted says the sandbox's web traffic goes through the proxy, which a policy or a secret asks for.
func Fronted(sb models.Sandbox) bool {
	return sb.Policy != "" || len(sb.Secrets) != 0 || len(sb.SandboxSecrets) != 0
}

// chained says the sandbox needs a chain of its own on the host.
func chained(sb models.Sandbox) bool {
	return Fronted(sb) || len(sb.SSHKeys) != 0
}

// sshTargets is every server of the sandbox's keys once; a key removed with --force has none.
func (s *Service) sshTargets(sb models.Sandbox) ([]network.SSHTarget, error) {
	if s.keys == nil {
		return nil, nil
	}
	var targets []network.SSHTarget
	for _, name := range sb.SSHKeys {
		key, err := s.keys.Get(name)
		if errors.Is(err, sshkey.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, server := range key.Servers {
			target := network.SSHTarget{Host: server.Host, Port: server.Port}
			if addr, err := netip.ParseAddr(server.Host); err == nil {
				target.Host, target.Addr = "", addr
			}
			if !slices.Contains(targets, target) {
				targets = append(targets, target)
			}
		}
	}

	return targets, nil
}

// Chains compiles one chain per fronted sandbox with an address, since a lease outlives a stop; a held sandbox's *network.HeldChains comes with every chain.
// It asks no nameserver, so a start takes as long with a dead one, however many policies name a host.
func (s *Service) Chains(ctx context.Context) ([]network.Chain, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// nil log: the daemon tasks already name a bad record, so the compiler just skips it and goes on (SHARD-343).
	sandboxes, err := sandboxstate.ListReadable(s.records, nil)
	if err != nil {
		return nil, err
	}

	var chains []network.Chain
	held := map[string]error{}
	for _, sb := range sandboxes {
		// A skip would leave a live sandbox no rule can match open, so the compile refuses it (SHARD-565).
		if chained(sb) && sb.State.Live() && !sb.Address.IsValid() {
			return nil, fmt.Errorf("sandbox %s is %s with no address on record, so no egress rule can guard it", sb.ID, sb.State)
		}
		// A failed create is terminal and never runs, and its teardown may have given its address to another sandbox.
		if !chained(sb) || !sb.Address.IsValid() || sb.State == models.StateFailed {
			continue
		}

		chain := network.Chain{ID: sb.ID, Address: sb.Address.Addr(), Policy: sb.Policy != "", SSHOnly: !Fronted(sb)}
		chain.SSH, err = s.sshTargets(sb)
		if err != nil {
			held[sb.ID] = fmt.Errorf("read the servers of its ssh keys: %w", err)
		}
		if !chain.Policy {
			chains = append(chains, chain)

			continue
		}

		// Without a policy nothing behind a VPN is open, and the private floor drops all of it.
		chain.VPN = s.behind(sb)
		effective, err := s.Effective(sb)
		if err != nil {
			return nil, fmt.Errorf("sandbox %s: %w", sb.ID, err)
		}

		whole, err := compileChain(chain, effective.Rules)
		if err != nil {
			// A chain with no rules is closed: web goes to the proxy, DNS to the resolver, and the rest is dropped.
			chains = append(chains, chain)
			held[sb.ID] = fmt.Errorf("policy %s, on a closed chain: %w", sb.Policy, err)

			continue
		}
		chains = append(chains, whole)
	}

	if len(held) != 0 {
		return chains, &network.HeldChains{Errs: held}
	}

	return chains, nil
}

// compileChain puts every rule into the chain, or none: a chain missing one rule may have lost a deny.
func compileChain(chain network.Chain, rules []EffectiveRule) (network.Chain, error) {
	for _, rule := range rules {
		compiled, err := compile(rule)
		if err != nil {
			return network.Chain{}, err
		}
		chain.Rules = append(chain.Rules, compiled)
	}

	return chain, nil
}

// Compiles compiles the policy as an apply does, and also looks up every whole name, so a typo never lands in a stored policy.
// Only a save looks names up: an apply matches a name through the sandbox's own lookups and needs no address.
func (s *Service) Compiles(ctx context.Context, policy models.Policy) error {
	for _, rule := range policy.Rules {
		if _, err := compile(EffectiveRule{Rule: rule}); err != nil {
			return fmt.Errorf("rule %q: %w", FormatRule(rule), err)
		}
		if rule.Destination.Kind != models.DestinationDomain || strings.Contains(rule.Destination.Value, "*") {
			continue
		}
		if _, err := s.resolve(ctx, rule.Destination.Value); err != nil {
			return fmt.Errorf("rule %q: %w", FormatRule(rule), err)
		}
	}

	return nil
}

func compile(rule EffectiveRule) (network.Compiled, error) {
	compiled := network.Compiled{ID: rule.ID, Sum: RuleSum(rule.Rule), Action: rule.Action, Protocol: rule.Protocol, Ports: slices.Clone(rule.Ports)}

	switch rule.Destination.Kind {
	case models.DestinationCIDR:
		prefix, err := parseCIDR(rule.Destination.Value)
		if err != nil {
			return network.Compiled{}, err
		}
		compiled.Prefixes = []netip.Prefix{prefix}
	case models.DestinationGroup:
		compiled.Prefixes = slices.Clone(network.Groups[rule.Destination.Value])
	case models.DestinationDomain:
		// The chain matches a name through the sandbox's own lookups, never an address the host resolved, which a shared address would open to every name on it.
		compiled.Host = rule.Destination.Value
	case models.DestinationDomainSuffix:
		compiled.Host, compiled.Suffix = rule.Destination.Value, true
	case models.DestinationVPN:
		// The VPN forwarder judges it. With no prefix it matches nothing on the host's own network.
	default:
		return network.Compiled{}, fmt.Errorf("the host cannot enforce a %s rule", rule.Destination.Kind)
	}

	return compiled, nil
}

// resolve is done on the host, for a save and for the proxy, so a guest that answers its own lookups changes nothing.
func (s *Service) resolve(ctx context.Context, host string) ([]netip.Prefix, error) {
	addrs, err := s.resolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s through the sandbox nameservers: %w", host, err)
	}

	prefixes := make([]netip.Prefix, 0, len(addrs))
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.Is4() {
			continue
		}
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("resolve %s: no IPv4 address", host)
	}

	slices.SortFunc(prefixes, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })

	return slices.Compact(prefixes), nil
}
