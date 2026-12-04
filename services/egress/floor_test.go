package egress

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netstack"
	"github.com/presmihaylov/shard/services/network"
)

var openedFloor = network.Floor{Opened: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}

// The proxy opens what the host opened only to a rule that names it: a host name or a private prefix, never any, 0.0.0.0/0 or *.
func TestDecideOpensARangeOnlyToARuleThatNamesIt(t *testing.T) {
	s := newStore(t)
	for _, p := range []models.Policy{
		{Name: "backend", Rules: []models.Rule{
			mustRule(t, models.ActionDeny, "admin.nairi.example"),
			mustRule(t, models.ActionAllow, "any"),
			mustRule(t, models.ActionAllow, "*"),
			mustRule(t, models.ActionAllow, "0.0.0.0/0"),
			mustRule(t, models.ActionAllow, "nairi.example"),
			mustRule(t, models.ActionAllow, "suffix:svc.example"),
			mustRule(t, models.ActionAllow, "10.20.30.0/24 tcp:8443"),
		}},
		{Name: "open", Rules: []models.Rule{mustRule(t, models.ActionAllow, "any"), mustRule(t, models.ActionAllow, "*")}},
	} {
		if err := s.Set(p); err != nil {
			t.Fatal(err)
		}
	}

	svc := New(s, nil, gateway, nameservers, fakeResolver{}).WithFloor(openedFloor)
	svc.local.Addresses = func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.20.0.9")}, nil }
	backend := models.Sandbox{ID: "sb1", Policy: "backend"}
	open := models.Sandbox{ID: "sb2", Policy: "open"}
	free := models.Sandbox{ID: "sb3"}
	opened := netip.MustParseAddr("10.20.0.5")

	// Rule ids count from 3, as the two implied DNS rules come first.
	for _, tc := range []struct {
		name string
		sb   models.Sandbox
		host string
		port int
		addr netip.Addr
		want models.Action
		id   string
	}{
		{"a domain rule names the host", backend, "nairi.example", 443, opened, models.ActionAllow, "7"},
		{"a suffix rule names the host", backend, "api.svc.example", 443, opened, models.ActionAllow, "8"},
		{"a private prefix names the address", backend, "10.20.30.4", 8443, netip.MustParseAddr("10.20.30.4"), models.ActionAllow, "9"},
		{"a deny before them still denies", backend, "admin.nairi.example", 443, opened, models.ActionDeny, "3"},
		{"no rule names an unknown host", backend, "other.example", 443, opened, models.ActionDeny, network.RulePrivate},
		{"any, * and 0.0.0.0/0 never open it", open, "nairi.example", 443, opened, models.ActionDeny, network.RulePrivate},
		{"a sandbox with no policy keeps the floor", free, "nairi.example", 443, opened, models.ActionDeny, network.RulePrivate},
		{"a range the host did not open", backend, "nairi.example", 443, netip.MustParseAddr("10.21.0.5"), models.ActionDeny, network.RulePrivate},
		{"loopback even under a name rule", backend, "nairi.example", 443, netip.MustParseAddr("127.0.0.1"), models.ActionDeny, network.RulePrivate},
		{"metadata even under a name rule", backend, "nairi.example", 80, netip.MustParseAddr("169.254.169.254"), models.ActionDeny, network.RulePrivate},
		{"the host's own address in the range", backend, "nairi.example", 443, netip.MustParseAddr("10.20.0.9"), models.ActionDeny, network.RuleLocal},
		{"public still takes any", open, "example.org", 443, netip.MustParseAddr("93.184.216.34"), models.ActionAllow, "3"},
	} {
		got, err := svc.Decide(tc.sb, tc.host, tc.port, tc.addr)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Action != tc.want || got.ID != tc.id {
			t.Errorf("%s: Decide(%s:%d at %s) = %s by %q (%s), want %s by %q", tc.name, tc.host, tc.port, tc.addr, got.Action, got.ID, got.Reason, tc.want, tc.id)
		}
		if strings.Contains(got.Reason, tc.addr.String()) && tc.addr.String() != tc.host {
			t.Errorf("%s: the reason %q carries the resolved address (SHARD-342)", tc.name, got.Reason)
		}
	}
}

// The zero floor is the floor as it was: a name rule never reaches a private address.
func TestDecideKeepsTheWholeFloorByDefault(t *testing.T) {
	s := newStore(t)
	if err := s.Set(models.Policy{Name: "backend", Rules: []models.Rule{mustRule(t, models.ActionAllow, "nairi.example"), mustRule(t, models.ActionAllow, "10.20.0.0/16")}}); err != nil {
		t.Fatal(err)
	}
	svc := New(s, nil, gateway, nameservers, fakeResolver{})

	for _, addr := range []string{"10.20.0.5", "100.64.0.1", "192.168.1.1", "127.0.0.1", "169.254.169.254"} {
		got, err := svc.Decide(models.Sandbox{ID: "sb", Policy: "backend"}, "nairi.example", 443, netip.MustParseAddr(addr))
		if err != nil || got.Action != models.ActionDeny || got.ID != network.RulePrivate {
			t.Errorf("%s = %+v, %v, want the floor", addr, got, err)
		}
	}
}

// A stack drop to an opened address carries the rule the judge named, and one to a closed range still reads as private.
func TestStackDropLabelsOnlyWhatTheFloorStillBlocks(t *testing.T) {
	guest := netip.MustParseAddr("10.87.0.2")
	if got := StackDrop(stackGateway, openedFloor, netstack.Drop{Guest: guest, Destination: netip.MustParseAddr("10.20.0.5"), Protocol: "udp"}); got.Rule != network.RuleStack {
		t.Errorf("an opened address read as %q, want %q", got.Rule, network.RuleStack)
	}
	if got := StackDrop(stackGateway, openedFloor, netstack.Drop{Guest: guest, Destination: netip.MustParseAddr("169.254.169.254"), Protocol: "udp"}); got.Rule != network.RulePrivate {
		t.Errorf("metadata read as %q, want %q", got.Rule, network.RulePrivate)
	}
}

func TestAPolicyCannotNamePrivateItself(t *testing.T) {
	for _, text := range []string{"private", "group:private"} {
		_, err := ParseRule(models.ActionAllow, text)
		if err == nil || !strings.Contains(err.Error(), "--egress-allow-private") {
			t.Errorf("ParseRule(%q) = %v, want the host setting named", text, err)
		}
	}
}
