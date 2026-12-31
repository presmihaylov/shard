package client

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/presmihaylov/shard/services/sandbox"
)

// SSHKey is a key without its private half, its servers and the sandboxes that hold it.
type SSHKey = sandbox.SSHKeyView

// SSHHostKey is what a server proved itself with.
type SSHHostKey = sandbox.SSHHostKey

// SSHKeysResult is what ssh-key list prints: the keys the daemon read, beside the files it could not.
type SSHKeysResult struct {
	SSHKeys  []SSHKey `json:"ssh_keys"`
	Warnings []string `json:"warnings,omitempty"`
}

// sshLoginTimeout covers a login to a server that answers slowly, on top of the call itself.
const sshLoginTimeout = time.Minute

func (c *Client) sshKey(ctx context.Context, method, path string, body any, timeout time.Duration) (SSHKey, error) {
	var out SSHKey
	if err := c.call(ctx, method, "/v0/ssh-keys/"+path, body, &out, timeout); err != nil {
		return SSHKey{}, err
	}

	return out, nil
}

func (c *Client) ListSSHKeys(ctx context.Context) (SSHKeysResult, error) {
	var out SSHKeysResult
	if err := c.call(ctx, http.MethodGet, "/v0/ssh-keys", nil, &out, c.Timeout); err != nil {
		return SSHKeysResult{}, err
	}

	return out, nil
}

func (c *Client) SSHKey(ctx context.Context, name string) (SSHKey, error) {
	return c.sshKey(ctx, http.MethodGet, url.PathEscape(name), nil, c.Timeout)
}

// CreateSSHKey makes a key on the host; its private half never leaves it.
func (c *Client) CreateSSHKey(ctx context.Context, name string) (SSHKey, error) {
	var out SSHKey
	if err := c.call(ctx, http.MethodPost, "/v0/ssh-keys", sandbox.CreateSSHKeyRequest{Name: name}, &out, c.Timeout); err != nil {
		return SSHKey{}, err
	}

	return out, nil
}

// SetSSHKey is the one call that carries a private key. Nothing on either side logs it or answers with it.
func (c *Client) SetSSHKey(ctx context.Context, name string, req sandbox.SSHKeyRequest) (SSHKey, error) {
	return c.sshKey(ctx, http.MethodPut, url.PathEscape(name), req, c.Timeout+sshLoginTimeout)
}

func (c *Client) RemoveSSHKey(ctx context.Context, name string, force bool) error {
	path := "/v0/ssh-keys/" + url.PathEscape(name)
	if force {
		path += "?force=true"
	}

	return c.call(ctx, http.MethodDelete, path, nil, nil, c.Timeout)
}

// AllowSSHServer logs in with the key and allows the server only when that works.
func (c *Client) AllowSSHServer(ctx context.Context, name string, req sandbox.SSHServerRequest) (SSHKey, error) {
	return c.sshKey(ctx, http.MethodPut, url.PathEscape(name)+"/servers", req, c.Timeout+sshLoginTimeout)
}

func (c *Client) DisallowSSHServer(ctx context.Context, name string, req sandbox.SSHLogin) (SSHKey, error) {
	return c.sshKey(ctx, http.MethodDelete, url.PathEscape(name)+"/servers", req, c.Timeout)
}

// ScanSSHHost asks a server for its host key, from the daemon's side of the network.
func (c *Client) ScanSSHHost(ctx context.Context, req sandbox.SSHHostRequest) (SSHHostKey, error) {
	var out SSHHostKey
	if err := c.call(ctx, http.MethodPost, "/v0/ssh-host-keys/scan", req, &out, c.Timeout+sshLoginTimeout); err != nil {
		return SSHHostKey{}, err
	}

	return out, nil
}
