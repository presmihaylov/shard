package api

import (
	"context"

	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/vpn"
)

type vpnsResponse struct {
	VPNs []sandbox.VPNView `json:"vpns"`
	Next *string           `json:"next"`
	// Warnings names the vpn files the daemon could not read, beside the ones it could.
	Warnings []string `json:"warnings,omitempty"`
}

type vpnPath struct {
	Name string `path:"name" doc:"The vpn name."`
}

type putVPNInput struct {
	Name string `path:"name" doc:"The vpn name."`
	Body sandbox.VPNRequest
}

type putVPNOwnerInput struct {
	Name string `path:"name" doc:"The vpn name."`
	Body sandbox.VPNOwnerRequest
}

type removeVPNInput struct {
	Name  string `path:"name" doc:"The vpn name."`
	Force bool   `query:"force" doc:"Remove the vpn even when a sandbox still holds it, and end the connections open through it."`
}

type vpnGrantPath struct {
	ID   string `path:"id" doc:"The sandbox id or name."`
	Name string `path:"name" doc:"The vpn name."`
}

// listVPNs answers with states and ranges. No route answers with a config or an auth key.
func (h *Handler) listVPNs(_ context.Context, in *pageInput) (*reply[vpnsResponse], error) {
	q, err := paged(in.Limit, in.Cursor, vpn.ValidName)
	if err != nil {
		return nil, fail(err)
	}

	vpns, unreadable := h.stores.VPNs()
	warnings, err := partial[*vpn.UnreadableError](unreadable, h.warning)
	if err != nil {
		return nil, fail(err)
	}

	vpns, next := page(vpns, q, func(v sandbox.VPNView) string { return v.Name })
	for i := range vpns {
		vpns[i] = listedVPN(vpns[i])
	}

	return answer(vpnsResponse{VPNs: vpns, Next: next, Warnings: warnings}, nil)
}

// listedVPN answers a vpn with nothing behind it and no holders as [], as the spec promises.
func listedVPN(v sandbox.VPNView) sandbox.VPNView {
	v.Routes = listOf(v.Routes)
	v.Identity.Addresses = listOf(v.Identity.Addresses)
	v.Domains = listOf(v.Domains)
	v.Sandboxes = listOf(v.Sandboxes)

	return v
}

func vpnReply(v sandbox.VPNView, err error) (*reply[sandbox.VPNView], error) {
	return answer(listedVPN(v), err)
}

func (h *Handler) getVPN(_ context.Context, in *vpnPath) (*reply[sandbox.VPNView], error) {
	return vpnReply(h.stores.VPN(in.Name))
}

func (h *Handler) putVPN(ctx context.Context, in *putVPNInput) (*reply[sandbox.VPNView], error) {
	return vpnReply(h.stores.SetVPN(ctx, in.Name, in.Body))
}

func (h *Handler) putVPNOwner(_ context.Context, in *putVPNOwnerInput) (*reply[sandbox.VPNView], error) {
	return vpnReply(h.stores.SetVPNOwner(in.Name, in.Body.Owner))
}

func (h *Handler) removeVPN(ctx context.Context, in *removeVPNInput) (*struct{}, error) {
	return done(h.stores.RemoveVPN(ctx, in.Name, in.Force))
}

func (h *Handler) grantVPN(ctx context.Context, in *vpnGrantPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.GrantVPN(ctx, in.ID, in.Name))
}

func (h *Handler) ungrantVPN(ctx context.Context, in *vpnGrantPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.UngrantVPN(ctx, in.ID, in.Name))
}
