package client

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/presmihaylov/shard/services/sandbox"
)

// VPN is a VPN without what it signs in with, its state and the sandboxes that hold it.
type VPN = sandbox.VPNView

// VPNsResult is what vpn list prints: the VPNs the daemon read, beside the files it could not.
type VPNsResult struct {
	VPNs     []VPN    `json:"vpns"`
	Warnings []string `json:"warnings,omitempty"`
}

// vpnJoinTimeout covers a tailnet that takes its time to let a device in, on top of the call itself.
const vpnJoinTimeout = time.Minute

func (c *Client) ListVPNs(ctx context.Context) (VPNsResult, error) {
	var out VPNsResult
	if err := c.call(ctx, http.MethodGet, "/v0/vpns", nil, &out, c.Timeout); err != nil {
		return VPNsResult{}, err
	}

	return out, nil
}

func (c *Client) VPN(ctx context.Context, name string) (VPN, error) {
	var out VPN
	if err := c.call(ctx, http.MethodGet, "/v0/vpns/"+url.PathEscape(name), nil, &out, c.Timeout); err != nil {
		return VPN{}, err
	}

	return out, nil
}

// SetVPN is the one call that carries what a VPN signs in with. Nothing on either side logs it or answers with it.
func (c *Client) SetVPN(ctx context.Context, name string, req sandbox.VPNRequest) (VPN, error) {
	var out VPN
	if err := c.call(ctx, http.MethodPut, "/v0/vpns/"+url.PathEscape(name), req, &out, c.Timeout+vpnJoinTimeout); err != nil {
		return VPN{}, err
	}

	return out, nil
}

// SetVPNOwner groups the VPN with the others of its owner; an empty one takes it out.
func (c *Client) SetVPNOwner(ctx context.Context, name, owner string) (VPN, error) {
	var out VPN
	if err := c.call(ctx, http.MethodPut, "/v0/vpns/"+url.PathEscape(name)+"/owner", sandbox.VPNOwnerRequest{Owner: owner}, &out, c.Timeout); err != nil {
		return VPN{}, err
	}

	return out, nil
}

func (c *Client) RemoveVPN(ctx context.Context, name string, force bool) error {
	path := "/v0/vpns/" + url.PathEscape(name)
	if force {
		path += "?force=true"
	}

	return c.call(ctx, http.MethodDelete, path, nil, nil, c.Timeout)
}

// GrantVPN lets a sandbox use a stored VPN at once, running or not.
func (c *Client) GrantVPN(ctx context.Context, ref, name string) (Sandbox, error) {
	return c.vpnGrant(ctx, http.MethodPut, ref, name)
}

// UngrantVPN takes the VPN off the sandbox and ends the connections it has open through it.
func (c *Client) UngrantVPN(ctx context.Context, ref, name string) (Sandbox, error) {
	return c.vpnGrant(ctx, http.MethodDelete, ref, name)
}

func (c *Client) vpnGrant(ctx context.Context, method, ref, name string) (Sandbox, error) {
	path := "/v0/sandboxes/" + url.PathEscape(ref) + "/vpns/" + url.PathEscape(name)

	var out Sandbox
	if err := c.call(ctx, method, path, nil, &out, c.Timeout); err != nil {
		return Sandbox{}, missing(ref, err)
	}

	return out, nil
}
