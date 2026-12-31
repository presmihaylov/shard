package api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sshkey"
)

func (f *fakeStores) key(name string) (sandbox.SSHKeyView, error) {
	f.name = name
	if f.err != nil {
		return sandbox.SSHKeyView{}, f.err
	}

	return sandbox.SSHKeyView{SSHKey: models.SSHKey{Name: name, PublicKey: "ssh-ed25519 AAAA " + name}}, nil
}

func (f *fakeStores) SSHKeys() ([]sandbox.SSHKeyView, error) {
	view, err := f.key("web")

	return []sandbox.SSHKeyView{view}, err
}

func (f *fakeStores) SSHKey(name string) (sandbox.SSHKeyView, error)       { return f.key(name) }
func (f *fakeStores) CreateSSHKey(name string) (sandbox.SSHKeyView, error) { return f.key(name) }

func (f *fakeStores) SetSSHKey(_ context.Context, name string, req sandbox.SSHKeyRequest) (sandbox.SSHKeyView, error) {
	f.value, f.force = req.PrivateKey, req.Force

	return f.key(name)
}

func (f *fakeStores) RemoveSSHKey(_ context.Context, name string, force bool) error {
	f.name, f.force = name, force

	return f.err
}

func (f *fakeStores) AllowSSHServer(_ context.Context, name string, req sandbox.SSHServerRequest) (sandbox.SSHKeyView, error) {
	f.value = req.User + "@" + req.Host + " " + req.HostKey

	return f.key(name)
}

func (f *fakeStores) DisallowSSHServer(_ context.Context, name string, req sandbox.SSHLogin) (sandbox.SSHKeyView, error) {
	f.value = req.User + "@" + req.Host

	return f.key(name)
}

func (f *fakeStores) ScanSSHHost(_ context.Context, req sandbox.SSHHostRequest) (sandbox.SSHHostKey, error) {
	f.name = req.Host

	return sandbox.SSHHostKey{HostKey: "ssh-ed25519 AAAA", Fingerprint: "SHA256:x"}, f.err
}

func sendTo(t *testing.T, s seeded, method, path, body string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, s.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(got)
}

// A key opens servers, so a create that names one needs the scope a secret does.
func TestACreateWithAnSSHKeyNeedsTheSecretScope(t *testing.T) {
	s := seed(t)
	body := `{"image":"alpine:3.20","ssh_keys":["web"]}`
	_, got := sendScoped(t, s, "sandbox:write", body)
	assertForbidden(t, got, "secret:*")
	if status, got := sendScoped(t, s, "sandbox:write,secret:*", body); status != http.StatusCreated {
		t.Fatalf("with secret:* it answered %d %v, want 201", status, got)
	}
}

func TestTheSSHKeyRoutesReachTheirVerbs(t *testing.T) {
	for _, tc := range []struct {
		method, path, body string
		status             int
		name, value        string
	}{
		{"POST", "/v0/ssh-keys", `{"name":"web"}`, http.StatusCreated, "web", ""},
		{"GET", "/v0/ssh-keys/web", "", http.StatusOK, "web", ""},
		{"PUT", "/v0/ssh-keys/web", `{"private_key":"PEM"}`, http.StatusOK, "web", "PEM"},
		{"PUT", "/v0/ssh-keys/web/servers", `{"user":"deploy","host":"a.dev","host_key":"SHA256:x"}`, http.StatusOK, "web", "deploy@a.dev SHA256:x"},
		{"DELETE", "/v0/ssh-keys/web/servers", `{"user":"deploy","host":"a.dev"}`, http.StatusOK, "web", "deploy@a.dev"},
		{"DELETE", "/v0/ssh-keys/web?force=true", "", http.StatusNoContent, "web", ""},
		{"POST", "/v0/ssh-host-keys/scan", `{"host":"a.dev"}`, http.StatusOK, "a.dev", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			s := seed(t)
			status, _ := sendTo(t, s, tc.method, tc.path, tc.body)
			if status != tc.status || s.stores.name != tc.name || s.stores.value != tc.value {
				t.Errorf("answered %d for %q %q, want %d for %q %q", status, s.stores.name, s.stores.value, tc.status, tc.name, tc.value)
			}
		})
	}
}

func TestAnSSHFailureAnswersItsOwnCode(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   models.Code
	}{
		{&sshproxy.UnreachableError{Host: "a.dev"}, http.StatusUnprocessableEntity, models.CodeSSHUnreachable},
		{&sshproxy.HostKeyError{Host: "a.dev", Want: "SHA256:x"}, http.StatusUnprocessableEntity, models.CodeSSHHostKeyMismatch},
		{&sandbox.CauseError{Text: "nothing changed", Err: &sshproxy.RefusedError{Host: "a.dev", User: "deploy"}}, http.StatusUnprocessableEntity, models.CodeSSHLoginRefused},
		{sshkey.ErrNotFound, http.StatusNotFound, models.CodeNotFound},
		{sshkey.ErrExists, http.StatusConflict, models.CodeNameTaken},
	} {
		s := seed(t)
		s.stores.err = tc.err
		status, got := sendTo(t, s, http.MethodPut, "/v0/ssh-keys/web/servers", `{"user":"deploy","host":"a.dev","host_key":"SHA256:x"}`)
		if status != tc.status || !strings.Contains(got, `"`+string(tc.code)+`"`) {
			t.Errorf("%v answered %d %s, want %d %s", tc.err, status, got, tc.status, tc.code)
		}
	}
}
