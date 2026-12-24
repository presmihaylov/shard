package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// upgradeEcho switches a request to the echo protocol and sends back each line it reads; flood.test gets an endless answer instead, upgraded or not.
func upgradeEcho(w http.ResponseWriter, r *http.Request) {
	chunk := strings.Repeat("x", 32<<10)
	if r.Header.Get("Upgrade") != "echo" {
		if r.Host != "flood.test" {
			http.Error(w, "upgrade to echo", http.StatusBadRequest)

			return
		}
		rc := http.NewResponseController(w)
		for {
			if _, err := io.WriteString(w, chunk); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n"); err != nil || rw.Flush() != nil {
		return
	}
	if r.Host == "flood.test" {
		for {
			if _, err := io.WriteString(conn, chunk); err != nil {
				return
			}
		}
	}
	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		if _, err := io.WriteString(rw, line); err != nil || rw.Flush() != nil {
			return
		}
	}
}

// ask sends a request for host through the proxy, upgraded to echo when upgrade is set, and answers the status the guest got; it never fails the test, so any goroutine may call it.
func (h *harness) ask(host string, upgrade bool) (net.Conn, *bufio.Reader, int, error) {
	conn, err := net.Dial("tcp", h.plain.Addr().String())
	if err != nil {
		return nil, nil, 0, err
	}
	head := "GET / HTTP/1.1\r\nHost: " + host + "\r\n"
	if upgrade {
		head += "Connection: Upgrade\r\nUpgrade: echo\r\n"
	}
	if _, err := io.WriteString(conn, head+"\r\n"); err != nil {
		conn.Close()

		return nil, nil, 0, err
	}
	r := bufio.NewReader(conn)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		conn.Close()

		return nil, nil, 0, err
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		conn.Close()

		return nil, nil, 0, fmt.Errorf("read the answer for %s: %w", host, err)
	}
	// A 101 has no body, and the upgraded bytes stay in r; any other answer is read no further.
	_ = resp.Body.Close()

	return conn, r, resp.StatusCode, nil
}

func (h *harness) upgrade(t *testing.T, host string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, r, status, err := h.ask(host, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	return conn, r, status
}

func upgraded(t *testing.T, h *harness, host string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, r, status := h.upgrade(t, host)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade of %s got %d, want 101", host, status)
	}
	echoes(t, conn, r)

	return conn, r
}

// echoes says whether a line written comes back.
func echoes(t *testing.T, conn net.Conn, r *bufio.Reader) {
	t.Helper()
	write(t, conn, "ping\n")
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if line, err := r.ReadString('\n'); err != nil || line != "ping\n" {
		t.Fatalf("the upgraded connection answered %q, %v; want the echo", line, err)
	}
}

// ends reads what is left and answers nil once the connection ends, or the timeout while it stays open.
func ends(conn net.Conn, r *bufio.Reader) error {
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	_, err := io.Copy(io.Discard, r)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}

	return nil
}

// cuts counts the lines that say a recheck cut a request to host.
func cuts(log, host string) int {
	return strings.Count(log, host+":80 cut by")
}

// slotsFree waits for the proxy to hold no request and track no stream, which only a handler that returned gives back.
func (h *harness) slotsFree(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.server.requests.mu.Lock()
		held := h.server.requests.open[netip.MustParseAddr("127.0.0.1")]
		h.server.requests.mu.Unlock()
		h.server.open.mu.Lock()
		tracked := len(h.server.open.open)
		h.server.open.mu.Unlock()
		if held == 0 && tracked == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the proxy still holds %d requests and tracks %d streams after the cut", held, tracked)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A tightened policy cuts the upgraded connection it now refuses, and the one it still allows carries on with no line logged for it.
func TestARecheckCutsTheUpgradedConnectionThePolicyNowRefusesAndKeepsTheRest(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	cutConn, cut := upgraded(t, h, "cut.test")
	keptConn, kept := upgraded(t, h, "kept.test")
	before := h.log.String()

	h.server.Recheck(t.Context())
	echoes(t, cutConn, cut)
	if log := strings.TrimPrefix(h.log.String(), before); log != "" {
		t.Errorf("a recheck that cut nothing logged:\n%s", log)
	}

	h.director.refuse("cut.test")
	h.server.Recheck(t.Context())

	if err := ends(cutConn, cut); err != nil {
		t.Errorf("the upgraded connection the policy now refuses is still open: %v", err)
	}
	echoes(t, keptConn, kept)
	log := strings.TrimPrefix(h.log.String(), before)
	if cuts(log, "cut.test") != 1 || strings.Contains(log, "kept.test") {
		t.Errorf("the log after the recheck is:\n%s\nwant one cut line for cut.test and none for kept.test", log)
	}
}

// A connection that ended is no longer judged.
func TestARecheckForgetsTheConnectionsThatEnded(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	conn, _ := upgraded(t, h, "gone.test")
	conn.Close()

	h.slotsFree(t)
	h.server.Recheck(t.Context())
	if calls := h.director.recheckCalls(); calls != 0 {
		t.Errorf("a recheck judged %d connections after the only one ended, want none", calls)
	}
}

// A recheck that cannot judge a connection, because a record or the log failed, leaves it up and says so.
func TestARecheckThatCannotJudgeAConnectionLeavesItUp(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	conn, r := upgraded(t, h, "cut.test")
	h.director.refuse("cut.test")
	h.director.mu.Lock()
	h.director.recheckFail = errors.New("the record of sb does not read back")
	h.director.mu.Unlock()

	h.server.Recheck(t.Context())

	echoes(t, conn, r)
	if log := h.log.String(); !strings.Contains(log, "could not be judged again, so it stays up") || cuts(log, "cut.test") != 0 {
		t.Errorf("the log after a recheck that failed is:\n%s", log)
	}
}

// Two rechecks that overlap on one connection judge it one after the other, so the cut is decided and logged once.
func TestOverlappingRechecksCutAConnectionOnce(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	conn, r := upgraded(t, h, "cut.test")
	h.director.refuse("cut.test")
	h.director.mu.Lock()
	h.director.rechecking = make(chan Request, 2)
	h.director.recheckRelease = make(chan struct{})
	h.director.mu.Unlock()

	var both sync.WaitGroup
	for range 2 {
		both.Go(func() { h.server.Recheck(context.Background()) })
	}
	select {
	case <-h.director.rechecking:
	case <-time.After(5 * time.Second):
		t.Fatal("no recheck reached the director")
	}
	// The second recheck has the stream in its snapshot and waits on the first.
	time.Sleep(100 * time.Millisecond)
	close(h.director.recheckRelease)
	both.Wait()

	if calls := h.director.recheckCalls(); calls != 1 {
		t.Errorf("the director judged the connection %d times, want once", calls)
	}
	if err := ends(conn, r); err != nil {
		t.Errorf("the refused connection is still open: %v", err)
	}
	if n := cuts(h.log.String(), "cut.test"); n != 1 {
		t.Errorf("the log has %d cut lines for one connection, want 1:\n%s", n, h.log.String())
	}
}

// An upgrade decided under the old rules and switched while a recheck runs is judged again under the new ones, so it is refused.
func TestAnUpgradeDecidedBeforeARecheckIsJudgedAgainUnderTheNewRules(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	h.director.deciding = make(chan context.Context)
	h.director.release = make(chan struct{})

	type answer struct {
		status int
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		conn, _, status, err := h.ask("late.test", true)
		if conn != nil {
			conn.Close()
		}
		answered <- answer{status, err}
	}()
	select {
	case <-h.director.deciding:
	case <-time.After(5 * time.Second):
		t.Fatal("the upgrade never reached the director")
	}

	h.director.refuse("late.test")
	h.server.Recheck(t.Context())
	close(h.director.release)

	select {
	case got := <-answered:
		if got.err != nil || got.status != http.StatusForbidden {
			t.Errorf("the upgrade decided before the recheck got %d, %v; want 403", got.status, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the upgrade decided before the recheck got no answer")
	}
	if calls := h.director.recheckCalls(); calls != 1 {
		t.Errorf("the director judged %d rechecks, want 1, the late upgrade's", calls)
	}
}

// A recheck cuts a connection whose guest reads nothing without waiting on it, and the proxy gives back its slot before the guest reads again.
func TestARecheckCutsAConnectionThatStalledAndFreesItsSlot(t *testing.T) {
	for name, upgrade := range map[string]bool{"upgraded": true, "a plain response": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, http.HandlerFunc(upgradeEcho))
			conn, r, status, err := h.ask("flood.test", upgrade)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if want := map[bool]int{true: http.StatusSwitchingProtocols, false: http.StatusOK}[upgrade]; status != want {
				t.Fatalf("the request got %d, want %d", status, want)
			}
			// The guest reads nothing, so the upstream's writes fill every buffer on the way and the proxy blocks writing to the guest.
			time.Sleep(300 * time.Millisecond)

			h.director.refuse("flood.test")
			done := make(chan struct{})
			go func() {
				h.server.Recheck(t.Context())
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("the recheck waited on a connection that stalled")
			}
			h.slotsFree(t)
			if err := ends(conn, r); err != nil {
				t.Errorf("the stalled connection the policy refuses is still open: %v", err)
			}
		})
	}
}

// A refusal the director reached but could not log still cuts the connection, and the log says the record is missing.
func TestARecheckCutsOnARefusalTheLogMissed(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	conn, r := upgraded(t, h, "cut.test")
	h.director.refuse("cut.test")
	h.director.mu.Lock()
	h.director.recheckFail = fmt.Errorf("%w: the disk is full", ErrUnlogged)
	h.director.mu.Unlock()

	h.server.Recheck(t.Context())

	if err := ends(conn, r); err != nil {
		t.Errorf("the refused connection whose record failed is still open: %v", err)
	}
	if log := h.log.String(); cuts(log, "cut.test") != 1 || !strings.Contains(log, "the cut is not in the egress log") {
		t.Errorf("the log after a cut the egress log missed is:\n%s", log)
	}
}

// A cut closes an upgraded TLS guest at once: a close_notify to a guest that reads nothing could hold every later cut for 5 seconds.
func TestACutClosesATLSGuestWithoutWaitingOnIt(t *testing.T) {
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM())
	// A pipe has no buffer, so any write the guest does not read blocks, as on a full socket.
	serverEnd, guestEnd := net.Pipe()
	defer guestEnd.Close()
	server := tls.Server(serverEnd, &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) { return ca.Leaf(hello.ServerName) }})
	guest := tls.Client(guestEnd, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: "api.test"})
	shook := make(chan error, 1)
	go func() { shook <- guest.Handshake() }()
	if err := server.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-shook; err != nil {
		t.Fatal(err)
	}

	st := &stream{cancel: func() {}}
	st.hijack(server)
	start := time.Now()
	st.mu.Lock()
	st.end()
	st.mu.Unlock()
	if took := time.Since(start); took > time.Second {
		t.Errorf("the cut of an idle TLS guest took %s, want no wait on it", took)
	}
}
