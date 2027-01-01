package api_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/vpn"
)

func (f *fakeStores) vpn(name string) (sandbox.VPNView, error) {
	f.name = name
	if f.err != nil {
		return sandbox.VPNView{}, f.err
	}

	return sandbox.VPNView{VPN: models.VPN{Name: name, Type: models.VPNWireGuard}, Status: "connected"}, nil
}

func (f *fakeStores) VPNs() ([]sandbox.VPNView, error) {
	view, err := f.vpn("office")

	return []sandbox.VPNView{view}, err
}

func (f *fakeStores) VPN(name string) (sandbox.VPNView, error) { return f.vpn(name) }

func (f *fakeStores) SetVPN(_ context.Context, name string, req sandbox.VPNRequest) (sandbox.VPNView, error) {
	f.value = req.Config + req.AuthKey

	return f.vpn(name)
}

func (f *fakeStores) SetVPNOwner(name, owner string) (sandbox.VPNView, error) {
	f.value = owner

	return f.vpn(name)
}

func (f *fakeStores) RemoveVPN(_ context.Context, name string, force bool) error {
	f.name, f.force = name, force

	return f.err
}

func TestTheVPNRoutesReachTheirVerbsAndAnswerNoSecret(t *testing.T) {
	for _, tc := range []struct {
		method, path, body string
		status             int
		value              string
	}{
		{"GET", "/v0/vpns/office", "", http.StatusOK, ""},
		{"PUT", "/v0/vpns/office", `{"type":"wireguard","config":"hidden"}`, http.StatusOK, "hidden"},
		{"PUT", "/v0/vpns/office", `{"type":"tailscale","auth_key":"hidden"}`, http.StatusOK, "hidden"},
		{"PUT", "/v0/vpns/office/owner", `{"owner":"acme"}`, http.StatusOK, "acme"},
		{"DELETE", "/v0/vpns/office?force=true", "", http.StatusNoContent, ""},
	} {
		s := seed(t)
		status, got := sendTo(t, s, tc.method, tc.path, tc.body)
		if status != tc.status || s.stores.name != "office" || s.stores.value != tc.value {
			t.Errorf("%s %s answered %d for %q %q, want %d", tc.method, tc.path, status, s.stores.name, s.stores.value, tc.status)
		}
		if strings.Contains(got, "hidden") {
			t.Errorf("%s %s answered the secret: %s", tc.method, tc.path, got)
		}
	}
}

// The daemon would send requests from the host's own network to whatever a control server's address names.
func TestAVPNTakesNoControlServer(t *testing.T) {
	s := seed(t)
	status, got := sendTo(t, s, http.MethodPut, "/v0/vpns/office", `{"type":"tailscale","auth_key":"x","control_url":"http://10.0.0.1"}`)
	if status != http.StatusBadRequest || s.stores.name != "" {
		t.Errorf("a control_url answered %d %s", status, got)
	}
}

func TestACreateWithAVPNNeedsTheSecretScope(t *testing.T) {
	s := seed(t)
	body := `{"image":"alpine:3.20","vpns":["office"]}`
	_, got := sendScoped(t, s, "sandbox:write", body)
	assertForbidden(t, got, "secret:*")
}

func TestAVPNRefusalAnswersItsOwnCode(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   models.Code
	}{
		{&vpn.KeyInUseError{}, http.StatusConflict, models.CodeVPNKeyInUse},
		{&vpn.JoinError{Reason: "invalid key"}, http.StatusUnprocessableEntity, models.CodeVPNJoinFailed},
		{&sandbox.VPNOverlapError{Err: errors.New("overlap")}, http.StatusConflict, models.CodeVPNOverlap},
		{&vpn.LimitError{Err: tunnel.TooMany("peers", tunnel.MaxPeers)}, http.StatusUnprocessableEntity, models.CodeVPNLimit},
		{&vpn.HostFullError{}, http.StatusConflict, models.CodeVPNHostFull},
		{vpn.ErrNotFound, http.StatusNotFound, models.CodeNotFound},
	} {
		s := seed(t)
		s.stores.err = tc.err
		status, got := sendTo(t, s, http.MethodPut, "/v0/vpns/office", `{"type":"wireguard","config":"x"}`)
		if status != tc.status || !strings.Contains(got, `"`+string(tc.code)+`"`) {
			t.Errorf("%v answered %d %s, want %d %s", tc.err, status, got, tc.status, tc.code)
		}
	}
}
