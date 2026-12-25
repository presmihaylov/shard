package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/image"
)

// sendScoped posts a create whose scopes header the front would have stamped; an empty scopes value sends no header.
func sendScoped(t *testing.T, s seeded, scopes, body string) (int, map[string]any) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.server.URL+"/v0/sandboxes", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if scopes != "" {
		req.Header.Set(api.ScopesHeader, scopes)
	}

	resp, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /v0/sandboxes: %v", err)
	}
	defer resp.Body.Close()

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode the body: %v", err)
	}

	return resp.StatusCode, decoded
}

const (
	bodyWithSecret = `{"image":"alpine:3.20","secrets":["TOKEN"],"resources":{"memory_mib":512,"vcpus":2}}`
	bodyWithPolicy = `{"image":"alpine:3.20","policy":"locked","resources":{"memory_mib":512,"vcpus":2}}`
	bodyWithBoth   = `{"image":"alpine:3.20","secrets":["TOKEN"],"policy":"locked","resources":{"memory_mib":512,"vcpus":2}}`
)

func TestCreateNamingASecretWithoutSecretScopeIs403(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "sandbox:read,sandbox:write,exec", bodyWithSecret)
	if status != http.StatusForbidden {
		t.Fatalf("POST answered %d %v, want 403", status, got)
	}
	assertForbidden(t, got, "secret:*")
	if s.verbs.created.Image != "" {
		t.Fatalf("Create ran on a refused request: %+v", s.verbs.created)
	}
}

func TestCreateNamingAPolicyWithoutPolicyScopeIs403(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "sandbox:read,sandbox:write,exec", bodyWithPolicy)
	if status != http.StatusForbidden {
		t.Fatalf("POST answered %d %v, want 403", status, got)
	}
	assertForbidden(t, got, "policy:*")
	if s.verbs.created.Image != "" {
		t.Fatalf("Create ran on a refused request: %+v", s.verbs.created)
	}
}

func TestCreateWithTheSecretAndPolicyScopesPasses(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "sandbox:write,secret:*,policy:*", bodyWithBoth)
	if status != http.StatusCreated {
		t.Fatalf("POST answered %d %v, want 201", status, got)
	}
}

func TestCreateWithTheStarScopePasses(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "*", bodyWithBoth)
	if status != http.StatusCreated {
		t.Fatalf("POST answered %d %v, want 201", status, got)
	}
}

// No scopes header is the local socket, which keeps every right, so a create naming a secret and a policy passes.
func TestCreateWithNoScopesHeaderKeepsEveryRight(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "", bodyWithBoth)
	if status != http.StatusCreated {
		t.Fatalf("POST answered %d %v, want 201", status, got)
	}
}

func assertForbidden(t *testing.T, got map[string]any, scope string) {
	t.Helper()

	obj, ok := got["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error object in %v", got)
	}
	if obj["code"] != "forbidden" {
		t.Errorf("code is %v, want forbidden", obj["code"])
	}
	message, _ := obj["message"].(string)
	if !strings.Contains(message, scope) {
		t.Errorf("message %q does not name the missing scope %q", message, scope)
	}
}

// A secret a sandbox owns is a secret all the same, so a create that sets one needs secret:*.
func TestCreateWithASandboxSecretWithoutSecretScopeIs403(t *testing.T) {
	s := seed(t)

	body := `{"image":"alpine:3.20","sandbox_secrets":[{"name":"AGENT_KEY","value":"sk_synthetic_0001","destinations":["api.example.com"]}]}`
	status, got := sendScoped(t, s, "sandbox:read,sandbox:write,exec", body)
	if status != http.StatusForbidden {
		t.Fatalf("POST answered %d %v, want 403", status, got)
	}
	assertForbidden(t, got, "secret:*")
	if s.verbs.created.Image != "" {
		t.Fatalf("Create ran on a refused request: %+v", s.verbs.created)
	}

	if status, got := sendScoped(t, s, "sandbox:write,secret:*", body); status != http.StatusCreated {
		t.Fatalf("POST with secret:* answered %d %v, want 201", status, got)
	}
	if len(s.verbs.created.SandboxSecrets) != 1 || s.verbs.created.SandboxSecrets[0].Value != "sk_synthetic_0001" {
		t.Errorf("the service got %+v, want the one sandbox secret with its value", s.verbs.created.SandboxSecrets)
	}
}

// The front stamps every request it forwards, so a stamped create is a remote one and its pull runs guarded.
func TestARemoteCreateReachesTheLifecycleGuarded(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "sandbox:write", `{"image":"alpine:3.20"}`)
	if status != http.StatusCreated || !s.verbs.guarded {
		t.Errorf("POST answered %d %v with guarded %v, want 201 and a guarded create", status, got, s.verbs.guarded)
	}
}

func TestALocalCreateReachesTheLifecycleUnguarded(t *testing.T) {
	s := seed(t)

	status, got := sendScoped(t, s, "", `{"image":"alpine:3.20"}`)
	if status != http.StatusCreated || s.verbs.guarded {
		t.Errorf("POST answered %d %v with guarded %v, want 201 and an unguarded create", status, got, s.verbs.guarded)
	}
}

func TestARegistryTheDaemonDoesNotAllowIs403(t *testing.T) {
	s := seed(t)
	s.verbs.err = &image.RegistryNotAllowedError{Ref: "ghcr.io/org/app:1", Registry: "ghcr.io"}

	status, got := sendScoped(t, s, "sandbox:write", `{"image":"ghcr.io/org/app:1"}`)
	if status != http.StatusForbidden {
		t.Fatalf("POST answered %d %v, want 403", status, got)
	}
	assertForbidden(t, got, "--allowed-registry ghcr.io")
}
