package tailscale

import (
	"net/netip"
	"slices"
	"testing"

	"tailscale.com/feature/buildfeatures"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/dnstype"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

// With the debug pages a tailnet can read the daemon's environment, arguments and stacks.
func TestTheDebugPagesAreBuiltOut(t *testing.T) {
	if buildfeatures.HasDebug {
		t.Fatal("the build has no -tags ts_omit_debug: use make test, or set GOFLAGS=-tags=ts_omit_debug")
	}
}

// stateOf is a tailnet whose one router offers the routes.
func stateOf(routes ...string) *ipnstate.Status {
	var offered []netip.Prefix
	for _, route := range routes {
		offered = append(offered, netip.MustParsePrefix(route))
	}
	primary := views.SliceOf(offered)

	return &ipnstate.Status{
		Self:           &ipnstate.PeerStatus{HostName: "agent"},
		CurrentTailnet: &ipnstate.TailnetStatus{MagicDNSSuffix: "tail.ts.net", MagicDNSEnabled: true},
		Peer:           map[key.NodePublic]*ipnstate.PeerStatus{key.NewNode().Public(): {PrimaryRoutes: &primary}},
	}
}

func TestWhatATailnetWithdrewOrDidNotSayStaysClosed(t *testing.T) {
	config := &tailcfg.DNSConfig{Routes: map[string][]*dnstype.Resolver{"corp.internal.": {{Addr: "10.50.0.1"}}}}
	held := network{}.after(stateOf("10.50.0.0/24", "10.60.0.0/24"), config)
	next := held.after(stateOf("10.60.0.0/24"), nil)
	if !slices.Contains(next.Routes, netip.MustParsePrefix("10.50.0.0/24")) {
		t.Errorf("a withdrawn route may leave another way: %v", next.Routes)
	}
	if servers := next.Domains["corp.internal"]; len(servers) != 1 {
		t.Errorf("names that could not be read again are %v", next.Domains)
	}
	if !next.same(next.after(stateOf("10.60.0.0/24"), nil)) {
		t.Error("the same answer counts as a change")
	}
	if gone := held.after(stateOf(), &tailcfg.DNSConfig{}); len(gone.Domains) != 1 {
		t.Errorf("a domain the tailnet took back stays: %v", gone.Domains)
	}
}
