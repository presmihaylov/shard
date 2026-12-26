package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	ggcr "github.com/google/go-containerregistry/pkg/registry"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/presmihaylov/shard/pkg/registry"
)

func TestPullStopsAManifestOrAnIndexAtTheCap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(t *testing.T) (*httptest.Server, string)
	}{
		{"a manifest", func(t *testing.T) (*httptest.Server, string) {
			return servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
		}},
		{"an index larger than its manifest", servedBigIndex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, ref := tc.serve(t)
			first := descriptorOf(t, server, ref)

			dir := t.TempDir()
			_, err := openCapped(t, dir, server, registry.Limits{Manifest: first.Size - 1}).Pull(t.Context(), ref, nil)
			limit, ok := errors.AsType[*registry.LimitError](err)
			if !ok || limit.Flag != "--image-max-manifest-size" {
				t.Fatalf("got %v, want a LimitError that names --image-max-manifest-size", err)
			}
			fetch, ok := errors.AsType[*registry.FetchError](err)
			if !ok || !strings.Contains(fetch.Public(), "--image-max-manifest-size") {
				t.Errorf("the public text %q does not name the flag", fetch.Public())
			}
			assertNothingStored(t, dir, server)

			pull(t, openCapped(t, t.TempDir(), server, registry.Limits{Manifest: first.Size}), ref)
		})
	}
}

func TestPullStopsAConfigOverTheCapBeforeItIsFetched(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	manifest := manifestOf(t, server, ref)

	dir := t.TempDir()
	_, err := openCapped(t, dir, server, registry.Limits{Config: manifest.Config.Size - 1}).Pull(t.Context(), ref, nil)
	limit, ok := errors.AsType[*registry.LimitError](err)
	if !ok || limit.Flag != "--image-max-config-size" || limit.Size != manifest.Config.Size {
		t.Fatalf("got %v, want a LimitError for the %d byte config", err, manifest.Config.Size)
	}
	assertNothingStored(t, dir, server)

	pull(t, openCapped(t, t.TempDir(), server, registry.Limits{Config: manifest.Config.Size}), ref)
}

func TestPullStopsADownloadOverTheCapBeforeALayerMoves(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box", "/bin/run": "#!/bin/sh\n"})
	manifest := manifestOf(t, server, ref)
	total := manifest.Config.Size
	for _, layer := range manifest.Layers {
		total += layer.Size
	}

	dir := t.TempDir()
	_, err := openCapped(t, dir, server, registry.Limits{Download: total - 1}).Pull(t.Context(), ref, nil)
	limit, ok := errors.AsType[*registry.LimitError](err)
	if !ok || limit.Flag != "--image-max-download-size" || limit.Size != total {
		t.Fatalf("got %v, want a LimitError for the %d byte download", err, total)
	}
	assertNothingStored(t, dir, server)

	pull(t, openCapped(t, t.TempDir(), server, registry.Limits{Download: total}), ref)
}

func TestPullRefusesABlobWithANegativeSize(t *testing.T) {
	server := httptest.NewServer(ggcr.New())
	t.Cleanup(server.Close)

	img := imageFor(t, runtime.GOARCH, map[string]string{"/etc/hostname": "box"})
	blobs, err := name.ParseReference(hostOf(t, server) + "/shard/app:blobs")
	if err != nil {
		t.Fatalf("parse the reference: %v", err)
	}
	if err := remote.Write(blobs, img, remote.WithTransport(server.Client().Transport)); err != nil {
		t.Fatalf("push %s: %v", blobs, err)
	}

	manifest, err := img.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	manifest.Layers[0].Size = -1
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("encode the manifest: %v", err)
	}
	putManifest(t, server, "1.0", manifest.MediaType, raw)

	// No cap is set: ggcr reads a blob of negative size without any bound, so the refusal never waits for one.
	dir := t.TempDir()
	_, err = openCapped(t, dir, server, registry.Limits{}).Pull(t.Context(), hostOf(t, server)+"/shard/app:1.0", nil)
	if err == nil || !strings.Contains(err.Error(), "negative size") {
		t.Fatalf("got %v, want the negative size refused", err)
	}
	assertNothingStored(t, dir, server)
}

func TestALimitErrorNamesTheCapTheWayTheFlagTakesIt(t *testing.T) {
	for _, tc := range []struct {
		err  registry.LimitError
		want string
	}{
		{
			registry.LimitError{What: "the config of r", Size: 12 << 20, Limit: 8 << 20, Flag: "--image-max-config-size"},
			"the config of r (12 MiB) is over the 8 MiB cap; start shard daemon with a larger --image-max-config-size to pull it",
		},
		{
			registry.LimitError{What: "the download of r", Size: 1505089768, Limit: 1 << 30, Flag: "--image-max-download-size"},
			"the download of r (1505089768 bytes) is over the 1 GiB cap; start shard daemon with a larger --image-max-download-size to pull it",
		},
		{
			registry.LimitError{What: "the file count of r", Limit: 1000000, Count: true, Flag: "--image-max-file-count"},
			"the file count of r is over the 1000000 cap; start shard daemon with a larger --image-max-file-count to pull it",
		},
		{registry.LimitError{What: "a path in r", Limit: 4096}, "a path in r is over the 4096 bytes cap"},
	} {
		if got := tc.err.Public(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

// servedBigIndex serves an index whose annotations make it larger than the one manifest it lists, so only the index can go over a cap.
func servedBigIndex(t *testing.T) (*httptest.Server, string) {
	t.Helper()

	server := httptest.NewServer(ggcr.New())
	t.Cleanup(server.Close)

	ref, err := name.ParseReference(hostOf(t, server) + "/shard/multi:1.0")
	if err != nil {
		t.Fatalf("parse the reference: %v", err)
	}

	index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
		Add:        imageFor(t, runtime.GOARCH, map[string]string{"/arch": runtime.GOARCH}),
		Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: runtime.GOARCH}},
	})
	annotated, ok := mutate.Annotations(index, map[string]string{"pad": strings.Repeat("x", 4096)}).(v1.ImageIndex)
	if !ok {
		t.Fatal("annotating an index did not give an index")
	}
	if err := remote.WriteIndex(ref, annotated, remote.WithTransport(server.Client().Transport)); err != nil {
		t.Fatalf("push the index %s: %v", ref, err)
	}

	listed, err := annotated.IndexManifest()
	if err != nil {
		t.Fatalf("IndexManifest: %v", err)
	}
	if child, whole := listed.Manifests[0].Size, descriptorOf(t, server, ref.Name()).Size; child >= whole-1 {
		t.Fatalf("the index is %d bytes and its manifest %d, so a cap under the index would stop the manifest too", whole, child)
	}

	return server, ref.Name()
}

func descriptorOf(t *testing.T, server *httptest.Server, ref string) *remote.Descriptor {
	t.Helper()

	parsed, err := name.ParseReference(ref)
	if err != nil {
		t.Fatalf("parse %s: %v", ref, err)
	}
	desc, err := remote.Get(parsed, remote.WithTransport(server.Client().Transport))
	if err != nil {
		t.Fatalf("get %s: %v", ref, err)
	}

	return desc
}

func manifestOf(t *testing.T, server *httptest.Server, ref string) *v1.Manifest {
	t.Helper()

	img, err := descriptorOf(t, server, ref).Image()
	if err != nil {
		t.Fatalf("read %s as an image: %v", ref, err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}

	return manifest
}

func openCapped(t *testing.T, dir string, server *httptest.Server, limits registry.Limits) *registry.Store {
	t.Helper()

	emptyDockerConfig(t)
	store, err := registry.Open(dir,
		registry.WithTransport(server.Client().Transport),
		registry.WithInsecureRegistries(hostOf(t, server)),
		registry.WithLimits(limits),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	return store
}

// assertNothingStored proves a refused pull left no index entry and wrote no blob.
func assertNothingStored(t *testing.T, dir string, server *httptest.Server) {
	t.Helper()

	images, err := openCapped(t, dir, server, registry.Limits{}).List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(images) != 0 {
		t.Errorf("the index holds %v after a refused pull", images)
	}

	blobs, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read the blobs: %v", err)
	}
	if len(blobs) != 0 {
		t.Errorf("a refused pull wrote %d blobs", len(blobs))
	}
}

// redirectedToCDN serves a registry whose manifests and blobs answer with a redirect to a /cdn/ path, which serves the
// blob as it is and, for a manifest, the bytes of oversized instead when it is set.
func redirectedToCDN(t *testing.T, oversized []byte) (*httptest.Server, string) {
	t.Helper()

	inner := ggcr.New()
	var pushed atomic.Bool
	server, ref := servedOverTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cdn, ok := strings.CutPrefix(r.URL.Path, "/cdn"); ok {
			if oversized != nil && strings.Contains(cdn, "/manifests/") {
				_, _ = w.Write(oversized)

				return
			}
			r.URL.Path = cdn
			inner.ServeHTTP(w, r)

			return
		}
		if pushed.Load() && r.Method == http.MethodGet && (strings.Contains(r.URL.Path, "/manifests/") || strings.Contains(r.URL.Path, "/blobs/")) {
			http.Redirect(w, r, "/cdn"+r.URL.Path, http.StatusTemporaryRedirect)

			return
		}
		inner.ServeHTTP(w, r)
	}))
	pushed.Store(true)

	return server, ref
}

func TestTheManifestCapHoldsAcrossARedirect(t *testing.T) {
	const limit = 4096
	server, ref := redirectedToCDN(t, []byte(strings.Repeat(" ", 4*limit)))
	store := openGuarded(t, server, registry.WithPrivateRegistries("127.0.0.1"), registry.WithLimits(registry.Limits{Manifest: limit}))

	for name, ctx := range map[string]context.Context{"the socket's transport": t.Context(), "a remote create's transport": guarded(t)} {
		_, err := store.Pull(ctx, ref, nil)
		if limit, ok := errors.AsType[*registry.LimitError](err); !ok || limit.Flag != "--image-max-manifest-size" {
			t.Errorf("on %s a redirected manifest answered %v, want a LimitError that names --image-max-manifest-size", name, err)
		}
	}
}

// Only a chain that started at a manifest is capped, so a layer a CDN serves still downloads in full.
func TestALayerBehindARedirectStillDownloads(t *testing.T) {
	server, ref := redirectedToCDN(t, nil)
	first := descriptorOf(t, server, ref)
	store := openGuarded(t, server, registry.WithPrivateRegistries("127.0.0.1"), registry.WithLimits(registry.Limits{Manifest: first.Size}))

	for name, ctx := range map[string]context.Context{"the socket's transport": t.Context(), "a remote create's transport": guarded(t)} {
		if _, err := store.Pull(ctx, ref, nil); err != nil {
			t.Errorf("on %s a pull through the CDN answered %v, want the image", name, err)
		}
	}
}
