package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/sandbox"
)

// getAndRm are the only sandbox-scoped routes a failed sandbox still answers; every other one is 409.
var getAndRm = map[string]bool{
	"GET /v0/sandboxes/{id}":    true,
	"DELETE /v0/sandboxes/{id}": true,
}

// bodies are the least each body route takes past Huma's own checks, so the failed guard is what answers.
var bodies = map[string]string{
	"POST /v0/sandboxes/{id}/exec":             `{"command":["true"]}`,
	"POST /v0/sandboxes/{id}/processes":        `{"command":["true"]}`,
	"POST /v0/sandboxes/{id}/mkdir":            `{"path":"/x"}`,
	"PUT /v0/sandboxes/{id}/policy":            `{"policy":"p"}`,
	"PUT /v0/sandboxes/{id}/secrets/{name}":    `{"value":"v"}`,
	"PUT /v0/sandboxes/{id}/ports/{host_port}": `{"guest_port":80}`,
	"POST /v0/sandboxes/{id}/rebuild":          `{"image":"debian:13"}`,
	"POST /v0/sandboxes/{id}/resize":           `{"resources":{"memory_mib":1024}}`,
}

// The walk reads api.Routes, so a route added to the daemon is covered here without an edit to this test.
func TestEveryVerbButGetAndRmIs409OnAFailedSandbox(t *testing.T) {
	s := seed(t)
	failed := create(t, s.repo, "broken", models.StateFailed)
	s.verbs.err = &sandbox.StateError{Sandbox: failed.ID, State: models.StateFailed, Fix: "remove it", Code: models.CodeSandboxFailed}

	subst := strings.NewReplacer("{id}", failed.ID, "{exec}", "e1", "{name}", "n1", "{host_port}", "8080")
	walked := 0
	for _, route := range api.Routes() {
		if !strings.HasPrefix(route.Pattern, "/v0/sandboxes/{id}") || getAndRm[route.Method+" "+route.Pattern] {
			continue
		}
		walked++

		// The file and archive routes require a path; the others ignore it.
		path := subst.Replace(route.Pattern) + "?path=/x"
		// A HEAD answer carries no body, so its status is all there is to check.
		if route.Method == http.MethodHead {
			if status := head(t, s.server, path); status != http.StatusConflict {
				t.Errorf("%s %s on a failed sandbox answered %d, want 409", route.Method, route.Pattern, status)
			}

			continue
		}
		status, body := send(t, s.server, route.Method, path, bodies[route.Method+" "+route.Pattern])
		if status != http.StatusConflict {
			t.Errorf("%s %s on a failed sandbox answered %d, want 409", route.Method, route.Pattern, status)

			continue
		}
		if got := errorOf(t, body).code; got != string(models.CodeSandboxFailed) {
			t.Errorf("%s %s answered code %q, want %q", route.Method, route.Pattern, got, models.CodeSandboxFailed)
		}
	}

	// A filter that matched nothing would pass in silence, so the walk proves it covered the sandbox verbs.
	if walked < 15 {
		t.Fatalf("the walk covered %d sandbox routes, want the full set", walked)
	}
}

// A failed sandbox is still readable, so an operator sees why it failed before removing it.
func TestGetIsAllowedOnAFailedSandbox(t *testing.T) {
	s := seed(t)
	failed := create(t, s.repo, "broken", models.StateFailed)

	status, got := get(t, s.server, "/v0/sandboxes/"+failed.ID)
	if status != http.StatusOK || got["state"] != "failed" {
		t.Fatalf("GET on a failed sandbox answered %d %v, want 200 with the failed record", status, got)
	}
}

// The egress log reads around the Service, so its handler carries the guard the lifecycle verbs get for free.
func TestEgressLogOnAFailedSandboxIs409(t *testing.T) {
	s := seed(t)
	failed := create(t, s.repo, "broken", models.StateFailed)

	for _, path := range []string{"/v0/sandboxes/" + failed.ID + "/egress-log", "/v0/sandboxes/" + failed.ID + "/egress-log?follow=true"} {
		status, body := get(t, s.server, path)
		if status != http.StatusConflict || errorOf(t, body).code != string(models.CodeSandboxFailed) {
			t.Errorf("GET %s answered %d %v, want 409 sandbox_failed", path, status, body)
		}
	}
}

// The follow log streams around the Service too, so both follow paths refuse a failed sandbox before the 200 or the 101.
func TestLogsFollowOnAFailedSandboxIs409(t *testing.T) {
	s := seed(t)
	failed := create(t, s.repo, "broken", models.StateFailed)
	path := "/v0/sandboxes/" + failed.ID + "/processes/web/logs?follow=true"

	// The plain follow (no WebSocket handshake) is refused before the 200.
	status, body := get(t, s.server, path)
	if status != http.StatusConflict || errorOf(t, body).code != string(models.CodeSandboxFailed) {
		t.Errorf("plain follow answered %d %v, want 409 sandbox_failed", status, body)
	}

	// The WebSocket follow is refused before the 101, not with a failure frame after it.
	conn, resp, err := dial(t, s, path)
	if err == nil || conn != nil {
		t.Fatal("a failed sandbox got the 101")
	}
	status, body = decodeRefusal(t, resp)
	if status != http.StatusConflict || errorOf(t, body).code != string(models.CodeSandboxFailed) {
		t.Errorf("websocket follow answered %d %v, want 409 sandbox_failed", status, body)
	}

	if s.verbs.followed {
		t.Error("the refusal still reached the orchestrator")
	}
}
