package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/sandboxtoken"
)

// tokenFront is the front over the daemon's own handler and token store, whose ssh route echoes.
type tokenFront struct {
	env     tokenEnv
	address string
	sandbox models.Sandbox
	other   models.Sandbox
	log     *lockedLog
	// stamps is the header of each request to a sandbox route, as the daemon read it.
	stamps chan http.Header
	stop   func()
}

func newTokenFront(t *testing.T, tune func(*Server)) *tokenFront {
	t.Helper()

	root := shortRoot(t)
	repo, err := sandboxstate.New(root)
	if err != nil {
		t.Fatal(err)
	}
	f := &tokenFront{env: newTokenEnv(t), log: &lockedLog{}, stamps: make(chan http.Header, 64)}
	for name, sb := range map[string]*models.Sandbox{"web": &f.sandbox, "other": &f.other} {
		*sb, err = repo.Create(models.Sandbox{Name: name, Image: "alpine", Provider: "gvisor", State: models.StateRunning, Address: netip.MustParsePrefix("10.88.0.7/24"), CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := sandboxtoken.Open(root, func(msg string) { t.Error(msg) })
	if err != nil {
		t.Fatal(err)
	}

	handler := api.NewHandler("v-test", nil, repo, nil, nil, nil, nil, nil, nil, f.log, api.WithTokens(store))
	listener, err := net.Listen("unix", filepath.Join(root, "shard.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v0/sandboxes") {
			f.stamps <- r.Header.Clone()
		}
		if strings.HasSuffix(r.URL.Path, "/ssh") {
			echoUntilClosed(w, r)

			return
		}
		handler.ServeHTTP(w, r)
	})}
	go server.Serve(listener)
	f.stop = func() { server.Close() }
	t.Cleanup(f.stop)

	f.address = frontWith(t, root, f.env.secret, func(s *Server, listener net.Listener) net.Listener {
		s.log.SetOutput(f.log)
		s.watch.interval, s.sandboxWatch.interval = 20*time.Millisecond, 20*time.Millisecond
		if tune != nil {
			tune(s)
		}

		return listener
	})

	return f
}

func echoUntilClosed(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	for {
		kind, payload, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if err := conn.Write(r.Context(), kind, payload); err != nil {
			return
		}
	}
}

// create makes a token over the API with parent's own token.
func (f *tokenFront) create(t *testing.T, parent string, req api.CreateTokenRequest) api.CreatedToken {
	t.Helper()

	if len(req.Sandboxes) == 0 {
		req.Sandboxes = []string{f.sandbox.ID}
	}
	if req.ExpiresInSeconds == 0 {
		req.ExpiresInSeconds = 600
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	status, answer := f.do(t, parent, http.MethodPost, "/v0/tokens", string(body), nil)
	if status != http.StatusCreated {
		t.Fatalf("create a token answered %d %s", status, answer)
	}
	var made api.CreatedToken
	if err := json.Unmarshal([]byte(answer), &made); err != nil {
		t.Fatal(err)
	}

	return made
}

func (f *tokenFront) do(t *testing.T, token, method, path, body string, header http.Header) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+f.address+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	return resp.StatusCode, readAll(t, resp)
}

// status is do for a test that reads only the status.
func (f *tokenFront) status(t *testing.T, token, method, path, body string) int {
	t.Helper()
	status, _ := f.do(t, token, method, path, body, nil)

	return status
}

func (f *tokenFront) get(t *testing.T, token string, sb models.Sandbox) int {
	t.Helper()

	return f.status(t, token, http.MethodGet, "/v0/sandboxes/"+sb.ID, "")
}

// ssh opens the ssh route, and answers the status of a refusal or a stream that echoes.
func (f *tokenFront) ssh(t *testing.T, token string) (*websocket.Conn, int) {
	t.Helper()

	//nolint:bodyclose // websocket.Dial owns the body of the response it answers.
	conn, resp, err := websocket.Dial(t.Context(), "ws://"+f.address+"/v0/sandboxes/"+f.sandbox.ID+"/ssh", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		if resp == nil {
			t.Fatalf("dial the ssh route: %v", err)
		}

		return nil, resp.StatusCode
	}
	t.Cleanup(func() { conn.CloseNow() })

	return conn, http.StatusSwitchingProtocols
}

func (f *tokenFront) stream(t *testing.T, token string) *websocket.Conn {
	t.Helper()

	conn, status := f.ssh(t, token)
	if conn == nil {
		t.Fatalf("the ssh route answered %d, want 101", status)
	}
	echoes(t, conn)

	return conn
}

func echoes(t *testing.T, conn *websocket.Conn) {
	t.Helper()

	if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("up")); err != nil {
		t.Fatalf("write on the stream: %v", err)
	}
	if _, _, err := conn.Read(t.Context()); err != nil {
		t.Fatalf("read the echo: %v", err)
	}
}

func ends(t *testing.T, conn *websocket.Conn, why string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%s: the stream did not end: %v", why, err)
	}
}

func TestASandboxTokenReachesItsSandboxThroughTheFront(t *testing.T) {
	f := newTokenFront(t, nil)
	parent := mintScoped(t, f.env, "backend", models.ScopeTokenWrite, models.ScopeSandboxRead, models.ScopeSSH)
	made := f.create(t, parent, api.CreateTokenRequest{Scopes: []string{models.ScopeSandboxRead, models.ScopeSSH}})

	if status := f.get(t, made.Token, f.sandbox); status != http.StatusOK {
		t.Fatalf("its own sandbox answered %d, want 200", status)
	}
	if status := f.get(t, made.Token, f.other); status != http.StatusForbidden {
		t.Errorf("another sandbox answered %d, want 403", status)
	}
	if status := f.status(t, made.Token, http.MethodPost, "/v0/sandboxes/"+f.sandbox.ID+"/exec", `{"command":["id"]}`); status != http.StatusForbidden {
		t.Errorf("a route past its scopes answered %d, want 403", status)
	}
	if status := f.status(t, made.Token, http.MethodPost, "/v0/tokens", `{}`); status != http.StatusForbidden {
		t.Errorf("making a token answered %d, want 403", status)
	}
	for _, path := range []string{"/v0/tokens/use", "/v0/tokens/live"} {
		if status := f.status(t, parent, http.MethodPost, path, `{}`); status != http.StatusForbidden {
			t.Errorf("%s answered %d over the front, want 403", path, status)
		}
	}
	f.stream(t, made.Token)

	wrong := sandboxtoken.Prefix + strings.Repeat("A", 43)
	for name, token := range map[string]string{"unknown": wrong, "cut short": made.Token[:len(made.Token)-1], "the bare prefix": sandboxtoken.Prefix, "too long": made.Token + strings.Repeat("A", 4096)} {
		if status := f.get(t, token, f.sandbox); status != http.StatusUnauthorized {
			t.Errorf("a token that is %s answered %d, want 401", name, status)
		}
	}
	for name, token := range map[string]string{"sandbox": made.Token, "parent": parent} {
		if strings.Contains(f.log.String(), token) {
			t.Errorf("the log holds the %s token", name)
		}
	}
}

func TestAClientCannotForgeWhatTheFrontStamps(t *testing.T) {
	f := newTokenFront(t, nil)
	parent := mintScoped(t, f.env, "backend", models.ScopeTokenWrite, models.ScopeSandboxRead)
	made := f.create(t, parent, api.CreateTokenRequest{Scopes: []string{models.ScopeSandboxRead}})
	forged := http.Header{api.ScopesHeader: {"*"}, api.LimitHeader: {"forged"}, api.ParentHeader: {"forged"}, api.ParentExpiresHeader: {"1"}, "x-shard-token-limit": {"forged"}, "X-Shard-Anything": {"forged"}}

	f.do(t, made.Token, http.MethodGet, "/v0/sandboxes/"+f.sandbox.ID, "", forged)
	got := <-f.stamps
	if limit := got.Values(api.LimitHeader); len(limit) != 1 || limit[0] != made.ID {
		t.Errorf("the daemon read the limit %v, want the token's own id", limit)
	}
	if scopes := got.Values(api.ScopesHeader); len(scopes) != 1 || scopes[0] != models.ScopeSandboxRead {
		t.Errorf("the daemon read the scopes %v, want the token's own", scopes)
	}
	if got.Get(api.ParentHeader) != "" || got.Get(api.ParentExpiresHeader) != "" || got.Get("X-Shard-Anything") != "" {
		t.Errorf("a forged header reached the daemon: %v", got)
	}

	f.do(t, parent, http.MethodGet, "/v0/sandboxes/"+f.sandbox.ID, "", forged)
	got = <-f.stamps
	if len(got.Values(api.LimitHeader)) != 0 || len(got.Values(api.ParentHeader)) != 1 || got.Get(api.ParentHeader) == "forged" {
		t.Errorf("the daemon read a forged stamp beside a ledger token: %v", got)
	}
}

func TestRevokingEitherTokenEndsTheOpenStream(t *testing.T) {
	f := newTokenFront(t, nil)
	minted, err := IssueToken([]byte(testSecret), f.env.tokens, "backend", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	first, second := f.create(t, minted.Token, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}}), f.create(t, minted.Token, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}})
	one, two := f.stream(t, first.Token), f.stream(t, second.Token)

	if status := f.status(t, minted.Token, http.MethodDelete, "/v0/tokens/"+first.ID, ""); status != http.StatusNoContent {
		t.Fatalf("the revoke answered %d, want 204", status)
	}
	ends(t, one, "its token was revoked")
	echoes(t, two)
	if _, status := f.ssh(t, first.Token); status != http.StatusUnauthorized {
		t.Errorf("a revoked token answered %d, want 401", status)
	}

	if _, err := RevokeSubject(f.env.tokens, "backend"); err != nil {
		t.Fatal(err)
	}
	ends(t, two, "its parent was revoked")
	if _, status := f.ssh(t, second.Token); status != http.StatusUnauthorized {
		t.Errorf("a token whose parent was revoked answered %d, want 401", status)
	}
}

func TestTheConnectDeadlineAndSingleUseLeaveTheOpenStream(t *testing.T) {
	f := newTokenFront(t, nil)
	parent := mint(t, f.env, "backend")
	made := f.create(t, parent, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, SingleUse: true, ConnectWithinSeconds: 1})

	conn := f.stream(t, made.Token)
	if _, status := f.ssh(t, made.Token); status != http.StatusUnauthorized {
		t.Errorf("a spent token answered %d, want 401", status)
	}

	late := f.create(t, parent, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, ConnectWithinSeconds: 1})
	time.Sleep(1100 * time.Millisecond)
	if _, status := f.ssh(t, late.Token); status != http.StatusUnauthorized {
		t.Errorf("a token past its connect deadline answered %d, want 401", status)
	}
	echoes(t, conn)
}

func TestAnExpiryEndsTheOpenStream(t *testing.T) {
	f := newTokenFront(t, nil)
	made := f.create(t, mint(t, f.env, "backend"), api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, ExpiresInSeconds: 1})
	ends(t, f.stream(t, made.Token), "its token expired")
	if _, status := f.ssh(t, made.Token); status != http.StatusUnauthorized {
		t.Errorf("an expired token answered %d, want 401", status)
	}
}

func TestSandboxTokensNeverTakeTheLedgerTokensConnections(t *testing.T) {
	f := newTokenFront(t, func(s *Server) {
		// Two, since the first create may still hold its connection when the second comes.
		s.postAuth = newPostAuth(2, 2, 1000)
		s.sandboxAuth = newPostAuth(3, 2, 1000)
	})
	parent := mint(t, f.env, "backend")
	first := f.create(t, parent, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}})
	second := f.create(t, parent, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}})

	f.stream(t, first.Token)
	f.stream(t, first.Token)
	if _, status := f.ssh(t, first.Token); status != http.StatusTooManyRequests {
		t.Errorf("a stream past one token's cap answered %d, want 429", status)
	}
	f.stream(t, second.Token)
	if _, status := f.ssh(t, second.Token); status != http.StatusTooManyRequests {
		t.Errorf("a stream past the cap of all sandbox tokens answered %d, want 429", status)
	}
	if status := f.get(t, parent, f.sandbox); status != http.StatusOK {
		t.Errorf("the backend's own token answered %d with the sandbox tokens' cap full, want 200", status)
	}
}

func TestAReplacedSigningKeyEndsTheSandboxTokensToo(t *testing.T) {
	sealed := sealParent([]byte(testSecret), "jti-1")
	if jti, ok := openParent([]byte(testSecret), sealed); !ok || jti != "jti-1" {
		t.Fatalf("a sealed parent opened as %q, %v", jti, ok)
	}
	for name, tc := range map[string]struct{ key, sealed string }{
		"another key":    {testSecret + "x", sealed},
		"another parent": {testSecret, "jti-2" + strings.TrimPrefix(sealed, "jti-1")},
		"no seal":        {testSecret, "jti-1"},
		"nothing":        {testSecret, ""},
	} {
		if _, ok := openParent([]byte(tc.key), tc.sealed); ok {
			t.Errorf("a parent sealed with %s opened", name)
		}
	}
}

// v0.1.26 answers its 404 to the question about a sandbox token, whatever it would do with the request itself.
func TestADaemonWithoutSandboxTokensServesNone(t *testing.T) {
	d := realDaemon(t)
	env := newTokenEnv(t)
	mint(t, env, "backend")
	address := front(t, d.root, env.secret)
	token := sandboxtoken.Prefix + strings.Repeat("A", 43)

	resp := askRoute(t, address, token, http.MethodGet, "/v0/version")
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("a daemon that keeps no sandbox tokens served one: %s", readAll(t, resp))
	}
	for _, path := range drain(d.dispatched) {
		if path != "POST /v0/tokens/use" {
			t.Errorf("the daemon got %s with a sandbox token it cannot know", path)
		}
	}
}

func TestASandboxTokenIsA502WithTheDaemonDown(t *testing.T) {
	f := newTokenFront(t, nil)
	made := f.create(t, mint(t, f.env, "backend"), api.CreateTokenRequest{Scopes: []string{models.ScopeAll}})
	conn := f.stream(t, made.Token)
	f.stop()
	if status := f.get(t, made.Token, f.sandbox); status != http.StatusBadGateway {
		t.Errorf("the front answered %d with no daemon, want 502", status)
	}
	ends(t, conn, "the front can no longer tell whether the token holds")
}

// slowDaemon puts a proxy before the daemon's socket that answers nothing while held counts down.
func slowDaemon(t *testing.T, s *Server, held *atomic.Int64) {
	t.Helper()
	path := filepath.Join(shortRoot(t), "slow.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	daemon := s.socket
	s.socket = path
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if held.Add(-1) >= 0 {
				t.Cleanup(func() { conn.Close() })

				continue
			}
			go func() {
				defer conn.Close()
				up, err := net.Dial("unix", daemon)
				if err != nil {
					return
				}
				defer up.Close()
				go io.Copy(up, conn)
				io.Copy(conn, up)
			}()
		}
	}()
}

func TestASlowDaemonCutsAStreamOnlyAfterTheSecondAttempt(t *testing.T) {
	var held atomic.Int64
	f := newTokenFront(t, func(s *Server) {
		s.answerTimeout = 300 * time.Millisecond
		slowDaemon(t, s, &held)
	})
	made := f.create(t, mint(t, f.env, "backend"), api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}})
	conn := f.stream(t, made.Token)

	held.Store(1)
	time.Sleep(500 * time.Millisecond)
	if n := held.Load(); n >= 0 {
		t.Fatalf("the watch asked nothing in 500 ms, %d answers are still held", n)
	}
	echoes(t, conn)

	began := time.Now()
	held.Store(1 << 30)
	ends(t, conn, "the daemon answers nothing")
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("a silent daemon ended the stream after %s, want two attempts of 300 ms", took)
	}
}
