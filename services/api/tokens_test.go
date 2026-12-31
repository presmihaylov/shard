package api_test

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/sandboxtoken"
	"github.com/presmihaylov/shard/services/sshd"
)

// seedTokens is seed with a store of sandbox tokens and an ssh server behind the routes.
func seedTokens(t *testing.T) (seeded, *fakeSSH) {
	t.Helper()

	s := seed(t)
	tokens, err := sandboxtoken.Open(s.root, func(msg string) { t.Errorf("open reported %q", msg) })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ssh := &fakeSSH{served: make(chan sshd.Options, 1), released: make(chan struct{}, 64)}
	s.log = &lockedBuffer{}
	s.server = httptest.NewServer(api.NewHandler("v-test", fakeProcess{}, s.repo, nil, s.verbs, s.stores, s.egress, ssh, nil, s.log, api.WithTokens(tokens)))
	t.Cleanup(s.server.Close)

	return s, ssh
}

// asParent is what the front stamps on a request of the ledger token named sealed.
func asParent(sealed string, scopes ...string) http.Header {
	return http.Header{api.ParentHeader: {sealed}, api.ScopesHeader: {strings.Join(scopes, ",")}}
}

// asLimited is what the front stamps on a request of the sandbox token with id.
func asLimited(id string) http.Header {
	return http.Header{api.LimitHeader: {id}, api.ScopesHeader: {models.ScopeAll}}
}

// stampedSend is send with the headers of the front, and answers the raw body of a refusal too.
func stampedSend(t *testing.T, s seeded, stamps http.Header, method, path, body string) (int, map[string]any) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, s.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	maps.Copy(req.Header, stamps)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if len(raw) == 0 {
		return resp.StatusCode, nil
	}
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("%s %s answered %q: %v", method, path, raw, err)
	}

	return resp.StatusCode, answer
}

func tokenBody(t *testing.T, req api.CreateTokenRequest) string {
	t.Helper()

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// limitedTo makes a token with every scope for the sandboxes named, and answers its id.
func limitedTo(t *testing.T, s seeded, refs ...string) string {
	t.Helper()

	status, body := stampedSend(t, s, asParent("parent-1", models.ScopeAll), http.MethodPost, "/v0/tokens",
		tokenBody(t, api.CreateTokenRequest{Scopes: []string{models.ScopeAll}, Sandboxes: refs, ExpiresInSeconds: 60}))
	if status != http.StatusCreated {
		t.Fatalf("create a token answered %d %v", status, body)
	}
	id, ok := body["id"].(string)
	if !ok || id == "" {
		t.Fatalf("the created token has no id: %v", body)
	}

	return id
}

// The walk reads api.Routes, so a new route is refused to sandbox tokens here until someone opens it on purpose.
func TestASandboxTokenIsHeldToItsSandboxOnEveryRoute(t *testing.T) {
	s, _ := seedTokens(t)
	other := create(t, s.repo, "other", models.StateRunning)
	limited := asLimited(limitedTo(t, s, s.running.ID))

	open := []string{"GET /v0/version", "GET /v0/capabilities", "GET /v0/scopes", "GET /v0/sandboxes"}
	refusedInside := []string{
		"POST /v0/sandboxes/{id}/fork", "POST /v0/sandboxes/{id}/resize", "POST /v0/sandboxes/{id}/rebuild", "POST /v0/sandboxes/{id}/secrets/{name}",
		"PUT /v0/sandboxes/{id}/ssh-keys/{name}", "DELETE /v0/sandboxes/{id}/ssh-keys/{name}",
		"PUT /v0/sandboxes/{id}/policy", "DELETE /v0/sandboxes/{id}/policy",
		"GET /v0/sandboxes/{id}/ports", "PUT /v0/sandboxes/{id}/ports/{host_port}", "DELETE /v0/sandboxes/{id}/ports/{host_port}",
	}
	seen := map[string]bool{}
	for _, route := range api.Routes() {
		if route.Class != api.Public {
			continue
		}
		name := route.Method + " " + route.Pattern
		seen[name] = true
		if slices.Contains(open, name) {
			if status, body := stampedSend(t, s, limited, route.Method, route.Pattern, ""); status != http.StatusOK {
				t.Errorf("%s answered %d %v, want 200", name, status, body)
			}

			continue
		}

		texts := map[string]bool{}
		refs := []string{other.ID, "no-such-0000", s.running.Name}
		if !strings.HasPrefix(route.Pattern, "/v0/sandboxes/{id}") || slices.Contains(refusedInside, name) {
			refs = append(refs, s.running.ID)
		}
		for _, ref := range refs {
			path := strings.NewReplacer("{id}", ref, "{exec}", "e1", "{name}", "n1", "{host_port}", "8080").Replace(route.Pattern) + "?path=/x"
			status, body := stampedSend(t, s, limited, route.Method, path, bodies[name])
			if status != http.StatusForbidden {
				t.Errorf("%s for %s answered %d %v, want 403", name, ref, status, body)

				continue
			}
			if route.Method != http.MethodHead {
				texts[errorOf(t, body).message] = true
			}
		}
		if len(texts) > 1 {
			t.Errorf("%s tells a sandbox that exists from one that does not: %v", name, slices.Collect(maps.Keys(texts)))
		}
	}
	for _, name := range append(open, refusedInside...) {
		if !seen[name] {
			t.Errorf("the test names %s, which is no public route", name)
		}
	}
	if s.verbs.ref != "" {
		t.Errorf("a refused request reached the lifecycle for %q", s.verbs.ref)
	}

	if status, body := stampedSend(t, s, limited, http.MethodGet, "/v0/sandboxes/"+s.running.ID, ""); status != http.StatusOK {
		t.Errorf("a get of the token's own sandbox answered %d %v, want 200", status, body)
	}
}

func TestASandboxTokenListsItsSandboxesOnly(t *testing.T) {
	s, _ := seedTokens(t)
	create(t, s.repo, "other", models.StateRunning)
	limited := asLimited(limitedTo(t, s, s.running.ID, s.stopped.ID))

	want := []string{s.running.ID, s.stopped.ID}
	slices.Sort(want)
	status, body := stampedSend(t, s, limited, http.MethodGet, "/v0/sandboxes?all=true", "")
	if status != http.StatusOK {
		t.Fatalf("a list answered %d %v", status, body)
	}
	got := ids(t, body)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("a list answered %v, want %v", got, want)
	}
}

func TestALimitTheDaemonCannotReadIsRefused(t *testing.T) {
	s, _ := seedTokens(t)
	id := limitedTo(t, s, s.running.ID)
	path := "/v0/sandboxes/" + s.running.ID

	for name, header := range map[string]http.Header{
		"an unknown id": {api.LimitHeader: {"nope"}},
		"an empty id":   {api.LimitHeader: {""}},
		"two ids":       {api.LimitHeader: {id, id}},
	} {
		if status, body := stampedSend(t, s, header, http.MethodGet, path, ""); status != http.StatusForbidden {
			t.Errorf("%s answered %d %v, want 403", name, status, body)
		}
	}

	bare := seed(t)
	if status, body := stampedSend(t, bare, asLimited(id), http.MethodGet, "/v0/version", ""); status != http.StatusForbidden {
		t.Errorf("a daemon that keeps no sandbox tokens answered %d %v, want 403", status, body)
	}
}

func TestATokenNeverHasMoreThanTheOneThatMakesIt(t *testing.T) {
	s, _ := seedTokens(t)
	narrow := asParent("parent-1", models.ScopeTokenWrite, models.ScopeSSH)
	soon := asParent("parent-1", models.ScopeAll)
	soon[api.ParentExpiresHeader] = []string{strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)}
	unreadable := asParent("parent-1", models.ScopeAll)
	unreadable[api.ParentExpiresHeader] = []string{"soon"}
	all := asParent("parent-1", models.ScopeAll)
	mine := []string{s.running.ID}

	for name, tc := range map[string]struct {
		as     http.Header
		req    api.CreateTokenRequest
		status int
		text   string
	}{
		"a scope the parent has":         {narrow, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: mine, ExpiresInSeconds: 60}, http.StatusCreated, ""},
		"a scope the parent lacks":       {narrow, api.CreateTokenRequest{Scopes: []string{models.ScopeExec}, Sandboxes: mine, ExpiresInSeconds: 60}, http.StatusForbidden, models.ScopeExec},
		"every scope from a narrow one":  {narrow, api.CreateTokenRequest{Scopes: []string{models.ScopeAll}, Sandboxes: mine, ExpiresInSeconds: 60}, http.StatusForbidden, `"*"`},
		"the scope that makes tokens":    {all, api.CreateTokenRequest{Scopes: []string{models.ScopeTokenWrite}, Sandboxes: mine, ExpiresInSeconds: 60}, http.StatusForbidden, models.ScopeTokenWrite},
		"an unknown scope":               {all, api.CreateTokenRequest{Scopes: []string{"root"}, Sandboxes: mine, ExpiresInSeconds: 60}, http.StatusBadRequest, "unknown scope"},
		"an expiry inside the parent's":  {soon, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: mine, ExpiresInSeconds: 30}, http.StatusCreated, ""},
		"an expiry past the parent's":    {soon, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: mine, ExpiresInSeconds: 120}, http.StatusBadRequest, "outlast"},
		"a parent expiry that is broken": {unreadable, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: mine, ExpiresInSeconds: 30}, http.StatusForbidden, "shard tokens mint"},
		"a connect deadline past expiry": {all, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: mine, ExpiresInSeconds: 60, ConnectWithinSeconds: 61}, http.StatusBadRequest, "connect_within_seconds"},
		"a sandbox that does not exist":  {all, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: []string{"nope"}, ExpiresInSeconds: 60}, http.StatusNotFound, "nope"},
		"no parent, as on the socket":    {http.Header{}, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: mine, ExpiresInSeconds: 60}, http.StatusForbidden, "shard tokens mint"},
	} {
		status, body := stampedSend(t, s, tc.as, http.MethodPost, "/v0/tokens", tokenBody(t, tc.req))
		if status != tc.status {
			t.Errorf("%s answered %d %v, want %d", name, status, body, tc.status)

			continue
		}
		if tc.text != "" && !strings.Contains(errorOf(t, body).message, tc.text) {
			t.Errorf("%s answered %v, want a message with %q", name, body, tc.text)
		}
	}

	for name, body := range map[string]string{
		"no scopes":                   `{"scopes":[],"sandboxes":["` + s.running.ID + `"],"expires_in_seconds":60}`,
		"no sandboxes":                `{"scopes":["ssh"],"sandboxes":[],"expires_in_seconds":60}`,
		"no expiry":                   `{"scopes":["ssh"],"sandboxes":["` + s.running.ID + `"]}`,
		"a zero expiry":               `{"scopes":["ssh"],"sandboxes":["` + s.running.ID + `"],"expires_in_seconds":0}`,
		"31 days":                     `{"scopes":["ssh"],"sandboxes":["` + s.running.ID + `"],"expires_in_seconds":2678400}`,
		"a field shard does not know": `{"scopes":["ssh"],"sandboxes":["` + s.running.ID + `"],"expires_in_seconds":60,"all":true}`,
	} {
		if status, answer := stampedSend(t, s, all, http.MethodPost, "/v0/tokens", body); status != http.StatusBadRequest {
			t.Errorf("%s answered %d %v, want 400", name, status, answer)
		}
	}
}

func TestARevokeReachesOnlyTheTokensItsTokenMade(t *testing.T) {
	s, _ := seedTokens(t)
	id := limitedTo(t, s, s.running.ID)
	limited := asLimited(id)
	other := asParent("parent-2", models.ScopeTokenWrite)

	// The ledger id of a token made with shard tokens mint is as unknown here as any other.
	texts := map[string]bool{}
	for _, ref := range []string{id, "9f2c4e1a7b3d5f60a1b2c3d4e5f60718", "nope"} {
		status, body := stampedSend(t, s, other, http.MethodDelete, "/v0/tokens/"+ref, "")
		if status != http.StatusNotFound {
			t.Fatalf("a revoke of %s by another token answered %d %v, want 404", ref, status, body)
		}
		texts[errorOf(t, body).message] = true
	}
	if len(texts) != 1 {
		t.Errorf("the refusals tell another's token from none: %v", slices.Collect(maps.Keys(texts)))
	}
	if status, _ := stampedSend(t, s, limited, http.MethodGet, "/v0/sandboxes/"+s.running.ID, ""); status != http.StatusOK {
		t.Fatalf("the token answered %d after another token's revoke, want 200", status)
	}

	if status, body := stampedSend(t, s, asParent("parent-1", models.ScopeTokenWrite), http.MethodDelete, "/v0/tokens/"+id, ""); status != http.StatusNoContent {
		t.Fatalf("a revoke by the token that made it answered %d %v, want 204", status, body)
	}
	if status, _ := stampedSend(t, s, limited, http.MethodGet, "/v0/sandboxes/"+s.running.ID, ""); status != http.StatusForbidden {
		t.Errorf("a revoked token answered %d, want 403", status)
	}

	id = limitedTo(t, s, s.running.ID)
	if status, body := stampedSend(t, s, asParent("parent-2", models.ScopeAll), http.MethodDelete, "/v0/tokens/"+id, ""); status != http.StatusNoContent {
		t.Errorf("a revoke by a token with * answered %d %v, want 204", status, body)
	}
	if status, _ := stampedSend(t, s, http.Header{}, http.MethodDelete, "/v0/tokens/"+id, ""); status != http.StatusForbidden {
		t.Errorf("a revoke on the socket answered %d, want 403", status)
	}
}

func TestATokenFollowsItsSandboxThroughAStopAndNeverToAFork(t *testing.T) {
	s, _ := seedTokens(t)
	limited := asLimited(limitedTo(t, s, s.running.ID))
	path := "/v0/sandboxes/" + s.running.ID

	for _, state := range []models.State{models.StateStopped, models.StateRunning, models.StatePaused, models.StateRunning} {
		if err := s.repo.Update(s.running.ID, func(sb *models.Sandbox) error {
			sb.State, sb.StartedAt = state, time.Now()

			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if status, body := stampedSend(t, s, limited, http.MethodGet, path, ""); status != http.StatusOK {
			t.Errorf("the token answered %d %v once its sandbox was %s, want 200", status, body, state)
		}
	}

	fork, err := s.repo.Create(models.Sandbox{Name: "copy", Image: s.running.Image, Provider: "gvisor", State: models.StateRunning, ForkedFrom: s.running.ID, CreatedAt: time.Now()})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if status, body := stampedSend(t, s, limited, http.MethodGet, "/v0/sandboxes/"+fork.ID, ""); status != http.StatusForbidden {
		t.Errorf("a fork answered %d %v to its source's token, want 403", status, body)
	}

	// Stands for a removed sandbox whose id a later create drew.
	if err := s.repo.Update(s.running.ID, func(sb *models.Sandbox) error {
		sb.CreatedAt = sb.CreatedAt.Add(time.Hour)

		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if status, body := stampedSend(t, s, limited, http.MethodGet, path, ""); status != http.StatusForbidden {
		t.Errorf("a later sandbox with the id answered %d %v, want 403", status, body)
	}
	if err := s.repo.Delete(s.running.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if status, body := stampedSend(t, s, limited, http.MethodGet, path, ""); status != http.StatusForbidden {
		t.Errorf("a removed sandbox answered %d %v, want 403", status, body)
	}
}

func TestTheDaemonLogHoldsNoToken(t *testing.T) {
	s, _ := seedTokens(t)
	parent := asParent("parent-1", models.ScopeAll)
	_, body := stampedSend(t, s, parent, http.MethodPost, "/v0/tokens", tokenBody(t, api.CreateTokenRequest{Scopes: []string{models.ScopeSSH}, Sandboxes: []string{s.running.ID}, ExpiresInSeconds: 60}))
	value, ok := body["token"].(string)
	if !ok || !strings.HasPrefix(value, sandboxtoken.Prefix) {
		t.Fatal("the create answered no token")
	}
	for _, hash := range []string{sandboxtoken.Hash(value), "nope"} {
		send(t, s.server, http.MethodPost, "/v0/tokens/use", `{"hash":"`+hash+`"}`)
	}
	if log := s.log.String(); strings.Contains(log, value) || strings.Contains(log, sandboxtoken.Hash(value)) {
		t.Error("the daemon log holds the token or its hash")
	}
}
