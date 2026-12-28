package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/sandboxtoken"
)

// The front stamps these beside ScopesHeader, and strips every X-Shard- header a client sent.
const (
	// ParentHeader is the front's sealed name of the ledger token behind a request, which its sandbox tokens record.
	ParentHeader = "X-Shard-Token"
	// ParentExpiresHeader is that token's expiry in Unix seconds, absent when it has none.
	ParentExpiresHeader = "X-Shard-Token-Expires"
	// LimitHeader is the id of the sandbox token behind a request, whose sandboxes bound it.
	LimitHeader = "X-Shard-Token-Limit"
)

const (
	// maxTokenLife is the longest a sandbox token lasts, in seconds, which the tag on CreateTokenRequest repeats.
	maxTokenLife = 30 * 24 * 60 * 60
	// maxTokenSandboxes is the most sandboxes one token names, which the tag on CreateTokenRequest repeats.
	maxTokenSandboxes = 100
)

// Reach is what a sandbox token gets of a route; the zero value is nothing, so a new route starts refused.
type Reach string

const (
	ReachNone    Reach = ""
	ReachSandbox Reach = "sandbox"
	ReachAll     Reach = "all"
)

// reachExtension names a route's Reach in the spec, which is also where checkReach reads it.
const reachExtension = "x-shard-sandbox-token"

// reachError is a sandbox token outside what it is limited to; it reads the same for a sandbox that exists and one that does not.
type reachError struct {
	text string
}

func (e *reachError) Error() string { return e.text }

func (e *reachError) Public() string { return e.text }

type limitKey struct{}

// limitOf is the sandbox token behind a request, if one is.
func limitOf(ctx context.Context) (sandboxtoken.Token, bool) {
	token, limited := ctx.Value(limitKey{}).(sandboxtoken.Token)

	return token, limited
}

// checkReach is the one place a sandbox token's limit is enforced, before any handler of a public route runs.
func (h *Handler) checkReach(r *http.Request, declared any) (*http.Request, error) {
	ids, limited := r.Header[http.CanonicalHeaderKey(LimitHeader)]
	if !limited {
		return r, nil
	}
	if len(ids) != 1 || h.tokens == nil {
		return r, &reachError{"the token is limited to given sandboxes, and this daemon does not know which"}
	}

	token, err := h.tokens.Get(ids[0])
	if errors.Is(err, sandboxtoken.ErrNotFound) {
		return r, &reachError{"the token expired or was revoked"}
	}
	if err != nil {
		return r, err
	}
	r = r.WithContext(context.WithValue(r.Context(), limitKey{}, token))

	switch declared {
	case ReachAll:
		return r, nil
	case ReachSandbox:
		return r, h.reachSandbox(token, r.PathValue("id"))
	default:
		return r, &reachError{"the token is limited to given sandboxes, and this route reaches past one sandbox"}
	}
}

// reachSandbox takes the id alone, since a name may move to another sandbox between this check and the handler.
func (h *Handler) reachSandbox(token sandboxtoken.Token, id string) error {
	refused := &reachError{"the token is not for this sandbox: use the id of a sandbox it was made for, and not a name"}
	if !slices.ContainsFunc(token.Sandboxes, func(sb sandboxtoken.Sandbox) bool { return sb.ID == id }) {
		return refused
	}

	resolved, err := h.repo.Resolve(id)
	if errors.Is(err, sandboxstate.ErrNotFound) {
		return refused
	}
	if err != nil {
		return err
	}
	if resolved != id {
		return refused
	}

	sb, err := h.repo.Get(id)
	if errors.Is(err, sandboxstate.ErrNotFound) {
		return refused
	}
	if err != nil {
		return err
	}
	if !token.Reaches(sb) {
		return refused
	}

	return nil
}

// CreateTokenRequest asks for a token that is never more than the one that asks.
type CreateTokenRequest struct {
	Scopes               []string `json:"scopes" minItems:"1" maxItems:"20" doc:"The scopes of the new token. The token that makes it must carry each one, and token:write is refused."`
	Sandboxes            []string `json:"sandboxes" minItems:"1" maxItems:"100" doc:"The ids or names of the sandboxes the new token reaches, all of which must exist."`
	ExpiresInSeconds     int64    `json:"expires_in_seconds" minimum:"1" maximum:"2592000" doc:"How long the new token lasts, which ends its open connections too. It cannot go past the expiry of the token that makes it."`
	ConnectWithinSeconds int64    `json:"connect_within_seconds,omitempty" minimum:"1" maximum:"2592000" doc:"How long the new token can open connections. An open connection stays until the token expires. Absent is as long as the token lasts."`
	SingleUse            bool     `json:"single_use,omitempty" doc:"Let the token make one request, whatever the answer. A connection that request upgraded stays open until the token expires."`
}

// CreatedToken is a new token, whose value no later request answers.
type CreatedToken struct {
	ID            string     `json:"id" doc:"The id that revokes the token. It is not a secret."`
	Token         string     `json:"token" doc:"The bearer token. This answer is the only one that carries it."`
	Scopes        []string   `json:"scopes"`
	Sandboxes     []string   `json:"sandboxes" doc:"The ids of the sandboxes the token reaches; its requests name them by id."`
	ExpiresAt     time.Time  `json:"expires_at"`
	ConnectBefore *time.Time `json:"connect_before" doc:"When the token stops opening connections; null is expires_at."`
	SingleUse     bool       `json:"single_use"`
}

type tokenPath struct {
	ID string `path:"id" doc:"The token id from the create response."`
}

func describeCreateToken(_ huma.Registry, op *huma.Operation) {
	op.Description = "The new token cannot carry a scope its parent, the token that makes it, lacks, or expire after it. It reaches its sandboxes by id, never by name, and cannot create tokens. It ends when it expires, when it is revoked, or when its parent expires or is revoked. If one of its sandboxes is removed, it does not reach a later sandbox that gets the same id. A parent can have 1024 tokens that can still connect and can make 10 a second; past either limit the answer is 429 token_limit. The daemon socket takes no token, so there the answer is 403."
}

func describeRevokeToken(_ huma.Registry, op *huma.Operation) {
	op.Description = "Ends the token and, within about a second, its open connections. This takes at most 16 seconds when the daemon is slow to answer. Only 204 or 404 means the token is gone, so repeat a call that got no answer. A token can revoke the tokens it made, and a token with the * scope can revoke any token made over the API. Any other id answers 404, including the id of a token made with shard tokens mint."
}

// parent is the ledger token behind a request, which only the front names.
type parent struct {
	sealed  string
	scopes  []string
	expires time.Time
}

type parentKey struct{}

// stampedParent reads the token the front stamped, and answers none for a request on the socket itself.
func stampedParent(header http.Header) (parent, bool) {
	sealed := header.Get(ParentHeader)
	scopes, stamped := stampedScopes(header)
	if sealed == "" || !stamped {
		return parent{}, false
	}

	p := parent{sealed: sealed, scopes: scopes}
	raw := header.Get(ParentExpiresHeader)
	if raw == "" {
		return p, true
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	// An expiry that does not read must not pass for a token that never expires.
	if err != nil {
		return parent{}, false
	}
	p.expires = time.Unix(seconds, 0)

	return p, true
}

// minting is the token behind a request that makes or revokes tokens.
func (h *Handler) minting(ctx context.Context) (parent, error) {
	if h.tokens == nil {
		return parent{}, models.ErrUnsupported
	}
	p, ok := ctx.Value(parentKey{}).(parent)
	if !ok {
		return parent{}, &reachError{"this route needs a token made with shard tokens mint, over shard serve; the socket takes none"}
	}

	return p, nil
}

func (h *Handler) createToken(ctx context.Context, in *bodyRequest[CreateTokenRequest]) (*reply[CreatedToken], error) {
	p, err := h.minting(ctx)
	if err != nil {
		return nil, fail(err)
	}

	token, err := h.childOf(p, in.Body, time.Now())
	if err != nil {
		return nil, fail(err)
	}

	token, value, err := h.tokens.Mint(token)
	if err != nil {
		return nil, fail(err)
	}

	ids := make([]string, 0, len(token.Sandboxes))
	for _, sb := range token.Sandboxes {
		ids = append(ids, sb.ID)
	}

	return answer(CreatedToken{ID: token.ID, Token: value, Scopes: token.Scopes, Sandboxes: ids, ExpiresAt: token.ExpiresAt, ConnectBefore: token.ConnectBefore, SingleUse: token.SingleUse}, nil)
}

// childOf is the token req describes, or the refusal of what p itself does not have.
func (h *Handler) childOf(p parent, req CreateTokenRequest, now time.Time) (sandboxtoken.Token, error) {
	scopes, err := childScopes(p.scopes, req.Scopes)
	if err != nil {
		return sandboxtoken.Token{}, err
	}

	if req.ExpiresInSeconds < 1 || req.ExpiresInSeconds > maxTokenLife {
		return sandboxtoken.Token{}, invalidToken("expires_in_seconds is 1 to %d", maxTokenLife)
	}
	expires := now.Add(time.Duration(req.ExpiresInSeconds) * time.Second).UTC().Truncate(time.Millisecond)
	if !p.expires.IsZero() && expires.After(p.expires) {
		return sandboxtoken.Token{}, invalidToken("the token would outlast the one that makes it, which expires at %s", p.expires.UTC().Format(time.RFC3339))
	}

	token := sandboxtoken.Token{Parent: p.sealed, Scopes: scopes, ExpiresAt: expires, SingleUse: req.SingleUse}
	if req.ConnectWithinSeconds < 0 || req.ConnectWithinSeconds > req.ExpiresInSeconds {
		return sandboxtoken.Token{}, invalidToken("connect_within_seconds is 1 to expires_in_seconds")
	}
	if req.ConnectWithinSeconds > 0 {
		before := now.Add(time.Duration(req.ConnectWithinSeconds) * time.Second).UTC().Truncate(time.Millisecond)
		token.ConnectBefore = &before
	}

	token.Sandboxes, err = h.namedSandboxes(req.Sandboxes)

	return token, err
}

func childScopes(held, asked []string) ([]string, error) {
	if len(asked) == 0 {
		return nil, invalidToken("scopes names no scope")
	}

	scopes := slices.Compact(slices.Sorted(slices.Values(asked)))
	for _, s := range scopes {
		if !slices.ContainsFunc(models.Scopes, func(known models.Scope) bool { return known.Name == s }) {
			return nil, invalidToken("unknown scope %q: GET /v0/scopes lists them", s)
		}
		if Scope(s) == TokenWrite {
			return nil, &reachError{"a token limited to sandboxes makes no tokens, so it cannot carry token:write"}
		}
		if !scopesCover(held, Scope(s)) {
			return nil, &reachError{fmt.Sprintf("the token does not carry the %q scope, so it cannot give it", s)}
		}
	}

	return scopes, nil
}

func (h *Handler) namedSandboxes(refs []string) ([]sandboxtoken.Sandbox, error) {
	if len(refs) == 0 || len(refs) > maxTokenSandboxes {
		return nil, invalidToken("sandboxes names 1 to %d sandboxes", maxTokenSandboxes)
	}

	named := make([]sandboxtoken.Sandbox, 0, len(refs))
	for _, ref := range refs {
		id, err := h.repo.Resolve(ref)
		if err != nil {
			return nil, err
		}
		sb, err := h.repo.Get(id)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(named, func(have sandboxtoken.Sandbox) bool { return have.ID == sb.ID }) {
			continue
		}
		named = append(named, sandboxtoken.Sandbox{ID: sb.ID, CreatedAt: sb.CreatedAt})
	}

	return named, nil
}

func invalidToken(format string, args ...any) error {
	return &sandbox.RequestError{Err: fmt.Errorf(format, args...)}
}

func (h *Handler) revokeToken(ctx context.Context, in *tokenPath) (*struct{}, error) {
	p, err := h.minting(ctx)
	if err != nil {
		return nil, fail(err)
	}

	if scopesCover(p.scopes, models.ScopeAll) {
		return done(h.tokens.RevokeAny(in.ID))
	}

	return done(h.tokens.Revoke(p.sealed, in.ID))
}

// UseTokenRequest is how the front spends a connection of the token whose value has this hash.
type UseTokenRequest struct {
	Hash string `json:"hash"`
}

// UsedToken is what the front checks before it forwards the request: the parent against its ledger, and the scopes.
type UsedToken struct {
	ID        string    `json:"id"`
	Parent    string    `json:"parent"`
	Scopes    []string  `json:"scopes"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (h *Handler) useToken(w http.ResponseWriter, r *http.Request) {
	var req UseTokenRequest
	if err := h.decodeForTokens(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	token, err := h.tokens.Use(req.Hash)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, http.StatusOK, UsedToken{ID: token.ID, Parent: token.Parent, Scopes: token.Scopes, ExpiresAt: token.ExpiresAt})
}

// LiveTokens is the ids the front asks about, and the ones of them that still hold.
type LiveTokens struct {
	IDs []string `json:"ids"`
}

func (h *Handler) liveTokens(w http.ResponseWriter, r *http.Request) {
	var req LiveTokens
	if err := h.decodeForTokens(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, http.StatusOK, LiveTokens{IDs: h.tokens.Live(req.IDs)})
}

func (h *Handler) decodeForTokens(w http.ResponseWriter, r *http.Request, out any) error {
	if h.tokens == nil {
		return models.ErrUnsupported
	}

	return decode(w, r, out)
}
