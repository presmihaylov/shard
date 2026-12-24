package serve

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type guardStream struct {
	upgrade bool
	active  bool
	delayed bool
}

func openGuardStream(t *testing.T, env tokenEnv, ttl time.Duration, mode guardStream) (io.Reader, <-chan struct{}, func() error) {
	t.Helper()
	root := shortRoot(t)
	listener, err := net.Listen("unix", filepath.Join(root, "shard.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		serveGuardPeer(t, listener, mode)
	}()
	t.Cleanup(func() {
		if err := listener.Close(); !quiet(err) {
			t.Error(err)
		}
		await(t, ended, "the stream peer did not close")
	})
	minted, err := IssueToken([]byte(testSecret), env.tokens, "ci", nil, ttl)
	if err != nil {
		t.Fatal(err)
	}
	address, stop := openGuardFront(t, root, env.secret)
	client, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); !quiet(err) {
			t.Error(err)
		}
	})
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	upgrade := ""
	if mode.upgrade {
		upgrade = "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
	}
	if _, err := fmt.Fprintf(client, "GET /v0/sandboxes/test/processes/web/logs?follow=true HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer %s\r\n%s\r\n", minted.Token, upgrade); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	if mode.delayed {
		return reader, ended, stop
	}

	return readGuardResponse(t, reader, mode.upgrade), ended, stop
}

func serveGuardPeer(t *testing.T, listener net.Listener, mode guardStream) {
	t.Helper()
	conn, err := listener.Accept()
	if err != nil {
		t.Errorf("accept the stream: %v", err)

		return
	}
	defer func() {
		if err := conn.Close(); !quiet(err) {
			t.Errorf("close the stream: %v", err)
		}
	}()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		t.Errorf("read the stream request: %v", err)

		return
	}
	if err := req.Body.Close(); err != nil {
		t.Errorf("close the request body: %v", err)

		return
	}
	hungUp := make(chan struct{})
	go func() {
		if _, err := io.Copy(io.Discard, reader); !quiet(err) {
			t.Errorf("read the stream: %v", err)
		}
		close(hungUp)
	}()
	if mode.delayed {
		<-hungUp

		return
	}
	head := "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"
	if mode.upgrade {
		head = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"
	}
	if _, err := io.WriteString(conn, head); err != nil {
		t.Errorf("write the stream response: %v", err)

		return
	}
	if !mode.active {
		<-hungUp

		return
	}
	writeGuardOutput(t, conn, hungUp)
}

func writeGuardOutput(t *testing.T, conn net.Conn, hungUp <-chan struct{}) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-hungUp:
			return
		case <-ticker.C:
		}
		_, err := io.WriteString(conn, "\x81\x01x")
		if err == nil {
			continue
		}
		if !quiet(err) {
			t.Errorf("write stream output: %v", err)
		}
		<-hungUp

		return
	}
}

func readGuardResponse(t *testing.T, reader *bufio.Reader, upgrade bool) io.Reader {
	t.Helper()
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := response.Body.Close(); err != nil {
			t.Error(err)
		}
	})
	want := http.StatusOK
	if upgrade {
		want = http.StatusSwitchingProtocols
	}
	if response.StatusCode != want {
		t.Fatalf("the stream answered %d, want %d", response.StatusCode, want)
	}
	if upgrade {
		return reader
	}

	return response.Body
}

func openGuardFront(t *testing.T, root, secret string) (string, func() error) {
	t.Helper()
	server, err := New(Config{Listen: "127.0.0.1:0", SigningKeyFile: secret, Root: root, Out: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := server.Listen()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = server.Serve(ctx, listener)
		close(ended)
	}()
	stop := func() error {
		cancel()
		select {
		case <-ended:
			return serveErr
		case <-time.After(2 * time.Second):
			return errors.New("the front did not stop")
		}
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})

	return listener.Addr().String(), stop
}

func TestTokenExpiryEndsSilentActiveAndDelayedStreams(t *testing.T) {
	for name, mode := range map[string]guardStream{
		"silent websocket":  {upgrade: true},
		"active websocket":  {upgrade: true, active: true},
		"plain HTTP follow": {active: true},
		"delayed handshake": {upgrade: true, delayed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newTokenEnv(t)
			reader, ended, _ := openGuardStream(t, env, 2*time.Second, mode)
			body, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("the expired stream stayed open: %v", err)
			}
			if mode.active && len(body) == 0 {
				t.Fatal("the active stream sent no output before expiry")
			}
			await(t, ended, "expiry did not close the daemon peer")
		})
	}
}

func TestLedgerChangesEndAnActiveConnection(t *testing.T) {
	for _, change := range []string{"revoke", "no-exp revoke", "absent id", "malformed ledger", "missing ledger", "unreadable ledger"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			if change == "unreadable ledger" && os.Geteuid() == 0 {
				t.Skip("root can read a ledger with no mode bits")
			}
			env := newTokenEnv(t)
			ttl := time.Hour
			if change == "no-exp revoke" {
				ttl = 0
			}
			reader, ended, _ := openGuardStream(t, env, ttl, guardStream{upgrade: change != "revoke", active: change == "revoke"})
			var err error
			switch change {
			case "revoke", "no-exp revoke":
				_, err = RevokeSubject(env.tokens, "ci")
			case "absent id":
				err = writeEntries(env.tokens, nil)
			case "malformed ledger":
				err = os.WriteFile(env.tokens, []byte("{\n"), 0o640)
			case "missing ledger":
				err = os.Remove(env.tokens)
			case "unreadable ledger":
				err = os.Chmod(env.tokens, 0)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(reader); err != nil {
				t.Fatalf("the refused stream stayed open: %v", err)
			}
			await(t, ended, "the ledger check did not close the daemon peer")
		})
	}
}

func TestExpiryDoesNotWaitForTheLedgerRead(t *testing.T) {
	env := newTokenEnv(t)
	token, err := IssueToken([]byte(testSecret), env.tokens, "ci", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verify([]byte(testSecret), token.Token)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := newLedger(env.tokens)
	if err != nil {
		t.Fatal(err)
	}
	ledger.mu.Lock()
	verified.ExpiresAt = jwt.NewNumericDate(time.Now().Add(3 * time.Second))
	ctx, stop := (&Server{tokens: ledger, watch: newWatcher(ledger)}).guard(t.Context(), verified)
	defer func() {
		ledger.mu.Unlock()
		stop()
	}()
	select {
	case <-ctx.Done():
		if !strings.Contains(context.Cause(ctx).Error(), "expired") {
			t.Fatalf("the connection ended for %v, want expiry", context.Cause(ctx))
		}
	case <-time.After(4 * time.Second):
		t.Fatal("expiry waited for the ledger read")
	}
}

func TestNormalTeardownStopsTheTokenGuard(t *testing.T) {
	ledger, err := newLedger(filepath.Join(shortRoot(t), "missing-ledger"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := (&Server{tokens: ledger, watch: newWatcher(ledger)}).guard(t.Context(), claims{})
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	await(t, stopped, "the guard did not stop with the proxy")
	if !errors.Is(context.Cause(ctx), context.Canceled) {
		t.Fatalf("normal teardown ended for %v", context.Cause(ctx))
	}
}

func TestFIFOLedgerDoesNotBlockServerShutdown(t *testing.T) {
	env := newTokenEnv(t)
	reader, ended, stop := openGuardStream(t, env, 2*time.Second, guardStream{upgrade: true})
	if err := os.Remove(env.tokens); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(env.tokens, 0o640); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Release a blocked reader if this regression fails against the old code.
		f, err := os.OpenFile(env.tokens, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Error(err)

			return
		}
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatalf("the FIFO ledger left the connection open: %v", err)
	}
	await(t, ended, "the FIFO ledger did not close the daemon peer")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// Each guarded connection read the ledger once a second on its own, so a thousand streams cost a thousand reads.
func TestOneWatcherEndsOnlyTheConnectionsOfARevokedToken(t *testing.T) {
	env := newTokenEnv(t)
	server := guardedServer(t, env)
	kept, revoked := guardedClaims(t, env, "kept"), guardedClaims(t, env, "revoked")

	var keptCtxs, revokedCtxs []context.Context
	for range 50 {
		ctx, stop := server.guard(t.Context(), kept)
		t.Cleanup(stop)
		keptCtxs = append(keptCtxs, ctx)
		ctx, stop = server.guard(t.Context(), revoked)
		t.Cleanup(stop)
		revokedCtxs = append(revokedCtxs, ctx)
	}
	if _, err := RevokeSubject(env.tokens, "revoked"); err != nil {
		t.Fatal(err)
	}

	for i, ctx := range revokedCtxs {
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("connection %d of the revoked token stayed open", i+1)
		}
	}
	for i, ctx := range keptCtxs {
		if ctx.Err() != nil {
			t.Fatalf("connection %d of a valid token ended for %v", i+1, context.Cause(ctx))
		}
	}
}

func TestTheWatcherStopsOnceNoConnectionIsGuarded(t *testing.T) {
	env := newTokenEnv(t)
	server := guardedServer(t, env)

	_, stop := server.guard(t.Context(), guardedClaims(t, env, "ci"))
	stop()

	deadline := time.Now().Add(2 * time.Second)
	for watching(server.watch) {
		if time.Now().After(deadline) {
			t.Fatal("the watcher still runs with no connection guarded")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, stop := server.guard(t.Context(), guardedClaims(t, env, "late"))
	defer stop()
	if _, err := RevokeSubject(env.tokens, "late"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("a connection guarded after the watcher stopped was never checked")
	}
}

func guardedServer(t *testing.T, env tokenEnv) *Server {
	t.Helper()

	if _, err := IssueToken([]byte(testSecret), env.tokens, "setup", nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	ledger, err := newLedger(env.tokens)
	if err != nil {
		t.Fatal(err)
	}
	watch := newWatcher(ledger)
	watch.interval = 20 * time.Millisecond

	return &Server{tokens: ledger, watch: watch}
}

func guardedClaims(t *testing.T, env tokenEnv, sub string) claims {
	t.Helper()

	minted, err := IssueToken([]byte(testSecret), env.tokens, sub, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verify([]byte(testSecret), minted.Token)
	if err != nil {
		t.Fatal(err)
	}

	return verified
}

func watching(w *watcher) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.running
}

// A stream authorized while a ledger read fails is judged by the next read, not cut for a failure older than it.
func TestAGuardThatJoinsDuringAFailedReadSurvivesIt(t *testing.T) {
	env := newTokenEnv(t)
	server := guardedServer(t, env)
	// Marked running, the watcher starts no loop of its own, so only the one check below reads refresh and late.
	server.watch.running = true
	early, earlyStop := server.guard(t.Context(), guardedClaims(t, env, "early"))
	t.Cleanup(earlyStop)

	var late context.Context
	server.watch.refresh = func() error {
		var lateStop func()
		late, lateStop = server.guard(t.Context(), guardedClaims(t, env, "late"))
		t.Cleanup(lateStop)

		return errors.New("the ledger is unreadable")
	}
	server.watch.check()

	if early.Err() == nil {
		t.Error("a guard from before the failed read stayed open")
	}
	if late.Err() != nil {
		t.Errorf("a guard that joined during the failed read ended for %v", context.Cause(late))
	}
}
