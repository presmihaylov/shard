package client_test

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/client"
)

// shortRoot skips t.TempDir, whose path carries the test name past the 104 bytes a macOS socket path allows.
func shortRoot(t *testing.T) string {
	t.Helper()

	root, err := os.MkdirTemp("", "shard") //nolint:usetesting // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove %s: %v", root, err)
		}
	})

	return root
}

// serve answers on the socket under root with handler, the way the daemon does, and returns the client for it.
func serve(t *testing.T, root string, handler http.HandlerFunc) *client.Client {
	t.Helper()

	listener, err := net.Listen("unix", filepath.Join(root, api.SocketFile))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return client.New(root)
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// graceResponses serves record as the one listed sandbox, and as the inspected one with its egress.
func graceResponses(record string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/sandboxes" {
			answer(http.StatusOK, `{"sandboxes":[`+record+`]}`)(w, r)

			return
		}
		answer(http.StatusOK, strings.TrimSuffix(record, "}")+`,"egress":{"missing":true}}`)(w, r)
	}
}

func TestVersionReadsWhatTheDaemonReports(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusOK, `{"version":"v-test"}`))

	got, err := c.Version(t.Context())
	if err != nil || got.Version != "v-test" {
		t.Errorf("Version = %+v, %v; want v-test", got, err)
	}
}

// A daemon from before the stop grace leaves it out and waits 30 seconds, so only an explicit 0 may read as an immediate kill.
func TestReadsTellAGraceADaemonLeftOutFromAnExplicitZero(t *testing.T) {
	for _, c := range []struct {
		name, field string
		want        int
	}{
		{name: "left out", want: 30},
		{name: "explicit zero", field: `,"stop_grace_seconds":0`},
		{name: "named", field: `,"stop_grace_seconds":90`, want: 90},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := serve(t, shortRoot(t), graceResponses(`{"id":"sb-1","state":"running"`+c.field+`}`))

			list, err := cl.ListSandboxes(t.Context(), false)
			if err != nil || len(list.Sandboxes) != 1 || list.Sandboxes[0].StopGraceSeconds != c.want {
				t.Errorf("list = %+v, %v; want one sandbox whose grace is %d", list.Sandboxes, err, c.want)
			}
			got, err := cl.GetSandbox(t.Context(), "sb-1")
			if err != nil || got.ID != "sb-1" || got.StopGraceSeconds != c.want || got.Egress == nil || !got.Egress.Missing {
				t.Errorf("inspect = %+v, %v; want sb-1 with grace %d and its egress", got, err, c.want)
			}
		})
	}
}

// Inspection decodes its embedded Sandbox and its own fields apart, so a field it gains needs its UnmarshalJSON to read it.
func TestInspectionDecodesEveryFieldBesideTheSandbox(t *testing.T) {
	if n := reflect.TypeFor[api.Inspection]().NumField(); n != 2 {
		t.Fatalf("Inspection has %d fields, want Sandbox and Egress; teach its UnmarshalJSON the new one, then this count", n)
	}
}

func TestListSandboxesAsksForAllOnlyWhenTold(t *testing.T) {
	var asked []string

	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		answer(http.StatusOK, `{"sandboxes":[{"id":"up-1","state":"running"}],"warnings":["decode sandbox.json of bad-2"]}`)(w, r)
	})

	got, err := c.ListSandboxes(t.Context(), false)
	if err != nil {
		t.Fatalf("ListSandboxes: %v", err)
	}
	if len(got.Sandboxes) != 1 || got.Sandboxes[0].ID != "up-1" || got.Sandboxes[0].State != models.StateRunning {
		t.Errorf("the list holds %+v, want up-1 running", got.Sandboxes)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "bad-2") {
		t.Errorf("the warnings are %v, want the one naming bad-2", got.Warnings)
	}

	if _, err := c.ListSandboxes(t.Context(), true); err != nil {
		t.Fatalf("ListSandboxes with all: %v", err)
	}

	if want := []string{"/v0/sandboxes", "/v0/sandboxes?all=true"}; strings.Join(asked, " ") != strings.Join(want, " ") {
		t.Errorf("the client asked %v, want %v", asked, want)
	}
}

func TestGetSandboxReadsTheRecordAndItsEgress(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/sandboxes/web" {
			answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"no route"}}`)(w, r)

			return
		}
		answer(http.StatusOK, `{"id":"up-1","name":"web","state":"running","policy":"deny-all","egress":{"rules":[]}}`)(w, r)
	})

	got, err := c.GetSandbox(t.Context(), "web")
	if err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}
	if got.ID != "up-1" || got.Policy != "deny-all" || got.Egress == nil {
		t.Errorf("GetSandbox = %+v, want up-1 with its egress", got)
	}
}

// A remote client reads the same public routes through the front, the wait included.
func TestARemoteClientReadsThePublicSandboxRoutes(t *testing.T) {
	asked := make(chan string, 3)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.RequestURI()
		if r.URL.Path == "/v0/sandboxes" {
			answer(http.StatusOK, `{"sandboxes":[{"id":"up-1","state":"running"}]}`)(w, r)

			return
		}
		answer(http.StatusOK, `{"id":"up-1","state":"running"}`)(w, r)
	}))
	t.Cleanup(server.Close)

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	c, err := client.NewRemote(server.URL, "front-token-value", ca)
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	if _, err := c.ListSandboxes(t.Context(), false); err != nil {
		t.Fatalf("ListSandboxes: %v", err)
	}
	if _, err := c.GetSandbox(t.Context(), "web"); err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}
	if _, err := c.WaitSandbox(t.Context(), "web"); err != nil {
		t.Fatalf("WaitSandbox: %v", err)
	}

	for _, want := range []string{"/v0/sandboxes", "/v0/sandboxes/web", "/v0/sandboxes/web?wait=true"} {
		if got := <-asked; got != want {
			t.Errorf("the remote client asked %s, want %s", got, want)
		}
	}
}

func TestGetSandboxTurnsNotFoundIntoItsOwnError(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"sandbox ghost not found"}}`))

	_, err := c.GetSandbox(t.Context(), "ghost")

	var missing *client.NotFoundError
	if !errors.As(err, &missing) || missing.Ref != "ghost" {
		t.Fatalf("GetSandbox = %v, want a NotFoundError for ghost", err)
	}
	if err.Error() != "no sandbox ghost" {
		t.Errorf("the error reads %q, want 'no sandbox ghost'", err.Error())
	}
}

func TestAnyOtherStatusCarriesTheDaemonsMessage(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusInternalServerError, `{"error":{"code":"internal","message":"read the tree: permission denied"}}`))

	_, err := c.ListSandboxes(t.Context(), false)
	if err == nil || err.Error() != "read the tree: permission denied" {
		t.Errorf("ListSandboxes = %v, want the daemon's message as it came", err)
	}

	// The flat shape of an older daemon is not read: the message and the code are quoted like any other body.
	for _, body := range []string{`not json`, `{"error":"read the tree: permission denied","code":"internal"}`} {
		c = serve(t, shortRoot(t), answer(http.StatusBadGateway, body))

		_, err = c.Version(t.Context())
		if err == nil || !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), fmt.Sprintf("%q", body)) {
			t.Errorf("Version = %v, want the status and the body %q quoted", err, body)
		}
	}
}

func TestNoDaemonIsOneConnectLine(t *testing.T) {
	root := shortRoot(t)
	c := client.New(root)

	_, err := c.Version(t.Context())

	var connect *client.ConnectError
	if !errors.As(err, &connect) {
		t.Fatalf("Version = %v, want a ConnectError", err)
	}
	want := "cannot connect to the shard daemon at " + filepath.Join(root, api.SocketFile) + ": is it running? shard --root " + root + " daemon"
	if err.Error() != want {
		t.Errorf("the error reads %q, want %q", err.Error(), want)
	}
}

// A socket this user may not open says permission denied and names sudo, since a daemon is behind it. (SHARD-672)
func TestADeniedSocketNamesSudo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a socket of any mode")
	}
	root := shortRoot(t)
	socket := filepath.Join(root, api.SocketFile)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Errorf("close the listener: %v", err)
		}
	})
	if err := os.Chmod(socket, 0o000); err != nil {
		t.Fatalf("chmod the socket: %v", err)
	}

	_, err = client.New(root).Version(t.Context())

	want := "cannot connect to the shard daemon at " + socket + ": permission denied; run the command again with sudo"
	if err == nil || err.Error() != want {
		t.Errorf("Version on a denied socket returned %v, want %q", err, want)
	}
}

// The CLI reads the host's setup only once a dial fails, so a verb that reaches its daemon reads nothing.
func TestSetHintIsReadOnlyWhenNothingAnswers(t *testing.T) {
	root := shortRoot(t)
	c := client.New(root)
	c.SetHint(func() (string, error) { return "is it set up? shard setup", nil })

	_, err := c.Version(t.Context())
	if want := "cannot connect to the shard daemon at " + filepath.Join(root, api.SocketFile) + ": is it set up? shard setup"; err == nil || err.Error() != want {
		t.Errorf("the error reads %v, want %q", err, want)
	}

	broken := errors.New("decode the installation manifest: unexpected EOF")
	c.SetHint(func() (string, error) { return "", broken })
	_, err = c.Version(t.Context())
	var connect *client.ConnectError
	if !errors.As(err, &connect) || !errors.Is(err, broken) {
		t.Errorf("a hint that fails reads %v, want a ConnectError that carries the cause", err)
	}

	served := serve(t, shortRoot(t), func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	served.SetHint(func() (string, error) {
		t.Error("the hint was read for a daemon that answered")
		return "", nil
	})
	if _, err := served.Version(t.Context()); errors.As(err, &connect) {
		t.Errorf("Version = %v", err)
	}
}

func TestADaemonThatNeverAnswersIsCutByTheDeadline(t *testing.T) {
	root := shortRoot(t)
	c := serve(t, root, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	c.Timeout = 100 * time.Millisecond

	start := time.Now()
	_, err := c.ListSandboxes(t.Context(), false)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("ListSandboxes took %s to give up, want the deadline", took)
	}
	want := "the daemon at " + filepath.Join(root, api.SocketFile) + " gave no answer within 100ms"
	if err == nil || err.Error() != want {
		t.Errorf("ListSandboxes = %v, want %q", err, want)
	}

	// The caller's own deadline is reported as what it is, not as the client's.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	c.Timeout = time.Minute
	if _, err := c.ListSandboxes(ctx, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ListSandboxes under the caller's deadline = %v, want context.DeadlineExceeded", err)
	}
}

func TestEgressLogWritesEveryRecordInOneWrite(t *testing.T) {
	body := `[{"time":"2026-01-01T00:00:00Z","source":"host","verdict":"deny","rule":"local"},` +
		`{"time":"2026-01-01T00:00:01Z","source":"proxy","verdict":"allow","rule":"r-1"}]`
	c := serve(t, shortRoot(t), answer(http.StatusOK, body))

	var out countingWriter
	var errOut bytes.Buffer
	if err := c.EgressLog(t.Context(), "web", &out, &errOut); err != nil {
		t.Fatalf("EgressLog: %v", err)
	}
	if errOut.Len() != 0 {
		t.Errorf("EgressLog wrote %q on stderr for a log it printed whole", errOut.String())
	}

	// One write, so grep -q closing the pipe early never leaves the CLI a partial write to SIGPIPE on.
	if out.writes != 1 {
		t.Errorf("EgressLog made %d writes, want exactly 1", out.writes)
	}

	want := `{"time":"2026-01-01T00:00:00Z","source":"host","verdict":"deny","rule":"local"}` + "\n" +
		`{"time":"2026-01-01T00:00:01Z","source":"proxy","verdict":"allow","rule":"r-1"}` + "\n"
	if got := out.buf.String(); got != want {
		t.Errorf("EgressLog wrote\n%q\nwant\n%q", got, want)
	}
}

func TestEgressLogSaysOnStderrHowManyOlderDecisionsTheDaemonLeftOut(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(api.EgressCutHeader, "12345")
		answer(http.StatusOK, `[{"time":"2026-01-01T00:00:00Z","source":"host","verdict":"deny","rule":"local"}]`)(w, nil)
	})

	var out, errOut bytes.Buffer
	if err := c.EgressLog(t.Context(), "web", &out, &errOut); err != nil {
		t.Fatalf("EgressLog: %v", err)
	}

	if got := errOut.String(); !strings.Contains(got, "12345 older decisions") || !strings.Contains(got, "web") {
		t.Errorf("EgressLog wrote %q on stderr, want the 12345 older decisions of web named", got)
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Errorf("EgressLog wrote %q, want the one record and nothing else", out.String())
	}
}

// countingWriter counts Write calls so a test can prove EgressLog emits the whole log in one write.
type countingWriter struct {
	writes int
	buf    bytes.Buffer
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++

	return w.buf.Write(p)
}
