package client_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/sandbox"
)

// seen is what one request carried, for a test to read back once the call returned.
type seen struct {
	method, uri, contentType string
	body                     []byte
}

// echo answers status and body, and records every request it saw.
func echo(status int, body string, saw *seen) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}
		*saw = seen{method: r.Method, uri: r.URL.RequestURI(), contentType: r.Header.Get("Content-Type"), body: raw}
		answer(status, body)(w, r)
	}
}

func TestCreateSandboxPostsTheRequestAndDecodesTheRecord(t *testing.T) {
	var saw seen
	c := serve(t, shortRoot(t), echo(http.StatusCreated, `{"id":"sandbox1","state":"running"}`, &saw))

	req := sandbox.CreateRequest{Image: "alpine:3.20", Name: "web", Secrets: []string{"TOKEN"}, Resources: sandbox.ResourceRequest{MemoryMiB: new(int64(512))}}

	sb, err := c.CreateSandbox(t.Context(), req)
	if err != nil || sb.ID != "sandbox1" || sb.State != models.StateRunning {
		t.Fatalf("CreateSandbox = %+v, %v; want sandbox1 running", sb, err)
	}

	if saw.method != http.MethodPost || saw.uri != "/v0/sandboxes" || saw.contentType != "application/json" {
		t.Errorf("the request was %s %s as %q, want POST /v0/sandboxes as JSON", saw.method, saw.uri, saw.contentType)
	}

	var got sandbox.CreateRequest
	if err := json.Unmarshal(saw.body, &got); err != nil {
		t.Fatalf("the body %s is not a request: %v", saw.body, err)
	}
	if got.Image != "alpine:3.20" || got.Name != "web" || got.Secrets[0] != "TOKEN" || got.Resources.MemoryMiB == nil || *got.Resources.MemoryMiB != 512 {
		t.Errorf("the daemon got %+v, want %+v", got, req)
	}
}

// A create pulls the image inside the daemon, and no per-request deadline can say how long that takes.
func TestWaitSandboxOutlivesTheClientTimeout(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		answer(http.StatusOK, `{"id":"sandbox1","state":"running"}`)(w, r)
	})
	c.Timeout = 20 * time.Millisecond

	if _, err := c.WaitSandbox(t.Context(), "sandbox1"); err != nil {
		t.Errorf("WaitSandbox = %v, want the record after the create finished however long it took", err)
	}
}

func TestStartSandboxPostsToTheReference(t *testing.T) {
	var saw seen
	c := serve(t, shortRoot(t), echo(http.StatusOK, `{"id":"sandbox1","state":"running"}`, &saw))

	sb, err := c.StartSandbox(t.Context(), "web")
	if err != nil || sb.ID != "sandbox1" {
		t.Fatalf("StartSandbox = %+v, %v; want sandbox1", sb, err)
	}
	if saw.method != http.MethodPost || saw.uri != "/v0/sandboxes/web/start" || len(saw.body) != 0 {
		t.Errorf("the request was %s %s with %q, want POST /v0/sandboxes/web/start with no body", saw.method, saw.uri, saw.body)
	}
}

// A stop that names no grace takes the sandbox's, so it carries no body for a daemon to read one from.
func TestStopSandboxPostsNoBody(t *testing.T) {
	var saw seen
	c := serve(t, shortRoot(t), echo(http.StatusOK, `{"id":"sandbox1","state":"stopped"}`, &saw))

	sb, err := c.StopSandbox(t.Context(), "web", sandbox.StopRequest{})
	if err != nil || sb.State != models.StateStopped {
		t.Fatalf("StopSandbox = %+v, %v; want stopped", sb, err)
	}
	if saw.method != http.MethodPost || saw.uri != "/v0/sandboxes/web/stop" || len(saw.body) != 0 {
		t.Errorf("the request was %s %s with %q, want POST /v0/sandboxes/web/stop with no body", saw.method, saw.uri, saw.body)
	}
}

func TestStopSandboxSendsTheGraceItNames(t *testing.T) {
	var saw seen
	c := serve(t, shortRoot(t), echo(http.StatusOK, `{"id":"sandbox1","state":"stopped"}`, &saw))

	if _, err := c.StopSandbox(t.Context(), "web", sandbox.StopRequest{GraceSeconds: new(0)}); err != nil {
		t.Fatalf("StopSandbox = %v", err)
	}
	if string(saw.body) != `{"grace_seconds":0}` {
		t.Errorf("the body was %q, want the grace of 0, which kills at once and is not the sandbox's own", saw.body)
	}
}

// The stop may wait the sandbox's grace out before it answers, and only the daemon knows it, so the deadline is the longest grace on top of the timeout.
func TestStopSandboxWaitsTheGraceOnTopOfTheTimeout(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		answer(http.StatusOK, `{"id":"sandbox1"}`)(w, r)
	})
	c.Timeout = 20 * time.Millisecond

	if _, err := c.StopSandbox(t.Context(), "sandbox1", sandbox.StopRequest{}); err != nil {
		t.Errorf("StopSandbox = %v, want the record once the grace ran out", err)
	}
}

// A stop that names its grace waits that grace and no more on top of the timeout.
func TestStopSandboxWithAGraceWaitsThatGraceAlone(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Second + 300*time.Millisecond)
		answer(http.StatusOK, `{"id":"sandbox1"}`)(w, r)
	})
	c.Timeout = 20 * time.Millisecond

	_, err := c.StopSandbox(t.Context(), "sandbox1", sandbox.StopRequest{GraceSeconds: new(1)})
	if err == nil || !strings.Contains(err.Error(), "gave no answer within 1.02s") {
		t.Errorf("StopSandbox = %v, want no answer within the timeout plus the one second named", err)
	}
}

func TestRemoveSandboxDeletesWithForceOnlyWhenForced(t *testing.T) {
	var saw seen
	c := serve(t, shortRoot(t), echo(http.StatusNoContent, "", &saw))

	if err := c.RemoveSandbox(t.Context(), "web", false); err != nil {
		t.Fatalf("RemoveSandbox = %v", err)
	}
	if saw.method != http.MethodDelete || saw.uri != "/v0/sandboxes/web" {
		t.Errorf("the request was %s %s, want DELETE /v0/sandboxes/web", saw.method, saw.uri)
	}

	if err := c.RemoveSandbox(t.Context(), "web", true); err != nil {
		t.Fatalf("RemoveSandbox --force = %v", err)
	}
	if saw.uri != "/v0/sandboxes/web?force=true" {
		t.Errorf("the forced request was %s, want the force and no grace in the query", saw.uri)
	}
}

func TestPauseAndResumePostToTheReference(t *testing.T) {
	cases := map[string]struct {
		call  func(*client.Client) (client.Sandbox, error)
		state models.State
	}{
		"pause":  {func(c *client.Client) (client.Sandbox, error) { return c.PauseSandbox(t.Context(), "web") }, models.StatePaused},
		"resume": {func(c *client.Client) (client.Sandbox, error) { return c.ResumeSandbox(t.Context(), "web") }, models.StateRunning},
	}

	for verb, c := range cases {
		var saw seen
		cl := serve(t, shortRoot(t), echo(http.StatusOK, `{"id":"sandbox1","state":"`+string(c.state)+`"}`, &saw))

		sb, err := c.call(cl)
		if err != nil || sb.ID != "sandbox1" || sb.State != c.state {
			t.Fatalf("%s = %+v, %v; want sandbox1 %s", verb, sb, err, c.state)
		}
		if saw.method != http.MethodPost || saw.uri != "/v0/sandboxes/web/"+verb || len(saw.body) != 0 {
			t.Errorf("the request was %s %s with %q, want POST /v0/sandboxes/web/%s with no body", saw.method, saw.uri, saw.body, verb)
		}
	}
}

func TestForkPostsTheNameAndDecodesTheNewRecord(t *testing.T) {
	var saw seen
	cl := serve(t, shortRoot(t), echo(http.StatusCreated, `{"id":"sandbox2","name":"web-2","state":"running"}`, &saw))

	sb, err := cl.ForkSandbox(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil || sb.ID != "sandbox2" || sb.Name != "web-2" {
		t.Fatalf("fork = %+v, %v; want sandbox2 named web-2", sb, err)
	}
	if saw.uri != "/v0/sandboxes/web/fork" || string(saw.body) != `{"name":"web-2"}` {
		t.Errorf("the request was %s with %q, want the fork route with the name", saw.uri, saw.body)
	}
}

func TestRebuildPostsTheImageAndTheKeptPaths(t *testing.T) {
	var saw seen
	cl := serve(t, shortRoot(t), echo(http.StatusOK, `{"id":"sandbox1","image":"debian:13","state":"running"}`, &saw))

	sb, err := cl.RebuildSandbox(t.Context(), "web", sandbox.RebuildRequest{Image: "debian:13", Keep: []string{"/home"}})
	if err != nil || sb.Image != "debian:13" {
		t.Fatalf("rebuild = %+v, %v; want it on debian:13", sb, err)
	}
	if saw.uri != "/v0/sandboxes/web/rebuild" || string(saw.body) != `{"image":"debian:13","keep":["/home"]}` {
		t.Errorf("the request was %s with %q", saw.uri, saw.body)
	}
}

// A checkpoint takes as long as the memory and the disk it writes, and a snapshot as long as its files, so no per-request deadline bounds either.
func TestTheCopyVerbsOutliveTheClientTimeout(t *testing.T) {
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		answer(http.StatusOK, `{"id":"sandbox1"}`)(w, r)
	})
	c.Timeout = 20 * time.Millisecond

	calls := map[string]func() error{
		"pause":  func() error { _, err := c.PauseSandbox(t.Context(), "sandbox1"); return err },
		"resume": func() error { _, err := c.ResumeSandbox(t.Context(), "sandbox1"); return err },
		"fork":   func() error { _, err := c.ForkSandbox(t.Context(), "sandbox1", sandbox.CopyRequest{}); return err },
		"rebuild": func() error {
			_, err := c.RebuildSandbox(t.Context(), "sandbox1", sandbox.RebuildRequest{Image: "debian:13"})
			return err
		},
		"snapshot create": func() error {
			_, err := c.CreateSnapshot(t.Context(), sandbox.SnapshotRequest{Sandbox: "sandbox1"})
			return err
		},
		"snapshot remove": func() error { return c.RemoveSnapshot(t.Context(), "base") },
	}

	for verb, call := range calls {
		if err := call(); err != nil {
			t.Errorf("%s = %v, want the answer however long the copy took", verb, err)
		}
	}
}

func TestTheLifecycleVerbsTurnA404IntoNotFound(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"sandbox ghost not found"}}`))

	calls := map[string]func() error{
		"start":  func() error { _, err := c.StartSandbox(t.Context(), "ghost"); return err },
		"stop":   func() error { _, err := c.StopSandbox(t.Context(), "ghost", sandbox.StopRequest{}); return err },
		"remove": func() error { return c.RemoveSandbox(t.Context(), "ghost", false) },
		"pause":  func() error { _, err := c.PauseSandbox(t.Context(), "ghost"); return err },
		"resume": func() error { _, err := c.ResumeSandbox(t.Context(), "ghost"); return err },
		"fork":   func() error { _, err := c.ForkSandbox(t.Context(), "ghost", sandbox.CopyRequest{}); return err },
	}

	for verb, call := range calls {
		err := call()

		var missing *client.NotFoundError
		if !errors.As(err, &missing) || missing.Ref != "ghost" {
			t.Errorf("%s = %v, want a NotFoundError for ghost", verb, err)
		}
	}
}

// A sandbox still there whose image left the host answers not_found too, and keeps the daemon's line with the pull to run (SHARD-585).
func TestAGoneImageKeepsTheDaemonsLineOverNotFound(t *testing.T) {
	const line = "sandbox dg: its image docker.io/library/alpine@sha256:0a1b is no longer on this host; pull that image, then start the sandbox again"
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			answer(http.StatusOK, `{"id":"sb_1","name":"dg"}`)(w, r)

			return
		}
		answer(http.StatusNotFound, `{"error":{"code":"not_found","message":"`+line+`"}}`)(w, r)
	})

	calls := map[string]func() error{
		"start":  func() error { _, err := c.StartSandbox(t.Context(), "dg"); return err },
		"resume": func() error { _, err := c.ResumeSandbox(t.Context(), "dg"); return err },
		"fork":   func() error { _, err := c.ForkSandbox(t.Context(), "dg", sandbox.CopyRequest{}); return err },
	}

	for verb, call := range calls {
		err := call()

		var refusal *client.APIError
		if !errors.As(err, &refusal) || refusal.Code != models.CodeNotFound || err.Error() != line {
			t.Errorf("%s = %v, want the daemon's not_found line as it came", verb, err)
		}
	}
}

// A refusal is an APIError a caller can errors.As on: the code and the holders ride with the daemon's line.
func TestARefusalDecodesIntoAnAPIErrorWithItsCode(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusConflict, `{"error":{"code":"in_use","message":"secret openai is granted to sandbox quiet-heron-3f0a: remove the sandbox first, or pass --force","holders":["quiet-heron-3f0a"]}}`))

	err := c.RemoveSecret(t.Context(), "openai", false)

	var refusal *client.APIError
	if !errors.As(err, &refusal) {
		t.Fatalf("RemoveSecret = %v, want an APIError", err)
	}
	if refusal.Status != http.StatusConflict || refusal.Code != models.CodeInUse || !reflect.DeepEqual(refusal.Holders, []string{"quiet-heron-3f0a"}) {
		t.Errorf("the refusal is %+v, want 409 in_use holding quiet-heron-3f0a", refusal)
	}
	if err.Error() != "secret openai is granted to sandbox quiet-heron-3f0a: remove the sandbox first, or pass --force" {
		t.Errorf("the error reads %q, want the daemon's line as it came", err.Error())
	}
}

// A 409 is the daemon's refusal in its own words, which the CLI prints as it came.
func TestAConflictCarriesTheDaemonsMessage(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusConflict, `{"error":{"code":"sandbox_not_stopped","message":"sandbox sandbox1 is running: stop it first with shard stop sandbox1, or pass --force"}}`))

	err := c.RemoveSandbox(t.Context(), "sandbox1", false)
	if err == nil || err.Error() != "sandbox sandbox1 is running: stop it first with shard stop sandbox1, or pass --force" {
		t.Errorf("RemoveSandbox = %v, want the daemon's message as it came", err)
	}
}

// A server's message reaches a terminal, so its escapes arrive disarmed and only its tabs and newlines stay as they came.
func TestARefusalEscapesTheControlCharactersOfItsMessage(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusConflict, `{"error":{"code":"sandbox_not_stopped","message":"one\tline\nand \u001b]52;c;cHduZWQ=\u0007\u001b[2J\r\u009b"}}`))

	err := c.RemoveSandbox(t.Context(), "sandbox1", false)
	if want := "one\tline\nand \\x1b]52;c;cHduZWQ=\\a\\x1b[2J\\r\\u009b"; err == nil || err.Error() != want {
		t.Errorf("RemoveSandbox = %q, want %q", err, want)
	}
}
