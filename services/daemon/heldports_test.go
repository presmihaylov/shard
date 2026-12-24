package daemon

import (
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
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
