package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/sandbox"
)

// stream is what a plain GET of a follow route answered, the way curl -N asks for it, with the body still open.
type stream struct {
	status      int
	contentType string
	body        *bufio.Reader
}

func follow(t *testing.T, s seeded, path string) stream {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.server.URL+path, nil)
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}

	resp, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	t.Cleanup(func() { resp.Body.Close() })

	return stream{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: bufio.NewReader(resp.Body)}
}

// A follow without the handshake is the bytes as they come, and the body ends with the sandbox.
func TestLogsFollowWithoutTheHandshakeStreamsAsPlainText(t *testing.T) {
	s := seed(t)
	s.verbs.lines = []string{"first\n"}
	s.verbs.stops = make(chan struct{})
	s.verbs.reason = sandbox.LogsStopped

	st := follow(t, s, "/v0/sandboxes/"+s.running.ID+"/processes/web/logs?follow=true")
	if st.status != http.StatusOK || st.contentType != "text/plain; charset=utf-8" {
		t.Fatalf("the follow answered %d %s, want 200 text/plain", st.status, st.contentType)
	}

	// The first line is out before the sandbox stops, which is what a flush per write buys.
	line, err := st.body.ReadString('\n')
	if err != nil || line != "first\n" {
		t.Fatalf("the follow began with %q, %v", line, err)
	}

	close(s.verbs.stops)

	rest, err := io.ReadAll(st.body)
	if err != nil || len(rest) != 0 {
		t.Errorf("after the stop the body carried %q, %v, want nothing and a clean end", rest, err)
	}
}

// A sandbox the daemon does not hold is refused as JSON, follow or not.
func TestLogsFollowWithoutTheHandshakeRefusesAnIDTheDaemonDoesNotHold(t *testing.T) {
	s := seed(t)

	status, body := send(t, s.server, http.MethodGet, "/v0/sandboxes/nosuch/processes/web/logs?follow=true", "")
	if status != http.StatusNotFound || errorOf(t, body).code != "not_found" {
		t.Errorf("the daemon answered %d %v, want 404 not_found", status, body)
	}
	if s.verbs.followed {
		t.Error("the refusal still reached the orchestrator")
	}
}

// The egress follow without the handshake is one JSON record per line, and a removed sandbox ends it.
func TestEgressLogFollowWithoutTheHandshakeStreamsAsNDJSON(t *testing.T) {
	s := seed(t)

	st := follow(t, s, "/v0/sandboxes/"+s.running.ID+"/egress-log?follow=true")
	if st.status != http.StatusOK || st.contentType != "application/x-ndjson" {
		t.Fatalf("the follow answered %d %s, want 200 application/x-ndjson", st.status, st.contentType)
	}

	body, err := io.ReadAll(st.body)
	if err != nil {
		t.Fatalf("read the body: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	if len(lines) != 1 || !strings.HasSuffix(string(body), "\n") {
		t.Fatalf("the body is %q, want one record and its newline", body)
	}

	var record egress.Record
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("decode the record: %v", err)
	}
	if record.Host != s.running.Name {
		t.Errorf("the record is %+v", record)
	}
}

// A stopped sandbox makes no more decisions, so the egress follow ends on the stop, not only on the rm.
func TestEgressLogFollowWithoutTheHandshakeEndsWhenTheSandboxStops(t *testing.T) {
	s := seed(t)
	s.egress.holds = true

	st := follow(t, s, "/v0/sandboxes/"+s.running.ID+"/egress-log?follow=true")
	if _, err := st.body.ReadString('\n'); err != nil {
		t.Fatalf("read the first record: %v", err)
	}

	stop(t, s)

	rest, err := io.ReadAll(st.body)
	if err != nil || len(rest) != 0 {
		t.Errorf("after the stop the body carried %q, %v, want nothing and a clean end", rest, err)
	}
}

func TestEgressLogFollowOverAWebSocketEndsWhenTheSandboxStops(t *testing.T) {
	s := seed(t)
	s.egress.holds = true

	conn := open(t, s, "/v0/sandboxes/"+s.running.ID+"/egress-log?follow=true")
	if _, _, err := conn.Read(t.Context()); err != nil {
		t.Fatalf("read the first record: %v", err)
	}

	stop(t, s)

	_, _, err := conn.Read(t.Context())

	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) {
		t.Fatalf("the follow went on: %v", err)
	}
	if closeErr.Code != websocket.StatusNormalClosure || !strings.Contains(closeErr.Reason, "stopped") {
		t.Errorf("the follow ended with %d %q, want 1000 saying the sandbox stopped", closeErr.Code, closeErr.Reason)
	}
}

func TestEgressLogFollowWithoutTheHandshakeEndsWhenTheSandboxFails(t *testing.T) {
	s := seed(t)
	s.egress.holds = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.server.URL+"/v0/sandboxes/"+s.running.ID+"/egress-log?follow=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	})
	body := bufio.NewReader(resp.Body)
	if _, err := body.ReadString('\n'); err != nil {
		t.Fatalf("read the first record from the running sandbox: %v", err)
	}

	failFollowSandbox(t, s)

	rest, err := io.ReadAll(body)
	if err != nil || len(rest) != 0 {
		t.Fatalf("the failed sandbox's follow ended with %q, %v, want a clean EOF", rest, err)
	}
}

func TestEgressLogFollowOverAWebSocketEndsWhenTheSandboxFails(t *testing.T) {
	s := seed(t)
	s.egress.holds = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn := open(t, s, "/v0/sandboxes/"+s.running.ID+"/egress-log?follow=true")
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read the first record from the running sandbox: %v", err)
	}

	failFollowSandbox(t, s)

	_, _, err := conn.Read(ctx)
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.StatusNormalClosure || closeErr.Reason != "the sandbox failed" {
		t.Fatalf("the failed sandbox's follow ended with %v, want 1000 with the public reason", err)
	}
}

func failFollowSandbox(t *testing.T, s seeded) {
	t.Helper()
	if err := s.repo.Update(s.running.ID, func(sb *models.Sandbox) error {
		sb.State = models.StateFailed
		sb.FailedReason = "checkpoint /synthetic/private/state failed"

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// stop marks the running sandbox stopped in the record, which is all an egress follow watches.
func stop(t *testing.T, s seeded) {
	t.Helper()

	err := s.repo.Update(s.running.ID, func(sb *models.Sandbox) error {
		sb.State = models.StateStopped

		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
}

// Past the cap on one sandbox's follows the next is refused with 429 naming the flag, and a follow that ends frees its slot.
func TestALogFollowPastTheSandboxCapIs429(t *testing.T) {
	s := seed(t)
	s.verbs.lines = []string{"first\n"}
	s.verbs.stops = make(chan struct{})
	s.verbs.reason = sandbox.LogsStopped
	server := httptest.NewServer(api.NewHandler("v-test", fakeProcess{}, s.repo, nil, s.verbs, s.stores, s.egress, nil, nil, s.log, api.WithFollowLimits(1, 10)))
	t.Cleanup(server.Close)
	s.server = server
	path := "/v0/sandboxes/" + s.running.ID + "/processes/web/logs?follow=true"

	held := follow(t, s, path)
	// The first line proves the follow holds its slot before the next asks.
	if line, err := held.body.ReadString('\n'); held.status != http.StatusOK || err != nil || line != "first\n" {
		t.Fatalf("a follow under the cap answered %d %q %v", held.status, line, err)
	}

	over := follow(t, s, path)
	var body map[string]any
	if err := json.NewDecoder(over.body).Decode(&body); err != nil {
		t.Fatalf("decode the refusal: %v", err)
	}
	if got := errorOf(t, body); over.status != http.StatusTooManyRequests || got.code != string(models.CodeConnectionLimit) || !strings.Contains(got.message, "--max-log-followers-per-sandbox") {
		t.Fatalf("the follow past the cap answered %d %+v, want 429 connection_limit naming the flag", over.status, got)
	}

	close(s.verbs.stops)
	if _, err := io.ReadAll(held.body); err != nil {
		t.Fatal(err)
	}
	<-s.verbs.ended
	s.verbs.stops = nil
	deadline := time.Now().Add(2 * time.Second)
	for {
		again := follow(t, s, path)
		if again.status == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a follow after the first ended answered %d, want its slot back", again.status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
