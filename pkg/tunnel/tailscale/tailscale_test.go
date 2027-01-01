package tailscale

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"tailscale.com/feature/buildfeatures"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/dnstype"
	"tailscale.com/types/key"
	"tailscale.com/types/views"

	"github.com/presmihaylov/shard/pkg/tunnel"
)

// With them a tailnet can read the daemon's environment, arguments and stacks, and ask the nameserver of the host.
func TestWhatADeviceServesItsTailnetIsBuiltOut(t *testing.T) {
	if buildfeatures.HasDebug || buildfeatures.HasPeerAPIServer {
		t.Fatal("the build lacks a tag: use make test, or set GOFLAGS=-tags=ts_omit_debug,ts_omit_peerapiserver")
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

func manyRoutes(n int) []string {
	routes := make([]string, n)
	for i := range routes {
		routes[i] = fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)
	}

	return routes
}

// The rules of every sandbox on the host wait for one VPN's routes, so a tailnet may not bring any number of them.
func TestATailnetWithTooManyRoutesClosesAllOfThemForGood(t *testing.T) {
	// The devices' own range is one of them.
	full := network{}.after(stateOf(manyRoutes(tunnel.MaxRoutes-1)...), nil)
	if full.Over != "" || len(full.Routes) != tunnel.MaxRoutes {
		t.Fatalf("%d routes, over %q; want all %d", len(full.Routes), full.Over, tunnel.MaxRoutes)
	}
	// One new route beside those it withdrew is one too many.
	over := full.after(stateOf("172.16.0.0/24"), nil)
	if over.Over == "" || over.same(full) {
		t.Fatalf("a withdrawn route is not counted: %d routes", len(over.Routes))
	}
	if again := over.after(stateOf("172.16.0.0/24"), nil); again.Over == "" || !again.same(over) {
		t.Error("it opened again with no one told which routes it had")
	}
	held := (&Tunnel{net: over}).Routes()
	for _, addr := range []string{"10.0.0.1", "172.16.0.1", "192.168.1.1", "100.64.0.1"} {
		if !slices.ContainsFunc(held, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(addr)) }) {
			t.Errorf("%s may leave another way", addr)
		}
	}
}

func TestATailnetsNamesAndNameserversAreBounded(t *testing.T) {
	config := func(names, servers int) *tailcfg.DNSConfig {
		c := &tailcfg.DNSConfig{Routes: map[string][]*dnstype.Resolver{}}
		for i := range names {
			for j := range servers {
				name := fmt.Sprintf("d%d.corp", i)
				c.Routes[name] = append(c.Routes[name], &dnstype.Resolver{Addr: fmt.Sprintf("10.0.0.%d", j+1)})
			}
		}

		return c
	}
	state := stateOf("10.0.0.0/24")
	state.CurrentTailnet = &ipnstate.TailnetStatus{}
	full := network{}.after(state, config(tunnel.MaxDomains, tunnel.MaxServers+2))
	if full.Over != "" || len(full.Domains) != tunnel.MaxDomains {
		t.Fatalf("%d names, over %q; want all %d", len(full.Domains), full.Over, tunnel.MaxDomains)
	}
	if n := len(full.Domains["d0.corp"]); n != tunnel.MaxServers {
		t.Errorf("one name has %d nameservers", n)
	}
	over := full.after(state, config(tunnel.MaxDomains+1, 1))
	if over.Over == "" || len(over.Domains) != tunnel.MaxDomains {
		t.Errorf("one name more: over %q, and %d names stay closed", over.Over, len(over.Domains))
	}
}

// It claims every private range, so until it says why, it would take them from the sandbox's other VPN.
func TestATailnetPastALimitIsDownFromTheFirstMomentAfterARestart(t *testing.T) {
	dir := t.TempDir()
	if err := save(dir, network{}.after(stateOf(manyRoutes(tunnel.MaxRoutes)...), nil)); err != nil {
		t.Fatal(err)
	}
	held, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	// What Open makes of it, before the first check.
	again := &Tunnel{net: held, status: tunnel.Status{State: tunnel.Connecting, Opening: true}}
	if status := again.Status(); status.Limit == nil || status.Up() || status.Opening {
		t.Errorf("after the restart it is %+v", status)
	}
}
