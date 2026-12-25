package daemon

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/presmihaylov/shard/pkg/dns"
)

// keptNetwork is a bridge host whose passes over its tables answer from a script, then find nothing.
type keptNetwork struct {
	hostlessNetwork
	mu     sync.Mutex
	losses [][]string
	done   chan struct{}
}

func (*keptNetwork) Gateway() netip.Addr                                          { return netip.Addr{} }
func (*keptNetwork) Resolved(context.Context, string, string, []dns.Answer) error { return nil }
func (*keptNetwork) Names(string, netip.Addr) []string                            { return nil }
func (*keptNetwork) OpenFirewall(context.Context) error                           { return nil }

func (n *keptNetwork) KeepTables(context.Context) ([]string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if len(n.losses) == 0 {
		select {
		case <-n.done:
		default:
			close(n.done)
		}

		return nil, nil
	}
	lost := n.losses[0]
	n.losses = n.losses[1:]

	return lost, nil
}

// Each loss let sandbox traffic past the policy, so the log names every one, not only the first of a run.
func TestTheFirewallTaskLogsEveryLostTable(t *testing.T) {
	gone := []string{"the nft table inet shard was gone"}
	network := &keptNetwork{losses: [][]string{gone, nil, gone}, done: make(chan struct{})}
	var out bytes.Buffer
	d := &deps{cfg: Config{Root: t.TempDir(), Out: &out}, netSvc: network}
	up := newGate()

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- (hostFirewall{deps: d, interval: time.Millisecond, up: up}).Run(ctx) }()

	select {
	case <-network.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the task made fewer than four passes in 5s")
	}
	cancel()
	if err := <-ended; err != nil {
		t.Fatalf("Run = %v, want a quiet end on cancel", err)
	}

	line := "task firewall: the nft table inet shard was gone; shard loaded its nft tables again"
	if got := strings.Count(out.String(), line); got != 2 {
		t.Errorf("logged the loss %d times, want 2:\n%s", got, out.String())
	}
	select {
	case <-up.ch:
	default:
		t.Error("the gate stayed shut after the firewall opened")
	}
}
