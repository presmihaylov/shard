package network

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/netstack"
)

var (
	dbAddr    = netip.MustParseAddr("203.0.113.10")
	epoch     = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dbAnswers = []dns.Answer{{Addr: dbAddr, TTL: 5 * time.Minute}}
)

// clockAt is a Names whose clock a test moves.
func clockAt(now *time.Time) *Names {
	return &Names{now: func() time.Time { return *now }}
}

func nameRule(id string, action models.Action, host string, suffix bool, ports ...int) Compiled {
	return Compiled{ID: id, Sum: "sum" + id, Action: action, Protocol: "tcp", Ports: ports, Host: host, Suffix: suffix}
}

// A name rule judges a raw port by what the sandbox itself resolved, and only that.
func TestTheJudgeMatchesANameRuleThroughTheSandboxsOwnLookups(t *testing.T) {
	now := epoch
	names := clockAt(&now)
	j := Judge{Names: names}
	j.Apply([]Chain{
		{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: []Compiled{nameRule("3", models.ActionAllow, "supabase.co", true, 5432, 6543)}},
		{ID: "sandbox2", Address: otherGuest, Policy: true, Rules: []Compiled{nameRule("3", models.ActionAllow, "supabase.co", true, 5432, 6543)}},
	})

	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); got != (netstack.Verdict{Rule: RuleDefault}) {
		t.Errorf("an address nobody resolved got %+v, want the default drop", got)
	}

	names.Record("sandbox1", "db.abc.supabase.co", dbAnswers, Floor{})

	for _, tc := range []struct {
		name string
		flow netstack.Flow
		want netstack.Verdict
	}{
		{"the resolved name on its port", flow(judgedGuest, "tcp", "203.0.113.10:5432"), netstack.Verdict{Allow: true, Rule: "3", Name: "db.abc.supabase.co"}},
		{"the other raw port", flow(judgedGuest, "tcp", "203.0.113.10:6543"), netstack.Verdict{Allow: true, Rule: "3", Name: "db.abc.supabase.co"}},
		{"a port the rule does not name", flow(judgedGuest, "tcp", "203.0.113.10:22"), netstack.Verdict{Rule: RuleDefault}},
		{"udp is never a name rule's", flow(judgedGuest, "udp", "203.0.113.10:5432"), netstack.Verdict{Rule: RuleDefault}},
		{"another address", flow(judgedGuest, "tcp", "203.0.113.11:5432"), netstack.Verdict{Rule: RuleDefault}},
		{"another sandbox that never asked", flow(otherGuest, "tcp", "203.0.113.10:5432"), netstack.Verdict{Rule: RuleDefault}},
	} {
		if got := j.Judge(tc.flow); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// The web ports stay the proxy's: a name rule never opens 80 or 443 by an address, so the request's own name decides there.
func TestANameRuleLeavesTheWebPortsToTheProxy(t *testing.T) {
	names := &Names{}
	j := Judge{Names: names}
	j.Apply([]Chain{{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: []Compiled{nameRule("3", models.ActionAllow, "api.example.com", false, 80, 443, 8443)}}})
	names.Record("sandbox1", "api.example.com", dbAnswers, Floor{})

	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:443")); got.Allow {
		t.Errorf("443 by an address got %+v, want the proxy to judge it", got)
	}
	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:8443")); !got.Allow {
		t.Errorf("8443 got %+v, want allowed", got)
	}

	if got := (nameRule("1", models.ActionAllow, "api.example.com", false, 80, 443)).rawPorts(); len(got) != 0 {
		t.Errorf("rawPorts = %v, want none", got)
	}
}

// SHARD-342 holds for a name: an answer in private or link-local space is never kept, so no name rule opens it, and the floor still drops it first.
func TestANameThatResolvesPrivateOpensNothing(t *testing.T) {
	names := &Names{}
	j := Judge{Names: names}
	j.Apply([]Chain{{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: []Compiled{nameRule("3", models.ActionAllow, "*", false, 5432)}}})

	private := []string{"10.0.0.5", "172.16.1.1", "192.168.1.1", "169.254.169.254", "127.0.0.1", "100.64.0.1"}
	for _, text := range private {
		names.Record("sandbox1", "rebind.example.com", []dns.Answer{{Addr: netip.MustParseAddr(text), TTL: time.Hour}}, Floor{})
	}

	for _, text := range private {
		if got := names.Lookup("sandbox1", netip.MustParseAddr(text)); got != nil {
			t.Errorf("%s was kept under %v", text, got)
		}
		// Loopback is the host's own before it is private, and either drop comes before any rule.
		if got := j.Judge(flow(judgedGuest, "tcp", text+":5432")); got.Allow || (got.Rule != RulePrivate && got.Rule != RuleLocal) {
			t.Errorf("%s got %+v, want the floor", text, got)
		}
	}
}

// A range the host opened is reached by a rule that names private space, never by a name.
func TestANameNeverReachesARangeTheHostOpened(t *testing.T) {
	opened := Floor{Opened: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}
	names := &Names{}
	j := Judge{Floor: opened, Names: names}
	j.Apply([]Chain{{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: []Compiled{
		nameRule("3", models.ActionDeny, "blocked.internal", false, 5432),
		nameRule("4", models.ActionAllow, "db.internal", false, 5432),
	}}})
	names.Record("sandbox1", "db.internal", []dns.Answer{{Addr: netip.MustParseAddr("10.20.0.5"), TTL: time.Hour}}, opened)
	names.Record("sandbox1", "blocked.internal", []dns.Answer{{Addr: netip.MustParseAddr("10.20.0.6"), TTL: time.Hour}}, opened)

	if got := j.Judge(flow(judgedGuest, "tcp", "10.20.0.5:5432")); got != (netstack.Verdict{Rule: RulePrivate}) {
		t.Errorf("an opened address by name got %+v, want the private drop", got)
	}
	if got := j.Judge(flow(judgedGuest, "tcp", "10.20.0.6:5432")); got != (netstack.Verdict{Rule: "3", Name: "blocked.internal"}) {
		t.Errorf("a deny by name in an opened range got %+v, want rule 3", got)
	}
}

// Each sandbox reads its own answers, and a sandbox that takes a lease another gave back inherits none of them.
func TestOneSandboxsLookupsOpenNothingForAnother(t *testing.T) {
	names := &Names{}
	j := Judge{Names: names}
	rules := []Compiled{nameRule("3", models.ActionAllow, "supabase.co", true, 5432)}
	j.Apply([]Chain{{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: rules}, {ID: "sandbox2", Address: otherGuest, Policy: true, Rules: rules}})
	names.Record("sandbox1", "db.supabase.co", dbAnswers, Floor{})

	if got := names.Lookup("sandbox2", dbAddr); got != nil {
		t.Errorf("sandbox2 read %v", got)
	}
	if got := j.Judge(flow(otherGuest, "tcp", "203.0.113.10:5432")); got.Allow {
		t.Errorf("sandbox2 got %+v from sandbox1's lookup", got)
	}

	// sandbox1 is removed, and sandbox3 takes its address.
	j.Apply([]Chain{{ID: "sandbox3", Address: judgedGuest, Policy: true, Rules: rules}})
	names.Retain([]Chain{{ID: "sandbox3"}})
	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); got.Allow {
		t.Errorf("the new holder of the lease got %+v", got)
	}
	if got := names.Lookup("sandbox1", dbAddr); got != nil {
		t.Errorf("a removed sandbox kept %v", got)
	}
}

// An entry lives between a minute and an hour whatever the TTL, and is gone once that runs out.
func TestAnAnswerExpiresWithinItsClampedTTL(t *testing.T) {
	now := epoch
	names := clockAt(&now)
	j := Judge{Names: names}
	j.Apply([]Chain{{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: []Compiled{nameRule("3", models.ActionAllow, "supabase.co", true, 5432)}}})

	for _, tc := range []struct {
		ttl, lives time.Duration
	}{
		{0, MinNameTTL},
		{5 * time.Second, MinNameTTL},
		{5 * time.Minute, 5 * time.Minute},
		{24 * time.Hour, MaxNameTTL},
	} {
		now = epoch
		names.Record("sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: tc.ttl}}, Floor{})

		now = epoch.Add(tc.lives - time.Second)
		if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); !got.Allow {
			t.Errorf("TTL %s: a second before %s got %+v, want allowed", tc.ttl, tc.lives, got)
		}
		now = epoch.Add(tc.lives)
		if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); got.Allow {
			t.Errorf("TTL %s: at %s got %+v, want expired", tc.ttl, tc.lives, got)
		}
		names.Retain(nil)
	}

	// A later answer extends an entry, and an earlier one never shortens it.
	now = epoch
	names.Record("sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: 30 * time.Minute}}, Floor{})
	names.Record("sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: 0}}, Floor{})
	now = epoch.Add(29 * time.Minute)
	if got := names.Lookup("sandbox1", dbAddr); !slices.Equal(got, []string{"db.supabase.co"}) {
		t.Errorf("a shorter answer cut the entry: %v", got)
	}
}

// An address shared by a name the rule allows and one it does not stays closed to the allow, and opens to a deny by either.
func TestASharedAddressIsJudgedByEveryNameOnIt(t *testing.T) {
	names := &Names{}
	j := Judge{Names: names}
	j.Apply([]Chain{
		{ID: "allows", Address: judgedGuest, Policy: true, Rules: []Compiled{nameRule("3", models.ActionAllow, "supabase.co", true, 5432)}},
		{ID: "denies", Address: otherGuest, Policy: true, Rules: []Compiled{
			nameRule("3", models.ActionDeny, "evil.example", false, 5432),
			{ID: "4", Action: models.ActionAllow, Protocol: "tcp", Ports: []int{5432}, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
		}},
	})
	for _, id := range []string{"allows", "denies"} {
		names.Record(id, "db.supabase.co", dbAnswers, Floor{})
		names.Record(id, "evil.example", dbAnswers, Floor{})
	}

	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); got.Allow {
		t.Errorf("an allow by one of two names got %+v, want closed", got)
	}
	if got := j.Judge(flow(otherGuest, "tcp", "203.0.113.10:5432")); got != (netstack.Verdict{Rule: "3", Name: "db.supabase.co,evil.example"}) {
		t.Errorf("a deny by one of two names got %+v, want rule 3", got)
	}
}

// Order still rules: a deny by name before an allow by name wins, whichever came first in the lookups.
func TestADenyBeforeAnAllowStillWins(t *testing.T) {
	names := &Names{}
	j := Judge{Names: names}
	j.Apply([]Chain{{ID: "sandbox1", Address: judgedGuest, Policy: true, Rules: []Compiled{
		nameRule("3", models.ActionDeny, "admin.supabase.co", false, 5432),
		nameRule("4", models.ActionAllow, "supabase.co", true, 5432),
	}}})
	names.Record("sandbox1", "admin.supabase.co", []dns.Answer{{Addr: netip.MustParseAddr("203.0.113.20"), TTL: time.Hour}}, Floor{})
	names.Record("sandbox1", "db.supabase.co", dbAnswers, Floor{})

	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.20:5432")); got != (netstack.Verdict{Rule: "3", Name: "admin.supabase.co"}) {
		t.Errorf("the denied name got %+v, want rule 3", got)
	}
	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); got != (netstack.Verdict{Allow: true, Rule: "4", Name: "db.supabase.co"}) {
		t.Errorf("the allowed name got %+v, want rule 4", got)
	}
}

// A table stops growing at its bound, and an address past it stays unnamed, so closed.
func TestATableStopsAtItsBound(t *testing.T) {
	names := &Names{}
	answers := make([]dns.Answer, 0, maxNamed+1)
	for i := range maxNamed + 1 {
		answers = append(answers, dns.Answer{Addr: netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)}), TTL: time.Hour})
	}
	names.Record("sandbox1", "many.example.com", answers, Floor{})

	if got := names.Lookup("sandbox1", answers[maxNamed-1].Addr); got == nil {
		t.Error("the last address within the bound was not kept")
	}
	if got := names.Lookup("sandbox1", answers[maxNamed].Addr); got != nil {
		t.Errorf("the address past the bound was kept under %v", got)
	}
}

// The chain loads each name rule's set with what the sandbox resolved, each element timing out with its last name.
func TestTheRulesetLoadsANameRuleThroughItsSet(t *testing.T) {
	now := epoch
	s := newService(t, Config{})
	s.names = clockAt(&now)
	chains := []Chain{{ID: "sandbox1", Address: netip.MustParseAddr("10.87.0.2"), Policy: true, Rules: []Compiled{
		nameRule("3", models.ActionDeny, "admin.supabase.co", false, 5432),
		nameRule("4", models.ActionAllow, "supabase.co", true, 443, 5432, 6543),
		nameRule("5", models.ActionAllow, "api.example.com", false, 80, 443),
	}}}
	s.names.Record("sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: 90 * time.Second}}, Floor{})
	s.names.Record("sandbox1", "admin.supabase.co", []dns.Answer{{Addr: netip.MustParseAddr("203.0.113.20"), TTL: time.Hour}}, Floor{})

	got := s.ruleset(chains, []netip.Addr{netip.MustParseAddr("10.87.0.2")}, s.namedSets(chains))

	for _, want := range []string{
		"\tset names_shardv2_3 {\n\t\ttype ipv4_addr\n\t\tflags timeout\n\t\telements = { 203.0.113.20 timeout 3600s }\n\t}",
		// The suffix allow holds both addresses; the deny before it is what keeps admin.supabase.co closed.
		"\tset names_shardv2_4 {\n\t\ttype ipv4_addr\n\t\tflags timeout\n\t\telements = { 203.0.113.10 timeout 90s, 203.0.113.20 timeout 3600s }\n\t}",
		"ip daddr @names_shardv2_3 meta l4proto tcp tcp dport { 5432 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=3 sum=sum3 \"\n\t\tip daddr @names_shardv2_3 meta l4proto tcp tcp dport { 5432 } drop",
		"ip daddr @names_shardv2_4 meta l4proto tcp tcp dport { 5432, 6543 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=4 sum=sum4 verdict=allow \"\n\t\tip daddr @names_shardv2_4 meta l4proto tcp tcp dport { 5432, 6543 } accept",
		"# a name on the web ports, which the proxy judges",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the ruleset has no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "names_shardv2_5") {
		t.Errorf("a name rule on the web ports alone got a set:\n%s", got)
	}
}

// A lookup rewrites only the sets it changed; an extension within a second, or an expiry the kernel already did, rewrites nothing.
func TestALookupRewritesOnlyTheSetsItChanged(t *testing.T) {
	now := epoch
	soon := now.Add(time.Minute)
	loaded := namedSets{
		"names_shardv2_4": {dbAddr: soon},
		"names_shardv2_5": {dbAddr: soon},
	}

	for _, tc := range []struct {
		name string
		sets namedSets
		want string
	}{
		{"nothing changed", namedSets{"names_shardv2_4": {dbAddr: soon}, "names_shardv2_5": {dbAddr: soon}}, ""},
		{"within the second a timeout rounds to", namedSets{"names_shardv2_4": {dbAddr: soon.Add(500 * time.Millisecond)}, "names_shardv2_5": {dbAddr: soon}}, ""},
		{"a new address", namedSets{"names_shardv2_4": {dbAddr: soon, netip.MustParseAddr("203.0.113.11"): soon}, "names_shardv2_5": {dbAddr: soon}},
			"flush set inet shard names_shardv2_4\nadd element inet shard names_shardv2_4 { 203.0.113.10 timeout 60s, 203.0.113.11 timeout 60s }\n"},
		{"a later timeout", namedSets{"names_shardv2_4": {dbAddr: soon}, "names_shardv2_5": {dbAddr: soon.Add(time.Hour)}},
			"flush set inet shard names_shardv2_5\nadd element inet shard names_shardv2_5 { 203.0.113.10 timeout 3660s }\n"},
		{"an address a second name closed", namedSets{"names_shardv2_4": {}, "names_shardv2_5": {dbAddr: soon}},
			"flush set inet shard names_shardv2_4\n"},
	} {
		if got := setUpdate(loaded, tc.sets, now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// What the kernel already timed out is gone there too, so its absence changes nothing.
	if got := setUpdate(loaded, namedSets{"names_shardv2_4": {}, "names_shardv2_5": {}}, soon); got != "" {
		t.Errorf("an expiry the kernel did rewrote %q", got)
	}
}

func TestSetNamesStayValidIdentifiers(t *testing.T) {
	s := newService(t, Config{})
	name := setName(s.hostInterface(netip.MustParseAddr("10.87.255.254")), Compiled{ID: fmt.Sprint(256)})
	if name != "names_shardv65534_256" {
		t.Errorf("setName = %q", name)
	}
}
