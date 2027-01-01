package network

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/pkg/hostfw"
)

type fakeFirewall struct {
	zones, rules int
	hole         hostfw.Hole
	err          error
}

func (f *fakeFirewall) EnsureZone(_ context.Context, hole hostfw.Hole) error {
	f.zones++
	f.hole = hole

	return f.err
}

func (f *fakeFirewall) EnsureRules(_ context.Context, hole hostfw.Hole) error {
	f.rules++
	f.hole = hole

	return nil
}

// The rules come back on every call, since a ufw reload flushes them, and the permanent zone is made once.
func TestOpenFirewallMakesTheZoneOnceAndTheRulesEveryTime(t *testing.T) {
	firewall := &fakeFirewall{}
	s := newService(t, Config{Firewall: firewall})

	for range 3 {
		if err := s.OpenFirewall(t.Context()); err != nil {
			t.Fatalf("OpenFirewall: %v", err)
		}
	}
	if firewall.zones != 1 || firewall.rules != 3 {
		t.Errorf("zone made %d times and rules %d times, want 1 and 3", firewall.zones, firewall.rules)
	}
}

// A zone that failed is tried again on the next call, and the rules wait for it.
func TestOpenFirewallRetriesAZoneThatFailed(t *testing.T) {
	firewall := &fakeFirewall{err: errors.New("ZONE_CONFLICT")}
	s := newService(t, Config{Firewall: firewall})

	if err := s.OpenFirewall(t.Context()); err == nil || !strings.Contains(err.Error(), "ZONE_CONFLICT") {
		t.Fatalf("OpenFirewall = %v, want the zone's failure", err)
	}
	firewall.err = nil
	if err := s.OpenFirewall(t.Context()); err != nil {
		t.Fatalf("OpenFirewall after the zone recovered: %v", err)
	}
	if firewall.zones != 2 || firewall.rules != 1 {
		t.Errorf("zone tried %d times and rules %d times, want 2 and 1", firewall.zones, firewall.rules)
	}
}

// The hole is the bridge's resolver, its proxy and its routed traffic, under the names removal looks for.
func TestOpenFirewallLetsTheBridgeThrough(t *testing.T) {
	firewall := &fakeFirewall{}
	s := newService(t, Config{Firewall: firewall})

	if err := s.OpenFirewall(t.Context()); err != nil {
		t.Fatalf("OpenFirewall: %v", err)
	}

	hole := firewall.hole
	if hole.Name != FirewallName || hole.Interface != DefaultBridge || hole.Policy != FirewallPolicy {
		t.Errorf("the hole is %q on %q with policy %q", hole.Name, hole.Interface, hole.Policy)
	}
	var got []string
	for _, rule := range hole.Rules {
		got = append(got, rule.Chain+" "+strings.Join(rule.Match, " "))
	}
	want := []string{
		"INPUT -d 10.87.0.1/32 -i shard0 -p udp -m udp --dport 53",
		"INPUT -d 10.87.0.1/32 -i shard0 -p tcp -m tcp --dport 53",
		"INPUT -d 10.87.0.1/32 -i shard0 -p tcp -m multiport --dports 30080,30443,30022",
		"FORWARD -i shard0",
		"FORWARD -o shard0 -m conntrack --ctstate RELATED,ESTABLISHED",
	}
	if !slices.Equal(got, want) {
		t.Errorf("rules:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// No firewall configured is no call at all.
func TestOpenFirewallWithoutOneIsANoop(t *testing.T) {
	if err := newService(t, Config{}).OpenFirewall(t.Context()); err != nil {
		t.Errorf("OpenFirewall = %v, want nil", err)
	}
}

// fakeTables is the kernel's side of a load: a load puts both tables in unless it is set to fail, and a test takes them away or changes them.
type fakeTables struct {
	tables   map[string]string
	loadErr  error
	listErr  error
	bridgeUp bool
	calls    []string
}

func (f *fakeTables) ApplyRuleset(_ context.Context, ruleset string) error {
	f.calls = append(f.calls, "apply")
	if f.loadErr != nil {
		return f.loadErr
	}
	f.tables = map[string]string{tableFamily: ruleset, bridgeFamily: ruleset}

	return nil
}

func (f *fakeTables) ListTable(_ context.Context, family, _ string) (string, bool, error) {
	f.calls = append(f.calls, "list "+family)
	if f.listErr != nil {
		return "", false, f.listErr
	}
	listed, found := f.tables[family]

	return listed, found, nil
}

func (f *fakeTables) SetUp(_ context.Context, link string) error {
	f.calls = append(f.calls, "up "+link)
	f.bridgeUp = true

	return nil
}

func (f *fakeTables) SetDown(_ context.Context, link string) error {
	f.calls = append(f.calls, "down "+link)
	f.bridgeUp = false

	return nil
}

// loaded is a service whose tables are in and whose bridge is up, as after the daemon's first Ensure.
func loaded(t *testing.T) (*Service, *fakeTables) {
	t.Helper()

	tables := &fakeTables{}
	s := newService(t, Config{})
	s.rules = tables
	s.ensure.Lock()
	err := s.load(t.Context(), nil)
	s.ensure.Unlock()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	tables.calls = nil

	return s, tables
}

func requireTableCalls(t *testing.T, tables *fakeTables, want ...string) {
	t.Helper()

	if !slices.Equal(tables.calls, want) {
		t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(tables.calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// The bridge comes up only once both tables are in and read back, so no packet crosses it before they judge it.
func TestLoadBringsTheBridgeUpOnlyOnceTheTablesAreIn(t *testing.T) {
	tables := &fakeTables{loadErr: errors.New("nft: Operation not permitted")}
	s := newService(t, Config{})
	s.rules = tables

	if err := s.load(t.Context(), nil); err == nil {
		t.Fatal("load succeeded over a refused ruleset")
	}
	requireTableCalls(t, tables, "apply")

	tables.loadErr, tables.calls = nil, nil
	if err := s.load(t.Context(), nil); err != nil {
		t.Fatalf("load: %v", err)
	}
	requireTableCalls(t, tables, "apply", "list inet", "list bridge", "up shard0")
}

func TestKeepTablesWaitsForTheFirstLoad(t *testing.T) {
	tables := &fakeTables{}
	s := newService(t, Config{})
	s.rules = tables

	lost, err := s.KeepTables(t.Context())
	if err != nil || lost != nil {
		t.Fatalf("KeepTables = %q, %v, want nothing before the first load", lost, err)
	}
	requireTableCalls(t, tables)
}

// A load that fails over tables nft still holds leaves the bridge to them: they judge it as before.
func TestLoadOrHoldLeavesTheBridgeOverTheTablesBefore(t *testing.T) {
	s, tables := loaded(t)
	tables.loadErr = errors.New("nft: syntax error")

	if err := s.loadOrHold(t.Context(), nil); err == nil {
		t.Fatal("loadOrHold succeeded over a refused ruleset")
	}
	requireTableCalls(t, tables, "apply", "list inet", "list bridge")
	if !tables.bridgeUp {
		t.Error("the bridge went down while the tables before the load still judge it")
	}
}

// A daemon that starts after a flush, and cannot load, holds down the bridge an earlier daemon brought
// up, and the firewall task loads the tables again before any verb does.
func TestLoadOrHoldHoldsTheBridgeWhenTheTablesAreGone(t *testing.T) {
	tables := &fakeTables{loadErr: errors.New("nft: Operation not permitted"), bridgeUp: true}
	s := newService(t, Config{})
	s.rules = tables

	err := s.loadOrHold(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "the bridge shard0 carries nothing until they load") {
		t.Fatalf("loadOrHold = %v, want the bridge held down", err)
	}
	if tables.bridgeUp {
		t.Fatal("the bridge is up with no table to judge it")
	}

	tables.loadErr = nil
	lost, err := s.KeepTables(t.Context())
	if err != nil {
		t.Fatalf("KeepTables: %v", err)
	}
	if !slices.Equal(lost, []string{"the nft table inet shard was gone", "the nft table bridge shard was gone", "the bridge shard0 was held down"}) {
		t.Errorf("lost = %q", lost)
	}
	if !tables.bridgeUp || len(tables.tables) != 2 {
		t.Errorf("bridge up %v, %d tables, want both tables in and the bridge up", tables.bridgeUp, len(tables.tables))
	}
}

// A cut that fails after the tables loaded again is reported, and the bridge stays up: the tables judge it.
func TestKeepTablesLeavesTheBridgeUpWhenOnlyTheCutFails(t *testing.T) {
	s, tables := loaded(t)
	s.uncut = []netip.Addr{netip.MustParseAddr("10.200.0.5")}
	s.forget = func(context.Context, []netip.Addr) error { return errors.New("netlink: operation not permitted") }
	clear(tables.tables)

	_, err := s.KeepTables(t.Context())
	if _, uncut := errors.AsType[*UncutError](err); !uncut {
		t.Fatalf("KeepTables = %v, want the failed cut", err)
	}
	if !tables.bridgeUp || len(tables.tables) != 2 || s.held {
		t.Errorf("bridge up %v, %d tables, held %v, want the tables in and the bridge up", tables.bridgeUp, len(tables.tables), s.held)
	}
}

// The quiet pass reads both tables and changes nothing.
func TestKeepTablesLeavesTablesAsLoaded(t *testing.T) {
	s, tables := loaded(t)

	lost, err := s.KeepTables(t.Context())
	if err != nil || lost != nil {
		t.Fatalf("KeepTables = %q, %v", lost, err)
	}
	requireTableCalls(t, tables, "list inet", "list bridge")
}

// nft flush ruleset, or a restart of the host's nftables, takes the tables; the next pass loads them again and says so.
func TestKeepTablesLoadsTablesThatAreGoneOrChanged(t *testing.T) {
	cases := map[string]struct {
		take func(map[string]string)
		want []string
	}{
		"flush ruleset":   {func(t map[string]string) { clear(t) }, []string{"the nft table inet shard was gone", "the nft table bridge shard was gone"}},
		"one table":       {func(t map[string]string) { delete(t, tableFamily) }, []string{"the nft table inet shard was gone"}},
		"a flushed chain": {func(t map[string]string) { t[bridgeFamily] = "table bridge shard {\n}" }, []string{"the nft table bridge shard was not what shard loaded"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s, tables := loaded(t)
			c.take(tables.tables)

			lost, err := s.KeepTables(t.Context())
			if err != nil {
				t.Fatalf("KeepTables: %v", err)
			}
			if !slices.Equal(lost, c.want) {
				t.Errorf("lost %q, want %q", lost, c.want)
			}
			requireTableCalls(t, tables, "list inet", "list bridge", "apply", "list inet", "list bridge", "up shard0")
			if len(tables.tables) != 2 || !tables.bridgeUp {
				t.Errorf("after the pass: %d tables, bridge up %v", len(tables.tables), tables.bridgeUp)
			}
		})
	}
}

// A load that fails leaves the sandboxes unjudged, so the bridge goes down and stays down until a later pass loads the tables.
func TestKeepTablesHoldsTheBridgeDownUntilTheTablesLoad(t *testing.T) {
	s, tables := loaded(t)
	clear(tables.tables)
	tables.loadErr = errors.New("nft: Operation not permitted")

	for range 2 {
		_, err := s.KeepTables(t.Context())
		if err == nil || !strings.Contains(err.Error(), "the bridge shard0 carries nothing until they load") {
			t.Fatalf("KeepTables = %v, want the bridge held down", err)
		}
		if tables.bridgeUp {
			t.Fatal("the bridge is up without its tables")
		}
	}

	tables.loadErr = nil
	lost, err := s.KeepTables(t.Context())
	if err != nil {
		t.Fatalf("KeepTables once the load works: %v", err)
	}
	if !slices.Contains(lost, "the bridge shard0 was held down") || !tables.bridgeUp || len(tables.tables) != 2 {
		t.Errorf("lost %q, bridge up %v, %d tables", lost, tables.bridgeUp, len(tables.tables))
	}

	tables.calls = nil
	if lost, err := s.KeepTables(t.Context()); err != nil || lost != nil {
		t.Errorf("the pass after the repair = %q, %v, want a quiet one", lost, err)
	}
}

// A listing that failed says nothing about the tables, so the bridge stays as it is and nothing loads.
func TestKeepTablesChangesNothingWhenTheListingFails(t *testing.T) {
	s, tables := loaded(t)
	tables.listErr = errors.New("nft: Operation not permitted")

	if _, err := s.KeepTables(t.Context()); err == nil {
		t.Fatal("KeepTables hid the failed listing")
	}
	requireTableCalls(t, tables, "list inet")
	if !tables.bridgeUp {
		t.Error("a failed listing took the bridge down")
	}
}
