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

// record keeps an answer a test means to be kept.
func record(t *testing.T, names *Names, id, name string, answers []dns.Answer, floor Floor) {
	t.Helper()
	if err := names.Record(id, name, answers, floor); err != nil {
		t.Fatalf("record %s for %s: %v", name, id, err)
	}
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

	record(t, names, "sandbox1", "db.abc.supabase.co", dbAnswers, Floor{})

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
	record(t, names, "sandbox1", "api.example.com", dbAnswers, Floor{})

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
		record(t, names, "sandbox1", "rebind.example.com", []dns.Answer{{Addr: netip.MustParseAddr(text), TTL: time.Hour}}, Floor{})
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
	record(t, names, "sandbox1", "db.internal", []dns.Answer{{Addr: netip.MustParseAddr("10.20.0.5"), TTL: time.Hour}}, opened)
	record(t, names, "sandbox1", "blocked.internal", []dns.Answer{{Addr: netip.MustParseAddr("10.20.0.6"), TTL: time.Hour}}, opened)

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
	record(t, names, "sandbox1", "db.supabase.co", dbAnswers, Floor{})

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
		record(t, names, "sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: tc.ttl}}, Floor{})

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
	record(t, names, "sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: 30 * time.Minute}}, Floor{})
	record(t, names, "sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: 0}}, Floor{})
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
		record(t, names, id, "db.supabase.co", dbAnswers, Floor{})
		record(t, names, id, "evil.example", dbAnswers, Floor{})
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
	record(t, names, "sandbox1", "admin.supabase.co", []dns.Answer{{Addr: netip.MustParseAddr("203.0.113.20"), TTL: time.Hour}}, Floor{})
	record(t, names, "sandbox1", "db.supabase.co", dbAnswers, Floor{})

	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.20:5432")); got != (netstack.Verdict{Rule: "3", Name: "admin.supabase.co"}) {
		t.Errorf("the denied name got %+v, want rule 3", got)
	}
	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.10:5432")); got != (netstack.Verdict{Allow: true, Rule: "4", Name: "db.supabase.co"}) {
		t.Errorf("the allowed name got %+v, want rule 4", got)
	}
}

// An answer that would pass a table's bound is refused whole, so no second name on an address goes missing from the shared-address check.
func TestATableRefusesAnAnswerPastItsBound(t *testing.T) {
	names := &Names{}
	answers := make([]dns.Answer, 0, maxNamed+1)
	for i := range maxNamed + 1 {
		answers = append(answers, dns.Answer{Addr: netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)}), TTL: time.Hour})
	}
	record(t, names, "sandbox1", "many.example.com", answers[:maxNamed], Floor{})

	// evil.example shares an address the allow names, and a table that dropped it would open that address to the allow.
	err := names.Record("sandbox1", "evil.example", answers[:1], Floor{})
	if err == nil {
		t.Fatal("an answer past the bound was accepted")
	}
	// The resolver logs this error, and the egress log is where a question is recorded.
	if strings.Contains(err.Error(), "evil.example") {
		t.Errorf("the error names the question: %v", err)
	}
	if got := names.Lookup("sandbox1", answers[0].Addr); !slices.Equal(got, []string{"many.example.com"}) {
		t.Errorf("the refused answer changed the table: %v", got)
	}
	if err := names.Record("sandbox1", "many.example.com", answers[:maxNamed], Floor{}); err != nil {
		t.Errorf("extending pairs already held was refused: %v", err)
	}
	if err := names.Record("sandbox2", "many.example.com", answers, Floor{}); err == nil {
		t.Error("one answer past the bound was accepted in part")
	}
	if got := names.Lookup("sandbox2", answers[0].Addr); got != nil {
		t.Errorf("a refused answer kept %v", got)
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
	record(t, s.names, "sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: 90 * time.Second}}, Floor{})
	record(t, s.names, "sandbox1", "admin.supabase.co", []dns.Answer{{Addr: netip.MustParseAddr("203.0.113.20"), TTL: time.Hour}}, Floor{})

	got := s.ruleset(chains, []netip.Addr{netip.MustParseAddr("10.87.0.2")}, s.namedSets(chains, s.names.snapshot(), now), now)

	for _, want := range []string{
		"\tset names_shardv2_3 {\n\t\ttype ipv4_addr\n\t\tflags timeout\n\t\telements = { 203.0.113.20 timeout 3600s }\n\t}",
		// The suffix allow holds both addresses; the deny before it is what keeps admin.supabase.co closed.
		"\tset names_shardv2_4 {\n\t\ttype ipv4_addr\n\t\tflags timeout\n\t\telements = { 203.0.113.10 timeout 90s, 203.0.113.20 timeout 3600s }\n\t}",
		"ip daddr @names_shardv2_3 meta l4proto tcp tcp dport { 5432 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=3 sum=sum3 \"\n\t\tip daddr @names_shardv2_3 meta l4proto tcp tcp dport { 5432 } drop",
		"\tset shared_shardv2_4 {\n\t\ttype ipv4_addr\n\t\tflags timeout\n\t}",
		"ip daddr @names_shardv2_4 ip daddr != @shared_shardv2_4 meta l4proto tcp tcp dport { 5432, 6543 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=4 sum=sum4 verdict=allow \"\n\t\tip daddr @names_shardv2_4 ip daddr != @shared_shardv2_4 meta l4proto tcp tcp dport { 5432, 6543 } accept",
		"# a name on the web ports, which the proxy judges",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the ruleset has no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "shared_shardv2_3") {
		t.Errorf("a deny got a shared set:\n%s", got)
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
		{"an earlier timeout the kernel outlasts", namedSets{"names_shardv2_4": {dbAddr: soon.Add(-500 * time.Millisecond)}, "names_shardv2_5": {dbAddr: soon}}, ""},
		{"a new address", namedSets{"names_shardv2_4": {dbAddr: soon, netip.MustParseAddr("203.0.113.11"): soon}, "names_shardv2_5": {dbAddr: soon}},
			"flush set inet shard names_shardv2_4\nadd element inet shard names_shardv2_4 { 203.0.113.10 timeout 60s, 203.0.113.11 timeout 60s }\n"},
		{"a later timeout", namedSets{"names_shardv2_4": {dbAddr: soon}, "names_shardv2_5": {dbAddr: soon.Add(time.Hour)}},
			"flush set inet shard names_shardv2_5\nadd element inet shard names_shardv2_5 { 203.0.113.10 timeout 3660s }\n"},
		{"an address a second name closed", namedSets{"names_shardv2_4": {}, "names_shardv2_5": {dbAddr: soon}},
			"flush set inet shard names_shardv2_4\n"},
	} {
		if got, _ := setUpdate(loaded, tc.sets, now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// What the kernel already timed out is gone there too, so its absence changes nothing.
	if got, _ := setUpdate(loaded, namedSets{"names_shardv2_4": {}, "names_shardv2_5": {}}, soon); got != "" {
		t.Errorf("an expiry the kernel did rewrote %q", got)
	}
}

// A set left alone keeps what the kernel holds, and one extended by under a second is rewritten, so the kernel never times it out before the table.
func TestALookupKeepsTheKernelsTimeoutsOfTheSetsItLeftAlone(t *testing.T) {
	now := epoch
	soon := now.Add(time.Minute)
	other := netip.MustParseAddr("203.0.113.11")
	loaded := namedSets{"names_shardv2_4": {dbAddr: soon}, "names_shardv2_5": {}}

	update, loaded := setUpdate(loaded, namedSets{"names_shardv2_4": {dbAddr: soon}, "names_shardv2_5": {other: soon}}, now)
	if update != "flush set inet shard names_shardv2_5\nadd element inet shard names_shardv2_5 { 203.0.113.11 timeout 60s }\n" {
		t.Fatalf("the first lookup wrote %q", update)
	}
	if got := loaded["names_shardv2_4"][dbAddr]; !got.Equal(soon) {
		t.Errorf("a set left alone moved to %s, past what the kernel holds", got)
	}

	// A same-TTL refresh 600ms on, with no lookup after it, must not leave the kernel 600ms short.
	now = now.Add(600 * time.Millisecond)
	update, loaded = setUpdate(loaded, namedSets{"names_shardv2_4": {dbAddr: soon.Add(600 * time.Millisecond)}, "names_shardv2_5": {other: soon}}, now)
	if update != "flush set inet shard names_shardv2_4\nadd element inet shard names_shardv2_4 { 203.0.113.10 timeout 60s }\n" {
		t.Errorf("an extension under a second wrote %q", update)
	}
	if got := loaded["names_shardv2_4"][dbAddr]; !got.Equal(soon.Add(600 * time.Millisecond)) {
		t.Errorf("the kernel holds the address until %s, want the rounded deadline it was given", got)
	}
}

// An address a name the allow does not match holds stays closed until that name expires, and then opens by itself while the allowed name lives.
func TestASharedAddressReopensWhenTheOtherNameExpires(t *testing.T) {
	now := epoch
	s := newService(t, Config{})
	s.names = clockAt(&now)
	chains := []Chain{{ID: "sandbox1", Address: netip.MustParseAddr("10.87.0.2"), Policy: true, Rules: []Compiled{
		nameRule("4", models.ActionAllow, "supabase.co", true, 5432),
	}}}
	record(t, s.names, "sandbox1", "db.supabase.co", []dns.Answer{{Addr: dbAddr, TTL: time.Hour}}, Floor{})
	record(t, s.names, "sandbox1", "evil.example", []dns.Answer{{Addr: dbAddr, TTL: time.Minute}}, Floor{})

	sets := s.namedSets(chains, s.names.snapshot(), now)
	if got := sets["names_shardv2_4"][dbAddr]; !got.Equal(now.Add(time.Hour)) {
		t.Errorf("the allow's set holds the address until %s, want the allowed name's hour", got)
	}
	if got := sets["shared_shardv2_4"][dbAddr]; !got.Equal(now.Add(time.Minute)) {
		t.Errorf("the shared set holds the address until %s, want the other name's minute", got)
	}
}

// A refresh the kernel refused keeps nothing, so a later one never loads an answer the guest was told failed.
func TestARefusedRefreshKeepsNothing(t *testing.T) {
	s := newService(t, Config{})
	s.applied = []Chain{{ID: "sandbox1", Address: netip.MustParseAddr("10.87.0.2"), Policy: true, Rules: []Compiled{
		nameRule("4", models.ActionAllow, "supabase.co", true, 5432),
	}}}
	s.sets = s.namedSets(s.applied, s.names.snapshot(), epoch)

	// The zero manager runs no nft, so every refresh that writes a set fails.
	if err := s.Resolved(t.Context(), "sandbox1", "db.supabase.co", dbAnswers); err == nil {
		t.Fatal("a refused refresh reported success")
	}
	if got := s.Names("sandbox1", dbAddr); got != nil {
		t.Errorf("a refused refresh kept %v", got)
	}
	if got := s.sets["names_shardv2_4"]; len(got) != 0 {
		t.Errorf("a refused refresh moved the loaded sets to %v", got)
	}

	// An answer no set needs writes nothing, so it is kept.
	if err := s.Resolved(t.Context(), "sandbox1", "api.example.com", dbAnswers); err != nil {
		t.Fatalf("an answer no rule names failed: %v", err)
	}
	if got := s.Names("sandbox1", dbAddr); !slices.Equal(got, []string{"api.example.com"}) {
		t.Errorf("the kept answer reads %v", got)
	}
}

func TestSetNamesStayValidIdentifiers(t *testing.T) {
	s := newService(t, Config{})
	host := s.hostInterface(netip.MustParseAddr("10.87.255.254"))
	if name := setName(host, Compiled{ID: fmt.Sprint(256)}); name != "names_shardv65534_256" {
		t.Errorf("setName = %q", name)
	}
	if name := sharedName(host, Compiled{ID: fmt.Sprint(256)}); name != "shared_shardv65534_256" {
		t.Errorf("sharedName = %q", name)
	}
}
