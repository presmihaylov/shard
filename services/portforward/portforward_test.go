package portforward_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/portforward"
)

// guests stands in for the sandboxes: each guest port is a loopback listener that answers what it read, upper cased, after the client's half close.
type guests struct {
	mu    sync.Mutex
	ports map[uint16]string
	dials []string
}

func newGuests(t *testing.T, ports ...uint16) *guests {
	t.Helper()
	g := &guests{ports: map[uint16]string{}}
	for _, port := range ports {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen for guest port %d: %v", port, err)
		}
		t.Cleanup(func() { l.Close() })
		g.ports[port] = l.Addr().String()
		go shout(l)
	}

	return g
}

func shout(l net.Listener) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			got, err := io.ReadAll(conn)
			if err != nil {
				return
			}
			conn.Write([]byte(strings.ToUpper(string(got))))
		}()
	}
}

func (g *guests) dial(ctx context.Context, id string, port uint16) (net.Conn, error) {
	g.mu.Lock()
	addr, ok := g.ports[port]
	g.dials = append(g.dials, fmt.Sprintf("%s:%d", id, port))
	g.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("dial 127.0.0.1:%d: %w", port, syscall.ECONNREFUSED)
	}
	var d net.Dialer

	return d.DialContext(ctx, "tcp4", addr)
}

func newForwarder(t *testing.T, g *guests) *portforward.Forwarder {
	t.Helper()
	f := portforward.New(g.dial, func(line string) { t.Log(line) }, "shard0", portforward.Limits{})
	t.Cleanup(func() {
		for _, id := range f.Sandboxes() {
			if err := f.CloseSandbox(id); err != nil {
				t.Errorf("close the forwards of %s: %v", id, err)
			}
		}
	})

	return f
}

// freePort answers a host port nothing listens on a moment ago.
func freePort(t *testing.T) uint16 {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	return uint16(port)
}

// roundTrip sends text to the host port, half closes, and answers what came back.
func roundTrip(t *testing.T, host uint16, text string) (string, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(host))), 5*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return "", err
	}
	if _, err := conn.Write([]byte(text)); err != nil {
		return "", err
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		return "", err
	}
	got, err := io.ReadAll(conn)

	return string(got), err
}

func TestOpenCarriesBytesBothWaysAcrossTheClientsHalfClose(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host := freePort(t)

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("open: %v", err)
	}

	got, err := roundTrip(t, host, "ping")
	if err != nil || got != "PING" {
		t.Fatalf("round trip answered %q, %v; want PING", got, err)
	}
	if status := f.Status(host); !status.Listening || status.Sandbox != "sb-1" || status.Error != "" {
		t.Errorf("status %+v, want sb-1 listening with no error", status)
	}
}

// A guest port nothing listens on shows in the status, and the next connection that gets through clears it.
func TestADialTheSandboxRefusedShowsUntilOneGetsThrough(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host := freePort(t)

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 9999}); err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := roundTrip(t, host, "ping"); err == nil && got != "" {
		t.Fatalf("round trip to a closed guest port answered %q", got)
	}
	waitFor(t, func() bool { return f.Status(host).Error == "nothing listens on 127.0.0.1:9999 in the sandbox" }, "the refusal in the status")

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("move the guest port: %v", err)
	}
	if got, err := roundTrip(t, host, "ping"); err != nil || got != "PING" {
		t.Fatalf("round trip answered %q, %v; want PING", got, err)
	}
	if status := f.Status(host); status.Error != "" || !status.Listening {
		t.Errorf("status %+v, want listening with the refusal cleared", status)
	}
}

func TestAHostPortAnotherProcessHoldsIsABindErrorThatSetRetries(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := uint16(taken.Addr().(*net.TCPAddr).Port)
	spec := models.PortForward{HostPort: host, GuestPort: 8100}

	err = f.Open("sb-1", spec)
	var bind *portforward.BindError
	if !errors.As(err, &bind) || bind.Port != host || !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("open on a taken port gave %v, want a BindError of EADDRINUSE", err)
	}
	if status := f.Status(host); status.Listening || !strings.Contains(status.Error, "is in use on the host") {
		t.Errorf("status %+v, want not listening with the bind error", status)
	}

	if err := taken.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Set("sb-1", []models.PortForward{spec}); err != nil {
		t.Fatalf("set once the port is free: %v", err)
	}
	if status := f.Status(host); !status.Listening || status.Error != "" {
		t.Errorf("status %+v, want listening with the bind error cleared", status)
	}
	if got, err := roundTrip(t, host, "ping"); err != nil || got != "PING" {
		t.Fatalf("round trip answered %q, %v; want PING", got, err)
	}
}

// A stop or a pause cuts what the forward carries too, since the sandbox it reaches is going.
func TestCloseSandboxEndsTheListenerAndEveryLiveConnection(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host, other := freePort(t), freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}
	if err := f.Open("sb-2", models.PortForward{HostPort: other, GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}
	live, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(host))))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if _, err := live.Write([]byte("held")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(g.dialed()) == 1 }, "the live connection to reach the guest")

	if err := f.CloseSandbox("sb-1"); err != nil {
		t.Fatalf("close the sandbox: %v", err)
	}

	if err := live.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Read(make([]byte, 1)); err == nil {
		t.Error("the live connection still reads after the close")
	}
	if _, err := roundTrip(t, host, "ping"); err == nil {
		t.Error("the host port still answers after the close")
	}
	if status := f.Status(host); status != (portforward.Status{}) {
		t.Errorf("status %+v, want nothing left", status)
	}
	if got, err := roundTrip(t, other, "pong"); err != nil || got != "PONG" {
		t.Errorf("the other sandbox's forward answered %q, %v; want PONG", got, err)
	}
}

// A half closed client leaves the copy from the guest waiting on a guest that says nothing; the removal must still close the guest end.
func TestCloseFreesTheGuestEndOfAHalfClosedConnection(t *testing.T) {
	guest, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := guest.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	closes := make(chan struct{}, 2)
	addr := net.TCPAddrFromAddrPort(netip.MustParseAddrPort(guest.Addr().String()))
	dial := func(context.Context, string, uint16) (net.Conn, error) {
		conn, err := net.DialTCP("tcp4", nil, addr)
		if err != nil {
			return nil, err
		}

		return closeWatch{TCPConn: conn, closes: closes}, nil
	}
	f := portforward.New(dial, func(line string) { t.Log(line) }, "shard0", portforward.Limits{})
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}

	client, err := net.DialTCP("tcp4", nil, net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), host)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	var idle net.Conn
	select {
	case idle = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection never reached the guest")
	}
	defer idle.Close()
	if err := idle.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(idle); err != nil {
		t.Fatalf("the client's half close never reached the guest: %v", err)
	}

	if err := f.Close("sb-1", host); err != nil {
		t.Fatalf("close the forward: %v", err)
	}

	// The first close is the removal's, and the second is the splice letting go as serve returns.
	for _, what := range []string{"the removal to close the guest end", "serve to let go of the guest end"} {
		select {
		case <-closes:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// closeWatch tells each close of the forwarder's guest end; the embedded TCPConn keeps CloseWrite, so the half close still crosses.
type closeWatch struct {
	*net.TCPConn
	closes chan<- struct{}
}

func (c closeWatch) Close() error {
	select {
	case c.closes <- struct{}{}:
	default:
	}

	return c.TCPConn.Close()
}

// The ports task retries every tick, so a host port another process holds logs once, not once a tick.
func TestSetKeepsARefusedPortInItsStatusAndReportsItOnce(t *testing.T) {
	var reports []string
	f := portforward.New(newGuests(t).dial, func(line string) { reports = append(reports, line) }, "shard0", portforward.Limits{})
	t.Cleanup(func() {
		for _, id := range f.Sandboxes() {
			if err := f.CloseSandbox(id); err != nil {
				t.Errorf("close the forwards of %s: %v", id, err)
			}
		}
	})
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	host := uint16(taken.Addr().(*net.TCPAddr).Port)

	for range 3 {
		if err := f.Set("sb-1", []models.PortForward{{HostPort: host, GuestPort: 8100}}); err != nil {
			t.Fatalf("set gave %v, want the refusal kept in the status", err)
		}
	}

	if status := f.Status(host); status.Listening || !strings.Contains(status.Error, "is in use on the host") {
		t.Errorf("status %+v, want not listening with the bind error", status)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "address already in use") {
		t.Errorf("reports %q, want the host's refusal once", reports)
	}
}

func TestProbeRefusesAHostPortTakenAndLetsGoOfAFreeOne(t *testing.T) {
	f := newForwarder(t, newGuests(t))
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	free := freePort(t)

	if err := f.Probe(models.PortForward{HostPort: uint16(taken.Addr().(*net.TCPAddr).Port), GuestPort: 1}); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("probe of a taken port gave %v, want EADDRINUSE", err)
	}
	if err := f.Probe(models.PortForward{HostPort: free, GuestPort: 1}); err != nil {
		t.Fatalf("probe of a free port: %v", err)
	}
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(free))))
	if err != nil {
		t.Fatalf("the probe kept the port: %v", err)
	}
	l.Close()
}

func TestSetClosesTheSandboxsOwnForwardsItNoLongerWants(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	keep, gone := freePort(t), freePort(t)
	if err := f.Set("sb-1", []models.PortForward{{HostPort: keep, GuestPort: 8100}, {HostPort: gone, GuestPort: 8100}}); err != nil {
		t.Fatal(err)
	}

	if err := f.Set("sb-1", []models.PortForward{{HostPort: keep, GuestPort: 8100}}); err != nil {
		t.Fatal(err)
	}

	if !f.Status(keep).Listening || f.Status(gone).Listening {
		t.Errorf("keep %+v gone %+v, want only keep listening", f.Status(keep), f.Status(gone))
	}
}

func TestCloseLeavesAnotherSandboxsForwardAlone(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}

	if err := f.Close("sb-2", host); err != nil {
		t.Fatal(err)
	}

	if !f.Status(host).Listening {
		t.Error("a close for sb-2 ended the forward of sb-1")
	}
}

func TestSandboxesNamesEveryOneWithAForwardRefusedOrNot(t *testing.T) {
	f := newForwarder(t, newGuests(t, 8100))
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if err := f.Open("sb-2", models.PortForward{HostPort: freePort(t), GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}
	if err := f.Set("sb-1", []models.PortForward{{HostPort: uint16(taken.Addr().(*net.TCPAddr).Port), GuestPort: 8100}}); err != nil {
		t.Fatal(err)
	}

	if got := f.Sandboxes(); !slices.Equal(got, []string{"sb-1", "sb-2"}) {
		t.Errorf("Sandboxes answered %v, want sb-1 and sb-2", got)
	}
}

// Going public rebinds on every interface, which a loopback listener of the same port would refuse, so the old one goes first.
func TestOpenAgainFlipsTheForwardToPublicAndBack(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100, Public: true}); err != nil {
		t.Fatalf("go public: %v", err)
	}
	if got, err := roundTrip(t, host, "ping"); err != nil || got != "PING" {
		t.Fatalf("public round trip answered %q, %v; want PING", got, err)
	}

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("go private: %v", err)
	}
	if got, err := roundTrip(t, host, "ping"); err != nil || got != "PING" {
		t.Fatalf("private round trip answered %q, %v; want PING", got, err)
	}
}

// held opens a connection to the host port and waits until the forward carried it to the guest.
func held(t *testing.T, g *guests, host uint16, dials int) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(host))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Write([]byte("held")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(g.dialed()) == dials }, "the held connection to reach the guest")

	return conn
}

// stillOpen says whether conn neither reads nor ends within a moment, which is what a live connection to a quiet guest does.
func stillOpen(t *testing.T, conn net.Conn) bool {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, err := conn.Read(make([]byte, 1))
	timeout, ok := errors.AsType[net.Error](err)

	return ok && timeout.Timeout()
}

func TestMakingAForwardPrivateEndsTheConnectionsItsPublicListenerCarried(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host, other := freePort(t), freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100, Public: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.Open("sb-1", models.PortForward{HostPort: other, GuestPort: 8100, Public: true}); err != nil {
		t.Fatal(err)
	}
	live := held(t, g, host, 1)
	untouched := held(t, g, other, 2)

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("go private: %v", err)
	}

	if err := live.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the connection the public listener carried still holds after the forward went private: %v", err)
	}
	if !stillOpen(t, untouched) {
		t.Error("the other public forward lost its connection")
	}
	if got, err := roundTrip(t, host, "ping"); err != nil || got != "PING" {
		t.Errorf("the private forward answered %q, %v; want PING", got, err)
	}
}

func TestMakingAForwardPublicKeepsTheConnectionsItCarried(t *testing.T) {
	g := newGuests(t, 8100)
	f := newForwarder(t, g)
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatal(err)
	}
	live := held(t, g, host, 1)

	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100, Public: true}); err != nil {
		t.Fatalf("go public: %v", err)
	}

	if !stillOpen(t, live) {
		t.Error("a loopback connection ended when the forward only widened")
	}
}

func TestReachableOfAPrivateForwardIsTheLoopbackAlone(t *testing.T) {
	f := newForwarder(t, newGuests(t))

	got, err := f.Reachable(false)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 1 || got[0].Address != "127.0.0.1" {
		t.Errorf("reachable on %+v, want 127.0.0.1 alone", got)
	}
}

func TestReachableOfAPublicForwardIsEveryIPv4OfAnInterfaceThatIsUp(t *testing.T) {
	f := newForwarder(t, newGuests(t))

	got, err := f.Reachable(true)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) == 0 || got[0].Address != "127.0.0.1" {
		t.Errorf("reachable on %+v, want the loopback first", got)
	}
	for _, e := range got {
		if net.ParseIP(e.Address).To4() == nil || e.Interface == "shard0" {
			t.Errorf("reachable on %+v, which is no IPv4 or is the sandbox bridge", e)
		}
	}
}

func (g *guests) dialed() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return append([]string(nil), g.dials...)
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// limited is a forwarder with the given caps whose reports the test reads.
func limited(t *testing.T, g *guests, limits portforward.Limits) (*portforward.Forwarder, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var reports []string
	f := portforward.New(g.dial, func(line string) {
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, line)
	}, "shard0", limits)
	t.Cleanup(func() {
		for _, id := range f.Sandboxes() {
			if err := f.CloseSandbox(id); err != nil {
				t.Errorf("close the forwards of %s: %v", id, err)
			}
		}
	})

	return f, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(reports)
	}
}

// holdOpen connects to the host port and waits until the guest side took the connection, so it holds its slot.
func holdOpen(t *testing.T, g *guests, host uint16, dials int) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(host))), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.mu.Lock()
		n := len(g.dials)
		g.mu.Unlock()
		if n >= dials {
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatalf("the forward dialed the guest %d times, want %d", n, dials)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A connection past the port's cap is closed at accept, the status and the log name the flag, and a slot frees with its connection.
func TestAConnectionPastThePortCapIsRefused(t *testing.T) {
	g := newGuests(t, 8100)
	f, reports := limited(t, g, portforward.Limits{MaxConnsPerPort: 2})
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("open: %v", err)
	}

	first := holdOpen(t, g, host, 1)
	holdOpen(t, g, host, 2)

	got, err := roundTrip(t, host, "ping")
	if err == nil && got == "PING" {
		t.Fatal("a third connection over a cap of 2 was carried")
	}
	if status := f.Status(host); !strings.Contains(status.Error, "--max-forward-conns-per-port") {
		t.Errorf("the status says %q, want it to name the flag", status.Error)
	}
	if lines := reports(); !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "--max-forward-conns-per-port") }) {
		t.Errorf("the log has %q, want the refusal", lines)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := roundTrip(t, host, "ping")
		if err == nil && got == "PING" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no slot freed with the closed connection: %q, %v", got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The cap over every forward refuses a port still under its own.
// A dial that finishes after a refusal keeps the refusal in the status, and a client retrying past the cap logs it once.
func TestARefusalOutlivesAnEarlierDialThatLands(t *testing.T) {
	g := newGuests(t, 8100)
	gate, dialing := make(chan struct{}), make(chan struct{}, 1)
	var mu sync.Mutex
	var reports []string
	f := portforward.New(func(ctx context.Context, id string, port uint16) (net.Conn, error) {
		dialing <- struct{}{}
		<-gate
		return g.dial(ctx, id, port)
	}, func(line string) {
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, line)
	}, "shard0", portforward.Limits{MaxConnsPerPort: 1})
	t.Cleanup(func() {
		if err := f.CloseSandbox("sb-1"); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("open: %v", err)
	}
	refusals := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(slices.DeleteFunc(slices.Clone(reports), func(l string) bool { return !strings.Contains(l, "refuse a connection") }))
	}

	a, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(host))), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	<-dialing
	if got, _ := roundTrip(t, host, "b"); got == "B" || refusals() != 1 {
		t.Fatalf("a connection while the first one dialed answered %q with %d refusal lines, want a refusal", got, refusals())
	}

	close(gate)
	waitFor(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.dials) == 1
	}, "the first dial to land")
	if status := f.Status(host); !strings.Contains(status.Error, "--max-forward-conns-per-port") {
		t.Errorf("after the earlier dial landed the status says %q, want the refusal", status.Error)
	}
	if got, _ := roundTrip(t, host, "c"); got == "C" {
		t.Fatal("a second connection over a cap of 1 was carried")
	}
	if got := refusals(); got != 1 {
		t.Errorf("the log has %d refusal lines for one run of refusals, want 1", got)
	}
}

func TestAConnectionPastTheDaemonCapIsRefused(t *testing.T) {
	g := newGuests(t, 8100, 8101)
	f, _ := limited(t, g, portforward.Limits{MaxConns: 1})
	a, b := freePort(t), freePort(t)
	for _, fw := range []models.PortForward{{HostPort: a, GuestPort: 8100}, {HostPort: b, GuestPort: 8101}} {
		if err := f.Open("sb-1", fw); err != nil {
			t.Fatalf("open: %v", err)
		}
	}

	holdOpen(t, g, a, 1)
	if got, err := roundTrip(t, b, "ping"); err == nil && got == "PING" {
		t.Fatal("a connection on another port past the daemon's cap of 1 was carried")
	}
	if status := f.Status(b); !strings.Contains(status.Error, "--max-forward-conns)") {
		t.Errorf("the status says %q, want it to name the daemon's flag", status.Error)
	}
}

// A connection that carries nothing for the idle timeout is closed both ways.
// With the default limits a quiet connection outlives the watchdog's shortest tick and still carries both ways.
func TestAQuietForwardedConnectionStaysOpenByDefault(t *testing.T) {
	g := newGuests(t, 8100)
	f, _ := limited(t, g, portforward.Limits{})
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("open: %v", err)
	}

	conn := holdOpen(t, g, host, 1)
	time.Sleep(1500 * time.Millisecond)
	if _, err := conn.Write([]byte("quiet")); err != nil {
		t.Fatalf("write after a quiet spell: %v", err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "QUIET" {
		t.Fatalf("the quiet connection answered %q, %v; want QUIET", got, err)
	}
}

func TestAnIdleForwardedConnectionIsClosed(t *testing.T) {
	g := newGuests(t, 8100)
	f, _ := limited(t, g, portforward.Limits{IdleTimeout: 100 * time.Millisecond})
	host := freePort(t)
	if err := f.Open("sb-1", models.PortForward{HostPort: host, GuestPort: 8100}); err != nil {
		t.Fatalf("open: %v", err)
	}

	conn := holdOpen(t, g, host, 1)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := io.ReadAll(conn); err != nil {
		t.Fatalf("the idle connection ended with %v, want a close", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the idle connection was closed after %v", took)
	}
}
