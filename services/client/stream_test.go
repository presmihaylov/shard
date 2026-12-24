package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/sandbox"
)

// warnBudget is how long a warning nobody wants has to arrive before the test says it never came.
const warnBudget = 2 * time.Second

// execDaemon answers one exec the way the daemon does: the create with a ticket, the attach over a WebSocket.
type execDaemon struct {
	t      *testing.T
	execID string

	out    string
	errOut string
	// exit or failure is the message that ends the session; hangUp ends it with neither, as a daemon that died does.
	exit    *api.ExitMessage
	failure *api.FailureMessage
	hangUp  bool
	// skipInput answers and exits without reading, the way a command that exited at once does.
	skipInput bool
	// waits reads the input until the client goes away, the way a command that never exits does.
	waits bool
	// record is what a plain GET of the exec answers, which a client asks once a stream ends with no exit.
	record string

	// req is what the client asked for, attached the path it opened, and input what it typed at the command.
	req      sandbox.ExecRequest
	attached string
	input    string
}

func (d *execDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&d.req); err != nil {
			d.t.Errorf("decode the exec request: %v", err)

			return
		}

		answer(http.StatusCreated, `{"exec":"`+d.execID+`","state":"running"}`)(w, r)

		return
	}

	if r.Header.Get("Upgrade") == "" {
		answer(http.StatusOK, d.record)(w, r)

		return
	}

	d.attached = r.URL.Path

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		d.t.Errorf("accept the attach: %v", err)

		return
	}
	defer conn.CloseNow()

	if !d.skipInput {
		d.input = d.readInput(conn)
	}
	if d.hangUp || d.waits {
		return
	}

	d.send(conn, api.StreamStdout, []byte(d.out))
	d.send(conn, api.StreamStderr, []byte(d.errOut))

	if d.failure != nil {
		d.send(conn, api.StreamFailure, mustJSON(d.t, d.failure))
	}
	if d.exit != nil {
		d.send(conn, api.StreamExit, mustJSON(d.t, d.exit))
	}

	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		d.t.Errorf("close the attach: %v", err)
	}
}

func (d *execDaemon) send(conn *websocket.Conn, stream byte, payload []byte) {
	if len(payload) == 0 {
		return
	}

	if err := api.Send(context.Background(), conn, stream, payload); err != nil {
		d.t.Errorf("send a message of stream %d: %v", stream, err)
	}
}

// readInput collects what the client typed until it says the keyboard has ended, or it goes away.
func (d *execDaemon) readInput(conn *websocket.Conn) string {
	var typed strings.Builder

	for {
		stream, payload, err := api.Receive(context.Background(), conn)
		if err != nil {
			return typed.String()
		}

		switch stream {
		case api.StreamStdin:
			typed.Write(payload)
		case api.StreamStdinClose:
			return typed.String()
		default:
			d.t.Errorf("the client sent a message of stream %d", stream)

			return typed.String()
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func TestExecCreatesThenAttachesAndReportsTheExitStatus(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", out: "hello\n", errOut: "careful\n", exit: &api.ExitMessage{Code: 7}}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out, errOut bytes.Buffer
	var named string

	req := sandbox.ExecRequest{Command: []string{"sh", "-c", "exit 7"}, Env: []string{"A=1"}, WorkDir: "/srv"}
	streams := client.ExecStreams{
		Stdin:   strings.NewReader("typed\n"),
		Stdout:  &out,
		Stderr:  &errOut,
		Started: func(execID string) { named = execID },
	}

	status, err := c.Exec(t.Context(), "sandbox1", req, streams)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if status.Code != 7 {
		t.Errorf("exit code = %d, want 7", status.Code)
	}
	if out.String() != "hello\n" || errOut.String() != "careful\n" {
		t.Errorf("stdout = %q, stderr = %q", out.String(), errOut.String())
	}
	if named != "1a2b3c4d5e6f7a8b" || daemon.attached != "/v0/sandboxes/sandbox1/exec/1a2b3c4d5e6f7a8b" {
		t.Errorf("the exec was named %q and attached at %q", named, daemon.attached)
	}
	if daemon.input != "typed\n" {
		t.Errorf("the daemon read %q, want typed", daemon.input)
	}
	if strings.Join(daemon.req.Command, " ") != "sh -c exit 7" || daemon.req.WorkDir != "/srv" || !daemon.req.Stdin || !daemon.req.Attach {
		t.Errorf("the daemon was asked for %+v", daemon.req)
	}
}

// A front checks the token per connection, and the attach is a connection of its own.
func TestExecCarriesTheTokenOfAFrontOnEveryConnection(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", exit: &api.ExitMessage{}, skipInput: true}

	seen := make(chan string, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Authorization")
		daemon.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	c, err := client.NewRemote(server.URL, "front-token-value", ca)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	if _, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{}); err != nil {
		t.Fatalf("Exec through a front: %v", err)
	}

	for _, step := range []string{"the create", "the attach"} {
		if got := <-seen; got != "Bearer front-token-value" {
			t.Errorf("%s carried %q, want the bearer token", step, got)
		}
	}
}

// A proxy routes by Host and answers an empty 200 to a site it does not hold, so every request names the --remote host. (SHARD-466)
func TestARemoteNamesItsOwnHostOnEveryRequest(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", exit: &api.ExitMessage{}, skipInput: true}

	var want string
	seen := make(chan string, 3)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.Host
		if r.Host != want {
			return
		}
		if r.URL.Path == "/v0/version" {
			answer(http.StatusOK, `{"version":"v-test"}`)(w, r)

			return
		}
		daemon.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	want = strings.TrimPrefix(server.URL, "https://")

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	c, err := client.NewRemote(server.URL, "front-token-value", ca)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	if _, err := c.Version(t.Context()); err != nil {
		t.Errorf("a GET through a proxy that routes by Host: %v", err)
	}
	if _, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{}); err != nil {
		t.Errorf("an exec through a proxy that routes by Host: %v", err)
	}

	for _, step := range []string{"the GET", "the POST", "the upgrade"} {
		select {
		case got := <-seen:
			if !strings.HasSuffix(got, " "+want) {
				t.Errorf("%s was %q, want Host %s", step, got, want)
			}
		default:
			t.Errorf("%s never reached the proxy", step)
		}
	}
}

// remoteOver serves handler as a front over http or https, and answers a remote client of it with its bearer token.
func remoteOver(t *testing.T, secure bool, handler http.Handler) *client.Client {
	t.Helper()

	server := httptest.NewUnstartedServer(handler)
	var ca []byte
	if secure {
		server.StartTLS()
		ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	}
	if !secure {
		server.Start()
	}
	t.Cleanup(server.Close)

	c, err := client.NewRemote(server.URL, "front-token-value", ca)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	if c.Plain() == secure {
		t.Errorf("Plain answered %v for %s", c.Plain(), server.URL)
	}

	return c
}

// http and https carry the bearer on a request, a file each way, and the websocket of an exec and of logs -f. (SHARD-503)
func TestEveryKindOfCallRidesAnHTTPOrHTTPSRemote(t *testing.T) {
	for name, secure := range map[string]bool{"http": false, "https": true} {
		t.Run(name, func(t *testing.T) {
			exec := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", out: "ran\n", exit: &api.ExitMessage{}, skipInput: true}
			follow := &followDaemon{t: t, messages: []message{
				{stream: api.StreamStdout, payload: "followed\n"},
				{stream: api.StreamExit, payload: `{"reason":"stopped"}`},
			}, code: websocket.StatusNormalClosure}
			stored := make(chan []byte, 1)
			seen := make(chan string, 16)

			c := remoteOver(t, secure, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Method + " " + r.URL.Path + ": " + r.Header.Get("Authorization")
				switch {
				case r.URL.Path == "/v0/version":
					answer(http.StatusOK, `{"version":"v-test"}`)(w, r)
				case strings.HasSuffix(r.URL.Path, "/logs"):
					follow.ServeHTTP(w, r)
				case strings.HasSuffix(r.URL.Path, "/files") && r.Method == http.MethodPut:
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read the put: %v", err)
					}
					stored <- body
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/files"):
					w.Header().Set(api.StatHeader, statJSON)
					_, _ = w.Write(<-stored)
				default:
					exec.ServeHTTP(w, r)
				}
			}))

			if _, err := c.Version(t.Context()); err != nil {
				t.Errorf("Version: %v", err)
			}
			var ran, followed bytes.Buffer
			if _, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{Stdout: &ran}); err != nil || ran.String() != "ran\n" {
				t.Errorf("Exec wrote %q, %v, want ran", ran.String(), err)
			}
			if err := c.Logs(t.Context(), "sandbox1", "web", true, &followed); err != nil || followed.String() != "followed\n" {
				t.Errorf("Logs -f wrote %q, %v, want followed", followed.String(), err)
			}
			if err := c.PutFile(t.Context(), "sandbox1", sandbox.FileWrite{Path: "/srv/app.conf", Size: 5}, strings.NewReader("hello")); err != nil {
				t.Errorf("PutFile: %v", err)
			}
			_, body, err := c.GetFile(t.Context(), "sandbox1", "/srv/app.conf")
			if err != nil {
				t.Fatalf("GetFile: %v", err)
			}
			got, err := io.ReadAll(body)
			if closeErr := body.Close(); closeErr != nil {
				t.Errorf("close the file: %v", closeErr)
			}
			if err != nil || string(got) != "hello" {
				t.Errorf("GetFile read %q, %v, want hello", got, err)
			}

			// The version, the exec create and attach, the follow, the put and the get.
			if len(seen) != 6 {
				t.Errorf("the front saw %d requests, want 6", len(seen))
			}
			for len(seen) > 0 {
				if got := <-seen; !strings.HasSuffix(got, ": Bearer front-token-value") {
					t.Errorf("%s, want the bearer token", got)
				}
			}
		})
	}
}

// A certificate the client does not trust fails over tls, so no route's error may quote an http:// url. (SHARD-472)
func TestAnUntrustedRemoteNamesOnlyItsHTTPSURL(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)

	c, err := client.NewRemote(server.URL, "front-token-value", nil)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	calls := map[string]func() error{
		"a plain call": func() error { _, err := c.Version(t.Context()); return err },
		"a file call":  func() error { _, err := c.StatFile(t.Context(), "sandbox1", "/etc/hostname"); return err },
		"a create":     func() error { _, err := c.CreateSandboxAndWait(t.Context(), sandbox.CreateRequest{}, nil); return err },
		"the logs":     func() error { return c.Logs(t.Context(), "sandbox1", "web", false, io.Discard) },
		"an attach": func() error {
			_, err := c.AttachExec(t.Context(), "sandbox1", "1a2b3c4d5e6f7a8b", client.ExecStreams{})
			return err
		},
	}
	for name, call := range calls {
		err := call()
		if err == nil || !strings.Contains(err.Error(), server.URL+": the server certificate is not trusted") || !strings.Contains(err.Error(), "set "+client.CAFileEnv) {
			t.Errorf("%s gave %v, want the untrusted certificate of %s and %s", name, err, server.URL, client.CAFileEnv)
		}
		if err != nil && strings.Contains(err.Error(), "http://") {
			t.Errorf("%s quotes an http:// url over tls: %v", name, err)
		}
	}
}

// A command that never ran exits with the code a shell answers and a reason, and rebuilds as the typed error.
func TestExecReportsACommandThatNeverRan(t *testing.T) {
	daemon := &execDaemon{t: t, exit: &api.ExitMessage{Code: 127, Error: "failed to load /bin/nope: no such file or directory"}}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"/bin/nope"}}, client.ExecStreams{})

	var notStarted *models.CommandNotStartedError
	if !errors.As(err, &notStarted) {
		t.Fatalf("Exec returned %v, want a command that never ran", err)
	}
	if notStarted.Code != 127 || notStarted.Reason != daemon.exit.Error || notStarted.Sandbox != "sandbox1" {
		t.Errorf("Exec returned %+v, want 127 with the reason in sandbox1", notStarted)
	}
	if daemon.req.Stdin {
		t.Error("the daemon was asked for stdin, and the client had none")
	}
}

// A failure after the 101 arrives as the last message, and rebuilds as the error a refusal would have been.
func TestExecReportsAFailureAfterThe101(t *testing.T) {
	daemon := &execDaemon{t: t, failure: &api.FailureMessage{Error: api.FailureError{Code: models.CodeInternal, Message: "runsc: boom"}}}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})

	var failure *client.APIError
	if !errors.As(err, &failure) || failure.Code != models.CodeInternal || failure.Message != "runsc: boom" {
		t.Fatalf("Exec returned %v, want the daemon's failure with its code", err)
	}
}

// A guest's reason for a command that never ran, and a failure after the 101, both arrive with their escapes disarmed.
func TestExecEscapesTheControlCharactersOfTheGuestsWords(t *testing.T) {
	daemon := &execDaemon{t: t, exit: &api.ExitMessage{Code: 127, Error: "no \x1b]52;c;cHduZWQ=\a here"}}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)
	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"/bin/nope"}}, client.ExecStreams{})
	var notStarted *models.CommandNotStartedError
	if !errors.As(err, &notStarted) || notStarted.Reason != `no \x1b]52;c;cHduZWQ=\a here` {
		t.Errorf("Exec returned %v, want the reason with its escape disarmed", err)
	}

	daemon = &execDaemon{t: t, failure: &api.FailureMessage{Error: api.FailureError{Code: models.CodeInternal, Message: "runsc: \x1b[2Jboom"}}}
	c = serve(t, shortRoot(t), daemon.ServeHTTP)
	_, err = c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})
	var failure *client.APIError
	if !errors.As(err, &failure) || failure.Message != `runsc: \x1b[2Jboom` {
		t.Errorf("Exec returned %v, want the failure with its escape disarmed", err)
	}
}

// Nothing is on the wire before the command runs, so a refusal is still a status and a JSON body.
func TestExecReportsARefusalOfTheCreate(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusConflict, `{"error":{"code":"sandbox_not_running","message":"sandbox sandbox1 is stopped: start it again with shard start sandbox1"}}`))

	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})

	var refusal *client.APIError
	if !errors.As(err, &refusal) || refusal.Code != models.CodeSandboxNotRunning || !strings.Contains(err.Error(), "shard start sandbox1") {
		t.Fatalf("Exec returned %v, want the daemon's refusal", err)
	}
}

// An attach the daemon refuses is a status and a JSON body instead of the 101, and it reads like any refusal.
func TestExecReportsARefusalOfTheAttach(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			answer(http.StatusCreated, `{"exec":"1a2b3c4d5e6f7a8b","state":"running"}`)(w, r)

			return
		}

		answer(http.StatusConflict, `{"error":{"code":"in_use","message":"exec 1a2b3c4d5e6f7a8b is already attached: create another"}}`)(w, r)
	})

	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})

	var refusal *client.APIError
	if !errors.As(err, &refusal) || refusal.Code != models.CodeInUse || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("Exec returned %v, want the daemon's refusal", err)
	}
}

func TestExecReportsAnIDTheDaemonDoesNotHold(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"sandbox ghost not found"}}`))

	_, err := c.Exec(t.Context(), "ghost", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})

	var missing *client.NotFoundError
	if !errors.As(err, &missing) || missing.Ref != "ghost" {
		t.Fatalf("Exec returned %v, want no sandbox ghost", err)
	}
}

// Every exec ends with an exit or a failure, so a session that ends with neither is a failure and not a zero.
// A daemon that detached a stalled client closed the socket with no word, so the record says what happened.
func TestExecReportsAnExecThatEndedWithNoStatus(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", hangUp: true, record: `{"id":"1a2b3c4d5e6f7a8b","state":"running","lost_bytes":4096}`}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})

	// No frame text, as a hang-up leaves nothing better to say than the record does.
	want := "the exec in sandbox sandbox1 ended without an exit status: the stream to the daemon dropped; the daemon detaches a client that reads no output for 30s, and exec 1a2b3c4d5e6f7a8b is running, with 4096 bytes of output lost"
	if err == nil || err.Error() != want {
		t.Fatalf("Exec returned %q, want %q", err, want)
	}
}

// A record the client cannot read leaves the cut stream named on its own, one line as logs -f prints it.
func TestExecReportsOnlyTheCutWhenTheRecordIsGone(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", hangUp: true}
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("Upgrade") == "" {
			answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"exec 1a2b3c4d5e6f7a8b does not exist"}}`)(w, r)

			return
		}
		daemon.ServeHTTP(w, r)
	})

	_, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, client.ExecStreams{})
	want := "the exec in sandbox sandbox1 ended without an exit status: the stream to the daemon dropped"
	if err == nil || err.Error() != want {
		t.Fatalf("Exec returned %q, want %q", err, want)
	}
}

// A command that passed while some of its output was evicted unread is still a failure to this client.
func TestExecReportsOutputTheDaemonLost(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", out: "tail\n", exit: &api.ExitMessage{LostBytes: 512}}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out bytes.Buffer
	status, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"cat", "big"}}, client.ExecStreams{Stdout: &out})

	var lost *client.LostOutputError
	if !errors.As(err, &lost) || lost.Bytes != 512 || lost.Exit.Code != 0 || status.Code != 0 {
		t.Fatalf("Exec = %+v, %v; want a LostOutputError of 512 bytes on code 0", status, err)
	}
	if out.String() != "tail\n" {
		t.Errorf("stdout = %q, want what did arrive", out.String())
	}
}

// An interrupt ends the session, which is how a client kills the command it was running.
func TestExecEndsWhenTheContextDoes(t *testing.T) {
	daemon := &execDaemon{t: t, waits: true}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	ctx, cancel := context.WithCancel(t.Context())
	streams := client.ExecStreams{Started: func(string) { cancel() }}

	_, err := c.Exec(ctx, "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}}, streams)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Exec returned %v, want the cancelled context", err)
	}
}

// keyboard blocks until the test releases it, so the input ends after the command already has.
type keyboard struct {
	release <-chan struct{}
}

func (k keyboard) Read([]byte) (int, error) {
	<-k.release

	return 0, io.EOF
}

// A command that exits first takes the session with it, and the message saying the input ended then
// has nowhere to go. That is how every exec ends, and no warning belongs to it.
func TestExecSaysNothingWhenTheCommandEndedFirst(t *testing.T) {
	daemon := &execDaemon{t: t, execID: "1a2b3c4d5e6f7a8b", exit: &api.ExitMessage{}, skipInput: true}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	release := make(chan struct{})
	warnings := make(chan string, 4)

	streams := client.ExecStreams{
		Stdin:  keyboard{release: release},
		Stdout: io.Discard,
		Warn:   func(message string) { warnings <- message },
	}

	status, err := c.Exec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, streams)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if status.Code != 0 {
		t.Errorf("exit code = %d, want 0", status.Code)
	}

	// The exec is over and the session with it, so the keyboard ends into nothing.
	close(release)

	select {
	case message := <-warnings:
		t.Errorf("the client warned %q about a command that had already exited", message)
	case <-time.After(warnBudget):
	}
}

func TestResizeExecPostsTheWindow(t *testing.T) {
	var asked string
	var body sandbox.TerminalSize

	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode the size: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if err := c.ResizeExec(t.Context(), "sandbox1", "1a2b3c4d5e6f7a8b", sandbox.TerminalSize{Rows: 24, Cols: 80}); err != nil {
		t.Fatalf("ResizeExec: %v", err)
	}

	if asked != "POST /v0/sandboxes/sandbox1/exec/1a2b3c4d5e6f7a8b/resize" {
		t.Errorf("the client asked %q", asked)
	}
	if body != (sandbox.TerminalSize{Rows: 24, Cols: 80}) {
		t.Errorf("the client sent %+v, want 24 by 80", body)
	}
}

func TestLogsWritesWhatTheDaemonAnswers(t *testing.T) {
	var asked string

	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RequestURI()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if _, err := io.WriteString(w, "hello\nworld\n"); err != nil {
			t.Errorf("write the output: %v", err)
		}
	})

	var out bytes.Buffer
	if err := c.Logs(t.Context(), "sandbox1", "web", false, &out); err != nil {
		t.Fatalf("Logs: %v", err)
	}

	if out.String() != "hello\nworld\n" {
		t.Errorf("Logs wrote %q", out.String())
	}
	if asked != "/v0/sandboxes/sandbox1/processes/web/logs" {
		t.Errorf("the client asked %q", asked)
	}
}

func TestLogsReportsAnIDTheDaemonDoesNotHold(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"sandbox ghost not found"}}`))

	var out bytes.Buffer

	for _, follow := range []bool{false, true} {
		err := c.Logs(t.Context(), "ghost", "web", follow, &out)

		var missing *client.NotFoundError
		if !errors.As(err, &missing) || missing.Ref != "ghost" {
			t.Fatalf("Logs with follow=%v returned %v, want no sandbox ghost", follow, err)
		}
	}
}

// message is one thing a follow says: a binary message of a stream, or a text one.
type message struct {
	stream  byte
	text    bool
	payload string
}

// followDaemon answers a follow the way the daemon does: the 101, the messages, and a close that says why.
type followDaemon struct {
	t        *testing.T
	messages []message
	code     websocket.StatusCode
	reason   string
	// hangUp ends the follow with no close frame, as a daemon that died does.
	hangUp bool

	asked string
}

func (d *followDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.asked = r.URL.RequestURI()

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		d.t.Errorf("accept the follow: %v", err)

		return
	}
	defer conn.CloseNow()

	for _, m := range d.messages {
		if m.text {
			if err := conn.Write(context.Background(), websocket.MessageText, []byte(m.payload)); err != nil {
				d.t.Errorf("send a text message: %v", err)
			}

			continue
		}

		if err := api.Send(context.Background(), conn, m.stream, []byte(m.payload)); err != nil {
			d.t.Errorf("send a message of stream %d: %v", m.stream, err)
		}
	}

	if d.hangUp {
		return
	}

	if err := conn.Close(d.code, d.reason); err != nil {
		d.t.Errorf("close the follow: %v", err)
	}
}

func TestLogsFollowWritesEveryMessageUntilTheEnd(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{
		{stream: api.StreamStdout, payload: "hello\n"},
		{stream: api.StreamStdout, payload: "world\n"},
		{stream: api.StreamExit, payload: `{"reason":"stopped"}`},
	}, code: websocket.StatusNormalClosure}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out bytes.Buffer
	if err := c.Logs(t.Context(), "sandbox1", "web", true, &out); err != nil {
		t.Fatalf("Logs: %v", err)
	}

	if out.String() != "hello\nworld\n" {
		t.Errorf("the follow wrote %q", out.String())
	}
	if daemon.asked != "/v0/sandboxes/sandbox1/processes/web/logs?follow=true" {
		t.Errorf("the client asked %q", daemon.asked)
	}
}

func TestLogsFollowReportsAFailureOfTheFollow(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{
		{stream: api.StreamFailure, payload: `{"error":{"code":"internal","message":"read the output: permission denied"}}`},
	}, code: websocket.StatusNormalClosure}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out bytes.Buffer

	err := c.Logs(t.Context(), "sandbox1", "web", true, &out)

	var failure *client.APIError
	if !errors.As(err, &failure) || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("Logs returned %v, want the daemon's failure", err)
	}
}

// A process's own output is the user's data and passes as it came; only the daemon's failure line is escaped.
func TestLogsFollowKeepsTheOutputAndEscapesTheFailure(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{
		{stream: api.StreamStdout, payload: "\x1b[32mgreen\x1b[0m\r\n"},
		{stream: api.StreamFailure, payload: `{"error":{"code":"internal","message":"read \u001b[2Jthe output"}}`},
	}, code: websocket.StatusNormalClosure}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out bytes.Buffer
	err := c.Logs(t.Context(), "sandbox1", "web", true, &out)
	if out.String() != "\x1b[32mgreen\x1b[0m\r\n" {
		t.Errorf("the follow wrote %q, want the output as it came", out.String())
	}
	if want := `read \x1b[2Jthe output`; err == nil || err.Error() != want {
		t.Errorf("Logs returned %q, want %q", err, want)
	}
}

func TestLogsFollowSaysOneLineWhenTheDaemonDrops(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{{stream: api.StreamStdout, payload: "hello\n"}}, hangUp: true}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out bytes.Buffer

	err := c.Logs(t.Context(), "sandbox1", "web", true, &out)

	want := "follow the output of process web of sandbox sandbox1: the stream to the daemon dropped"
	if err == nil || err.Error() != want {
		t.Fatalf("Logs returned %q, want %q", err, want)
	}
	if out.String() != "hello\n" {
		t.Errorf("the follow wrote %q before the drop", out.String())
	}
}

// A daemon that answered wrong is not one that went away, so its error keeps its own words.
func TestLogsFollowKeepsAMessageThatNamesNoStreamApartFromADrop(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{{text: true, payload: "hello"}}, code: websocket.StatusNormalClosure}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out bytes.Buffer

	err := c.Logs(t.Context(), "sandbox1", "web", true, &out)
	if err == nil || !strings.Contains(err.Error(), "names no stream") || strings.Contains(err.Error(), "dropped") {
		t.Fatalf("Logs returned %v, want the message that names no stream", err)
	}
}

func TestFollowEgressLogPrintsEveryRecordAndWhyItEnded(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{
		{text: true, payload: `{"rule":"1"}`},
		{text: true, payload: `{"rule":"2"}`},
		{text: true, payload: `{"rule":"3"}`},
	}, code: websocket.StatusNormalClosure, reason: "the sandbox was removed"}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out, errOut bytes.Buffer
	if err := c.FollowEgressLog(t.Context(), "sandbox1", &out, &errOut); err != nil {
		t.Fatalf("FollowEgressLog: %v", err)
	}

	if want := `{"rule":"1"}` + "\n" + `{"rule":"2"}` + "\n" + `{"rule":"3"}` + "\n"; out.String() != want {
		t.Errorf("the follow printed %q", out.String())
	}
	if !strings.Contains(errOut.String(), "the sandbox was removed") {
		t.Errorf("the follow said %q about why it ended", errOut.String())
	}
	if daemon.asked != "/v0/sandboxes/sandbox1/egress-log?follow=true" {
		t.Errorf("the client asked %q", daemon.asked)
	}
}

// A failure of the follow itself is not a removed sandbox, and it must reach the operator as one.
func TestFollowEgressLogReportsAFailureOfTheFollow(t *testing.T) {
	daemon := &followDaemon{t: t, code: websocket.StatusInternalError, reason: "read the log: permission denied"}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out, errOut bytes.Buffer

	err := c.FollowEgressLog(t.Context(), "sandbox1", &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("FollowEgressLog returned %v", err)
	}
}

func TestFollowEgressLogSaysOneLineWhenTheDaemonDrops(t *testing.T) {
	daemon := &followDaemon{t: t, messages: []message{{text: true, payload: `{"rule":"1"}`}}, hangUp: true}
	c := serve(t, shortRoot(t), daemon.ServeHTTP)

	var out, errOut bytes.Buffer

	err := c.FollowEgressLog(t.Context(), "sandbox1", &out, &errOut)

	want := "follow the egress log of sandbox sandbox1: the stream to the daemon dropped"
	if err == nil || err.Error() != want {
		t.Fatalf("FollowEgressLog returned %q, want %q", err, want)
	}
	if out.String() != `{"rule":"1"}`+"\n" {
		t.Errorf("the follow printed %q before the drop", out.String())
	}
}

func TestFollowEgressLogReportsAnIDTheDaemonDoesNotHold(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"sandbox ghost not found"}}`))

	var out, errOut bytes.Buffer

	err := c.FollowEgressLog(t.Context(), "ghost", &out, &errOut)

	var missing *client.NotFoundError
	if !errors.As(err, &missing) || missing.Ref != "ghost" {
		t.Fatalf("FollowEgressLog returned %v, want no sandbox ghost", err)
	}
}
