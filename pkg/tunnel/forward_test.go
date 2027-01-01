package tunnel

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// opening is a tunnel to one local server that comes up when up is set.
type opening struct {
	Tunnel
	up, down atomic.Bool
	far      string
}

func (o *opening) Status() Status {
	if o.down.Load() {
		return Status{State: Connecting, Reason: "lost it"}
	}
	if o.up.Load() {
		return Status{State: Connected}
	}

	return Status{State: Connecting, Reason: "waiting", Opening: true}
}

func (o *opening) Dial(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, o.far)
}

// gate lets everything through until it is shut, and tells each failure.
type gate struct {
	tunnel Tunnel
	shut   atomic.Bool
	failed chan string
}

func (g *gate) Route(_ context.Context, source netip.Addr, destination netip.AddrPort) (Route, error) {
	return Route{Source: source, Destination: destination, Owner: "a", VPN: "one", Tunnel: g.tunnel}, nil
}
func (g *gate) Allowed(context.Context, Route) (bool, error) { return !g.shut.Load(), nil }
func (g *gate) Failed(_ context.Context, _ Route, cause error) error {
	g.failed <- cause.Error()

	return nil
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	return ln
}

// waiting is a forwarder with one guest connected through a tunnel that is not up, and what that guest reads in the end.
func waiting(t *testing.T, o *opening) (*Forwarder, *gate, <-chan string) {
	t.Helper()
	far := listen(t)
	go func() {
		for {
			conn, err := far.Accept()
			if err != nil {
				return
			}
			if _, err := conn.Write([]byte("hello")); err != nil {
				t.Error(err)
			}
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	t.Cleanup(func() {
		if err := far.Close(); err != nil {
			t.Error(err)
		}
	})
	o.far = far.Addr().String()
	g := &gate{tunnel: o, failed: make(chan string, 1)}
	f := NewForwarder(g, log.New(t.Output(), "", 0))
	ln := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- f.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	read := make(chan string, 1)
	guest, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Addr().String())
	// A refusal can be faster than the end of the dial, and is then its error.
	if errors.Is(err, syscall.ECONNRESET) {
		read <- ""

		return f, g, read
	}
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		// A reset is the answer of a refusal, so what was read before it is all that counts.
		got, err := io.ReadAll(guest)
		if err != nil {
			t.Logf("the guest's read ended: %v", err)
		}
		read <- string(got)
	}()

	return f, g, read
}

func (f *Forwarder) waitsOf(owner string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.waits[owner]
}

func untilWaiting(t *testing.T, f *Forwarder) {
	t.Helper()
	for range 200 {
		if f.waitsOf("a") == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the connection does not wait for the tunnel")
}

func TestAConnectionWaitsForATunnelThatJustOpened(t *testing.T) {
	o := &opening{}
	f, _, read := waiting(t, o)
	untilWaiting(t, f)
	o.up.Store(true)
	if got := <-read; got != "hello" {
		t.Errorf("the guest read %q", got)
	}
	if n := f.waitsOf("a"); n != 0 {
		t.Errorf("%d connections still count as waiting", n)
	}
}

func TestAnUngrantEndsTheWaitAndNothingIsDialed(t *testing.T) {
	o := &opening{}
	f, g, read := waiting(t, o)
	untilWaiting(t, f)
	began := time.Now()
	g.shut.Store(true)
	// The tunnel comes up as the grant goes, and still opens nothing.
	o.up.Store(true)
	if got := <-read; got != "" {
		t.Errorf("the guest read %q after the ungrant", got)
	}
	if waited := time.Since(began); waited > openingWait/2 {
		t.Errorf("the wait went on for %s", waited)
	}
}

func TestATunnelThatWentDownIsRefusedAtOnce(t *testing.T) {
	o := &opening{}
	o.down.Store(true)
	began := time.Now()
	_, g, read := waiting(t, o)
	if got := <-read; got != "" {
		t.Errorf("the guest read %q", got)
	}
	if why := <-g.failed; !strings.Contains(why, "lost it") {
		t.Errorf("the log says %q", why)
	}
	if waited := time.Since(began); waited > openingWait/2 {
		t.Errorf("it waited %s", waited)
	}
}

func TestOneSandboxHoldsABoundedShareOfTheWaits(t *testing.T) {
	f := NewForwarder(nil, nil)
	for range maxSourceWaits {
		if !f.queue("a") {
			t.Fatal("refused under the bound")
		}
	}
	if f.queue("a") || !f.queue("b") {
		t.Error("the bound is not one sandbox's own")
	}
}
