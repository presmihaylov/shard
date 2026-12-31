package netstack

import (
	"context"
	"io"
	"net/netip"
	"testing"
	"time"
)

// A captured flow lands on its listener with the address the guest dialed, is never judged, and ends with its link.
func TestACapturedFlowReachesItsListenerAndEndsWithTheLink(t *testing.T) {
	flows := make(chan Flow, 1)
	host, err := New(Config{
		Address:  gateway,
		Judge:    func(f Flow) Verdict { flows <- f; return denied },
		Captured: func(f Flow) bool { return f.Destination == remote },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	guest := attach(t, host, guestA)
	ln := host.Captured()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := guest.dialTCP(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	late := time.AfterFunc(5*time.Second, func() { _ = ln.Close() })
	conn, err := ln.Accept()
	late.Stop()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if conn.LocalAddr().String() != remote.String() {
		t.Errorf("LocalAddr = %s, want %s", conn.LocalAddr(), remote)
	}
	if source := netip.MustParseAddrPort(conn.RemoteAddr().String()); source.Addr() != guestA {
		t.Errorf("RemoteAddr = %s, want the guest %s", source, guestA)
	}
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q, %v", buf, err)
	}

	// A change of the guest's rules is the listener's to act on, so the stack leaves the flow up.
	host.Recheck(guestA)
	if _, err := conn.Write([]byte("pong")); err != nil {
		t.Fatalf("a recheck ended a captured flow: %v", err)
	}
	if len(flows) != 0 {
		t.Errorf("the judge ruled on a captured flow: %+v", <-flows)
	}

	if err := onlyLink(host).Close(); err != nil {
		t.Errorf("close the link: %v", err)
	}
	if _, err := conn.Read(buf); err == nil {
		t.Error("the flow outlived its link")
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ln.Accept(); err == nil {
		t.Error("Accept went on past the listener's close")
	}
}
