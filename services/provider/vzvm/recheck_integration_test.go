//go:build integration && darwin && arm64

package vzvm_test

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netstack"
)

// A guest's open connection that the policy now refuses is cut at the recheck an apply runs, and its connection to a host the policy still allows carries on.
func TestARecheckCutsAGuestsOpenConnectionThePolicyNowRefuses(t *testing.T) {
	cutDest, keptDest := netip.MustParseAddrPort("203.0.113.10:8080"), netip.MustParseAddrPort("203.0.113.20:8080")
	cutHost, keptHost := hostListener(t), hostListener(t)
	var refused atomic.Bool
	// guest is the address the stack saw the flows come from, which the recheck names.
	var guest atomic.Value
	judge := func(f netstack.Flow) netstack.Verdict {
		guest.Store(f.Guest)
		if f.Destination == cutDest && refused.Load() {
			return netstack.Verdict{Rule: "default"}
		}

		return netstack.Verdict{Allow: true, Rule: "open"}
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		target := keptHost.Addr().String()
		if address == cutDest.String() {
			target = cutHost.Addr().String()
		}

		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	h := newVMHarnessFor(t, testImage, func(cfg *netstack.Config) { cfg.Judge, cfg.Dial = judge, dial })
	id := h.running(t)
	ticks := "while true; do echo tick; sleep 0.3; done | nc "
	runProcess(t, h.provider, id, "cut", models.RestartSpec{Policy: models.RestartNo}, "/bin/sh", "-c", ticks+cutDest.Addr().String()+" "+strconv.Itoa(int(cutDest.Port())))
	runProcess(t, h.provider, id, "kept", models.RestartSpec{Policy: models.RestartNo}, "/bin/sh", "-c", ticks+keptDest.Addr().String()+" "+strconv.Itoa(int(keptDest.Port())))
	cut, kept := ticking(t, cutHost), ticking(t, keptHost)

	refused.Store(true)
	h.stack.Recheck(guest.Load().(netip.Addr))

	if err := endsWithin(cut, 10*time.Second); err != nil {
		t.Errorf("the connection the policy now refuses is still open after the recheck: %v", err)
	}
	if _, err := lineWithin(kept, 5*time.Second); err != nil {
		t.Errorf("the connection the policy still allows stopped after the recheck: %v", err)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case d := <-h.drops:
			if d.Destination == cutDest.Addr() && d.Port == int(cutDest.Port()) && d.Rule == "default" {
				return
			}
		case <-deadline:
			t.Fatal("no drop recorded for the connection the recheck cut")
		}
	}
}

func hostListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	return ln
}

// ticking takes the guest's connection on ln and waits for its first tick, which proves the flow carries bytes.
func ticking(t *testing.T, ln net.Listener) *bufio.Reader {
	t.Helper()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	select {
	case conn := <-accepted:
		t.Cleanup(func() { conn.Close() })
		r := bufio.NewReader(&deadlined{conn})
		if _, err := lineWithin(r, guestPatience); err != nil {
			t.Fatalf("no tick over the guest's connection: %v", err)
		}

		return r
	case <-time.After(guestPatience):
		t.Fatal("the guest's connection never reached the host")

		return nil
	}
}

// deadlined gives each read the deadline lineWithin last set.
type deadlined struct{ net.Conn }

var readFor atomic.Int64

func (c *deadlined) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(time.Duration(readFor.Load()))); err != nil {
		return 0, err
	}

	return c.Conn.Read(p)
}

func lineWithin(r *bufio.Reader, within time.Duration) (string, error) {
	readFor.Store(int64(within))

	return r.ReadString('\n')
}

// endsWithin reads what is left of a connection and answers nil once it ends, or the timeout when it stays open.
func endsWithin(r *bufio.Reader, within time.Duration) error {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if _, err := lineWithin(r, time.Until(deadline)); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return err
			}

			return nil
		}
	}

	return os.ErrDeadlineExceeded
}
