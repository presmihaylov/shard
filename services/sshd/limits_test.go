package sshd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// host is one Server that takes connections into any sandbox, each admitted as the API route admits it.
type host struct {
	srv    *Server
	signer ssh.Signer
	wg     sync.WaitGroup
	// overHeld counts the connections closed for the input they held.
	overHeld atomic.Int32
	// left counts the connections closed for a client that answered nothing.
	left atomic.Int32
	// wrap changes the client's end of each connection, when set.
	wrap func(net.Conn) net.Conn
}

func newHost(t *testing.T, sandboxes Sandboxes) *host {
	t.Helper()
	keys, err := LoadHostKeys(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &host{srv: New(keys, sandboxes, func(string) {}), signer: keys.Ed25519}
	t.Cleanup(h.wg.Wait)

	return h
}

func (h *host) connect(t *testing.T, token, sandboxID, user string) (*ssh.Client, error) {
	t.Helper()
	release, err := h.srv.Admit(token, sandboxID)
	if err != nil {
		return nil, err
	}
	near, far := loopbackPair(t)
	if h.wrap != nil {
		near = h.wrap(near)
	}
	h.wg.Go(func() {
		defer release()
		opts := Options{Sandbox: sandboxID, Token: token, Explain: func(err error) string { return err.Error() }}
		err := h.srv.Serve(context.WithoutCancel(t.Context()), far, opts)
		if _, held := errors.AsType[*heldError](err); held {
			h.overHeld.Add(1)
		}
		if _, left := errors.AsType[*goneError](err); left {
			h.left.Add(1)
		}
	})
	config := &ssh.ClientConfig{User: user, HostKeyCallback: ssh.FixedHostKey(h.signer.PublicKey()), HostKeyAlgorithms: []string{ssh.KeyAlgoED25519}, Timeout: 10 * time.Second}
	conn, chans, reqs, err := ssh.NewClientConn(near, "sandbox", config)
	if err != nil {
		return nil, errors.Join(err, near.Close())
	}
	client := ssh.NewClient(conn, chans, reqs)
	t.Cleanup(func() {
		if err := client.Close(); err != nil && !gone(err) {
			t.Errorf("close the client: %v", err)
		}
	})

	return client, nil
}

func (h *host) must(t *testing.T, token, sandboxID string) *ssh.Client {
	t.Helper()
	client, err := h.connect(t, token, sandboxID, "root")
	if err != nil {
		t.Fatal(err)
	}

	return client
}

func session1(t *testing.T, client *ssh.Client) *ssh.Session {
	t.Helper()
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}

	return session
}

func TestAQuotaCountsPerTokenPerSandboxAndInAll(t *testing.T) {
	q := newQuota("things", 2, 3, 4)
	holder := func(token, sandbox string) string {
		t.Helper()
		_, err := q.take(token, sandbox)
		if err == nil {
			return ""
		}
		limit, ok := errors.AsType[*LimitError](err)
		if !ok {
			t.Fatalf("take = %v, want a LimitError", err)
		}

		return limit.Holder
	}

	release, err := q.take("t1", "a")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ token, sandbox, refused string }{
		{"t1", "a", ""}, {"t1", "b", "the token"}, {"", "a", ""}, {"t2", "a", "sandbox a"}, {"t2", "b", ""}, {"t3", "c", "the daemon"},
	} {
		if got := holder(step.token, step.sandbox); got != step.refused {
			t.Errorf("token %q into %s was refused by %q, want %q", step.token, step.sandbox, got, step.refused)
		}
	}
	release()
	release()
	if q.all != 3 {
		t.Errorf("%d are held after one was released twice, want 3", q.all)
	}
	if got := holder("t1", "a"); got != "" {
		t.Errorf("the released place was refused by %q", got)
	}
}

func TestEnvStopsAtItsBytesPerSessionAndPerConnection(t *testing.T) {
	client := newHost(t, &fakeSandboxes{}).must(t, "", "a")
	half := strings.Repeat("v", maxEnvBytes/2-1)
	first, second, third := session1(t, client), session1(t, client), session1(t, client)
	for _, s := range []*ssh.Session{first, second} {
		if err := errors.Join(s.Setenv("A", half), s.Setenv("B", half)); err != nil {
			t.Fatalf("env within the session's share: %v", err)
		}
		if err := s.Setenv("C", "one more"); err == nil {
			t.Error("a session took more env than its share")
		}
	}
	if err := third.Setenv("A", "b"); err == nil {
		t.Error("a connection took more env than its share")
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for third.Setenv("A", "b") != nil {
		if time.Now().After(deadline) {
			t.Fatal("a closed session kept its env's share")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestACommandATerminalAndAUserPastTheirLengthAreRefused(t *testing.T) {
	h := newHost(t, &fakeSandboxes{})
	client := h.must(t, "", "a")
	if err := session1(t, client).Start(strings.Repeat("c", maxCommand)); err == nil {
		t.Error("a command longer than Linux takes was started")
	}
	if err := session1(t, client).RequestPty(strings.Repeat("t", maxTerm+1), 24, 80, nil); err == nil {
		t.Error("a terminal name past its bound was taken")
	}
	if _, err := h.connect(t, "", "a", strings.Repeat("u", maxUser+1)); err == nil {
		t.Error("a user name past its bound was taken")
	}
	if _, _, err := client.OpenChannel("direct-tcpip", make([]byte, maxOpenData+1)); err == nil {
		t.Error("a channel opened with more data than its bound")
	}
}

// Every substrate takes its command as JSON, which swaps such bytes for others without a word.
func TestBytesThatAreNotUTF8AreRefusedNotReplaced(t *testing.T) {
	fake := &fakeSandboxes{command: func(*fakeExec, sandbox.Streams) models.ExitStatus { return models.ExitStatus{} }}
	client := newHost(t, fake).must(t, "", "a")
	session := session1(t, client)
	var stderr bytes.Buffer
	session.Stderr = &stderr

	err := session.Run("rm caf\xe9")
	exit, ok := errors.AsType[*ssh.ExitError](err)
	if !ok || exit.ExitStatus() != refusedExitCode || !strings.Contains(stderr.String(), "not UTF-8") {
		t.Errorf("Run = %v with stderr %q, want exit %d and the reason", err, stderr.String(), refusedExitCode)
	}
	if err := session1(t, client).Setenv("NAME", "caf\xe9"); err == nil {
		t.Error("a variable that is not UTF-8 was taken")
	}
	if _, err := newHost(t, fake).connect(t, "", "a", "caf\xe9"); err == nil {
		t.Error("a user name that is not UTF-8 was taken")
	}
	if err := session1(t, client).Run("echo café"); err != nil {
		t.Errorf("a UTF-8 command returned %v", err)
	}
}

// stuck is a guest that accepts forwards and commands and never reads a byte.
func stuck() *fakeSandboxes {
	return &fakeSandboxes{
		command: func(e *fakeExec, _ sandbox.Streams) models.ExitStatus {
			<-e.signals

			return models.ExitStatus{Signal: 1}
		},
		dial: func(uint16) (net.Conn, error) {
			conn, _ := net.Pipe()

			return conn, nil
		},
	}
}

func TestForwardsStopAtTheSandboxsShareAcrossConnections(t *testing.T) {
	h := newHost(t, stuck())
	for i := range maxSandboxForwards {
		if i%maxForwards != 0 {
			continue
		}
		client := h.must(t, "", "a")
		for range maxForwards {
			if _, err := client.Dial("tcp", "localhost:80"); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, err := h.must(t, "", "a").Dial("tcp", "localhost:80")
	refused, ok := errors.AsType[*ssh.OpenChannelError](err)
	if !ok || refused.Reason != ssh.ResourceShortage {
		t.Errorf("a forward past the sandbox's share = %v, want a resource shortage", err)
	}
	if _, err := h.must(t, "", "b").Dial("tcp", "localhost:80"); err != nil {
		t.Errorf("another sandbox's forward: %v", err)
	}
}

// A transfer many times the budget passes, since only what nothing read counts.
func TestInputThatIsReadNeverCountsAgainstTheBudget(t *testing.T) {
	var got atomic.Int64
	h := newHost(t, &fakeSandboxes{command: func(_ *fakeExec, streams sandbox.Streams) models.ExitStatus {
		n, err := io.Copy(io.Discard, streams.Stdin)
		// The idle session is still open when the test ends, and its stdin ends with the connection.
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("read stdin: %v", err)
		}
		got.Store(n)

		return models.ExitStatus{}
	}})
	h.srv.inbound = newInbound(4<<20, 4<<20)
	client := h.must(t, "", "a")
	// An idle session beside it must not make the count stick.
	idle := session1(t, client)
	if _, err := idle.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := idle.Start("cat"); err != nil {
		t.Fatal(err)
	}

	busy := session1(t, client)
	const size = 64 << 20
	busy.Stdin = io.LimitReader(zeros{}, size)
	if err := busy.Run("cat"); err != nil {
		t.Fatalf("a large copy: %v", err)
	}
	if got.Load() != size {
		t.Errorf("the command read %d bytes, want %d", got.Load(), size)
	}
	// One byte a packet costs far more on the wire than its payload.
	small := session1(t, client)
	in, err := small.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := small.Start("cat"); err != nil {
		t.Fatal(err)
	}
	for range 200_000 {
		if _, err := in.Write([]byte("x")); err != nil {
			t.Fatalf("a stream of small packets: %v", err)
		}
	}
	if err := errors.Join(in.Close(), small.Wait()); err != nil {
		t.Errorf("a stream of small packets: %v", err)
	}
	if n := h.overHeld.Load(); n != 0 {
		t.Errorf("%d connections were closed for input their command read", n)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }

// flood sends on every route of client that holds input, until the daemon hangs up or all of it is sent.
func flood(client *ssh.Client) {
	var wg sync.WaitGroup
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	fill := func(w io.Writer) {
		for range (2 << 20) / len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
	for i := range maxSessions {
		ch, reqs, err := client.OpenChannel("session", nil)
		if err != nil {
			continue
		}
		go ssh.DiscardRequests(reqs)
		wg.Go(func() {
			for range maxEnv {
				if _, err := ch.SendRequest("env", false, ssh.Marshal(struct{ Name, Value string }{"A", string(chunk)})); err != nil {
					return
				}
			}
			// Half of the sessions never run a command, so no exec slot counts them.
			if i%2 == 0 {
				if _, err := ch.SendRequest("exec", false, ssh.Marshal(struct{ Command string }{string(chunk)})); err != nil {
					return
				}
			}
			fill(ch)
		})
		wg.Go(func() { fill(ch.Stderr()) })
	}
	for range maxForwards {
		conn, err := client.Dial("tcp", "localhost:80")
		if err != nil {
			break
		}
		wg.Go(func() { fill(conn) })
	}
	for range 64 {
		if _, _, err := client.SendRequest("flood", false, chunk); err != nil {
			break
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	// A window nothing opens again blocks the writer, which is the state the test wants.
	case <-time.After(10 * time.Second):
	}
}

func TestOneSandboxUsingEveryRouteAtOnceLeavesTheOthersWorking(t *testing.T) {
	if testing.Short() {
		t.Skip("moves over a gigabyte")
	}
	bad := stuck()
	h := newHost(t, routed{"bad": bad, "good": &fakeSandboxes{command: func(_ *fakeExec, streams sandbox.Streams) models.ExitStatus {
		write(t, streams.Stdout, "fine\n")

		return models.ExitStatus{}
	}}})

	var before, now runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	var attackers sync.WaitGroup
	refused := 0
	var clients []*ssh.Client
	for range maxSandboxConnections + 8 {
		client, err := h.connect(t, "", "bad", "root")
		if limit, ok := errors.AsType[*LimitError](err); ok && limit.Limit == maxSandboxConnections {
			refused++

			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		clients = append(clients, client)
	}
	if refused == 0 {
		t.Error("the sandbox took more connections than its share")
	}

	for _, client := range clients {
		attackers.Go(func() { flood(client) })
	}

	over := make(chan struct{})
	go func() { attackers.Wait(); close(over) }()
	good := h.must(t, "", "good")
	var peak uint64
	for calls := 0; ; calls++ {
		began := time.Now()
		out, err := session1(t, good).Output("true")
		if err != nil || string(out) != "fine\n" {
			t.Fatalf("call %d into the other sandbox = %q, %v", calls, out, err)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("call %d into the other sandbox took %s", calls, took)
		}
		// What survives a collection is what the connections hold, both ends of them.
		runtime.GC()
		runtime.ReadMemStats(&now)
		peak = max(peak, now.HeapAlloc)
		select {
		case <-over:
			held := (int64(peak) - int64(before.HeapAlloc)) >> 20
			t.Logf("%d calls worked; at most %d MiB held; %d connections closed for their input", calls+1, held, h.overHeld.Load())
			if held > 400 {
				t.Errorf("one sandbox's connections held %d MiB", held)
			}
			if h.overHeld.Load() == 0 {
				t.Error("no connection was closed for the input it held")
			}

			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// routed gives every sandbox id a fake of its own.
type routed map[string]*fakeSandboxes

func (r routed) CreateExec(ctx context.Context, ref string, req sandbox.ExecRequest) (models.Exec, error) {
	return r[ref].CreateExec(ctx, ref, req)
}

func (r routed) Attach(ctx context.Context, ref, execID string, streams sandbox.Streams) (sandbox.Attached, error) {
	return r[ref].Attach(ctx, ref, execID, streams)
}

func (r routed) ResizeExec(ctx context.Context, ref, execID string, size sandbox.TerminalSize) error {
	return r[ref].ResizeExec(ctx, ref, execID, size)
}

func (r routed) KillExec(ctx context.Context, ref, execID, signal string) error {
	return r[ref].KillExec(ctx, ref, execID, signal)
}

func (r routed) HangUpExec(ctx context.Context, ref, execID string) error {
	return r[ref].HangUpExec(ctx, ref, execID)
}

func (r routed) BreakExecOutput(ctx context.Context, ref, execID string) error {
	return r[ref].BreakExecOutput(ctx, ref, execID)
}

func (r routed) DeleteExec(ctx context.Context, ref, execID string) error {
	return r[ref].DeleteExec(ctx, ref, execID)
}

func (r routed) DialPort(ctx context.Context, ref string, port uint16) (net.Conn, error) {
	return r[ref].DialPort(ctx, ref, port)
}
