package egress

import (
	"net/netip"
	"testing"

	"github.com/presmihaylov/shard/models"
)

func TestAVPNRuleReadsBackAsItWasWritten(t *testing.T) {
	for text, want := range map[string]string{
		"vpn:office":                               "allow vpn:office tcp",
		"vpn:office tcp:443,8000-8001":             "allow vpn:office tcp:443,8000,8001",
		"vpn:office 10.50.0.9 tcp:5432":            "allow vpn:office 10.50.0.9 tcp:5432",
		"vpn:office 10.50.0.0/24":                  "allow vpn:office 10.50.0.0/24 tcp",
		"vpn:office DB.corp.internal. tcp:5432":    "allow vpn:office db.corp.internal tcp:5432",
		"vpn:office suffix:corp.internal tcp:5432": "allow vpn:office suffix:corp.internal tcp:5432",
		"vpn:office *.corp.internal":               "allow vpn:office *.corp.internal tcp",
	} {
		if got := FormatRule(mustRule(t, models.ActionAllow, text)); got != want {
			t.Errorf("%q reads back as %q, want %q", text, got, want)
		}
	}
	for _, text := range []string{"vpn:", "vpn:Not_A_Name", "vpn:office udp:53", "vpn:office *", "vpn:office a.internal b.internal", "vpn:office suffix:*.internal", "vpn:office tcp:0"} {
		if _, err := ParseRule(models.ActionAllow, text); err == nil {
			t.Errorf("%q was accepted", text)
		}
	}
}

// behind holds what is behind each VPN; no policy save may ask it about a name.
type behind map[string][]netip.Prefix

func (b behind) Routes(name string) []netip.Prefix { return b[name] }

func vpnService(t *testing.T, rules ...string) (*Service, models.Sandbox) {
	t.Helper()

	s := newStore(t)
	policy := models.Policy{Name: "p"}
	for _, text := range rules {
		action := models.ActionAllow
		if text[0] == '!' {
			action, text = models.ActionDeny, text[1:]
		}
		policy.Rules = append(policy.Rules, mustRule(t, action, text))
	}
	if err := s.Set(policy); err != nil {
		t.Fatal(err)
	}
	range10 := []netip.Prefix{netip.MustParsePrefix("10.50.0.0/24")}
	svc := New(s, nil, gateway, nameservers, fakeResolver{}).WithVPNs(behind{"one": range10, "two": range10})

	return svc, models.Sandbox{ID: "a", Policy: "p", VPNs: []string{"one"}}
}

func TestARuleOpensAnAddressBehindItsOwnVPNAlone(t *testing.T) {
	const web, db = "10.50.0.1:443", "10.50.0.9:5432"
	for _, tc := range []struct {
		name  string
		rules []string
		vpn   string
		names []string
		to    string
		want  models.Action
	}{
		{"allow any opens nothing behind a vpn", []string{"any"}, "one", nil, web, models.ActionDeny},
		{"the whole vpn", []string{"vpn:one"}, "one", nil, web, models.ActionAllow},
		{"another vpn of the same range", []string{"vpn:one"}, "two", nil, web, models.ActionDeny},
		{"a port the rule leaves out", []string{"vpn:one tcp:443"}, "one", nil, db, models.ActionDeny},
		{"an address", []string{"vpn:one 10.50.0.9 tcp:5432"}, "one", nil, db, models.ActionAllow},
		{"the same address of another vpn", []string{"vpn:one 10.50.0.9 tcp:5432"}, "two", nil, db, models.ActionDeny},
		{"a name the vpn gave the address", []string{"vpn:one db.corp.internal"}, "one", []string{"db.corp.internal"}, db, models.ActionAllow},
		{"a name never looked up", []string{"vpn:one db.corp.internal"}, "one", nil, db, models.ActionDeny},
		{"a name from another vpn", []string{"vpn:one db.corp.internal"}, "two", []string{"db.corp.internal"}, db, models.ActionDeny},
		{"a deny before the allow", []string{"!vpn:one 10.50.0.9", "vpn:one"}, "one", nil, db, models.ActionDeny},
	} {
		svc, sb := vpnService(t, tc.rules...)
		got, err := svc.DecideVPN(sb, tc.vpn, tc.names, netip.MustParseAddrPort(tc.to))
		if err != nil || got.Action != tc.want {
			t.Errorf("%s: %s (%s), %v; want %s", tc.name, got.Action, got.Reason, err, tc.want)
		}
	}
}

func TestALookupReachesAVPNOnlyThroughARuleForIt(t *testing.T) {
	routes := []netip.Prefix{netip.MustParsePrefix("10.50.0.0/24")}
	for _, tc := range []struct {
		name  string
		rules []string
		vpn   string
		whole bool
		want  models.Action
	}{
		{"allow any", []string{"any"}, "one", false, models.ActionDeny},
		{"the whole vpn", []string{"vpn:one"}, "one", false, models.ActionAllow},
		{"another vpn", []string{"vpn:one"}, "two", false, models.ActionDeny},
		{"the whole vpn where its nameserver takes every name", []string{"vpn:one"}, "one", true, models.ActionDeny},
		{"the name itself there", []string{"vpn:one db.corp.internal"}, "one", true, models.ActionAllow},
		{"a deny of one port", []string{"!vpn:one db.corp.internal tcp:22", "vpn:one"}, "one", false, models.ActionAllow},
		{"a deny of the name", []string{"!vpn:one db.corp.internal", "vpn:one"}, "one", false, models.ActionDeny},
	} {
		svc, sb := vpnService(t, tc.rules...)
		got, err := svc.DecideVPNName(sb, tc.vpn, "db.corp.internal", routes, tc.whole)
		if err != nil || got.Action != tc.want {
			t.Errorf("%s: %s (%s), %v; want %s", tc.name, got.Action, got.Reason, err, tc.want)
		}
	}
}

// fakeResolver knows no name here, so a save or a compile that asked anyone would fail.
func TestAVPNRuleIsStoredAndCompiledWithNoLookup(t *testing.T) {
	svc, sb := vpnService(t, "vpn:one new.corp.internal tcp:443", "vpn:gone x.corp.internal")
	policy := models.Policy{Name: "p", Rules: []models.Rule{mustRule(t, models.ActionAllow, "vpn:gone x.corp.internal")}}
	if err := svc.Compiles(t.Context(), policy); err != nil {
		t.Errorf("a save asked for the name: %v", err)
	}
	spelled, err := svc.SpelledVPN(sb, "x.corp.internal")
	if err != nil || spelled != "gone" {
		t.Errorf("x.corp.internal is asked through %q, %v; want the vpn its rule names alone", spelled, err)
	}
}
