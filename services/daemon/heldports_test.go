package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/tunnel"
)

func freePort(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	return ln.Addr().(*net.TCPAddr).AddrPort().Port()
}

func TestAGuestThatConnectsBeforeTheProxyServesWaitsForIt(t *testing.T) {
	address, port := netip.MustParseAddr("127.0.0.1"), freePort(t)
	held := &heldPorts{}
	held.hold(address, []uint16{port}, []uint16{port})
	front := gatewayFront{address: address, held: held}

	guest, err := net.Dial("tcp", netip.AddrPortFrom(address, port).String())
	if err != nil {
		t.Fatalf("a held port refused the guest: %v", err)
	}
	defer func() { _ = guest.Close() }()
	if _, err := guest.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	ln, err := front.ListenTCP(port)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	got := make([]byte, 5)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v; want what the guest sent while it waited", got, err)
	}

	// A task that failed listens afresh, on the port its last listener gave back.
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := front.ListenTCP(port)
	if err != nil {
		t.Fatalf("listen again: %v", err)
	}
	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
	udp, err := front.ListenPacket(port)
	if err != nil {
		t.Fatal(err)
	}
	if err := udp.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAPortThatCannotBeHeldIsLeftToItsTask(t *testing.T) {
	address := netip.MustParseAddr("127.0.0.1")
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := taken.Addr().(*net.TCPAddr).AddrPort().Port()
	held := &heldPorts{}
	held.hold(address, []uint16{port}, nil)
	if err := taken.Close(); err != nil {
		t.Fatal(err)
	}

	ln, err := gatewayFront{address: address, held: held}.ListenTCP(port)
	if err != nil {
		t.Fatalf("the task did not listen for itself: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseClosesAPortNoTaskTook(t *testing.T) {
	address, port := netip.MustParseAddr("127.0.0.1"), freePort(t)
	held := &heldPorts{}
	held.hold(address, []uint16{port}, nil)
	if err := held.release(); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", netip.AddrPortFrom(address, port).String())
	if err != nil {
		t.Fatalf("the port is still held: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyADaemonThatOwnsTheHostHoldsThePorts(t *testing.T) {
	d := &deps{cfg: Config{Root: t.TempDir(), Out: io.Discard}}
	// The rest of the reconcile may fail on a host with no runtime; the ports are decided first.
	_ = reconciler{deps: d, lifecycle: &lifecycle{deps: d, base: t.Context()}}.Reconcile(t.Context(), func(string) {})
	if d.ports.tcp != nil || d.ports.udp != nil {
		t.Fatalf("a daemon without the host lock held %d tcp and %d udp ports", len(d.ports.tcp), len(d.ports.udp))
	}
}

type failingReconciler func()

func (f failingReconciler) Reconcile(context.Context, func(string)) error {
	f()

	return errors.New("the reconcile failed")
}

func TestAFailedReconcileGivesThePortsBackUnderTheHostLock(t *testing.T) {
	address, port := netip.MustParseAddr("127.0.0.1"), freePort(t)
	held, hostLock := &heldPorts{}, filepath.Join(t.TempDir(), "host.lock")
	drained := false
	err := New(t.TempDir(), io.Discard).WithHostLock(hostLock).
		WithReconciler(failingReconciler(func() { held.hold(address, []uint16{port}, nil) })).
		WithDrain(func() {
			drained = true
			if err := held.release(); err != nil {
				t.Error(err)
			}
			if lock, err := takeHostLock(hostLock, "the next root"); err == nil {
				t.Errorf("the host lock was free before the ports were given back: %v", lock.Release())
			}
		}).Run(t.Context())
	if err == nil || !drained {
		t.Fatalf("Run = %v, drained %t; want the reconcile's error after the drain", err, drained)
	}

	ln, err := net.Listen("tcp", netip.AddrPortFrom(address, port).String())
	if err != nil {
		t.Fatalf("the next daemon finds the port busy: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

// publishing is one sandbox with a public forward on each port of the range.
func publishing(from, to uint16) []models.Sandbox {
	sb := models.Sandbox{ID: "old"}
	for port := from; port <= to; port++ {
		sb.Ports = append(sb.Ports, models.PortForward{HostPort: port, GuestPort: 80, Public: true})
	}

	return []models.Sandbox{sb}
}

func TestTheVPNPortLeavesAForwardASandboxHadBefore(t *testing.T) {
	gateway := netip.MustParseAddr("127.0.0.1")
	port, err := freeVPNPort(gateway, publishing(tunnel.Port, tunnel.Port))
	if err != nil || port == tunnel.Port {
		t.Fatalf("the daemon took port %d, %v, which an existing sandbox published", port, err)
	}
	held := &heldPorts{}
	held.hold(gateway, []uint16{port}, nil)
	defer func() {
		if err := held.release(); err != nil {
			t.Error(err)
		}
	}()
	// The forward comes back after the daemon holds its own ports, on every address of the host.
	ln, err := net.Listen("tcp", netip.AddrPortFrom(netip.IPv4Unspecified(), tunnel.Port).String())
	if err != nil {
		t.Fatalf("the forward did not come back: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTheVPNPortIsNeverOneTheDaemonItselfNeeds(t *testing.T) {
	gateway := netip.MustParseAddr("127.0.0.1")
	for _, last := range []uint16{proxy.PlainPort - 1, proxy.TLSPort - 1} {
		port, err := freeVPNPort(gateway, publishing(tunnel.Port, last))
		if err != nil || slices.Contains(fixedPorts, port) || port <= last {
			t.Errorf("with %d to %d published it took %d, %v", tunnel.Port, last, port, err)
		}
	}
}

func TestWithNoFreePortTheVPNsAloneFail(t *testing.T) {
	_, err := freeVPNPort(netip.MustParseAddr("127.0.0.1"), publishing(tunnel.Port, tunnel.Port+vpnPortTries))
	if err == nil {
		t.Fatal("a port was found where every one is published")
	}
	up := newGate()
	if got := (vpnTask{deps: &deps{vpnClosed: err}, up: up}).Run(t.Context()); !errors.Is(got, err) {
		t.Errorf("the vpn task answered %v, want %v", got, err)
	}
	select {
	case <-up.ch:
	default:
		t.Error("the sandboxes that start with the daemon still wait for the VPNs")
	}
}
