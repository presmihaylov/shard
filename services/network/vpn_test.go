package network

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/pkg/hostfw"
)

func TestWhatASandboxSendsToAVPNLandsOnTheForwarderOrNowhere(t *testing.T) {
	guest := netip.MustParseAddr("10.87.0.2")
	chains := []Chain{{ID: "sb", Address: guest, Policy: true, VPN: []netip.Prefix{netip.MustParsePrefix("10.50.0.0/24")}}}
	const accept = "iifname \"shard0\" ip saddr 10.87.0.2 ip daddr 10.87.0.1 tcp dport 3002"
	for _, closed := range []bool{false, true} {
		s := newService(t, Config{})
		turned, port := "30024", uint16(30024)
		if closed {
			turned, port = "30023", 0
		}
		s.OpenVPNPort(port)
		if holed := slices.ContainsFunc(s.hole().Rules, func(r hostfw.Rule) bool { return slices.Contains(r.Match, "30024") }); holed == closed {
			t.Errorf("closed %v: the host's own firewall lets the port through: %v", closed, holed)
		}
		got := s.ruleset(chains, []netip.Addr{guest}, nil, epoch)
		// The turn comes before the web proxy's in both, or the proxy would dial the address from the host.
		turn := strings.Index(got, "ip daddr { 10.50.0.0/24 } meta l4proto tcp dnat ip to 10.87.0.1:"+turned)
		if web := strings.Index(got, "tcp dport 80 dnat"); turn < 0 || web < turn {
			t.Errorf("closed %v: the VPN's traffic is not turned first:\n%s", closed, got)
		}
		if strings.Contains(got, accept) == closed {
			t.Errorf("closed %v: the forwarder's port is wrong in:\n%s", closed, got)
		}
		if !strings.Contains(got, "ip saddr 10.87.0.2 ip daddr { 10.50.0.0/24 } drop") {
			t.Errorf("closed %v: what is not TCP could leave by the host:\n%s", closed, got)
		}
	}
}
