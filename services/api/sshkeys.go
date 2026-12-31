package api

import (
	"context"

	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sshkey"
)

type sshKeysResponse struct {
	SSHKeys []sandbox.SSHKeyView `json:"ssh_keys"`
	Next    *string              `json:"next"`
	// Warnings names the key files the daemon could not read, beside the ones it could.
	Warnings []string `json:"warnings,omitempty"`
}

type sshKeyPath struct {
	Name string `path:"name" doc:"The ssh key name."`
}

type createSSHKeyInput struct {
	Body sandbox.CreateSSHKeyRequest
}

type sshKeyBody[B any] struct {
	Name string `path:"name" doc:"The ssh key name."`
	Body B
}

type removeSSHKeyInput struct {
	Name  string `path:"name" doc:"The ssh key name."`
	Force bool   `query:"force" doc:"Remove the key even when a sandbox still holds it, and end the connections made with it."`
}

type sshHostBody struct {
	Body sandbox.SSHHostRequest
}

type sshGrantPath struct {
	ID   string `path:"id" doc:"The sandbox id or name."`
	Name string `path:"name" doc:"The ssh key name."`
}

// listSSHKeys answers with public halves and servers. No route answers with a private one.
func (h *Handler) listSSHKeys(_ context.Context, in *pageInput) (*reply[sshKeysResponse], error) {
	q, err := paged(in.Limit, in.Cursor, sshkey.ValidName)
	if err != nil {
		return nil, fail(err)
	}

	keys, unreadable := h.stores.SSHKeys()
	warnings, err := partial[*sshkey.UnreadableError](unreadable, h.warning)
	if err != nil {
		return nil, fail(err)
	}

	keys, next := page(keys, q, func(k sandbox.SSHKeyView) string { return k.Name })
	for i := range keys {
		keys[i] = listedKey(keys[i])
	}

	return answer(sshKeysResponse{SSHKeys: keys, Next: next, Warnings: warnings}, nil)
}

// listedKey answers a key with no servers and no holders as [], as the spec promises.
func listedKey(key sandbox.SSHKeyView) sandbox.SSHKeyView {
	key.Servers = listOf(key.Servers)
	key.Sandboxes = listOf(key.Sandboxes)

	return key
}

func sshKeyReply(key sandbox.SSHKeyView, err error) (*reply[sandbox.SSHKeyView], error) {
	return answer(listedKey(key), err)
}

func (h *Handler) getSSHKey(_ context.Context, in *sshKeyPath) (*reply[sandbox.SSHKeyView], error) {
	return sshKeyReply(h.stores.SSHKey(in.Name))
}

func (h *Handler) createSSHKey(_ context.Context, in *createSSHKeyInput) (*reply[sandbox.SSHKeyView], error) {
	return sshKeyReply(h.stores.CreateSSHKey(in.Body.Name))
}

func (h *Handler) putSSHKey(ctx context.Context, in *sshKeyBody[sandbox.SSHKeyRequest]) (*reply[sandbox.SSHKeyView], error) {
	return sshKeyReply(h.stores.SetSSHKey(ctx, in.Name, in.Body))
}

func (h *Handler) removeSSHKey(ctx context.Context, in *removeSSHKeyInput) (*struct{}, error) {
	return done(h.stores.RemoveSSHKey(ctx, in.Name, in.Force))
}

func (h *Handler) allowSSHServer(ctx context.Context, in *sshKeyBody[sandbox.SSHServerRequest]) (*reply[sandbox.SSHKeyView], error) {
	return sshKeyReply(h.stores.AllowSSHServer(ctx, in.Name, in.Body))
}

func (h *Handler) disallowSSHServer(ctx context.Context, in *sshKeyBody[sandbox.SSHLogin]) (*reply[sandbox.SSHKeyView], error) {
	return sshKeyReply(h.stores.DisallowSSHServer(ctx, in.Name, in.Body))
}

func (h *Handler) scanSSHHost(ctx context.Context, in *sshHostBody) (*reply[sandbox.SSHHostKey], error) {
	return answer(h.stores.ScanSSHHost(ctx, in.Body))
}

func (h *Handler) grantSSHKey(ctx context.Context, in *sshGrantPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.GrantSSHKey(ctx, in.ID, in.Name))
}

func (h *Handler) ungrantSSHKey(ctx context.Context, in *sshGrantPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.UngrantSSHKey(ctx, in.ID, in.Name))
}
