package registry_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	ggcr "github.com/google/go-containerregistry/pkg/registry"

	"github.com/presmihaylov/shard/pkg/registry"
)

// servedOverTLS starts an in-process registry on 127.0.0.1 behind TLS, so the private address is the only thing a guarded pull trips on.
func servedOverTLS(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()

	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	return server, pushImage(t, server, "app:1.0", map[string]string{"/etc/hostname": "box"})
}

func openGuarded(t *testing.T, server *httptest.Server, opts ...registry.Option) *registry.Store {
	t.Helper()

	emptyDockerConfig(t)
	store, err := registry.Open(t.TempDir(), append([]registry.Option{registry.WithTransport(server.Client().Transport)}, opts...)...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	return store
}

func guarded(t *testing.T) context.Context {
	t.Helper()

	return registry.WithGuard(t.Context())
}

// refusedHost is the host a guarded pull refused, or a failure when it was refused for anything else.
func refusedHost(t *testing.T, err error) string {
	t.Helper()

	refused, ok := errors.AsType[*registry.PrivateAddressError](err)
	if !ok {
		t.Fatalf("the guarded pull answered %v, want a private address refusal", err)
	}

	return refused.Host
}

func TestAGuardedPullRefusesARegistryOnAPrivateAddress(t *testing.T) {
	server, ref := servedOverTLS(t, ggcr.New())
	store := openGuarded(t, server)

	_, err := store.Pull(guarded(t), ref, nil)
	if host := refusedHost(t, err); host != "127.0.0.1" {
		t.Errorf("refused %q, want 127.0.0.1", host)
	}
	fetch, ok := errors.AsType[*registry.FetchError](err)
	if !ok || !strings.Contains(fetch.Public(), "--private-registry 127.0.0.1") {
		t.Errorf("the public text of %v does not name the opt-in", err)
	}

	// The same store, unguarded, is the operator on the socket: it reaches the same registry.
	if _, err := store.Pull(t.Context(), ref, nil); err != nil {
		t.Errorf("the unguarded pull answered %v, want the image", err)
	}
}

func TestAGuardedPullRefusesANameThatResolvesToAPrivateAddress(t *testing.T) {
	server, ref := servedOverTLS(t, ggcr.New())
	store := openGuarded(t, server)
	byName := strings.Replace(ref, "127.0.0.1", "localhost", 1)

	_, err := store.Pull(guarded(t), byName, nil)
	if host := refusedHost(t, err); host != "localhost" {
		t.Errorf("refused %q, want localhost", host)
	}

	fetch, ok := errors.AsType[*registry.FetchError](err)
	if !ok {
		t.Fatalf("got %v, want a fetch error", err)
	}
	public := fetch.Public()
	if strings.Contains(public, "127.0.0.1") || strings.Contains(public, "::1") {
		t.Errorf("the public text %q names the address the host resolved to", public)
	}
}

// The first hop is opened, so only the guard on the redirect's own dial can refuse the blob host.
func TestAGuardedPullRefusesARedirectToAPrivateAddress(t *testing.T) {
	// Empty through the push, so only the pull's blob reads are sent on.
	var target atomic.Pointer[string]
	inner := ggcr.New()
	server, ref := servedOverTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := target.Load(); to != nil && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") && strings.HasPrefix(r.Host, "127.0.0.1") {
			http.Redirect(w, r, *to+r.URL.RequestURI(), http.StatusTemporaryRedirect)

			return
		}
		inner.ServeHTTP(w, r)
	}))
	to := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	target.Store(&to)
	store := openGuarded(t, server, registry.WithPrivateRegistries("127.0.0.1"))

	_, err := store.Pull(guarded(t), ref, nil)
	if host := refusedHost(t, err); host != "localhost" {
		t.Errorf("refused %q, want the redirect's localhost", host)
	}
	fetch, ok := errors.AsType[*registry.FetchError](err)
	if !ok || !strings.Contains(fetch.Public(), "--private-registry localhost") {
		t.Errorf("a refused redirect answered %v, want a public text that names the opt-in", err)
	}
}

func TestAPrivateRegistryOpensItsHostAndOnlyThePortItNames(t *testing.T) {
	server, ref := servedOverTLS(t, ggcr.New())
	host := hostOf(t, server)

	for _, opened := range []string{"127.0.0.1", host} {
		store := openGuarded(t, server, registry.WithPrivateRegistries(opened))
		if _, err := store.Pull(guarded(t), ref, nil); err != nil {
			t.Errorf("with --private-registry %s the guarded pull answered %v, want the image", opened, err)
		}
	}

	store := openGuarded(t, server, registry.WithPrivateRegistries("127.0.0.1:1"))
	_, err := store.Pull(guarded(t), ref, nil)
	refusedHost(t, err)
}

// An --insecure-registry host is a local registry the operator already opened, so a remote create keeps reaching it.
func TestAnInsecureRegistryStaysOpenToAGuardedPull(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	store := openStore(t, server)

	if _, err := store.Pull(guarded(t), ref, nil); err != nil {
		t.Errorf("the guarded pull of an insecure registry answered %v, want the image", err)
	}
}

func TestRegistryHostFoldsDockerHubIntoOneName(t *testing.T) {
	for ref, want := range map[string]string{
		"alpine:3.20":                              "docker.io",
		"docker.io/library/alpine:3.20":            "docker.io",
		"index.docker.io/library/alpine:3.20":      "docker.io",
		"registry-1.docker.io/library/alpine:3.20": "docker.io",
		"preslavmihaylov/eksecd-docker:latest":     "docker.io",
		"ghcr.io/org/app:1":                        "ghcr.io",
		"localhost:5000/app:1":                     "localhost:5000",
		"registry.example.com:8443/team/app@sha256:" + strings.Repeat("a", 64): "registry.example.com:8443",
	} {
		got, err := registry.RegistryHost(ref)
		if err != nil || got != want {
			t.Errorf("RegistryHost(%q) = %q, %v, want %q", ref, got, err, want)
		}
	}

	for _, host := range []string{"docker.io", "Index.Docker.IO", "registry-1.docker.io"} {
		if got := registry.NormalRegistry(host); got != "docker.io" {
			t.Errorf("NormalRegistry(%q) = %q, want docker.io", host, got)
		}
	}
	if got := registry.NormalRegistry("GHCR.io"); got != "ghcr.io" {
		t.Errorf("NormalRegistry(GHCR.io) = %q, want ghcr.io", got)
	}
}

// A remote create's pull runs on its own transport, so the manifest cap has to wrap that one too.
func TestAGuardedPullKeepsTheManifestCap(t *testing.T) {
	server, ref := servedOverTLS(t, ggcr.New())
	first := descriptorOf(t, server, ref)
	store := openGuarded(t, server, registry.WithPrivateRegistries("127.0.0.1"), registry.WithLimits(registry.Limits{Manifest: first.Size - 1}))

	_, err := store.Pull(guarded(t), ref, nil)
	if limit, ok := errors.AsType[*registry.LimitError](err); !ok || limit.Flag != "--image-max-manifest-size" {
		t.Fatalf("the guarded pull answered %v, want a LimitError that names --image-max-manifest-size", err)
	}
}
