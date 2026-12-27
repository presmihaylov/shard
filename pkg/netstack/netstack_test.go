package netstack

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var (
	gateway = netip.MustParseAddr("10.200.0.1")
	guestA  = netip.MustParseAddr("10.200.0.2")
	guestB  = netip.MustParseAddr("10.200.0.3")
)

// wire is one datagram socketpair: the host end the stack pumps, and the guest end a second stack plays the VM with.
func wire(t *testing.T) (host, guest *os.File) {
	t.Helper()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	host, err = File(fds[1], "host")
	if err != nil {
		t.Fatal(err)
	}
	guest, err = File(fds[0], "guest")
	if err != nil {
		t.Fatal(err)
	}

	return host, guest
}

// attach puts a guest on the host stack and gives back the guest's own stack, routed to the host through the wire.
func attach(t *testing.T, host *Stack, addr netip.Addr) *Stack {
	t.Helper()

	hostEnd, guestEnd := wire(t)

	return attachOver(t, host, addr, hostEnd, guestEnd)
}

// attachOver is attach over a host end the test chose, which may fail its writes.
func attachOver(t *testing.T, host *Stack, addr netip.Addr, hostEnd io.ReadWriteCloser, guestEnd *os.File) *Stack {
	t.Helper()

	if _, err := host.Attach(hostEnd, addr); err != nil {
		t.Fatalf("attach %s: %v", addr, err)
	}

	guest, err := New(Config{Address: addr, MAC: net.HardwareAddr{0x02, 0, 0, 0, 0, byte(addr.As4()[3])}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guest.Attach(guestEnd, host.Address()); err != nil {
		t.Fatalf("attach the guest side: %v", err)
	}
	guest.defaultRoute(host.Address())
	t.Cleanup(func() {
		if err := guest.Close(); err != nil {
			t.Errorf("close the guest stack: %v", err)
		}
	})

	return guest
}

func hostStack(t *testing.T) *Stack {
	t.Helper()

	s, err := New(Config{Address: gateway})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close the host stack: %v", err)
		}
	})

	return s
}

// A guest reaches a TCP listener on the stack address, and the listener sees the guest's own address as the source.
func TestAGuestReachesATCPListenerOnTheAddress(t *testing.T) {
	host := hostStack(t)
	guest := attach(t, host, guestA)

	ln, err := host.ListenTCP(30080)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			close(accepted)

			return
		}
		accepted <- conn
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := guest.dialTCP(ctx, netip.AddrPortFrom(gateway, 30080))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	server := <-accepted
	if server == nil {
		t.FailNow()
	}
	defer server.Close()

	if got := server.RemoteAddr().(*net.TCPAddr).IP.String(); got != guestA.String() {
		t.Errorf("the listener saw source %s, want %s", got, guestA)
	}

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := server.Read(buf); err != nil || string(buf) != "hello" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if _, err := server.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(buf); err != nil || string(buf) != "world" {
		t.Fatalf("read back %q, %v", buf, err)
	}
}

// awaitConnected waits until the stack holds want open TCP connections.
func awaitConnected(t *testing.T, s *Stack, want uint64) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for s.connected() != want {
		if time.Now().After(deadline) {
			t.Fatalf("the stack holds %d connections, want %d", s.connected(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// A connection the guest reset while it waited to be accepted has no remote address: the listener skips it and serves the next one.
func TestAConnectionResetBeforeTheAcceptIsSkipped(t *testing.T) {
	host := hostStack(t)
	guest := attach(t, host, guestA)
	ln, err := host.ListenTCP(30080)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	remote := netip.AddrPortFrom(gateway, 30080)
	gone, err := guest.dialTCPToReset(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}
	awaitConnected(t, host, 1)
	if err := gone.Close(); err != nil {
		t.Fatal(err)
	}
	awaitConnected(t, host, 0)

	client, err := guest.dialTCP(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept after the reset: %v", err)
	}
	defer server.Close()

	if got, want := server.RemoteAddr().String(), client.LocalAddr().String(); got != want {
		t.Errorf("the listener handed on the connection from %s, want %s", got, want)
	}
	if active := counted(host, host.linkOf(guestA)); active != 2 {
		t.Errorf("one open connection counts %d on the link and the stack together, want 2", active)
	}
}

// A server reads the remote address after the accept, so a reset in between must not take the address away.
func TestAnAcceptedConnectionKeepsItsAddressesAfterAReset(t *testing.T) {
	host := hostStack(t)
	guest := attach(t, host, guestA)
	ln, err := host.ListenTCP(30080)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := guest.dialTCPToReset(ctx, netip.AddrPortFrom(gateway, 30080))
	if err != nil {
		t.Fatal(err)
	}
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	local, remote := server.LocalAddr().String(), server.RemoteAddr().String()
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	awaitConnected(t, host, 0)

	if got := server.RemoteAddr(); got == nil || got.String() != remote {
		t.Errorf("the remote address after the reset is %v, want %s", got, remote)
	}
	if got := server.LocalAddr(); got == nil || got.String() != local {
		t.Errorf("the local address after the reset is %v, want %s", got, local)
	}
}

// A UDP reply goes back out the link that carries the guest it answers.
func TestAGuestReachesAUDPSocketAndGetsTheReply(t *testing.T) {
	host := hostStack(t)
	guest := attach(t, host, guestA)

	pc, err := host.ListenPacket(53)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	client, err := guest.dialUDP(netip.AddrPortFrom(gateway, 53))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("question")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, from, err := pc.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "question" {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
	if got := from.(*net.UDPAddr).IP.String(); got != guestA.String() {
		t.Errorf("the socket saw source %s, want %s", got, guestA)
	}
	if _, err := pc.WriteTo([]byte("answer"), from); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, err = client.Read(buf)
	if err != nil || string(buf[:n]) != "answer" {
		t.Fatalf("read back %q, %v", buf[:n], err)
	}
}

// Two guests share the one listener and keep their own source addresses; neither reaches the other or anything beyond.
func TestTwoGuestsShareTheAddressAndReachNothingElse(t *testing.T) {
	host := hostStack(t)
	a := attach(t, host, guestA)
	b := attach(t, host, guestB)

	ln, err := host.ListenTCP(30080)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	for _, guest := range []*Stack{a, b} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		conn, err := guest.dialTCP(ctx, netip.AddrPortFrom(gateway, 30080))
		cancel()
		if err != nil {
			t.Fatalf("guest %s: %v", guest.Address(), err)
		}
		conn.Close()
	}

	for _, remote := range []netip.AddrPort{netip.AddrPortFrom(guestB, 30080), netip.MustParseAddrPort("1.1.1.1:80")} {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		conn, err := a.dialTCP(ctx, remote)
		cancel()
		if err == nil {
			conn.Close()
			t.Fatalf("guest A reached %s", remote)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("dial %s: %v, want a silent drop", remote, err)
		}
	}
}

// A closed link frees its guest address, and a stack close ends the listeners on it.
func TestACloseFreesTheGuestAndEndsTheListeners(t *testing.T) {
	host := hostStack(t)

	hostEnd, guestEnd := wire(t)
	defer guestEnd.Close()
	link, err := host.Attach(hostEnd, guestA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Attach(guestEnd, guestA); err == nil || !strings.Contains(err.Error(), "already carries") {
		t.Fatalf("a second link took the address: %v", err)
	}
	if err := link.Close(); err != nil {
		t.Fatalf("close the link: %v", err)
	}
	again, err := host.Attach(guestEnd, guestA)
	if err != nil {
		t.Fatalf("attach after the close: %v", err)
	}
	if err := again.Close(); err != nil {
		t.Fatal(err)
	}

	ln, err := host.ListenTCP(30080)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		ended <- err
	}()
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("accept returned a connection after the close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("accept outlived the stack")
	}
}

// A frame whose source is not the link's guest never reaches a listener, whether it is IP or the ARP before it.
func TestAFrameFromAnotherAddressIsDropped(t *testing.T) {
	host := hostStack(t)
	conn, err := host.ListenPacket(5353)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// One wire is attached as guestA; a stack claiming guestB on its far end is the forged sibling.
	forge := func(t *testing.T, seed bool) {
		t.Helper()
		hostEnd, guestEnd := wire(t)
		link, err := host.Attach(hostEnd, guestA)
		if err != nil {
			t.Fatal(err)
		}
		defer link.Close()
		guest, err := New(Config{Address: guestB, MAC: net.HardwareAddr{0x02, 0, 0, 0, 0, 3}})
		if err != nil {
			t.Fatal(err)
		}
		defer guest.Close()
		if _, err := guest.Attach(guestEnd, gateway); err != nil {
			t.Fatal(err)
		}
		guest.defaultRoute(gateway)
		if seed {
			if err := guest.knows(gateway, host.cfg.MAC); err != nil {
				t.Fatal(err)
			}
		}
		client, err := guest.dialUDP(netip.AddrPortFrom(gateway, 5353))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if _, err := client.Write([]byte("forged")); err != nil {
			t.Fatal(err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, from, err := conn.ReadFrom(buf)
		if err == nil {
			t.Fatalf("the listener got %q from %s, want nothing", buf[:n], from)
		}
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatal(err)
		}
	}
	t.Run("ip", func(t *testing.T) { forge(t, true) })
	t.Run("arp", func(t *testing.T) { forge(t, false) })

	// The real guest on a fresh wire still gets through, so the drop is the source and not the port.
	guest := attach(t, host, guestA)
	client, err := guest.dialUDP(netip.AddrPortFrom(gateway, 5353))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte("real")); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, from, err := conn.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "real" {
		t.Fatalf("read %q from %v, %v", buf[:n], from, err)
	}
}

// A guest that dials port 80 anywhere lands on the redirected listener, and the listener still sees the guest as the source.
func TestARedirectedPortLandsOnTheListenerWhereverTheGuestDialed(t *testing.T) {
	host, err := New(Config{Address: gateway, Redirects: map[uint16]uint16{80: 30080}})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	guest := attach(t, host, guestA)

	ln, err := host.ListenTCP(30080)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			close(accepted)

			return
		}
		accepted <- conn
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := guest.dialTCP(ctx, netip.MustParseAddrPort("93.184.216.34:80"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	server := <-accepted
	if server == nil {
		t.FailNow()
	}
	defer server.Close()
	if got := server.RemoteAddr().(*net.TCPAddr).IP.String(); got != guestA.String() {
		t.Errorf("the listener saw source %s, want %s", got, guestA)
	}
	if _, err := client.Write([]byte("GET /")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := server.Read(buf); err != nil || string(buf) != "GET /" {
		t.Fatalf("read %q, %v", buf, err)
	}
}

// A frame the stack refuses is reported once, naming the guest, where it reached for and on which port.
func TestARefusedFrameIsReportedAsADrop(t *testing.T) {
	drops := make(chan Drop, 16)
	host, err := New(Config{Address: gateway, Drops: func(d Drop) { drops <- d }})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	guest := attach(t, host, guestA)
	if err := guest.knows(gateway, host.cfg.MAC); err != nil {
		t.Fatal(err)
	}

	for _, remote := range []netip.AddrPort{netip.MustParseAddrPort("1.1.1.1:443"), netip.AddrPortFrom(gateway, 22)} {
		client, err := guest.dialUDP(remote)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Write([]byte("out")); err != nil {
			t.Fatal(err)
		}
		client.Close()

		select {
		case got := <-drops:
			want := Drop{Guest: guestA, Destination: remote.Addr(), Protocol: "udp", Port: int(remote.Port())}
			got.Time = time.Time{}
			if got != want {
				t.Errorf("reported %+v, want %+v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no drop reported for %s", remote)
		}
	}

	// A served port on the address is not a drop.
	conn, err := host.ListenPacket(5353)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client, err := guest.dialUDP(netip.AddrPortFrom(gateway, 5353))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte("in")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	if n, _, err := conn.ReadFrom(buf); err != nil || string(buf[:n]) != "in" {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
	select {
	case got := <-drops:
		t.Fatalf("a served port was reported as a drop: %+v", got)
	default:
	}
}

// A frame the guest could not have sent is refused on its link and charged to that guest: a forged source and IPv6 alike.
func TestAFrameTheGuestDidNotSendIsReportedOnItsLink(t *testing.T) {
	drops := make(chan Drop, 16)
	host, err := New(Config{Address: gateway, Drops: func(d Drop) { drops <- d }})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()

	await := func(t *testing.T, want Drop) {
		t.Helper()
		select {
		case got := <-drops:
			got.Time = time.Time{}
			if got != want {
				t.Errorf("reported %+v, want %+v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no drop reported, want %+v", want)
		}
	}

	t.Run("forged", func(t *testing.T) {
		hostEnd, guestEnd := wire(t)
		link, err := host.Attach(hostEnd, guestA)
		if err != nil {
			t.Fatal(err)
		}
		defer link.Close()
		guest, err := New(Config{Address: guestB, MAC: net.HardwareAddr{0x02, 0, 0, 0, 0, 3}})
		if err != nil {
			t.Fatal(err)
		}
		defer guest.Close()
		if _, err := guest.Attach(guestEnd, gateway); err != nil {
			t.Fatal(err)
		}
		guest.defaultRoute(gateway)
		if err := guest.knows(gateway, host.cfg.MAC); err != nil {
			t.Fatal(err)
		}
		remote := netip.MustParseAddrPort("1.1.1.1:53")
		client, err := guest.dialUDP(remote)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if _, err := client.Write([]byte("forged")); err != nil {
			t.Fatal(err)
		}
		await(t, Drop{Guest: guestA, Destination: remote.Addr(), Protocol: "forged udp", Port: int(remote.Port())})
	})

	t.Run("ipv6", func(t *testing.T) {
		hostEnd, guestEnd := wire(t)
		link, err := host.Attach(hostEnd, guestA)
		if err != nil {
			t.Fatal(err)
		}
		defer link.Close()
		defer guestEnd.Close()
		destination := netip.MustParseAddr("2001:db8::1")
		frame := append([]byte(nil), host.cfg.MAC...)
		frame = append(frame, 0x02, 0, 0, 0, 0, 2, 0x86, 0xdd)
		frame = append(frame, 0x60, 0, 0, 0, 0, 0, 17, 64)
		frame = append(frame, netip.MustParseAddr("fe80::2").AsSlice()...)
		frame = append(frame, destination.AsSlice()...)
		if _, err := guestEnd.Write(frame); err != nil {
			t.Fatal(err)
		}
		await(t, Drop{Guest: guestA, Destination: destination, Protocol: "ipv6"})
	})
}

// fullFrames is a host end whose guest has no room for the next full writes, which fail with err.
type fullFrames struct {
	io.ReadWriteCloser
	full int
	err  error
}

func (f *fullFrames) Write(frame []byte) (int, error) {
	if f.full > 0 {
		f.full--

		return 0, &os.PathError{Op: "write", Path: "vmnet-host", Err: f.err}
	}

	return f.ReadWriteCloser.Write(frame)
}

// A guest socket with no room drops the frame and counts it, and the link carries the next one: the pump never ends on back-pressure (SHARD-384).
func TestAFullGuestSocketDropsTheFrameAndKeepsTheLink(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOBUFS, syscall.EAGAIN} {
		t.Run(errno.Error(), func(t *testing.T) {
			counts := make(chan uint64, 16)
			host, err := New(Config{Address: gateway, Overflow: func(guest netip.Addr, dropped uint64) {
				if guest != guestA {
					t.Errorf("overflow on %s, want %s", guest, guestA)
				}
				counts <- dropped
			}})
			if err != nil {
				t.Fatal(err)
			}
			hostEnd, guestEnd := wire(t)
			// Three frames find the guest full on every try.
			guest := attachOver(t, host, guestA, &fullFrames{ReadWriteCloser: hostEnd, full: 3 * busyTries, err: errno}, guestEnd)
			if err := guest.knows(gateway, host.cfg.MAC); err != nil {
				t.Fatal(err)
			}
			if err := host.knows(guestA, net.HardwareAddr{0x02, 0, 0, 0, 0, guestA.As4()[3]}); err != nil {
				t.Fatal(err)
			}

			conn, err := host.ListenPacket(5353)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			client, err := guest.dialUDP(netip.AddrPortFrom(gateway, 5353))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if _, err := client.Write([]byte("hi")); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 8)
			_, from, err := conn.ReadFrom(buf)
			if err != nil {
				t.Fatal(err)
			}

			for _, reply := range []string{"one", "two", "three", "four"} {
				if _, err := conn.WriteTo([]byte(reply), from); err != nil {
					t.Fatal(err)
				}
			}
			if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			n, err := client.Read(buf)
			if err != nil || string(buf[:n]) != "four" {
				t.Fatalf("read %q, %v; want the frame after the three dropped", buf[:n], err)
			}

			if got := <-counts; got != 1 {
				t.Errorf("first overflow report counts %d, want 1", got)
			}
			if err := host.Close(); err != nil {
				t.Fatalf("close the host stack: %v", err)
			}
			if got := <-counts; got != 3 {
				t.Errorf("the report on close counts %d, want 3", got)
			}
			select {
			case got := <-counts:
				t.Errorf("a third report counts %d; the limit allows the first and the one on close", got)
			default:
			}
		})
	}
}

// floodFrames is a host end whose guest sends a junk frame on every read, as fast as the link reads them.
type floodFrames struct {
	reads atomic.Int64
	done  chan struct{}
}

func (f *floodFrames) Read(p []byte) (int, error) {
	select {
	case <-f.done:
		return 0, net.ErrClosed
	default:
	}
	f.reads.Add(1)

	return copy(p, make([]byte, 14)), nil
}

func (f *floodFrames) Write(p []byte) (int, error) { return len(p), nil }

func (f *floodFrames) Close() error {
	close(f.done)

	return nil
}

// A guest that floods its link is paced to the frame rate, so it cannot keep the stack's lock busy for every other guest.
func TestAFloodingLinkIsPacedToTheFrameRate(t *testing.T) {
	rate, burst := frameRate, frameBurst
	frameRate, frameBurst = 1000, 100
	t.Cleanup(func() { frameRate, frameBurst = rate, burst })

	host := hostStack(t)
	flood := &floodFrames{done: make(chan struct{})}
	link, err := host.Attach(flood, guestA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := link.Close(); err != nil {
			t.Errorf("close the link: %v", err)
		}
	})

	time.Sleep(500 * time.Millisecond)
	// 100 at once and 1000 a second for half a second is 600; room for scheduling, far below an unpaced loop.
	if got := flood.reads.Load(); got > 1000 {
		t.Fatalf("the link took %d frames in half a second at a rate of 1000 a second", got)
	}
}
