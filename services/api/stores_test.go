package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/secret"
)

// fakeStores answers every store verb with err, and records what the route handed it.
type fakeStores struct {
	err error

	name  string
	ref   string
	force bool
	rules []sandbox.RuleText
	// value is what a secret PUT carried, which nothing else may ever hold.
	value        string
	destinations []string
	placeholder  string

	policies []models.Policy
	// holders is what the policy GET answers beside the policy itself.
	holders  []string
	secrets  []secret.Secret
	images   []image.Image
	warnings []string
	removed  []string
	// listErr is what the secret list reports beside the secrets that read.
	listErr error
	// dns is the word the policy view carries, open or closed.
	dns string
	// pulled is what a pull reports to the progress on its context before it answers.
	pulled []image.Event
	// archive is the body a load read to its end.
	archive string
}

func (f *fakeStores) SetPolicy(_ context.Context, name string, req sandbox.PolicyRequest) (sandbox.PolicyView, error) {
	f.name, f.rules = name, req.Rules
	if f.err != nil {
		return sandbox.PolicyView{}, f.err
	}

	return sandbox.PolicyView{Policy: models.Policy{Name: name}, DNS: f.dns}, nil
}

func (f *fakeStores) Policy(name string) (sandbox.PolicyView, error) {
	f.name = name
	if f.err != nil {
		return sandbox.PolicyView{}, f.err
	}

	return sandbox.PolicyView{Policy: models.Policy{Name: name}, Holders: f.holders}, nil
}

func (f *fakeStores) Policies() ([]models.Policy, error) { return f.policies, f.err }

func (f *fakeStores) RemovePolicy(name string) error {
	f.name = name

	return f.err
}

func (f *fakeStores) SetSecret(name string, req sandbox.SecretRequest) (secret.Secret, error) {
	f.name, f.value, f.destinations, f.placeholder = name, req.Value, req.Destinations, req.Placeholder
	if f.err != nil {
		return secret.Secret{}, f.err
	}

	return secret.Secret{Name: name, Destinations: req.Destinations, Placeholder: req.Placeholder}, nil
}

func (f *fakeStores) Secrets() ([]secret.Secret, error) { return f.secrets, f.listErr }

func (f *fakeStores) RemoveSecret(name string, force bool) error {
	f.name, f.force = name, force

	return f.err
}

func (f *fakeStores) LoadImage(_ context.Context, src io.Reader, tag string) ([]image.Image, error) {
	raw, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	f.archive, f.ref = string(raw), tag
	if f.err != nil {
		return nil, f.err
	}

	return []image.Image{{Reference: tag, Digest: "sha256:beef"}}, nil
}

func (f *fakeStores) PullImage(ctx context.Context, ref string) (image.Image, error) {
	f.ref = ref
	for _, e := range f.pulled {
		image.ProgressFrom(ctx).Add(e)
	}
	if f.err != nil {
		return image.Image{}, f.err
	}

	return image.Image{Reference: ref, Digest: "sha256:beef"}, nil
}

func (f *fakeStores) Images() ([]image.Image, error) { return f.images, f.err }

func (f *fakeStores) RemoveImage(_ context.Context, ref string, force bool) ([]string, error) {
	f.ref, f.force = ref, force

	return f.warnings, f.err
}

func (f *fakeStores) PruneImages(context.Context) ([]string, []string, error) {
	return f.removed, f.warnings, f.err
}

func TestPolicyRoutesAnswerTheStore(t *testing.T) {
	s := seed(t)
	s.stores.policies = []models.Policy{{Name: "web"}, {Name: "db"}}

	status, body := get(t, s.server, "/v0/policies")
	rows, ok := body["policies"].([]any)
	if status != http.StatusOK || !ok || len(rows) != 2 {
		t.Fatalf("GET /v0/policies answered %d %v, want both policies", status, body)
	}

	status, body = get(t, s.server, "/v0/policies/web")
	if status != http.StatusOK || body["name"] != "web" {
		t.Errorf("GET /v0/policies/web answered %d %v", status, body)
	}
}

func TestPutPolicyHandsTheRulesOverInOrder(t *testing.T) {
	s := seed(t)

	body := `{"rules":[{"action":"allow","rule":"api.example.com"},{"action":"deny","rule":"any"}]}`
	status, answer := send(t, s.server, http.MethodPut, "/v0/policies/web", body)
	if status != http.StatusOK || answer["name"] != "web" {
		t.Fatalf("PUT /v0/policies/web answered %d %v", status, answer)
	}

	want := []sandbox.RuleText{
		{Action: models.ActionAllow, Rule: "api.example.com"},
		{Action: models.ActionDeny, Rule: "any"},
	}
	if s.stores.name != "web" || len(s.stores.rules) != 2 || s.stores.rules[0] != want[0] || s.stores.rules[1] != want[1] {
		t.Errorf("the store got %s %v, want %v", s.stores.name, s.stores.rules, want)
	}
}

func TestARuleTheDaemonRefusesIsABadRequest(t *testing.T) {
	s := seed(t)
	s.stores.err = &sandbox.RequestError{Err: errors.New("not a rule")}

	status, body := send(t, s.server, http.MethodPut, "/v0/policies/web", `{"rules":[{"action":"allow","rule":"???"}]}`)
	if status != http.StatusBadRequest || !strings.Contains(errorOf(t, body).message, "not a rule") {
		t.Errorf("PUT of a bad rule answered %d %v, want 400", status, body)
	}
}

func TestAMissingPolicyIsNotFound(t *testing.T) {
	s := seed(t)
	s.stores.err = egress.ErrNotFound

	status, body := get(t, s.server, "/v0/policies/gone")
	if status != http.StatusNotFound {
		t.Errorf("GET of a missing policy answered %d %v, want 404", status, body)
	}
}

func TestRemovingAHeldPolicyIsAConflictThatNamesTheHolders(t *testing.T) {
	s := seed(t)
	s.stores.err = &sandbox.HeldError{Subject: "policy web", Verb: "held by", Noun: "sandbox", Users: []string{"quiet-heron-3f0a"}, Fix: "remove the sandbox first"}

	status, body := send(t, s.server, http.MethodDelete, "/v0/policies/web", "")
	if status != http.StatusConflict || !strings.Contains(errorOf(t, body).message, "quiet-heron-3f0a") {
		t.Errorf("DELETE of a held policy answered %d %v, want 409 naming the holder", status, body)
	}
	if errorOf(t, body).code != "in_use" || !reflect.DeepEqual(errorOf(t, body).holders, []any{"quiet-heron-3f0a"}) {
		t.Errorf("the body is %v, want in_use with the holder in holders", body)
	}
}

func TestRemovingAPolicyAnswers204(t *testing.T) {
	s := seed(t)

	status, _ := send(t, s.server, http.MethodDelete, "/v0/policies/web", "")
	if status != http.StatusNoContent || s.stores.name != "web" {
		t.Errorf("DELETE /v0/policies/web answered %d for %q", status, s.stores.name)
	}
}

// A value never leaves the host, so the list route answers with names and destinations alone.
func TestSecretListCarriesNoValue(t *testing.T) {
	s := seed(t)
	s.stores.secrets = []secret.Secret{{
		Name:         "openai",
		Destinations: []string{"api.example.com"},
		UpdatedAt:    time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC),
	}}
	s.stores.listErr = &secret.UnreadableError{Name: "broken", Err: errors.New("decode /var/lib/shard/secrets/broken: unexpected end of JSON input")}

	status, body := get(t, s.server, "/v0/secrets")
	if status != http.StatusOK {
		t.Fatalf("GET /v0/secrets answered %d %v", status, body)
	}

	rows, ok := body["secrets"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("the body holds %v, want one secret", body["secrets"])
	}
	row := rows[0].(map[string]any)
	if _, ok := row["value"]; ok {
		t.Error("the list answered with a value")
	}
	if row["name"] != "openai" {
		t.Errorf("the row is %v", row)
	}

	warnings, ok := body["warnings"].([]any)
	if !ok || len(warnings) != 1 || warnings[0] != "secret broken cannot be read; ask the server administrator to check the daemon log" {
		t.Errorf("the warnings are %v, want the one secret that does not decode, by name alone", body["warnings"])
	}
	if !strings.Contains(s.log.String(), "/var/lib/shard/secrets/broken") {
		t.Errorf("the daemon log %q lacks the cause of the warning", s.log.String())
	}
}

// A list that failed as a whole is no warning: the store itself could not be read, so the route answers internal.
func TestSecretListThatCannotReadTheStoreIsInternal(t *testing.T) {
	s := seed(t)
	s.stores.listErr = errors.New("read /var/lib/shard/secrets: permission denied")

	status, body := get(t, s.server, "/v0/secrets")
	wantInternal(t, s, status, body, "read /var/lib/shard/secrets: permission denied")
}

// The value crosses the socket on this route and on no other, and the answer carries it back nowhere.
func TestPutSecretCarriesTheValueOnceAndAnswersWithout(t *testing.T) {
	s := seed(t)

	body := `{"value":"sk-live-synthetic","destinations":["api.example.com"],"placeholder":"sk_test_shaped01"}`
	status, answer := send(t, s.server, http.MethodPut, "/v0/secrets/openai", body)
	if status != http.StatusOK {
		t.Fatalf("PUT /v0/secrets/openai answered %d %v", status, answer)
	}
	if s.stores.value != "sk-live-synthetic" || s.stores.placeholder != "sk_test_shaped01" {
		t.Errorf("the store got value %q and placeholder %q", s.stores.value, s.stores.placeholder)
	}
	if _, ok := answer["value"]; ok {
		t.Errorf("the answer carries the value: %v", answer)
	}
	if answer["name"] != "openai" {
		t.Errorf("the answer is %v", answer)
	}
}

// The bytes of every secret answer are what a leak would show up in, so the decoded map is not what is checked.
func TestNoSecretRouteAnswersWithTheValue(t *testing.T) {
	s := seed(t)
	value := "sk-synthetic-7f3a9c1e5b2d4e6f8a0b1c2d3e4f5a6b"

	status, answer := raw(t, s.server, http.MethodPut, "/v0/secrets/openai", `{"value":"`+value+`","destinations":["api.example.com"]}`)
	if status != http.StatusOK || s.stores.value != value {
		t.Fatalf("PUT /v0/secrets/openai answered %d %s and the store got %q", status, answer, s.stores.value)
	}
	if bytes.Contains(answer, []byte(value)) {
		t.Errorf("PUT /v0/secrets/openai answered with the value: %s", answer)
	}

	s.stores.secrets = []secret.Secret{{Name: "openai", Destinations: []string{"api.example.com"}, Placeholder: "sk_test_shaped01", UpdatedAt: time.Now()}}
	status, answer = raw(t, s.server, http.MethodGet, "/v0/secrets", "")
	if status != http.StatusOK || !bytes.Contains(answer, []byte("openai")) {
		t.Fatalf("GET /v0/secrets answered %d %s", status, answer)
	}
	if bytes.Contains(answer, []byte(value)) {
		t.Errorf("GET /v0/secrets answered with the value: %s", answer)
	}
}

// A validation message names the field and never the value, so a refused PUT cannot answer with the secret either.
func TestARefusedSecretPutNeverAnswersWithTheValue(t *testing.T) {
	s := seed(t)
	value := "sk-synthetic-7f3a9c1e5b2d4e6f8a0b1c2d3e4f5a6b"

	for _, body := range []string{
		`{"value":"` + value + `","destinations":["api.example.com"],"bogus":"` + value + `"}`,
		`{"value":"` + value + `","destinations":"` + value + `"}`,
		`{"value":["` + value + `"],"destinations":["api.example.com"]}`,
		`{"value":"` + value + `","destinations":[7]}`,
		`{"destinations":["` + value + `"]}`,
		`{"value":"` + value + `","destinations":["api.example.com"]`,
	} {
		status, answer := raw(t, s.server, http.MethodPut, "/v0/secrets/openai", body)
		if status != http.StatusBadRequest {
			t.Errorf("PUT %s answered %d %s, want 400", body, status, answer)
		}
		if bytes.Contains(answer, []byte(value)) {
			t.Errorf("PUT %s answered with the value: %s", body, answer)
		}
	}
	if s.stores.value != "" {
		t.Errorf("the store got %q from a refused body", s.stores.value)
	}
}

// The record has no field a value could ride in, so a route cannot answer with one by mistake.
func TestTheSecretRecordHasNoValueInItsJSONForm(t *testing.T) {
	encoded, err := json.Marshal(secret.Secret{Name: "openai", Destinations: []string{"api.example.com"}, Placeholder: "sk_test_shaped01", UpdatedAt: time.Now()})
	if err != nil {
		t.Fatalf("marshal the record: %v", err)
	}

	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatalf("decode the record: %v", err)
	}
	keys := slices.Sorted(maps.Keys(fields))
	if want := []string{"destinations", "name", "placeholder", "updated_at"}; !slices.Equal(keys, want) {
		t.Errorf("the record encodes %v, want exactly %v", keys, want)
	}
}

// raw sends a request and hands the answer back as it came, for a test that greps the bytes.
func raw(t *testing.T, server *httptest.Server, method, path, body string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the answer to %s %s: %v", method, path, err)
	}

	return resp.StatusCode, answer
}

func TestRemovingAGrantedSecretIsAConflictUnlessForced(t *testing.T) {
	s := seed(t)
	s.stores.err = &sandbox.HeldError{Subject: "secret openai", Verb: "granted to", Noun: "sandbox", Users: []string{"quiet-heron-3f0a"}, Fix: "remove the sandbox first, or pass --force"}

	status, body := send(t, s.server, http.MethodDelete, "/v0/secrets/openai", "")
	if status != http.StatusConflict || !strings.Contains(errorOf(t, body).message, "quiet-heron-3f0a") {
		t.Fatalf("DELETE of a granted secret answered %d %v, want 409", status, body)
	}

	s.stores.err = nil
	status, _ = send(t, s.server, http.MethodDelete, "/v0/secrets/openai?force=true", "")
	if status != http.StatusNoContent || !s.stores.force {
		t.Errorf("DELETE with force answered %d, forced %v", status, s.stores.force)
	}
}

func TestAMissingSecretIsNotFound(t *testing.T) {
	s := seed(t)
	s.stores.err = secret.ErrNotFound

	status, body := send(t, s.server, http.MethodDelete, "/v0/secrets/gone", "")
	if status != http.StatusNotFound {
		t.Errorf("DELETE of a missing secret answered %d %v, want 404", status, body)
	}
}

func TestImageListAndPull(t *testing.T) {
	s := seed(t)
	s.stores.images = []image.Image{{Reference: "docker.io/library/alpine:3.20", Digest: "sha256:beef", Size: 2048}}

	status, body := get(t, s.server, "/v0/images")
	rows, ok := body["images"].([]any)
	if status != http.StatusOK || !ok || len(rows) != 1 {
		t.Fatalf("GET /v0/images answered %d %v", status, body)
	}

	status, body = send(t, s.server, http.MethodPost, "/v0/images/pull", `{"ref":"docker.io/library/alpine:3.20"}`)
	if status != http.StatusOK || body["reference"] != "docker.io/library/alpine:3.20" {
		t.Errorf("POST /v0/images/pull answered %d %v", status, body)
	}
}

// A reference the registry cannot parse is the caller's input, so the pull is a 400 and not a 500.
func TestPullingABadReferenceIsABadRequest(t *testing.T) {
	s := seed(t)
	s.stores.err = image.ErrBadReference

	status, body := send(t, s.server, http.MethodPost, "/v0/images/pull", `{"ref":":::not a ref:::"}`)
	if status != http.StatusBadRequest || errorOf(t, body).code != "invalid_request" {
		t.Errorf("POST of a bad reference answered %d %v, want 400 invalid_request", status, body)
	}
}

// A registry that fails on a reference that parsed is the host's fault, so the pull stays a 500.
func TestPullingThroughARegistryFailureIsInternal(t *testing.T) {
	s := seed(t)
	s.stores.err = errors.New("the registry hung up")

	status, body := send(t, s.server, http.MethodPost, "/v0/images/pull", `{"ref":"docker.io/library/alpine:3.20"}`)
	if status != http.StatusInternalServerError || errorOf(t, body).code != "internal" {
		t.Errorf("POST through a registry failure answered %d %v, want 500 internal", status, body)
	}
}

// A load streams the tarball through to the store with the tag from the query, and answers every image it unpacked.
func TestLoadingAnImageStreamsTheArchive(t *testing.T) {
	s := seed(t)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.server.URL+"/v0/images/load?tag=app:v1", strings.NewReader("tar bytes"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var body struct {
		Images []image.Image `json:"images"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(body.Images) != 1 || body.Images[0].Reference != "app:v1" {
		t.Errorf("POST /v0/images/load answered %d %+v", resp.StatusCode, body)
	}
	if s.stores.archive != "tar bytes" || s.stores.ref != "app:v1" {
		t.Errorf("the store got %q tagged %q, want the body tagged app:v1", s.stores.archive, s.stores.ref)
	}
}

// An archive the store refuses is the caller's input, so the load is a 400 that keeps the reason.
func TestLoadingABadArchiveIsABadRequest(t *testing.T) {
	s := seed(t)
	s.stores.err = &sandbox.RequestError{Err: image.ErrBadArchive}

	status, body := send(t, s.server, http.MethodPost, "/v0/images/load", "not a tar")
	if status != http.StatusBadRequest || errorOf(t, body).code != "invalid_request" || !strings.Contains(errorOf(t, body).message, "bad image archive") {
		t.Errorf("POST of a bad archive answered %d %v, want 400 invalid_request naming the archive", status, body)
	}
}

// A reference carries slashes, so the route must hand the store the whole of it and not one segment.
func TestRemovingAnImageKeepsTheWholeReference(t *testing.T) {
	s := seed(t)
	s.stores.warnings = []string{"a blob was not reclaimed"}

	status, body := send(t, s.server, http.MethodDelete, "/v0/images/docker.io/library/alpine:3.20?force=true", "")
	if status != http.StatusOK {
		t.Fatalf("DELETE of an image answered %d %v", status, body)
	}
	if s.stores.ref != "docker.io/library/alpine:3.20" || !s.stores.force {
		t.Errorf("the store got %q, forced %v", s.stores.ref, s.stores.force)
	}

	warnings, ok := body["warnings"].([]any)
	if !ok || len(warnings) != 1 {
		t.Errorf("the warnings are %v", body["warnings"])
	}
}

func TestRemovingAReferencedImageIsAConflict(t *testing.T) {
	s := seed(t)
	s.stores.err = &sandbox.HeldError{Subject: "image alpine:3.20", Verb: "referenced by", Noun: "sandbox", Users: []string{"quiet-heron-3f0a"}, Fix: "remove the sandbox first, or pass --force"}

	status, body := send(t, s.server, http.MethodDelete, "/v0/images/alpine:3.20", "")
	if status != http.StatusConflict || !strings.Contains(errorOf(t, body).message, "quiet-heron-3f0a") {
		t.Errorf("DELETE of a referenced image answered %d %v, want 409", status, body)
	}
}

func TestAMissingImageIsNotFound(t *testing.T) {
	s := seed(t)
	s.stores.err = image.ErrNotFound

	status, body := send(t, s.server, http.MethodDelete, "/v0/images/alpine:3.20", "")
	if status != http.StatusNotFound {
		t.Errorf("DELETE of a missing image answered %d %v, want 404", status, body)
	}
}

func TestPruneAnswersWhatItRemovedAndWhatItLeft(t *testing.T) {
	s := seed(t)
	s.stores.removed = []string{"docker.io/library/alpine:3.20"}
	s.stores.warnings = []string{"a blob was not reclaimed"}

	status, body := send(t, s.server, http.MethodPost, "/v0/images/prune", "")
	if status != http.StatusOK {
		t.Fatalf("POST /v0/images/prune answered %d %v", status, body)
	}

	removed, ok := body["removed"].([]any)
	if !ok || len(removed) != 1 || removed[0] != "docker.io/library/alpine:3.20" {
		t.Errorf("the removed images are %v", body["removed"])
	}
	if warnings, ok := body["warnings"].([]any); !ok || len(warnings) != 1 {
		t.Errorf("the warnings are %v", body["warnings"])
	}
}

// A prune that removed nothing still answers an array, so a client never reads null as a list.
func TestPruneThatRemovesNothingAnswersAnEmptyArray(t *testing.T) {
	s := seed(t)

	status, body := send(t, s.server, http.MethodPost, "/v0/images/prune", "")
	if status != http.StatusOK {
		t.Fatalf("POST /v0/images/prune answered %d %v", status, body)
	}
	if removed, ok := body["removed"].([]any); !ok || len(removed) != 0 {
		t.Errorf("the removed images are %#v, want []", body["removed"])
	}
	if _, ok := body["warnings"]; ok {
		t.Errorf("the warnings are %v, want the key absent", body["warnings"])
	}
}
