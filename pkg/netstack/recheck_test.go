package netstack

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"
)

// kept is a second destination whose verdict a test never changes, so its flow shows what a recheck must leave alone.
var kept = netip.MustParseAddrPort("203.0.113.20:8080")

// policy is a judge whose verdict per destination a test changes between flows, the way a policy edit does.
type policy struct {
	mu      sync.Mutex
	refused map[netip.AddrPort]bool
	judged  int
}

func (p *policy) judge(f Flow) Verdict {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.judged++
	if p.refused[f.Destination] {
		return denied
	}

	return allowed
}

func (p *policy) refuse(dest netip.AddrPort) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refused[dest] = true
}

func (p *policy) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.judged
}

// rechecking builds a host stack ruled by p, whose host side dials through dial, and whose drops land on the channel.
func rechecking(t *testing.T, p *policy, dial func(ctx context.Context, network, address string) (net.Conn, error)) (*Stack, chan Drop) {
	t.Helper()

	drops := make(chan Drop, 16)
	s, err := New(Config{Address: gateway, Drops: func(d Drop) { drops <- d }, Judge: p.judge, Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close the host stack: %v", err)
		}
	})

	return s, drops
}

func to(target string) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
}

// echoed opens a TCP flow from the guest to dest and proves it carries bytes both ways.
func echoed(t *testing.T, guest *Stack, dest netip.AddrPort) net.Conn {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := guest.dialTCP(ctx, dest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := echoes(conn); err != nil {
		t.Fatalf("the flow to %s does not echo: %v", dest, err)
	}

	return conn
}

func echoes(conn net.Conn) error {
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		return err
	}
	buf := make([]byte, 4)
	if _, err := conn.Read(buf); err != nil {
		return err
	}
	if string(buf) != "ping" {
		return errors.New("echoed " + string(buf))
	}

	return nil
}

// ended says the guest's side of a flow reads its end within a moment, rather than timing out on a flow still open.
func ended(conn net.Conn) bool {
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return true
	}
	_, err := conn.Read(make([]byte, 1))

	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

func wantDropTo(t *testing.T, drops chan Drop, dest netip.AddrPort, rule string) {
	t.Helper()
	select {
	case got := <-drops:
		if got.Destination != dest.Addr() || got.Port != int(dest.Port()) || got.Rule != rule || got.Allowed {
			t.Errorf("reported %+v, want a refusal of %s under rule %s", got, dest, rule)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no drop reported for %s", dest)
	}
}

func noDrop(t *testing.T, drops chan Drop) {
	t.Helper()
	select {
	case got := <-drops:
		t.Errorf("reported a drop the recheck should not have made: %+v", got)
	default:
	}
}

// A policy that now refuses a destination ends the open flow to it with one drop record, and the flow to a destination it still allows carries on.
func TestARecheckEndsTheOpenTCPFlowThePolicyNowRefusesAndKeepsTheRest(t *testing.T) {
	target, _ := echoTCP(t)
	p := &policy{refused: map[netip.AddrPort]bool{}}
	host, drops := rechecking(t, p, to(target))
	guest := attach(t, host, guestA)
	cut := echoed(t, guest, remote)
	stayed := echoed(t, guest, kept)

	host.Recheck(guestA)
	noDrop(t, drops)
	if err := echoes(cut); err != nil {
		t.Fatalf("a recheck under the same policy ended a flow: %v", err)
	}

	p.refuse(remote)
	host.Recheck(guestA)

	wantDropTo(t, drops, remote, denied.Rule)
	if !ended(cut) {
		t.Error("the flow the policy now refuses is still open after the recheck")
	}
	if err := echoes(stayed); err != nil {
		t.Errorf("the flow the policy still allows lost its connection: %v", err)
	}
	noDrop(t, drops)
}

// A UDP flow is ended the same way, so a guest cannot keep a datagram path the policy took away.
func TestARecheckEndsTheOpenUDPFlowThePolicyNowRefuses(t *testing.T) {
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		buf := make([]byte, 64)
		for {
			n, from, err := server.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := server.WriteTo(buf[:n], from); err != nil {
				return
			}
		}
	}()
	p := &policy{refused: map[netip.AddrPort]bool{}}
	host, drops := rechecking(t, p, to(server.LocalAddr().String()))
	guest := attach(t, host, guestA)
	if err := guest.knows(gateway, host.cfg.MAC); err != nil {
		t.Fatal(err)
	}
	client, err := guest.dialUDP(remote)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := echoes(client); err != nil {
		t.Fatalf("the allowed udp flow does not echo: %v", err)
	}
	host.mu.Lock()
	open := len(host.links) == 1 && len(onlyLink(host).flows) == 1
	host.mu.Unlock()
	if !open {
		t.Fatal("the udp flow is not tracked")
	}

	p.refuse(remote)
	host.Recheck(guestA)

	wantDropTo(t, drops, remote, denied.Rule)
	waitUntracked(t, host)
}

// A flow the judge allowed before a policy change, but whose host dial was still in flight when the recheck walked the links, is ruled on again as it is tracked.
func TestAFlowStillOpeningDuringARecheckIsRuledOnByTheNewPolicy(t *testing.T) {
	target, _ := echoTCP(t)
	p := &policy{refused: map[netip.AddrPort]bool{}}
	dialing, release := make(chan struct{}), make(chan struct{})
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		close(dialing)
		<-release

		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	host, drops := rechecking(t, p, dial)
	guest := attach(t, host, guestA)

	opened := make(chan net.Conn, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := guest.dialTCP(ctx, remote)
		if err != nil {
			t.Errorf("dial: %v", err)
			opened <- nil

			return
		}
		opened <- conn
	}()
	select {
	case <-dialing:
	case <-time.After(5 * time.Second):
		t.Fatal("the flow never reached its host dial")
	}
	p.refuse(remote)
	host.Recheck(guestA)
	close(release)

	conn := <-opened
	if conn == nil {
		return
	}
	defer conn.Close()
	wantDropTo(t, drops, remote, denied.Rule)
	if !ended(conn) {
		t.Error("a flow the new policy refuses stayed open because it was still opening during the recheck")
	}
	if got := p.calls(); got != 2 {
		t.Errorf("the judge ruled %d times, want the first rule and one more after the recheck", got)
	}
}

// A recheck closes a refused flow's sides and returns; it never waits for a splice stuck writing to a host that stopped reading.
func TestARecheckDoesNotWaitOnAStalledFlow(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stalled := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			stalled <- conn
		}
	}()
	p := &policy{refused: map[netip.AddrPort]bool{}}
	host, drops := rechecking(t, p, to(ln.Addr().String()))
	guest := attach(t, host, guestA)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := guest.dialTCP(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	server := <-stalled
	defer server.Close()
	// The host never reads, so the splice fills both socket buffers and blocks in its write to the host.
	go func() {
		chunk := make([]byte, 64*1024)
		for range 256 {
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond)

	p.refuse(remote)
	done := make(chan struct{})
	go func() {
		host.Recheck(guestA)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the recheck waited on a stalled flow")
	}
	wantDropTo(t, drops, remote, denied.Rule)
	waitUntracked(t, host)
}

// A guest that becomes redirected keeps no direct flow to a redirected port: the listener alone may take that port, as for a new flow.
func TestARecheckEndsADirectFlowToAPortTheGuestIsNowRedirectedOn(t *testing.T) {
	target, _ := echoTCP(t)
	var mu sync.Mutex
	redirected := false
	host, drops, _ := redirecting(t, func(netip.Addr) bool {
		mu.Lock()
		defer mu.Unlock()

		return redirected
	}, func() Verdict { return allowed }, target)
	guest := attach(t, host, guestA)
	https := netip.AddrPortFrom(remote.Addr(), 443)
	conn := echoed(t, guest, https)

	mu.Lock()
	redirected = true
	mu.Unlock()
	host.Recheck(guestA)

	wantDropTo(t, drops, https, RuleRedirect)
	if !ended(conn) {
		t.Error("the direct flow to a port the guest is now redirected on stayed open")
	}
}

func onlyLink(s *Stack) *Link {
	for _, l := range s.links {
		return l
	}

	return nil
}

func waitUntracked(t *testing.T, s *Stack) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		left := len(onlyLink(s).flows)
		s.mu.Unlock()
		if left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections still tracked after the recheck ended the flow", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A recheck rules only on the guests it names, so a guest whose rules did not change keeps its flows whatever the judge would now say of them.
func TestARecheckLeavesTheFlowsOfAGuestItDoesNotName(t *testing.T) {
	target, _ := echoTCP(t)
	p := &policy{refused: map[netip.AddrPort]bool{}}
	host, drops := rechecking(t, p, to(target))
	named := echoed(t, attach(t, host, guestA), remote)
	other := echoed(t, attach(t, host, guestB), remote)

	p.refuse(remote)
	host.Recheck(guestA)

	wantDropTo(t, drops, remote, denied.Rule)
	if !ended(named) {
		t.Error("the flow of the guest the recheck named is still open")
	}
	if err := echoes(other); err != nil {
		t.Errorf("the flow of a guest the recheck did not name lost its connection: %v", err)
	}
	noDrop(t, drops)
}

// Two rechecks that both take the same open flow and both refuse it end it once, with one drop record.
func TestTwoRechecksThatRefuseOneFlowRecordOneDrop(t *testing.T) {
	target, _ := echoTCP(t)
	p := &policy{refused: map[netip.AddrPort]bool{}}
	entered, release := make(chan struct{}, 2), make(chan struct{})
	held := false
	var mu sync.Mutex
	judge := func(f Flow) Verdict {
		mu.Lock()
		hold := held
		mu.Unlock()
		if hold {
			entered <- struct{}{}
			<-release
		}

		return p.judge(f)
	}
	drops := make(chan Drop, 16)
	host, err := New(Config{Address: gateway, Drops: func(d Drop) { drops <- d }, Judge: judge, Dial: to(target)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	conn := echoed(t, attach(t, host, guestA), remote)

	p.refuse(remote)
	mu.Lock()
	held = true
	mu.Unlock()
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() { host.Recheck(guestA) })
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the two rechecks never both took the flow")
		}
	}
	close(release)
	both.Wait()

	wantDropTo(t, drops, remote, denied.Rule)
	noDrop(t, drops)
	if !ended(conn) {
		t.Error("the refused flow is still open after both rechecks")
	}
}

// Two connections from one guest to one destination are cut one by one, each with its own drop record.
func TestARecheckRecordsADropForEachConnectionToOneDestination(t *testing.T) {
	target, _ := echoTCP(t)
	p := &policy{refused: map[netip.AddrPort]bool{}}
	host, drops := rechecking(t, p, to(target))
	guest := attach(t, host, guestA)
	first, second := echoed(t, guest, remote), echoed(t, guest, remote)

	p.refuse(remote)
	host.Recheck(guestA)

	wantDropTo(t, drops, remote, denied.Rule)
	wantDropTo(t, drops, remote, denied.Rule)
	noDrop(t, drops)
	if !ended(first) || !ended(second) {
		t.Error("a connection to the destination the policy now refuses is still open")
	}
}
