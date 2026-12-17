package sandbox_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/runspec"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/secret"
)

const imageRoots = "-----BEGIN CERTIFICATE-----\nimage-root\n-----END CERTIFICATE-----\n"

// granted wires the service over a stopped sandbox whose bundle is on disk, which is what a grant edits.
func granted(t *testing.T, r *recorder, sb models.Sandbox, env ...string) (*sandbox.Service, layers, bundle.Bundle) {
	t.Helper()

	return grantedWith(t, r, sb, nil, env...)
}

// grantedWith is granted over a service that tune adjusts first.
func grantedWith(t *testing.T, r *recorder, sb models.Sandbox, tune []func(*sandbox.Config), env ...string) (*sandbox.Service, layers, bundle.Bundle) {
	t.Helper()

	svc, l := newService(t, r, sb, tune...)
	l.repo.stateDir = t.TempDir()

	rootfs := filepath.Join(t.TempDir(), "rootfs")
	if err := os.MkdirAll(filepath.Join(rootfs, "etc/ssl/certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "etc/ssl/certs/ca-certificates.crt"), []byte(imageRoots), 0o644); err != nil {
		t.Fatal(err)
	}

	builder, err := bundle.New("/usr/local/bin/shard-init")
	if err != nil {
		t.Fatalf("bundle.New: %v", err)
	}

	spec := runspec.Resolve(models.SandboxSpec{ID: sb.ID, StateDir: l.repo.stateDir, RootFS: rootfs, Env: env},
		models.ImageConfig{})

	b, err := builder.Build(spec)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if _, err := l.secrets.Set("TOKEN", "s3cr3t", []string{"api.example.com"}, ""); err != nil {
		t.Fatalf("secrets.Set: %v", err)
	}

	return svc, l, b
}

func guestEnv(t *testing.T, b bundle.Bundle, name string) (string, bool) {
	t.Helper()

	rt, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}

	for _, entry := range rt.Env {
		if key, value, ok := strings.Cut(entry, "="); ok && key == name {
			return value, true
		}
	}

	return "", false
}

func TestGrantSecretPlantsThePlaceholderTheCAAndTheRecord(t *testing.T) {
	r := &recorder{}
	svc, l, b := granted(t, r, stopped())

	sb, err := svc.GrantSecret(context.Background(), "web", "TOKEN", sandbox.GrantRequest{})
	if err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}

	if !slices.Contains(sb.Secrets, "TOKEN") {
		t.Errorf("the record holds %v, want the grant", sb.Secrets)
	}
	if value, _ := guestEnv(t, b, "TOKEN"); value != secret.DefaultPlaceholder("TOKEN") {
		t.Errorf("$TOKEN = %q, want the placeholder", value)
	}

	trusted, _ := guestEnv(t, b, "SSL_CERT_FILE")
	if trusted != "/etc/ssl/certs/ca-certificates.crt" {
		t.Errorf("SSL_CERT_FILE = %q, want the path the image reads", trusted)
	}
	merged, err := os.ReadFile(filepath.Join(b.Upper, trusted))
	if err != nil {
		t.Fatalf("read the merged CA bundle: %v", err)
	}
	if !strings.HasPrefix(string(merged), imageRoots) || len(merged) == len(imageRoots) {
		t.Errorf("the merged bundle is not the image roots plus the proxy CA:\n%s", merged)
	}

	// The grant fronts the sandbox, so the host must send its web ports to the proxy.
	if !slices.Contains(r.calls, "net.Reapply") {
		t.Errorf("the grant did not reapply the host rules: %v", r.calls)
	}
	if !slices.Contains(l.repo.sb.Secrets, "TOKEN") {
		t.Errorf("the stored record holds %v", l.repo.sb.Secrets)
	}
}

func TestGrantSecretTakesASecondCall(t *testing.T) {
	svc, _, b := granted(t, &recorder{}, stopped())

	if _, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	if _, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{}); err != nil {
		t.Fatalf("the second GrantSecret: %v", err)
	}

	if value, _ := guestEnv(t, b, "TOKEN"); value != secret.DefaultPlaceholder("TOKEN") {
		t.Errorf("$TOKEN = %q after two grants", value)
	}
}

func TestGrantSecretRefusesARunningSandbox(t *testing.T) {
	svc, _, _ := granted(t, &recorder{}, running())

	_, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{})
	if err == nil {
		t.Fatal("the grant took a running sandbox")
	}
	if !strings.Contains(err.Error(), "stop it first") {
		t.Errorf("the error does not name the fix: %v", err)
	}
}

func TestGrantSecretRefusesAPausedSandbox(t *testing.T) {
	svc, _, _ := granted(t, &recorder{}, pausedSandbox())

	_, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{})
	if err == nil {
		t.Fatal("the grant took a paused sandbox, whose checkpoint already holds the environment")
	}
	if !strings.Contains(err.Error(), "sandbox web") {
		t.Errorf("the refusal %v names the sandbox by its id, want the name its user gave", err)
	}
}

func TestGrantSecretRefusesASecretThatDoesNotExist(t *testing.T) {
	svc, _, b := granted(t, &recorder{}, stopped())
	before := config(t, b)

	_, err := svc.GrantSecret(context.Background(), "sandbox1", "MISSING", sandbox.GrantRequest{})
	if err == nil {
		t.Fatal("the grant took a secret the store does not hold")
	}
	if !strings.Contains(err.Error(), "shard secret set") {
		t.Errorf("the error does not name the fix: %v", err)
	}
	if config(t, b) != before {
		t.Error("the refused grant rewrote config.json")
	}
}

func TestGrantSecretRefusesANameTheGuestHoldsAndWritesNothing(t *testing.T) {
	svc, l, b := granted(t, &recorder{}, stopped(), "TOKEN=of-its-own")
	before := config(t, b)

	_, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{})
	if _, ok := errors.AsType[*sandbox.RequestError](err); !ok {
		t.Fatalf("grant = %v, want a request error for a name the guest environment already holds", err)
	}

	if config(t, b) != before {
		t.Error("the refused grant rewrote config.json")
	}
	// The CA is the other write a grant makes, and a refused one must not have planted it either.
	if _, err := os.Stat(filepath.Join(b.Upper, "etc/ssl/certs/ca-certificates.crt")); !os.IsNotExist(err) {
		t.Errorf("the refused grant wrote the writable layer: %v", err)
	}
	if len(l.repo.sb.Secrets) != 0 {
		t.Errorf("the record holds %v after a refused grant", l.repo.sb.Secrets)
	}
}

// An environment the daemon cannot read is its own fault, so the answer is a 500 that names no host path.
func TestGrantSecretOverAnUnreadableEnvironmentIsNoBadRequest(t *testing.T) {
	svc, _, b := granted(t, &recorder{}, stopped())
	if err := os.WriteFile(filepath.Join(b.Dir, "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{})
	var request *sandbox.RequestError
	if err == nil || errors.As(err, &request) {
		t.Fatalf("grant = %v, want a failure that is not the request's fault", err)
	}
	if public, ok := sandbox.PublicText(err); ok {
		t.Errorf("public text = %q, want none for a host failure", public)
	}
}

// SHARD-766: the image is the request's fault, so the grant names it and the fix instead of a 500.
func TestGrantSecretRefusesAnImageWithNoCABundle(t *testing.T) {
	svc, _, b := granted(t, &recorder{}, withImage(stopped()))
	dropRoots(t, b)

	_, err := svc.GrantSecret(t.Context(), "sandbox1", "TOKEN", sandbox.GrantRequest{})

	if public, ok := sandbox.PublicText(err); !ok || public != noRootsText {
		t.Fatalf("grant = %v, want the public text %q", err, noRootsText)
	}
}

const noRootsText = "image index.docker.io/library/alpine:3.20 has no CA bundle, which a sandbox with a secret or a policy needs: use an image with ca-certificates"

// dropRoots takes the CA bundle out of the image under b, as node:22-bookworm-slim ships.
func dropRoots(t *testing.T, b bundle.Bundle) {
	t.Helper()

	rt, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}
	if err := os.Remove(filepath.Join(rt.RootFS, "etc/ssl/certs/ca-certificates.crt")); err != nil {
		t.Fatal(err)
	}
}

func TestUngrantSecretTakesThePlaceholderBackAndLeavesTheCA(t *testing.T) {
	svc, l, b := granted(t, &recorder{}, stopped())

	if _, err := svc.GrantSecret(context.Background(), "sandbox1", "TOKEN", sandbox.GrantRequest{}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}

	sb, err := svc.UngrantSecret(context.Background(), "sandbox1", "TOKEN")
	if err != nil {
		t.Fatalf("UngrantSecret: %v", err)
	}

	if slices.Contains(sb.Secrets, "TOKEN") {
		t.Errorf("the record still holds %v", sb.Secrets)
	}
	if _, held := guestEnv(t, b, "TOKEN"); held {
		t.Error("the guest environment still holds the placeholder")
	}
	if _, held := guestEnv(t, b, "SSL_CERT_FILE"); !held {
		t.Error("the ungrant took the proxy CA away")
	}
	if len(l.repo.sb.Secrets) != 0 {
		t.Errorf("the stored record holds %v", l.repo.sb.Secrets)
	}

	// A second ungrant changes nothing, so an interrupted one is finished by a retry.
	if _, err := svc.UngrantSecret(context.Background(), "sandbox1", "TOKEN"); err != nil {
		t.Fatalf("the second UngrantSecret: %v", err)
	}
}

func TestSecretHoldersNamesEverySandboxThatGrantsIt(t *testing.T) {
	r := &recorder{}
	_, l, _ := granted(t, r, stopped())
	l.repo.left = []models.Sandbox{
		{ID: "sandbox1", Secrets: []string{"TOKEN"}},
		{ID: "sandbox2"},
		{ID: "sandbox3", Name: "web", Secrets: []string{"OTHER", "TOKEN"}},
	}

	holders, err := sandbox.SecretHolders(l.repo, "TOKEN")
	if err != nil {
		t.Fatalf("SecretHolders: %v", err)
	}
	if !slices.Equal(holders, []string{"sandbox1", "web"}) {
		t.Errorf("SecretHolders = %v", holders)
	}
}

// A placeholder change a guest still holds is refused as held, so the API answers in_use and names the holder.
func TestSetSecretRefusesAHeldPlaceholderAsHeld(t *testing.T) {
	root := t.TempDir()
	var holders []string
	secrets, err := secret.New(filepath.Join(root, "secrets"), func(string) ([]string, error) { return holders, nil })
	if err != nil {
		t.Fatal(err)
	}
	stores := sandbox.NewStores(sandbox.StoresConfig{Secrets: secrets})

	if _, err := stores.SetSecret("TOKEN", sandbox.SecretRequest{Value: "old-value-1", Destinations: []string{"a.example.com"}, Placeholder: "sk_test_first001"}); err != nil {
		t.Fatal(err)
	}
	holders = []string{"sandbox1"}
	_, err = stores.SetSecret("TOKEN", sandbox.SecretRequest{Value: "new-value-2", Placeholder: "sk_test_second02"})

	var held *sandbox.HeldError
	if !errors.As(err, &held) || !slices.Equal(held.Users, []string{"sandbox1"}) {
		t.Fatalf("a change of a held placeholder = %v, want a HeldError naming sandbox1", err)
	}
	if !strings.Contains(err.Error(), "secret TOKEN is granted to sandbox sandbox1") || !strings.Contains(err.Error(), "ungrant it first") {
		t.Errorf("the refusal reads %q", err.Error())
	}

	if err := secrets.Remove("TOKEN", nil); err != nil {
		t.Fatal(err)
	}
	_, err = stores.SetSecret("TOKEN", sandbox.SecretRequest{Value: "new-value-2", Destinations: []string{"a.example.com"}})
	if !errors.As(err, &held) || !strings.Contains(err.Error(), "still hold the placeholder of the removed secret") {
		t.Errorf("a set after a forced remove = %v, want a HeldError for the removed secret", err)
	}
}

func config(t *testing.T, b bundle.Bundle) string {
	t.Helper()

	blob, err := os.ReadFile(filepath.Join(b.Dir, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}

	return string(blob)
}

// The proxy sets the trust variables itself, so a secret of that name is refused before the CA is planted.
func TestGrantSecretRefusesATrustVariableNameAndWritesNothing(t *testing.T) {
	for _, name := range bundle.TrustEnv {
		t.Run(name, func(t *testing.T) {
			svc, l, b := granted(t, &recorder{}, stopped())
			if _, err := l.secrets.Set(name, "s3cr3t", []string{"api.example.com"}, ""); err != nil {
				t.Fatalf("secrets.Set: %v", err)
			}
			before := config(t, b)

			_, err := svc.GrantSecret(context.Background(), "sandbox1", name, sandbox.GrantRequest{})
			if err == nil || !strings.Contains(err.Error(), "trust store") {
				t.Fatalf("GrantSecret = %v, want a refusal that names the trust store", err)
			}
			if config(t, b) != before {
				t.Error("the refused grant rewrote config.json")
			}
			if _, err := os.Stat(filepath.Join(b.Upper, "etc/ssl/certs/ca-certificates.crt")); !os.IsNotExist(err) {
				t.Errorf("the refused grant wrote the writable layer: %v", err)
			}
		})
	}
}

// An ungrant of a name the record never held leaves the image's own variable of that name where it is.
func TestUngrantSecretLeavesAVariableTheGrantNeverPlanted(t *testing.T) {
	svc, _, b := granted(t, &recorder{}, stopped(), "TOKEN=of-its-own")
	before := config(t, b)

	sb, err := svc.UngrantSecret(context.Background(), "sandbox1", "TOKEN")
	if err != nil {
		t.Fatalf("UngrantSecret: %v", err)
	}
	if len(sb.Secrets) != 0 {
		t.Errorf("the record holds %v", sb.Secrets)
	}
	if config(t, b) != before {
		t.Error("the ungrant rewrote config.json")
	}
	if value, held := guestEnv(t, b, "TOKEN"); !held || value != "of-its-own" {
		t.Errorf("the guest environment holds TOKEN=%q, %v; want the image's own", value, held)
	}
}

// A grant under another variable plants the placeholder there and records where, so the ungrant takes that variable back.
func TestGrantSecretUnderAnotherVariable(t *testing.T) {
	svc, l, b := granted(t, &recorder{}, stopped())

	sb, err := svc.GrantSecret(t.Context(), "web", "TOKEN", sandbox.GrantRequest{Env: "GITHUB_TOKEN"})
	if err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	if value, _ := guestEnv(t, b, "GITHUB_TOKEN"); value != secret.DefaultPlaceholder("TOKEN") {
		t.Errorf("$GITHUB_TOKEN = %q, want the placeholder", value)
	}
	if _, held := guestEnv(t, b, "TOKEN"); held {
		t.Error("the grant also set $TOKEN")
	}
	if sb.SecretEnv["TOKEN"] != "GITHUB_TOKEN" || l.repo.sb.SecretEnv["TOKEN"] != "GITHUB_TOKEN" {
		t.Errorf("the record holds %v, want TOKEN in GITHUB_TOKEN", l.repo.sb.SecretEnv)
	}

	if _, err := svc.GrantSecret(t.Context(), "web", "TOKEN", sandbox.GrantRequest{Env: "GITHUB_TOKEN"}); err != nil {
		t.Errorf("the same grant again: %v", err)
	}
	_, err = svc.GrantSecret(t.Context(), "web", "TOKEN", sandbox.GrantRequest{})
	if !isRequestError(err) || !strings.Contains(err.Error(), "ungrant it first") {
		t.Errorf("a grant of the held secret into another variable = %v, want a refusal", err)
	}

	sb, err = svc.UngrantSecret(t.Context(), "web", "TOKEN")
	if err != nil {
		t.Fatalf("UngrantSecret: %v", err)
	}
	if _, held := guestEnv(t, b, "GITHUB_TOKEN"); held {
		t.Error("the ungrant left $GITHUB_TOKEN")
	}
	if len(sb.Secrets) != 0 || sb.SecretEnv != nil {
		t.Errorf("the record holds %v %v after the ungrant", sb.Secrets, sb.SecretEnv)
	}
}

// Two grants in one variable would leave one of them unreachable, and a variable the proxy owns would lose the placeholder.
func TestGrantSecretRefusesAVariableTheSandboxAlreadyUses(t *testing.T) {
	svc, l, b := granted(t, &recorder{}, stopped())
	if _, err := l.secrets.Set("OTHER", "0th3r-value", []string{"api.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GrantSecret(t.Context(), "web", "TOKEN", sandbox.GrantRequest{Env: "GITHUB_TOKEN"}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	before := config(t, b)

	for _, req := range []sandbox.GrantRequest{{Env: "GITHUB_TOKEN"}, {Env: "SSL_CERT_FILE"}, {Env: "1BAD"}, {Env: "X", NoEnv: true}} {
		if _, err := svc.GrantSecret(t.Context(), "web", "OTHER", req); !isRequestError(err) {
			t.Errorf("GrantSecret(%+v) = %v, want a request error", req, err)
		}
	}
	if config(t, b) != before {
		t.Error("a refused grant rewrote config.json")
	}
}

// The proxy finds a secret by its placeholder among one sandbox's grants, so one sandbox may hold a placeholder once.
func TestGrantSecretRefusesASecondSecretOfOnePlaceholder(t *testing.T) {
	svc, l, b := granted(t, &recorder{}, stopped())
	for _, name := range []string{"TENANT_A_TOKEN", "TENANT_B_TOKEN"} {
		if _, err := l.secrets.Set(name, "value-of-"+name, []string{"api.example.com"}, "ghp_placeholder01"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.GrantSecret(t.Context(), "web", "TENANT_A_TOKEN", sandbox.GrantRequest{Env: "GITHUB_TOKEN"}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	before := config(t, b)

	_, err := svc.GrantSecret(t.Context(), "web", "TENANT_B_TOKEN", sandbox.GrantRequest{Env: "OTHER_TOKEN"})
	if !isRequestError(err) || !strings.Contains(err.Error(), "share a placeholder") {
		t.Errorf("a second secret of the placeholder = %v, want a refusal", err)
	}
	if config(t, b) != before {
		t.Error("the refused grant rewrote config.json")
	}
}

// A grant with no variable writes nothing in the guest, so a live or paused sandbox already behind the proxy takes it at once, and gives it back.
func TestAGrantWithNoVariableTakesALiveSandboxBehindTheProxy(t *testing.T) {
	for name, sb := range map[string]models.Sandbox{"running": running(), "paused": pausedSandbox()} {
		t.Run(name, func(t *testing.T) { grantAndUngrantLive(t, sb) })
	}
}

// grantAndUngrantLive grants TOKEN with no variable to a sandbox a policy fronts and takes it back, on a host whose
// rules cannot be reapplied: a sandbox that stays fronted changes no rule, so neither verb may report a failure.
func grantAndUngrantLive(t *testing.T, sb models.Sandbox) {
	t.Helper()

	sb.Policy = "locked"
	r := &recorder{fail: []string{"net.Reapply"}}
	svc, l, _ := granted(t, r, sb)

	got, err := svc.GrantSecret(t.Context(), "sandbox1", "TOKEN", sandbox.GrantRequest{NoEnv: true})
	if err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	if variable, ok := got.SecretEnv["TOKEN"]; !slices.Contains(got.Secrets, "TOKEN") || !ok || variable != "" {
		t.Errorf("the record holds %v %v, want TOKEN with no variable", got.Secrets, got.SecretEnv)
	}
	if !slices.Contains(l.repo.sb.Secrets, "TOKEN") {
		t.Errorf("the stored record holds %v", l.repo.sb.Secrets)
	}

	got, err = svc.UngrantSecret(t.Context(), "sandbox1", "TOKEN")
	if err != nil {
		t.Fatalf("UngrantSecret: %v", err)
	}
	if len(got.Secrets) != 0 || got.SecretEnv != nil {
		t.Errorf("the record holds %v %v after the ungrant", got.Secrets, got.SecretEnv)
	}
	if slices.Contains(r.calls, "net.Reapply") {
		t.Errorf("a sandbox that stayed fronted had its rules reapplied: %v", r.calls)
	}
}

// A forced removal leaves the guest its custom placeholder; a grant of another secret under it waits for the ungrant.
func TestAGrantWaitsForASecretRemovedWhileGrantedToBeUngranted(t *testing.T) {
	svc, l, _ := granted(t, &recorder{}, stopped())
	setSecrets(t, l.secrets, map[string]string{"OLD": "ghp_shared01", "NEW": "ghp_shared01"})
	grantNoEnv(t, svc, "OLD")
	if err := l.secrets.Remove("OLD", nil); err != nil {
		t.Fatal(err)
	}

	_, err := svc.GrantSecret(t.Context(), "sandbox1", "NEW", sandbox.GrantRequest{NoEnv: true})
	if !isRequestError(err) || !strings.Contains(err.Error(), "ungrant OLD") {
		t.Fatalf("a grant beside a secret removed while granted = %v, want a refusal that names the ungrant", err)
	}

	if _, err := svc.UngrantSecret(t.Context(), "sandbox1", "OLD"); err != nil {
		t.Fatalf("UngrantSecret: %v", err)
	}
	grantNoEnv(t, svc, "NEW")
}

// A set that would move the placeholder of a secret being granted onto one the sandbox holds waits out the grant,
// then sees it and refuses, so one sandbox never holds two secrets of one placeholder.
func TestAPlaceholderMoveWaitsOutAGrantAndIsRefused(t *testing.T) {
	sb := stopped()
	sb.Secrets = []string{"OLD"}
	store, live := heldStore(t)
	svc, l, _ := grantedWith(t, &recorder{}, sb, []func(*sandbox.Config){func(cfg *sandbox.Config) { cfg.Secrets = store }})
	setSecrets(t, store, map[string]string{"OLD": "ghp_shared01", "NEW": "ghp_other01"})
	// The holders read the record only once both secrets exist, as a store that knew them before the grant would.
	live.repo = l.repo

	moved, early := race(&l.repo.onUpdate, func() error { return moveOnto(store, "NEW", "ghp_shared01") })
	grantNoEnv(t, svc, "NEW")
	if *early {
		t.Fatal("the placeholder move landed between the grant's check and its record")
	}

	var held *secret.HeldError
	if err := <-moved; !errors.As(err, &held) {
		t.Errorf("the move after the grant = %v, want a refusal that names the holder", err)
	}
}

// A move that races a create's pending record waits it out, then sees the record and refuses, so the guest never starts
// under a placeholder the store has moved on from, nor beside a second secret of one placeholder.
func TestAPlaceholderMoveWaitsOutACreateAndIsRefused(t *testing.T) {
	store, live := heldStore(t)
	svc, l := newService(t, &recorder{}, models.Sandbox{}, func(cfg *sandbox.Config) { cfg.Secrets = store })
	live.repo = l.repo
	setSecrets(t, store, map[string]string{"OLD": "ghp_shared01", "NEW": "ghp_other01"})

	moved, early := race(&l.repo.beforeRecord, func() error { return moveOnto(store, "NEW", "ghp_shared01") })
	req := alpine()
	req.Secrets = []string{"OLD", "NEW"}
	if _, err := svc.Prepare(t.Context(), req); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if *early {
		t.Fatal("the placeholder move landed between the create's check and its record")
	}

	var held *secret.HeldError
	if err := <-moved; !errors.As(err, &held) {
		t.Errorf("the move after the create = %v, want a refusal that names the holder", err)
	}
}

// A remove that races a grant's commit waits it out, then sees the grant and refuses, so only --force takes a granted secret.
func TestARemoveWaitsOutAGrantAndIsRefused(t *testing.T) {
	store, live := heldStore(t)
	svc, l, _ := grantedWith(t, &recorder{}, stopped(), []func(*sandbox.Config){func(cfg *sandbox.Config) { cfg.Secrets = store }})
	live.repo = l.repo
	setSecrets(t, store, map[string]string{"NEW": ""})
	stores := sandbox.NewStores(sandbox.StoresConfig{Repo: live, Secrets: store})

	removed, _ := race(&l.repo.onUpdate, func() error { return stores.RemoveSecret("NEW", false) })
	grantNoEnv(t, svc, "NEW")

	var held *sandbox.HeldError
	if err := <-removed; !errors.As(err, &held) {
		t.Errorf("the remove that raced the grant = %v, want a refusal that names the holder", err)
	}
	if _, err := store.Get("NEW"); err != nil {
		t.Errorf("the granted secret is gone: %v", err)
	}
}

// race runs verb on its own goroutine once the hook fires, and says whether it finished before the hook returned.
func race(hook *func(), verb func() error) (chan error, *bool) {
	done := make(chan error, 1)
	early := new(bool)
	*hook = func() {
		*hook = nil
		go func() { done <- verb() }()
		select {
		case err := <-done:
			*early = true
			done <- err
		case <-time.After(100 * time.Millisecond):
		}
	}

	return done, early
}

// heldStore is a secret store whose holders are read from the fake repository's record once live points at it.
func heldStore(t *testing.T) (*secret.Store, *liveRecord) {
	t.Helper()

	live := &liveRecord{}
	store, err := secret.New(filepath.Join(t.TempDir(), "secrets"), func(name string) ([]string, error) {
		return sandbox.SecretHolders(live, name)
	})
	if err != nil {
		t.Fatal(err)
	}

	return store, live
}

// liveRecord lists the one record a fake repository holds, as the daemon's repository lists every record.
type liveRecord struct{ repo *fakeRepo }

func (l *liveRecord) Get(string) (models.Sandbox, error) { return l.repo.sb, nil }

func (l *liveRecord) Resolve(ref string) (string, error) { return ref, nil }

func (l *liveRecord) List() ([]models.Sandbox, error) {
	if l.repo == nil {
		return nil, nil
	}

	return []models.Sandbox{l.repo.sb}, nil
}

func setSecrets(t *testing.T, store *secret.Store, placeholders map[string]string) {
	t.Helper()

	for name, placeholder := range placeholders {
		if _, err := store.Set(name, "value-of-"+name, []string{"api.example.com"}, placeholder); err != nil {
			t.Fatal(err)
		}
	}
}

func moveOnto(store *secret.Store, name, placeholder string) error {
	_, err := store.Set(name, "value-of-"+name, nil, placeholder)

	return err
}

func grantNoEnv(t *testing.T, svc *sandbox.Service, name string) {
	t.Helper()

	if _, err := svc.GrantSecret(t.Context(), "sandbox1", name, sandbox.GrantRequest{NoEnv: true}); err != nil {
		t.Fatalf("GrantSecret %s: %v", name, err)
	}
}

// Fronting a live guest would hand it a certificate it never trusted, and a variable cannot reach processes already running.
func TestALiveSandboxRefusesWhatWouldChangeItsGuest(t *testing.T) {
	svc, _, _ := granted(t, &recorder{}, running())

	_, err := svc.GrantSecret(t.Context(), "sandbox1", "TOKEN", sandbox.GrantRequest{NoEnv: true})
	if err == nil || !strings.Contains(err.Error(), "behind the proxy") {
		t.Errorf("a grant with no variable on a sandbox the proxy does not front = %v, want a refusal", err)
	}

	fronted := running()
	fronted.Policy = "locked"
	fronted.Secrets = []string{"TOKEN"}
	svc, _, _ = granted(t, &recorder{}, fronted)
	if _, err := svc.GrantSecret(t.Context(), "sandbox1", "TOKEN", sandbox.GrantRequest{Env: "GITHUB_TOKEN"}); err == nil || !strings.Contains(err.Error(), "stop it first") {
		t.Errorf("a grant with a variable on a running sandbox = %v, want a refusal", err)
	}
	if _, err := svc.UngrantSecret(t.Context(), "sandbox1", "TOKEN"); err == nil || !strings.Contains(err.Error(), "stop it first") {
		t.Errorf("an ungrant of a variable from a running sandbox = %v, want a refusal", err)
	}
}
