package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// upgradeEcho switches every request to the echo protocol and sends back each line it reads, or floods the guest when the host is flood.test.
func upgradeEcho(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "echo" {
		http.Error(w, "upgrade to echo", http.StatusBadRequest)

		return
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
		chunk := strings.Repeat("x", 32<<10)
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

// upgrade opens a connection to host through the proxy and switches it to the echo protocol, and answers the status the guest got.
func (h *harness) upgrade(t *testing.T, host string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn := h.dial(t, false)
	write(t, conn, "GET / HTTP/1.1\r\nHost: "+host+"\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	r := bufio.NewReader(conn)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatalf("read the answer to the upgrade of %s: %v", host, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body.Close()
	}

	return conn, r, resp.StatusCode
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
	if !strings.Contains(log, "cut.test:80 cut by deny cut.test") || strings.Contains(log, "kept.test") {
		t.Errorf("the log after the recheck is:\n%s\nwant one line for cut.test and none for kept.test", log)
	}
}

// A connection that ended is no longer judged.
func TestARecheckForgetsTheConnectionsThatEnded(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	conn, _ := upgraded(t, h, "gone.test")
	conn.Close()

	// The proxy forgets the connection once its copies end, which follows the close by a moment.
	deadline := time.Now().Add(5 * time.Second)
	for {
		before := h.director.recheckCalls()
		h.server.Recheck(t.Context())
		if after := h.director.recheckCalls(); after == before || time.Now().After(deadline) {
			if after != before {
				t.Errorf("a recheck still judges a connection 5s after the only one ended")
			}

			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An upgrade decided under the old rules and switched while a recheck runs is judged again under the new ones, so it is refused.
func TestAnUpgradeDecidedBeforeARecheckIsJudgedAgainUnderTheNewRules(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	h.director.deciding = make(chan context.Context)
	h.director.release = make(chan struct{})

	type answer struct {
		conn   net.Conn
		r      *bufio.Reader
		status int
	}
	answered := make(chan answer, 1)
	go func() {
		conn, r, status := h.upgrade(t, "late.test")
		answered <- answer{conn, r, status}
	}()
	<-h.director.deciding

	h.director.refuse("late.test")
	h.server.Recheck(t.Context())
	close(h.director.release)

	got := <-answered
	if got.status != http.StatusForbidden {
		t.Errorf("the upgrade decided before the recheck got %d, want 403", got.status)
	}
	if calls := h.director.recheckCalls(); calls != 1 {
		t.Errorf("the director judged %d rechecks, want 1, the late upgrade's", calls)
	}
}

// A recheck ends a connection whose guest reads nothing without waiting on it.
func TestARecheckDoesNotWaitOnAConnectionThatStalled(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(upgradeEcho))
	conn, r, status := h.upgrade(t, "flood.test")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade got %d, want 101", status)
	}
	// The guest reads nothing, so the upstream's writes fill every buffer on the way.
	time.Sleep(200 * time.Millisecond)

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
	if err := ends(conn, r); err != nil {
		t.Errorf("the stalled connection the policy refuses is still open: %v", err)
	}
}
