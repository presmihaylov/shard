package hostfw_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/pkg/hostfw"
)

var hole = hostfw.Hole{
	Name:      "shard",
	Marker:    "managed-by-shard",
	Interface: "shard0",
	Policy:    "shard-forwarding",
	Rules: []hostfw.Rule{
		{Chain: "INPUT", Match: []string{"-d", "10.87.0.1/32", "-i", "shard0", "-p", "udp", "-m", "udp", "--dport", "53"}},
		{Chain: "FORWARD", Match: []string{"-i", "shard0"}},
	},
}

const (
	inputLine   = "-A INPUT -d 10.87.0.1/32 -i shard0 -p udp -m udp --dport 53 -m comment --comment managed-by-shard -j ACCEPT"
	forwardLine = "-A FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT"
	open        = "-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-P OUTPUT ACCEPT\n"
	ufw         = "-P INPUT DROP\n-P FORWARD DROP\n-P OUTPUT ACCEPT\n-N ufw-before-input\n-A INPUT -j ufw-before-input\n-A FORWARD -j ufw-before-forward\n"
)

// exitError is a failed command's exit status, as *exec.ExitError carries it.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (e exitError) ExitCode() int { return int(e) }

type answer struct {
	out  string
	code int
}

// fakeHost answers each command line it knows and passes any other with no output, recording every call.
type fakeHost struct {
	answers map[string]answer
	calls   []string
}

func (f *fakeHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call)
	a := f.answers[call]
	if a.code != 0 {
		return []byte(a.out), fmt.Errorf("%s: %w", call, exitError(a.code))
	}

	return []byte(a.out), nil
}

func iptablesHost(answers map[string]answer) (*fakeHost, *hostfw.Manager) {
	f := &fakeHost{answers: answers}

	return f, hostfw.New(f.run, "iptables", "")
}

func requireCalls(t *testing.T, f *fakeHost, want ...string) {
	t.Helper()

	if !slices.Equal(f.calls, want) {
		t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(f.calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// A host whose chains drop nothing gets no rule, so the bridge works as it did and nothing new appears.
func TestEnsureRulesLeavesAHostThatDoesNotFilter(t *testing.T) {
	cases := map[string]string{
		"every chain accepts":              open,
		"a chain the hole does not use":    "-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-P OUTPUT DROP\n-A OUTPUT -j DROP\n",
		"only the hole's own rules remain": open + inputLine + "\n",
	}
	for name, listing := range cases {
		t.Run(name, func(t *testing.T) {
			f, m := iptablesHost(map[string]answer{"iptables -w -S": {out: listing}})

			if err := m.EnsureRules(t.Context(), hole); err != nil {
				t.Fatalf("EnsureRules: %v", err)
			}
			requireCalls(t, f, "iptables -w -S")
		})
	}
}

// A chain that drops, by its policy or by a rule of another, gets the hole's rules after the host's own, or before a rule that drops everything.
func TestEnsureRulesOpensAChainThatDrops(t *testing.T) {
	cases := map[string]struct {
		listing string
		want    []string
	}{
		"ufw": {ufw, []string{
			"iptables -w -S",
			"iptables -w -A INPUT -d 10.87.0.1/32 -i shard0 -p udp -m udp --dport 53 -m comment --comment managed-by-shard -j ACCEPT",
			"iptables -w -A FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT",
		}},
		"an accept policy, then a drop": {"-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-A INPUT -j DROP\n", []string{
			"iptables -w -S",
			"iptables -w -I INPUT 1 -d 10.87.0.1/32 -i shard0 -p udp -m udp --dport 53 -m comment --comment managed-by-shard -j ACCEPT",
			"iptables -w -A FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT",
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, m := iptablesHost(map[string]answer{"iptables -w -S": {out: c.listing}})

			if err := m.EnsureRules(t.Context(), hole); err != nil {
				t.Fatalf("EnsureRules: %v", err)
			}
			requireCalls(t, f, c.want...)
		})
	}
}

// The timer's quiet pass is one listing: rules a reload has not flushed are found there and touched no further.
func TestEnsureRulesFindsItsRulesInOneListing(t *testing.T) {
	f, m := iptablesHost(map[string]answer{"iptables -w -S": {out: ufw + inputLine + "\n" + forwardLine + "\n"}})

	if err := m.EnsureRules(t.Context(), hole); err != nil {
		t.Fatalf("EnsureRules: %v", err)
	}
	requireCalls(t, f, "iptables -w -S")
}

// iptables prints the rule in another order than Match on some versions; -C is what says the marked rule is the hole's.
const reorderedForward = "-A FORWARD -m comment --comment managed-by-shard -i shard0 -j ACCEPT"

// An iptables that prints a rule in another order still holds it, and -C is what says so.
func TestEnsureRulesTrustsTheCheckOverTheListing(t *testing.T) {
	f, m := iptablesHost(map[string]answer{"iptables -w -S": {out: ufw + inputLine + "\n" + reorderedForward + "\n"}})

	if err := m.EnsureRules(t.Context(), hole); err != nil {
		t.Fatalf("EnsureRules: %v", err)
	}
	requireCalls(t, f, "iptables -w -S", "iptables -w -C FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT")
}

// Only exit status 1 means the rule is missing; any other failure of the check is the caller's to see.
func TestEnsureRulesReturnsAFailedCheck(t *testing.T) {
	f, m := iptablesHost(map[string]answer{
		"iptables -w -S": {out: ufw + inputLine + "\n" + reorderedForward + "\n"},
		"iptables -w -C FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT": {out: "Another app is currently holding the xtables lock", code: 4},
	})

	err := m.EnsureRules(t.Context(), hole)
	if err == nil || !strings.Contains(err.Error(), "check the FORWARD chain") {
		t.Fatalf("EnsureRules = %v, want the failed check", err)
	}
	if slices.ContainsFunc(f.calls, func(call string) bool { return !strings.Contains(call, " -S") && !strings.Contains(call, " -C ") }) {
		t.Errorf("EnsureRules changed a chain after a failed check: %q", f.calls)
	}
}

// twoWay is the bridge's FORWARD share as the network service asks for it: out of the bridge, and the replies.
var twoWay = hostfw.Hole{
	Name:      "shard",
	Marker:    "managed-by-shard",
	Interface: "shard0",
	Rules: []hostfw.Rule{
		{Chain: "INPUT", Match: []string{"-d", "10.87.0.1/32", "-i", "shard0", "-p", "udp", "-m", "udp", "--dport", "53"}},
		{Chain: "FORWARD", Match: []string{"-i", "shard0"}},
		{Chain: "FORWARD", Match: []string{"-o", "shard0", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED"}},
	},
}

const (
	inputRule   = "-d 10.87.0.1/32 -i shard0 -p udp -m udp --dport 53 -m comment --comment managed-by-shard -j ACCEPT"
	forwardOut  = "-i shard0 -m comment --comment managed-by-shard -j ACCEPT"
	forwardBack = "-o shard0 -m conntrack --ctstate RELATED,ESTABLISHED -m comment --comment managed-by-shard -j ACCEPT"
	hostDeny    = "-d 203.0.113.7/32 -j DROP"
)

// filterTable is iptables' filter table: it answers -S, -A, -I, -D and -C over its chains, and fails the
// test when a change leaves a chain without a rule of the hole it held before that change.
type filterTable struct {
	t        *testing.T
	policies map[string]string
	chains   map[string][]string
	calls    []string
}

func newFilterTable(t *testing.T, forwardPolicy string, chains map[string][]string) (*filterTable, *hostfw.Manager) {
	f := &filterTable{t: t, policies: map[string]string{"INPUT": "ACCEPT", "FORWARD": forwardPolicy, "OUTPUT": "ACCEPT"}, chains: chains}

	return f, hostfw.New(f.run, "iptables", "")
}

// newAtomicFilterTable is newFilterTable with iptables-restore, which moves rules in one transaction.
func newAtomicFilterTable(t *testing.T, forwardPolicy string, chains map[string][]string) (*filterTable, *hostfw.Manager) {
	f, m := newFilterTable(t, forwardPolicy, chains)

	return f, m.WithRestore(f.restore)
}

func (f *filterTable) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	if args[1] == "-S" {
		return []byte(f.listing()), nil
	}

	before := f.snapshot()
	if err := f.apply(args[1:]); err != nil {
		return nil, err
	}
	f.requireLive(before)

	return nil, nil
}

// restore applies the script's lines in order and checks continuity only once, after the commit, as the kernel would show it.
func (f *filterTable) restore(_ context.Context, script string) error {
	f.calls = append(f.calls, "iptables-restore "+script)
	lines := strings.Split(strings.TrimSpace(script), "\n")
	if len(lines) < 2 || lines[0] != "*filter" || lines[len(lines)-1] != "COMMIT" {
		return fmt.Errorf("a script outside *filter ... COMMIT: %q", script)
	}

	before := f.snapshot()
	staged := f.snapshot()
	committed := f.chains
	f.chains = staged
	for _, line := range lines[1 : len(lines)-1] {
		if err := f.apply(strings.Fields(line)); err != nil {
			f.chains = committed

			return fmt.Errorf("line %q: %w", line, err)
		}
	}
	f.requireLive(before)

	return nil
}

// apply is one iptables verb, its arguments after -w.
func (f *filterTable) apply(args []string) error {
	chain := args[1]
	switch args[0] {
	case "-A":
		f.chains[chain] = append(f.chains[chain], strings.Join(args[2:], " "))
	case "-I":
		at, err := strconv.Atoi(args[2])
		if err != nil || at < 1 || at > len(f.chains[chain])+1 {
			return fmt.Errorf("index of insertion %q too big: %w", args[2], exitError(1))
		}
		f.chains[chain] = slices.Insert(f.chains[chain], at-1, strings.Join(args[3:], " "))
	case "-D":
		at := slices.Index(f.chains[chain], strings.Join(args[2:], " "))
		if at < 0 {
			return exitError(1)
		}
		f.chains[chain] = slices.Delete(f.chains[chain], at, at+1)
	case "-C":
		if !slices.Contains(f.chains[chain], strings.Join(args[2:], " ")) {
			return exitError(1)
		}
	}

	return nil
}

func (f *filterTable) snapshot() map[string][]string {
	copied := make(map[string][]string, len(f.chains))
	for chain, rules := range f.chains {
		copied[chain] = slices.Clone(rules)
	}

	return copied
}

// requireLive fails the test when a change left a chain without a bridge accept a packet could reach before it.
func (f *filterTable) requireLive(before map[string][]string) {
	for chain := range before {
		for _, rule := range []string{inputRule, forwardOut, forwardBack} {
			if slices.Contains(live(before[chain]), rule) && !slices.Contains(live(f.chains[chain]), rule) {
				f.t.Errorf("%q left %s without %q", f.calls[len(f.calls)-1], chain, rule)
			}
		}
	}
}

// live is the rules a packet can reach: those ahead of the first that drops everything.
func live(rules []string) []string {
	end := slices.IndexFunc(rules, func(rule string) bool { return rule == "-j DROP" || strings.HasPrefix(rule, "-j REJECT") })
	if end < 0 {
		return rules
	}

	return rules[:end]
}

func (f *filterTable) listing() string {
	var b strings.Builder
	for _, chain := range []string{"INPUT", "FORWARD", "OUTPUT"} {
		fmt.Fprintf(&b, "-P %s %s\n", chain, f.policies[chain])
	}
	for _, chain := range []string{"INPUT", "FORWARD", "OUTPUT"} {
		for _, rule := range f.chains[chain] {
			fmt.Fprintf(&b, "-A %s %s\n", chain, rule)
		}
	}

	return b.String()
}

func requireChain(t *testing.T, f *filterTable, chain string, want ...string) {
	t.Helper()

	if !slices.Equal(f.chains[chain], want) {
		t.Errorf("%s:\n  %s\nwant:\n  %s", chain, strings.Join(f.chains[chain], "\n  "), strings.Join(want, "\n  "))
	}
}

// A drop the host wrote comes before the bridge's accepts, so it still stops a sandbox, and a second pass changes nothing.
func TestEnsureRulesKeepsTheHostsDropAhead(t *testing.T) {
	f, m := newFilterTable(t, "DROP", map[string][]string{"FORWARD": {hostDeny, "-j DOCKER-USER"}})

	for range 2 {
		if err := m.EnsureRules(t.Context(), twoWay); err != nil {
			t.Fatalf("EnsureRules: %v", err)
		}
	}
	requireChain(t, f, "FORWARD", hostDeny, "-j DOCKER-USER", forwardOut, forwardBack)
	requireChain(t, f, "INPUT", inputRule)
	if last := f.calls[len(f.calls)-1]; last != "iptables -w -S" {
		t.Errorf("the second pass ended with %q, want the listing alone", last)
	}
}

// Rules an older shard put at the top, or that the host later appended a rule after, move behind the host's
// rules: the new copy goes in before the old one goes, so the bridge never loses its accept.
func TestEnsureRulesMovesItsRulesBehindTheHosts(t *testing.T) {
	f, m := newFilterTable(t, "DROP", map[string][]string{
		"INPUT":   {inputRule},
		"FORWARD": {forwardOut, forwardBack, "-j DOCKER-USER", "-j DOCKER-FORWARD", hostDeny},
	})

	if err := m.EnsureRules(t.Context(), twoWay); err != nil {
		t.Fatalf("EnsureRules: %v", err)
	}
	requireChain(t, f, "FORWARD", "-j DOCKER-USER", "-j DOCKER-FORWARD", hostDeny, forwardOut, forwardBack)
	requireChain(t, f, "INPUT", inputRule)
	requireCalls2(t, f.calls,
		"iptables -w -S",
		"iptables -w -A FORWARD "+forwardOut,
		"iptables -w -A FORWARD "+forwardBack,
		"iptables -w -D FORWARD "+forwardOut,
		"iptables -w -D FORWARD "+forwardBack,
	)
}

// A rule that drops every packet is the chain's policy written as a rule, so the accepts go just before it, as they do before a policy.
func TestEnsureRulesGoesBeforeACatchAll(t *testing.T) {
	reject := "-j REJECT --reject-with icmp-host-prohibited"
	ssh := "-p tcp -m tcp --dport 22 -j ACCEPT"
	f, m := newFilterTable(t, "ACCEPT", map[string][]string{
		"INPUT":   {ssh, reject},
		"FORWARD": {hostDeny, reject},
	})

	if err := m.EnsureRules(t.Context(), twoWay); err != nil {
		t.Fatalf("EnsureRules: %v", err)
	}
	requireChain(t, f, "INPUT", ssh, inputRule, reject)
	requireChain(t, f, "FORWARD", hostDeny, forwardOut, forwardBack, reject)
}

// Accepts the host's catch-all shadows carry nothing, so they go first, and their replacements go in ahead of the catch-all.
func TestEnsureRulesBringsRulesBackFromBehindACatchAll(t *testing.T) {
	f, m := newFilterTable(t, "ACCEPT", map[string][]string{
		"INPUT":   {inputRule},
		"FORWARD": {hostDeny, "-j DROP", forwardOut, forwardBack},
	})

	if err := m.EnsureRules(t.Context(), twoWay); err != nil {
		t.Fatalf("EnsureRules: %v", err)
	}
	requireChain(t, f, "FORWARD", hostDeny, forwardOut, forwardBack, "-j DROP")
}

// With iptables-restore, a catch-all between the bridge's rules splits them into a live copy and a shadowed
// one; the move is one transaction, so the live accept never leaves before its replacement is in.
func TestEnsureRulesMovesASplitGroupInOneTransaction(t *testing.T) {
	for name, forward := range map[string][]string{
		"split":     {forwardOut, hostDeny, "-j DROP", forwardBack},
		"duplicate": {forwardOut, "-j DROP", forwardOut, forwardBack},
	} {
		t.Run(name, func(t *testing.T) {
			f, m := newAtomicFilterTable(t, "ACCEPT", map[string][]string{"INPUT": {inputRule}, "FORWARD": slices.Clone(forward)})

			for range 2 {
				if err := m.EnsureRules(t.Context(), twoWay); err != nil {
					t.Fatalf("EnsureRules: %v", err)
				}
			}
			want := []string{forwardOut, forwardBack, "-j DROP"}
			if name == "split" {
				want = slices.Insert(want, 0, hostDeny)
			}
			requireChain(t, f, "FORWARD", want...)
			requireChain(t, f, "INPUT", inputRule)
		})
	}
}

// Without iptables-restore a split group still moves without a gap: the shadowed copy goes first, the new
// copies go in, and the live copy goes last. A shadowed twin of a live copy cannot be dropped alone, so
// nothing changes and the error says why.
func TestEnsureRulesMovesASplitGroupCommandByCommand(t *testing.T) {
	f, m := newFilterTable(t, "ACCEPT", map[string][]string{"INPUT": {inputRule}, "FORWARD": {forwardOut, hostDeny, "-j DROP", forwardBack}})

	for range 2 {
		if err := m.EnsureRules(t.Context(), twoWay); err != nil {
			t.Fatalf("EnsureRules: %v", err)
		}
	}
	requireChain(t, f, "FORWARD", hostDeny, forwardOut, forwardBack, "-j DROP")

	twins := []string{forwardOut, "-j DROP", forwardOut, forwardBack}
	f, m = newFilterTable(t, "ACCEPT", map[string][]string{"INPUT": {inputRule}, "FORWARD": slices.Clone(twins)})
	err := m.EnsureRules(t.Context(), twoWay)
	if err == nil || !strings.Contains(err.Error(), "needs iptables-restore") {
		t.Fatalf("EnsureRules = %v, want the refusal", err)
	}
	requireChain(t, f, "FORWARD", twins...)
}

// The upgrade from rules an older shard put at the top is one iptables-restore transaction per chain.
func TestEnsureRulesMovesItsRulesInOneTransaction(t *testing.T) {
	f, m := newAtomicFilterTable(t, "DROP", map[string][]string{
		"INPUT":   {inputRule},
		"FORWARD": {forwardOut, forwardBack, "-j DOCKER-USER", "-j DOCKER-FORWARD"},
	})

	if err := m.EnsureRules(t.Context(), twoWay); err != nil {
		t.Fatalf("EnsureRules: %v", err)
	}
	requireChain(t, f, "FORWARD", "-j DOCKER-USER", "-j DOCKER-FORWARD", forwardOut, forwardBack)
	requireCalls2(t, f.calls,
		"iptables -w -S",
		"iptables-restore *filter\n"+
			"-D FORWARD "+forwardOut+"\n"+
			"-D FORWARD "+forwardBack+"\n"+
			"-A FORWARD "+forwardOut+"\n"+
			"-A FORWARD "+forwardBack+"\n"+
			"COMMIT\n",
	)
}

// A transaction iptables-restore refuses changes nothing and says which interface it was for.
func TestEnsureRulesReturnsARefusedTransaction(t *testing.T) {
	f, m := newFilterTable(t, "DROP", map[string][]string{"INPUT": {inputRule}, "FORWARD": {forwardOut, forwardBack, hostDeny}})
	m.WithRestore(func(context.Context, string) error { return errors.New("iptables-restore: line 2 failed") })

	err := m.EnsureRules(t.Context(), twoWay)
	if err == nil || !strings.Contains(err.Error(), "line 2 failed") {
		t.Fatalf("EnsureRules = %v, want the refusal", err)
	}
	requireChain(t, f, "FORWARD", forwardOut, forwardBack, hostDeny)
}

func requireCalls2(t *testing.T, calls []string, want ...string) {
	t.Helper()

	if !slices.Equal(calls, want) {
		t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// A host without the tools gets no call at all.
func TestAManagerWithoutToolsDoesNothing(t *testing.T) {
	f := &fakeHost{}
	m := hostfw.New(f.run, "", "")

	for name, call := range map[string]func(context.Context, hostfw.Hole) error{
		"EnsureRules": m.EnsureRules,
		"EnsureZone":  m.EnsureZone,
		"Close":       m.Close,
	} {
		if err := call(t.Context(), hole); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	requireCalls(t, f)
}

// Close drops each rule the marker tags, and leaves the host's own, even one an admin named after shard.
func TestCloseDropsOnlyTheHolesRules(t *testing.T) {
	other := "-A FORWARD -i docker0 -m comment --comment shardish -j ACCEPT\n-A INPUT -p tcp -m tcp --dport 22 -m comment --comment shard -j ACCEPT"
	f, m := iptablesHost(map[string]answer{"iptables -w -S": {out: ufw + inputLine + "\n" + other + "\n" + forwardLine + "\n"}})

	if err := m.Close(t.Context(), hole); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireCalls(t, f,
		"iptables -w -S",
		"iptables -w -D INPUT -d 10.87.0.1/32 -i shard0 -p udp -m udp --dport 53 -m comment --comment managed-by-shard -j ACCEPT",
		"iptables -w -D FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT",
	)
}

func firewalldHost(answers map[string]answer) (*fakeHost, *hostfw.Manager) {
	f := &fakeHost{answers: answers}

	return f, hostfw.New(f.run, "", "firewall-cmd")
}

const (
	newZone = "shard\n  target: default\n  icmp-block-inversion: no\n  interfaces: \n  sources: \n"
	ourZone = "shard\n  target: ACCEPT\n  icmp-block-inversion: no\n  interfaces: shard0\n  sources: \n"
	newPol  = "shard-forwarding\n  priority: -1\n  target: CONTINUE\n  ingress-zones: \n  egress-zones: \n"
	ourPol  = "shard-forwarding\n  priority: -1\n  target: ACCEPT\n  ingress-zones: shard\n  egress-zones: ANY\n"
)

// withMarks answers that the zone and the policy carry the marker, so they are shard's.
func withMarks(answers map[string]answer) map[string]answer {
	answers["firewall-cmd --permanent --zone=shard --get-description"] = answer{out: "managed-by-shard\n"}
	answers["firewall-cmd --permanent --policy=shard-forwarding --get-description"] = answer{out: "managed-by-shard\n"}

	return answers
}

// firewalld off is a host without it: one question, and nothing else.
func TestEnsureZoneLeavesAStoppedFirewalld(t *testing.T) {
	f, m := firewalldHost(map[string]answer{"firewall-cmd --state": {out: "not running", code: 252}})

	if err := m.EnsureZone(t.Context(), hole); err != nil {
		t.Fatalf("EnsureZone: %v", err)
	}
	requireCalls(t, f, "firewall-cmd --state")
}

// A firewall-cmd that fails for another reason than a stopped daemon is an error, never a host without one.
func TestEnsureZoneReturnsAFailedState(t *testing.T) {
	_, m := firewalldHost(map[string]answer{"firewall-cmd --state": {code: 1}})

	if err := m.EnsureZone(t.Context(), hole); err == nil {
		t.Fatal("EnsureZone = nil, want the failed --state")
	}
}

// On firewalld 1.x the zone takes the interface and accepts it, the policy lets it forward, and one reload applies both.
func TestEnsureZoneCreatesTheZoneAndThePolicy(t *testing.T) {
	f, m := firewalldHost(map[string]answer{
		"firewall-cmd --version":                                  {out: "1.3.4\n"},
		"firewall-cmd --permanent --get-zones":                    {out: "block dmz drop public trusted\n"},
		"firewall-cmd --permanent --info-zone=shard":              {out: newZone},
		"firewall-cmd --permanent --get-policies":                 {out: "allow-host-ipv6\n"},
		"firewall-cmd --permanent --info-policy=shard-forwarding": {out: newPol},
		"firewall-cmd --get-zones":                                {out: "block dmz drop public trusted\n"},
	})

	if err := m.EnsureZone(t.Context(), hole); err != nil {
		t.Fatalf("EnsureZone: %v", err)
	}
	requireCalls(t, f,
		"firewall-cmd --state",
		"firewall-cmd --permanent --get-zones",
		"firewall-cmd --permanent --new-zone=shard",
		"firewall-cmd --permanent --zone=shard --set-description=managed-by-shard",
		"firewall-cmd --permanent --info-zone=shard",
		"firewall-cmd --permanent --zone=shard --set-target=ACCEPT",
		"firewall-cmd --permanent --zone=shard --add-interface=shard0",
		"firewall-cmd --version",
		"firewall-cmd --permanent --get-policies",
		"firewall-cmd --permanent --new-policy=shard-forwarding",
		"firewall-cmd --permanent --policy=shard-forwarding --set-description=managed-by-shard",
		"firewall-cmd --permanent --info-policy=shard-forwarding",
		"firewall-cmd --permanent --policy=shard-forwarding --set-target=ACCEPT",
		"firewall-cmd --permanent --policy=shard-forwarding --add-ingress-zone=shard",
		"firewall-cmd --permanent --policy=shard-forwarding --add-egress-zone=ANY",
		"firewall-cmd --get-zones",
		"firewall-cmd --reload",
	)
}

// A zone and policy already in place, and live, cost no change and no reload.
func TestEnsureZoneLeavesWhatIsInPlace(t *testing.T) {
	f, m := firewalldHost(withMarks(map[string]answer{
		"firewall-cmd --version":                                  {out: "1.3.4\n"},
		"firewall-cmd --permanent --get-zones":                    {out: "public shard trusted\n"},
		"firewall-cmd --permanent --info-zone=shard":              {out: ourZone},
		"firewall-cmd --permanent --get-policies":                 {out: "allow-host-ipv6 shard-forwarding\n"},
		"firewall-cmd --permanent --info-policy=shard-forwarding": {out: ourPol},
		"firewall-cmd --get-zones":                                {out: "public shard trusted\n"},
	}))

	if err := m.EnsureZone(t.Context(), hole); err != nil {
		t.Fatalf("EnsureZone: %v", err)
	}
	requireCalls(t, f,
		"firewall-cmd --state",
		"firewall-cmd --permanent --get-zones",
		"firewall-cmd --permanent --zone=shard --get-description",
		"firewall-cmd --permanent --info-zone=shard",
		"firewall-cmd --version",
		"firewall-cmd --permanent --get-policies",
		"firewall-cmd --permanent --policy=shard-forwarding --get-description",
		"firewall-cmd --permanent --info-policy=shard-forwarding",
		"firewall-cmd --get-zones",
	)
}

// A permanent zone the running firewalld has not loaded yet takes a reload, though nothing changed.
func TestEnsureZoneReloadsAZoneNotYetLive(t *testing.T) {
	f, m := firewalldHost(withMarks(map[string]answer{
		"firewall-cmd --version":                                  {out: "1.3.4\n"},
		"firewall-cmd --permanent --get-zones":                    {out: "public shard\n"},
		"firewall-cmd --permanent --info-zone=shard":              {out: ourZone},
		"firewall-cmd --permanent --get-policies":                 {out: "shard-forwarding\n"},
		"firewall-cmd --permanent --info-policy=shard-forwarding": {out: ourPol},
		"firewall-cmd --get-zones":                                {out: "public\n"},
	}))

	if err := m.EnsureZone(t.Context(), hole); err != nil {
		t.Fatalf("EnsureZone: %v", err)
	}
	if !slices.Contains(f.calls, "firewall-cmd --reload") {
		t.Errorf("calls %q, want a reload", f.calls)
	}
}

// Before 1.0 a zone's target still covers what it forwards, so no policy is made.
func TestEnsureZoneMakesNoPolicyBeforeFirewalldOne(t *testing.T) {
	f, m := firewalldHost(map[string]answer{
		"firewall-cmd --version":                     {out: "0.8.2\n"},
		"firewall-cmd --permanent --get-zones":       {out: "public\n"},
		"firewall-cmd --permanent --info-zone=shard": {out: newZone},
		"firewall-cmd --get-zones":                   {out: "public\n"},
	})

	if err := m.EnsureZone(t.Context(), hole); err != nil {
		t.Fatalf("EnsureZone: %v", err)
	}
	if slices.ContainsFunc(f.calls, func(call string) bool { return strings.Contains(call, "polic") }) {
		t.Errorf("calls %q, want no policy on firewalld 0.8", f.calls)
	}
	if !slices.Contains(f.calls, "firewall-cmd --reload") {
		t.Errorf("calls %q, want a reload for the new zone", f.calls)
	}
}

// Close takes the policy and the zone out of the permanent config, and reloads only when it took something.
func TestCloseRemovesTheZoneAndThePolicy(t *testing.T) {
	f, m := firewalldHost(withMarks(map[string]answer{
		"firewall-cmd --version":                  {out: "1.3.4\n"},
		"firewall-cmd --permanent --get-policies": {out: "allow-host-ipv6 shard-forwarding\n"},
		"firewall-cmd --permanent --get-zones":    {out: "public shard\n"},
	}))

	if err := m.Close(t.Context(), hole); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireCalls(t, f,
		"firewall-cmd --state",
		"firewall-cmd --version",
		"firewall-cmd --permanent --get-policies",
		"firewall-cmd --permanent --policy=shard-forwarding --get-description",
		"firewall-cmd --permanent --get-zones",
		"firewall-cmd --permanent --zone=shard --get-description",
		"firewall-cmd --permanent --delete-policy=shard-forwarding",
		"firewall-cmd --permanent --delete-zone=shard",
		"firewall-cmd --reload",
	)

	f, m = firewalldHost(map[string]answer{
		"firewall-cmd --version":                  {out: "1.3.4\n"},
		"firewall-cmd --permanent --get-policies": {out: "allow-host-ipv6\n"},
		"firewall-cmd --permanent --get-zones":    {out: "public\n"},
	})
	if err := m.Close(t.Context(), hole); err != nil {
		t.Fatalf("Close a second time: %v", err)
	}
	if slices.Contains(f.calls, "firewall-cmd --reload") {
		t.Errorf("calls %q, want no reload when nothing was there", f.calls)
	}
}

// A zone or policy of that name without the marker is the host's own: EnsureZone refuses it and changes nothing.
func TestEnsureZoneRefusesAZoneOrPolicyItDidNotMake(t *testing.T) {
	cases := map[string]string{
		"zone":   "firewall-cmd --permanent --zone=shard --get-description",
		"policy": "firewall-cmd --permanent --policy=shard-forwarding --get-description",
	}
	for kind, foreign := range cases {
		t.Run(kind, func(t *testing.T) {
			answers := withMarks(map[string]answer{
				"firewall-cmd --version":                                  {out: "1.3.4\n"},
				"firewall-cmd --permanent --get-zones":                    {out: "public shard\n"},
				"firewall-cmd --permanent --info-zone=shard":              {out: ourZone},
				"firewall-cmd --permanent --get-policies":                 {out: "shard-forwarding\n"},
				"firewall-cmd --permanent --info-policy=shard-forwarding": {out: ourPol},
				"firewall-cmd --get-zones":                                {out: "public\n"},
			})
			answers[foreign] = answer{out: "the admin's own\n"}
			f, m := firewalldHost(answers)

			err := m.EnsureZone(t.Context(), hole)
			foreign, ok := errors.AsType[*hostfw.ForeignError](err)
			if !ok || foreign.Kind != kind || foreign.Public() != err.Error() || !strings.Contains(err.Error(), "the host's own") {
				t.Fatalf("EnsureZone = %v, want a refusal of the %s that a client may read", err, kind)
			}
			if slices.ContainsFunc(f.calls, func(call string) bool {
				return strings.Contains(call, "--set-") || strings.Contains(call, "--add-") || strings.Contains(call, "--reload")
			}) {
				t.Errorf("calls %q, want no change to the host's own %s", f.calls, kind)
			}
		})
	}
}

// Close leaves a zone and a policy of those names without the marker, and reloads nothing.
func TestCloseLeavesAZoneAndPolicyItDidNotMake(t *testing.T) {
	f, m := firewalldHost(map[string]answer{
		"firewall-cmd --version":                                               {out: "1.3.4\n"},
		"firewall-cmd --permanent --get-policies":                              {out: "shard-forwarding\n"},
		"firewall-cmd --permanent --get-zones":                                 {out: "public shard\n"},
		"firewall-cmd --permanent --zone=shard --get-description":              {out: "the admin's own\n"},
		"firewall-cmd --permanent --policy=shard-forwarding --get-description": {out: "\n"},
	})

	if err := m.Close(t.Context(), hole); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if slices.ContainsFunc(f.calls, func(call string) bool {
		return strings.Contains(call, "--delete-") || strings.Contains(call, "--reload")
	}) {
		t.Errorf("calls %q, want the host's own zone and policy left as they are", f.calls)
	}
}
