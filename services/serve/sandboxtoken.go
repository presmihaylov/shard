package serve

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/sandboxtoken"
)

const (
	// daemonAnswerTimeout bounds each question about sandbox tokens, dial and answer together, which the daemon answers from memory.
	daemonAnswerTimeout = 5 * time.Second
	// liveAttempts is how often a tick asks before it cuts. A revoke ends access within 16 s at worst: an answer from
	// just before it (5 s), the tick after (1 s) and two attempts (10 s).
	liveAttempts = 2
	// daemonAnswerBytes is well past an answer that names every live connection of the pool.
	daemonAnswerBytes = 1 << 20
	// parentLabel keeps a sealed parent apart from anything else the signing key signs; no JWT holds a colon.
	parentLabel = "shard-token-parent:"

	// sandboxConnections and sandboxConnectionsPerToken cap sandbox tokens apart from ledger tokens, so SSH sessions never fill the backend's share.
	sandboxConnections         = 1024
	sandboxConnectionsPerToken = 128
	// sandboxFDShare is the part of the front's fds the sandbox tokens get, one in this many.
	sandboxFDShare = 4
)

// sealParent names a ledger token for the daemon to record, in a form only this signing key makes, so replacing the key ends its sandbox tokens too.
func sealParent(key []byte, jti string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parentLabel + jti))

	return jti + "." + hex.EncodeToString(mac.Sum(nil))
}

// openParent answers the ledger token a sealed name is of.
func openParent(key []byte, sealed string) (string, bool) {
	jti, _, found := strings.Cut(sealed, ".")

	return jti, found && hmac.Equal([]byte(sealed), []byte(sealParent(key, jti)))
}

// isSandboxToken checks the shape first, so nothing else in the header costs the daemon a question.
func isSandboxToken(token string) bool {
	key, found := strings.CutPrefix(token, sandboxtoken.Prefix)
	if !found {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(key)

	return err == nil && len(raw) == sha256.Size
}

// admitSandboxToken spends one connection of token at the daemon, and keeps the daemon connection that answered for the request itself.
func (s *Server) admitSandboxToken(ctx context.Context, token string) (grant, error) {
	deadline := time.Now().Add(s.answerTimeout)
	upstream, err := s.dialDaemon(ctx, deadline)
	if err != nil {
		return grant{}, err
	}

	g, err := s.useSandboxToken(upstream, deadline, token)
	if err != nil {
		return grant{}, errors.Join(err, upstream.Close())
	}

	return g, nil
}

// useSandboxToken asks on the connection that then carries the request, so an older daemon, which has no such route, never serves one.
func (s *Server) useSandboxToken(upstream net.Conn, deadline time.Time, token string) (grant, error) {
	var used api.UsedToken
	known, err := askDaemon(upstream, deadline, "/v0/tokens/use", api.UseTokenRequest{Hash: sandboxtoken.Hash(token)}, &used)
	if err != nil {
		return grant{}, err
	}
	if !known {
		return grant{}, &unauthorizedError{"the sandbox token is unknown, spent, expired or revoked"}
	}

	jti, sealed := openParent(s.signingKey, used.Parent)
	if !sealed {
		return grant{}, &unauthorizedError{"another signing key made the sandbox token's parent"}
	}
	parent, err := s.honoured(jti)
	if err != nil {
		return grant{}, err
	}
	if statusOf(parent, time.Now()) != StatusActive {
		return grant{}, &unauthorizedError{"the sandbox token's parent expired"}
	}
	// No scope reads as every scope further on, so an answer that lacks what limits the token is refused.
	if used.ID == "" || len(used.Scopes) == 0 || used.ExpiresAt.IsZero() {
		return grant{}, errors.New("the daemon's answer about a sandbox token is incomplete")
	}

	return grant{
		claims: claims{Scopes: used.Scopes, RegisteredClaims: jwt.RegisteredClaims{
			ID:        jti,
			Subject:   parent.Sub + " through the sandbox token " + used.ID,
			ExpiresAt: &jwt.NumericDate{Time: used.ExpiresAt},
		}},
		sandboxToken: used.ID,
		upstream:     upstream,
	}, nil
}

func (s *Server) dialDaemon(ctx context.Context, deadline time.Time) (net.Conn, error) {
	conn, err := (&net.Dialer{Deadline: deadline}).DialContext(ctx, "unix", s.socket)
	if err != nil {
		return nil, fmt.Errorf("dial the daemon socket %s: %w", s.socket, err)
	}

	return conn, nil
}

// askDaemon posts in to a local route and reads the answer into out, leaving conn ready for another request; known is false on a 404.
func askDaemon(conn net.Conn, deadline time.Time, path string, in, out any) (known bool, err error) {
	body, err := json.Marshal(in)
	if err != nil {
		return false, fmt.Errorf("encode the question to %s: %w", path, err)
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return false, fmt.Errorf("set the deadline of %s: %w", path, err)
	}

	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: shard\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", path, len(body))
	if _, err := conn.Write(append([]byte(head), body...)); err != nil {
		return false, fmt.Errorf("ask the daemon %s: %w", path, err)
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		return false, fmt.Errorf("read the answer of %s: %w", path, err)
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, daemonAnswerBytes))
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		return false, fmt.Errorf("read the answer of %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the daemon answered %s with %s", path, resp.Status)
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return false, fmt.Errorf("parse the answer of %s: %w", path, err)
	}
	// Bytes past the answer would be lost to the request that follows on this connection.
	if resp.Close || reader.Buffered() > 0 {
		return false, fmt.Errorf("the daemon's answer to %s left the connection unusable", path)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return false, fmt.Errorf("clear the deadline of %s: %w", path, err)
	}

	return true, nil
}

// liveSandboxTokens asks the daemon which of ids still hold, again when an answer fails, so one slow answer cuts no session.
func (s *Server) liveSandboxTokens(ids []string) (func(string) bool, error) {
	var failed error
	for range liveAttempts {
		live, err := s.askLive(ids, time.Now().Add(s.answerTimeout))
		if err == nil {
			return live, nil
		}
		failed = errors.Join(failed, err)
	}

	return nil, failed
}

func (s *Server) askLive(ids []string, deadline time.Time) (func(string) bool, error) {
	conn, err := s.dialDaemon(context.Background(), deadline)
	if err != nil {
		return nil, err
	}

	var answer api.LiveTokens
	known, err := askDaemon(conn, deadline, "/v0/tokens/live", api.LiveTokens{IDs: ids}, &answer)
	if err := errors.Join(err, conn.Close()); err != nil {
		return nil, err
	}
	if !known {
		return nil, errors.New("the daemon keeps no sandbox tokens")
	}

	live := make(map[string]bool, len(answer.IDs))
	for _, id := range answer.IDs {
		live[id] = true
	}

	return func(id string) bool { return live[id] }, nil
}

// stamps are the header lines, past the scopes, that tell the daemon which token a request came with.
func (s *Server) stamps(g grant) []string {
	if g.sandboxToken != "" {
		return []string{api.LimitHeader + ": " + g.sandboxToken}
	}

	lines := []string{api.ParentHeader + ": " + sealParent(s.signingKey, g.ID)}
	if g.ExpiresAt != nil {
		lines = append(lines, fmt.Sprintf("%s: %d", api.ParentExpiresHeader, g.ExpiresAt.Unix()))
	}

	return lines
}

// stamped reports whether a header line names a header only the front sets.
func stamped(line []byte) bool {
	name, _, found := bytes.Cut(line, []byte(":"))

	return found && strings.HasPrefix(strings.ToLower(strings.TrimSpace(string(name))), "x-shard-")
}
