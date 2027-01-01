package network

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/pkg/netstack"
)

// A key turns only its own servers to the ssh proxy, and a sandbox with nothing but a key keeps its web traffic off the web proxy.
func TestASandboxWithAKeyHasOnlyItsServersTurned(t *testing.T) {
	guest := netip.MustParseAddr("10.87.0.2")
	got := newService(t, Config{}).ruleset([]Chain{{
		ID: "sb", Address: guest, SSHOnly: true,
		SSH: []SSHTarget{{Host: "web.example.com", Port: 2222}, {Addr: netip.MustParseAddr("203.0.113.9"), Port: 22}},
	}}, []netip.Addr{guest}, nil, epoch)

	for _, want := range []string{
		"iifname \"shard0\" ip saddr 10.87.0.2 ip daddr @ssh_shardv2_0 tcp dport 2222 dnat ip to 10.87.0.1:30022",
		"iifname \"shard0\" ip saddr 10.87.0.2 ip daddr 203.0.113.9 tcp dport 22 dnat ip to 10.87.0.1:30022",
		"iifname \"shard0\" ip saddr 10.87.0.2 udp dport 53 dnat ip to 10.87.0.1:53",
		"iifname \"shard0\" ip saddr 10.87.0.2 ip daddr 10.87.0.1 tcp dport 30022 ct count over 64 drop",
		"iifname \"shard0\" ip saddr 10.87.0.2 ip daddr 10.87.0.1 tcp dport 30022 accept",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the ruleset has no %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"30080", "30443", "egress_shardv2"} {
		if strings.Contains(got, not) {
			t.Errorf("a sandbox with a key alone got %q:\n%s", not, got)
		}
	}
}

func TestTheJudgeTurnsOnlyAServerTheGuestHoldsAKeyFor(t *testing.T) {
	guest, server := netip.MustParseAddr("10.87.0.2"), netip.MustParseAddr("203.0.113.9")
	j := &Judge{chains: map[netip.Addr]Chain{guest: {ID: "sb", Address: guest, SSHOnly: true, SSH: []SSHTarget{{Addr: server, Port: 22}}}}}

	for to, want := range map[netip.AddrPort]bool{
		netip.AddrPortFrom(server, 22):                             true,
		netip.AddrPortFrom(server, 2222):                           false,
		netip.AddrPortFrom(netip.MustParseAddr("203.0.113.8"), 22): false,
	} {
		if got := j.SSH(netstack.Flow{Guest: guest, Destination: to}); got != want {
			t.Errorf("SSH(%s) = %v, want %v", to, got, want)
		}
	}
	if j.Fronted(netstack.Flow{Guest: guest}) {
		t.Error("a sandbox with a key alone has its web ports sent to the proxy")
	}
}
