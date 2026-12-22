package registry_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	ggcr "github.com/google/go-containerregistry/pkg/registry"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/presmihaylov/shard/pkg/registry"
)

func TestPullThenGetOffline(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	store := openStore(t, server)

	pulled := pull(t, store, ref)

	if pulled.Size <= 0 {
		t.Errorf("got size %d, want the sum of the layers", pulled.Size)
	}

	// The registry goes away, so anything that answers now answered from disk.
	server.Close()

	cached, err := store.Get(ref)
	if err != nil {
		t.Fatalf("Get after the registry closed: %v", err)
	}

	if cached.Digest != pulled.Digest {
		t.Errorf("got digest %s, want %s", cached.Digest, pulled.Digest)
	}

	layers, err := cached.Layers()
	if err != nil {
		t.Fatalf("Layers: %v", err)
	}

	if len(layers) != 1 {
		t.Fatalf("got %d layers, want 1", len(layers))
	}

	cfg, err := cached.Config()
	if err != nil {
		t.Fatalf("Config: %v", err)
	}

	if len(cfg.Config.Entrypoint) == 0 {
		t.Error("the cached config lost the entrypoint")
	}
}

// A host with no ~/.docker/config.json and a broken auth file elsewhere still pulls in a test.
func TestAPullNeverReadsTheHostAuthFiles(t *testing.T) {
	home := t.TempDir()
	broken := filepath.Join(home, "auth.json")
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", home)
	t.Setenv("REGISTRY_AUTH_FILE", broken)
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})

	pull(t, openStore(t, server), ref)
}

func TestPullIsReachableFromASecondStore(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	dir := t.TempDir()
	store := openStoreAt(t, dir, server)

	pull(t, store, ref)

	server.Close()

	// A fresh process reads the same layout, which is the whole point of caching on disk.
	reopened, err := registry.Open(dir)
	if err != nil {
		t.Fatalf("Open the second time: %v", err)
	}

	if _, err := reopened.Get(ref); err != nil {
		t.Fatalf("Get from the reopened store: %v", err)
	}
}

func TestGetMissingImage(t *testing.T) {
	store := openStore(t, nil)

	if _, err := store.Get("app:1.0"); !errors.Is(err, registry.ErrNotCached) {
		t.Fatalf("got %v, want ErrNotCached", err)
	}
}

func TestPullPicksTheHostArchitectureOutOfAManifestList(t *testing.T) {
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}

	// The foreign entry goes first, so a pick by list order fails and only a pick by platform passes.
	server, ref := servedIndex(t, "app:1.0", other, runtime.GOARCH)

	pulled := pull(t, openStore(t, server), ref)

	cfg, err := pulled.Config()
	if err != nil {
		t.Fatalf("Config: %v", err)
	}

	if cfg.Architecture != runtime.GOARCH {
		t.Errorf("got a %s image, want the %s one this host runs", cfg.Architecture, runtime.GOARCH)
	}

	// The same list through WithPlatform lands the other entry, so the pick is by platform and not by chance.
	pinned, err := registry.Open(t.TempDir(), registry.WithTransport(server.Client().Transport),
		registry.WithInsecureRegistries(hostOf(t, server)), registry.WithPlatform(v1.Platform{OS: "linux", Architecture: other}))
	if err != nil {
		t.Fatalf("Open with a platform: %v", err)
	}

	cfg, err = pull(t, pinned, ref).Config()
	if err != nil {
		t.Fatalf("Config of the pinned pull: %v", err)
	}

	if cfg.Architecture != other {
		t.Errorf("got a %s image through WithPlatform, want %s", cfg.Architecture, other)
	}
}

func TestListIsOrderedByReference(t *testing.T) {
	server, first := servedImage(t, "beta:1.0", map[string]string{"/beta": "1"})
	second := pushImage(t, server, "alpha:1.0", map[string]string{"/alpha": "1"})
	store := openStore(t, server)

	for _, ref := range []string{first, second} {
		pull(t, store, ref)
	}

	images, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(images) != 2 {
		t.Fatalf("got %d images, want 2", len(images))
	}

	if images[0].Reference >= images[1].Reference {
		t.Errorf("List is not ordered: %s came before %s", images[0].Reference, images[1].Reference)
	}
}

func TestPullTwiceKeepsOneEntry(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	store := openStore(t, server)

	for range 2 {
		pull(t, store, ref)
	}

	images, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(images) != 1 {
		t.Fatalf("got %d images, want 1", len(images))
	}
}

func TestRemoveDropsTheBlobs(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	dir := t.TempDir()
	store := openStoreAt(t, dir, server)

	pull(t, store, ref)

	if err := store.Remove(ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if _, err := store.Get(ref); !errors.Is(err, registry.ErrNotCached) {
		t.Fatalf("got %v after Remove, want ErrNotCached", err)
	}

	blobs, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	if len(blobs) != 0 {
		t.Errorf("got %d blobs after Remove, want none", len(blobs))
	}
}

func TestRemoveMissingImage(t *testing.T) {
	store := openStore(t, nil)

	if err := store.Remove("app:1.0"); !errors.Is(err, registry.ErrNotCached) {
		t.Fatalf("got %v, want ErrNotCached", err)
	}
}

func openStore(t *testing.T, server *httptest.Server) *registry.Store {
	t.Helper()

	return openStoreAt(t, t.TempDir(), server)
}

// emptyDockerConfig points DOCKER_CONFIG at a config.json of {}: a directory without one sends the keychain on to the host's REGISTRY_AUTH_FILE and Podman auth.
func emptyDockerConfig(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
}

func openStoreAt(t *testing.T, dir string, server *httptest.Server) *registry.Store {
	t.Helper()

	emptyDockerConfig(t)

	var opts []registry.Option
	if server != nil {
		opts = append(opts, registry.WithTransport(server.Client().Transport), registry.WithInsecureRegistries(hostOf(t, server)))
	}

	store, err := registry.Open(dir, opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	return store
}

func hostOf(t *testing.T, server *httptest.Server) string {
	t.Helper()

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse the server URL: %v", err)
	}

	return parsed.Host
}

func pull(t *testing.T, store *registry.Store, ref string) registry.Image {
	t.Helper()

	img, err := store.Pull(t.Context(), ref, nil)
	if err != nil {
		t.Fatalf("Pull %s: %v", ref, err)
	}

	return img
}

// servedImage starts an in-process registry and pushes one image into it.
func servedImage(t *testing.T, tag string, files map[string]string) (*httptest.Server, string) {
	t.Helper()

	server := httptest.NewServer(ggcr.New())
	t.Cleanup(server.Close)

	return server, pushImage(t, server, tag, files)
}

func pushImage(t *testing.T, server *httptest.Server, tag string, files map[string]string) string {
	t.Helper()

	host, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse the server URL: %v", err)
	}

	ref, err := name.ParseReference(host.Host + "/shard/" + tag)
	if err != nil {
		t.Fatalf("parse the reference: %v", err)
	}

	if err := remote.Write(ref, imageFor(t, "amd64", files), remote.WithTransport(server.Client().Transport)); err != nil {
		t.Fatalf("push %s: %v", ref, err)
	}

	return ref.Name()
}

// servedIndex starts an in-process registry and pushes one manifest list with an image per architecture, in that order.
func servedIndex(t *testing.T, tag string, archs ...string) (*httptest.Server, string) {
	t.Helper()

	server := httptest.NewServer(ggcr.New())
	t.Cleanup(server.Close)

	ref, err := name.ParseReference(hostOf(t, server) + "/shard/" + tag)
	if err != nil {
		t.Fatalf("parse the reference: %v", err)
	}

	var index v1.ImageIndex = empty.Index
	for _, arch := range archs {
		index = mutate.AppendManifests(index, mutate.IndexAddendum{
			Add:        imageFor(t, arch, map[string]string{"/arch": arch}),
			Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}},
		})
	}

	if err := remote.WriteIndex(ref, index, remote.WithTransport(server.Client().Transport)); err != nil {
		t.Fatalf("push the index %s: %v", ref, err)
	}

	return server, ref.Name()
}

func imageFor(t *testing.T, arch string, files map[string]string) v1.Image {
	t.Helper()

	img, err := mutate.AppendLayers(empty.Image, tarLayer(t, files))
	if err != nil {
		t.Fatalf("append the layer: %v", err)
	}

	img, err = mutate.ConfigFile(img, &v1.ConfigFile{
		OS:           "linux",
		Architecture: arch,
		Created:      v1.Time{Time: time.Unix(1700000000, 0).UTC()},
		Config:       v1.Config{Entrypoint: []string{"/bin/sh"}, Env: []string{"PATH=/usr/bin"}},
	})
	if err != nil {
		t.Fatalf("set the config: %v", err)
	}

	return img
}

// tarLayer builds a tar layer. A name that starts with .wh. is a whiteout, exactly as an image would carry it.
func tarLayer(t *testing.T, files map[string]string) v1.Layer {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	for path, content := range files {
		header := &tar.Header{Name: path, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("write the tar header for %s: %v", path, err)
		}

		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatalf("close the tar: %v", err)
	}

	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	})
	if err != nil {
		t.Fatalf("build the layer: %v", err)
	}

	return layer
}

func TestPullRefusesPlaintextHTTP(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	emptyDockerConfig(t)

	// The same store, minus the opt-in: ggcr would downgrade a loopback or RFC1918 registry silently.
	store, err := registry.Open(t.TempDir(), registry.WithTransport(server.Client().Transport))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	_, err = store.Pull(t.Context(), ref, nil)
	if err == nil {
		t.Fatal("Pull over plaintext http returned no error")
	}

	if !strings.Contains(err.Error(), "--insecure-registry") {
		t.Errorf("got %v, want an error that names --insecure-registry", err)
	}
}

func TestPullRefusesADotDotSegment(t *testing.T) {
	store := openStore(t, nil)

	_, err := store.Pull(t.Context(), "127.0.0.1:5000/../v2/app:1.0", nil)
	if !errors.Is(err, registry.ErrBadReference) || !strings.Contains(err.Error(), "path segment") {
		t.Fatalf("got %v, want a rejected .. segment as ErrBadReference", err)
	}
}

func TestPullRefusesATagThatResolvesToAnotherAlgorithm(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(t *testing.T, server *httptest.Server, img v1.Image)
	}{
		{"a platform manifest", func(t *testing.T, server *httptest.Server, img v1.Image) {
			raw, mediaType := rawManifest(t, img)
			digest := v1.Hash{Algorithm: "sha512", Hex: sha512Hex(raw)}
			putManifest(t, server, digest.String(), mediaType, raw)

			index, err := json.Marshal(v1.IndexManifest{
				SchemaVersion: 2,
				MediaType:     types.OCIImageIndex,
				Manifests: []v1.Descriptor{{
					MediaType: mediaType,
					Size:      int64(len(raw)),
					Digest:    digest,
					Platform:  &v1.Platform{OS: "linux", Architecture: runtime.GOARCH},
				}},
			})
			if err != nil {
				t.Fatalf("encode the index: %v", err)
			}
			putManifest(t, server, "1.0", types.OCIImageIndex, index)
		}},
		{"a config", func(t *testing.T, server *httptest.Server, img v1.Image) {
			manifest, err := img.Manifest()
			if err != nil {
				t.Fatalf("Manifest: %v", err)
			}
			config, err := img.RawConfigFile()
			if err != nil {
				t.Fatalf("RawConfigFile: %v", err)
			}
			manifest.Config.Digest = v1.Hash{Algorithm: "sha512", Hex: sha512Hex(config)}

			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatalf("encode the manifest: %v", err)
			}
			putManifest(t, server, "1.0", manifest.MediaType, raw)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, kept := servedImage(t, "kept:1.0", map[string]string{"/etc/hostname": "kept"})
			store := openStore(t, server)
			if _, err := store.Pull(t.Context(), kept, nil); err != nil {
				t.Fatalf("Pull %s: %v", kept, err)
			}

			img := imageFor(t, runtime.GOARCH, map[string]string{"/etc/hostname": "box"})
			blobs, err := name.ParseReference(hostOf(t, server) + "/shard/app:blobs")
			if err != nil {
				t.Fatalf("parse the reference: %v", err)
			}
			if err := remote.Write(blobs, img, remote.WithTransport(server.Client().Transport)); err != nil {
				t.Fatalf("push %s: %v", blobs, err)
			}
			tc.serve(t, server, img)

			_, err = store.Pull(t.Context(), hostOf(t, server)+"/shard/app:1.0", nil)
			if !errors.Is(err, registry.ErrBadReference) || !strings.Contains(err.Error(), "sha256 only") {
				t.Fatalf("got %v, want the tag refused as ErrBadReference", err)
			}

			images, err := store.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(images) != 1 || images[0].Reference != kept || images[0].Broken != nil {
				t.Errorf("the index holds %v after a refused pull, want only %s", images, kept)
			}
		})
	}
}

func rawManifest(t *testing.T, img v1.Image) ([]byte, types.MediaType) {
	t.Helper()

	raw, err := img.RawManifest()
	if err != nil {
		t.Fatalf("RawManifest: %v", err)
	}

	mediaType, err := img.MediaType()
	if err != nil {
		t.Fatalf("MediaType: %v", err)
	}

	return raw, mediaType
}

func sha512Hex(b []byte) string {
	sum := sha512.Sum512(b)
	return hex.EncodeToString(sum[:])
}

// putManifest stores raw under reference in shard/app as it stands, where remote.Write would name it by its sha256.
func putManifest(t *testing.T, server *httptest.Server, reference string, mediaType types.MediaType, raw []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL+"/v2/shard/app/manifests/"+reference, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}
	req.Header.Set("Content-Type", string(mediaType))

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("put the manifest %s: %v", reference, err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close the response: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("put the manifest %s: %s", reference, resp.Status)
	}
}

func TestPullRefusesADigestThatIsNotSHA256(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	store := openStore(t, server)

	byDigest := ref[:strings.LastIndex(ref, ":")] + "@sha512:" + strings.Repeat("ab", 64)
	_, err := store.Pull(t.Context(), byDigest, nil)
	if !errors.Is(err, registry.ErrBadReference) || !strings.Contains(err.Error(), "not sha256") {
		t.Fatalf("got %v, want a sha512 digest refused as ErrBadReference", err)
	}

	images, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(images) != 0 {
		t.Errorf("the index holds %v after a refused pull, want nothing", images)
	}
}

func TestPullRefusesAReferenceThatDoesNotParse(t *testing.T) {
	store := openStore(t, nil)

	for _, ref := range []string{":::not a ref:::", "has space/x:y"} {
		_, err := store.Pull(t.Context(), ref, nil)
		if !errors.Is(err, registry.ErrBadReference) {
			t.Errorf("Pull(%q) got %v, want ErrBadReference", ref, err)
		}
	}
}

func TestRemoveAcceptsTheDigestListPrints(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	store := openStore(t, server)

	pulled := pull(t, store, ref)

	byDigest := strings.Split(ref, ":")[0] + "@" + pulled.Digest
	if err := store.Remove(byDigest); err != nil {
		t.Fatalf("Remove by digest: %v", err)
	}

	if _, err := store.Get(ref); !errors.Is(err, registry.ErrNotCached) {
		t.Fatalf("got %v after Remove, want ErrNotCached", err)
	}
}

func TestRemoveNamesTheTagsTheStoreHolds(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	store := openStore(t, server)

	pull(t, store, ref)

	// The tag-less form parses as :latest, which the store does not hold, so the miss must name what it does.
	repository := strings.Split(ref, ":1.0")[0]
	err := store.Remove(repository)
	if !errors.Is(err, registry.ErrNotCached) {
		t.Fatalf("got %v, want ErrNotCached", err)
	}

	if !strings.Contains(err.Error(), ref) {
		t.Errorf("got %v, want an error that names the held tag %s", err, ref)
	}
}

func TestRemoveSurvivesATempBlobFromAKilledPull(t *testing.T) {
	server, first := servedImage(t, "beta:1.0", map[string]string{"/beta": "1"})
	second := pushImage(t, server, "alpha:1.0", map[string]string{"/alpha": "1"})
	dir := t.TempDir()
	store := openStoreAt(t, dir, server)

	for _, ref := range []string{first, second} {
		pull(t, store, ref)
	}

	// ggcr writes a layer through os.CreateTemp(dir, hash.Hex), so a killed pull leaves a name like this.
	blobs := filepath.Join(dir, "blobs", "sha256")
	debris := filepath.Join(blobs, strings.Repeat("a", 64)+"1234567890")
	if err := os.WriteFile(debris, []byte("partial"), 0o600); err != nil {
		t.Fatalf("plant the temp blob: %v", err)
	}

	if err := store.Remove(first); err != nil {
		t.Fatalf("Remove with a temp blob present: %v", err)
	}

	if _, err := os.Stat(debris); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temp blob survived the collect: %v", err)
	}
}

func TestListDegradesOnAnUnreadableEntry(t *testing.T) {
	server, first := servedImage(t, "beta:1.0", map[string]string{"/beta": "1"})
	second := pushImage(t, server, "alpha:1.0", map[string]string{"/alpha": "1"})
	dir := t.TempDir()
	store := openStoreAt(t, dir, server)

	broken := pull(t, store, first)
	pull(t, store, second)

	hex := strings.TrimPrefix(broken.Digest, "sha256:")
	if err := os.Remove(filepath.Join(dir, "blobs", "sha256", hex)); err != nil {
		t.Fatalf("remove the manifest blob: %v", err)
	}

	images, err := store.List()
	if err != nil {
		t.Fatalf("List with one broken entry: %v", err)
	}

	if len(images) != 2 {
		t.Fatalf("got %d images, want both entries listed", len(images))
	}

	for _, img := range images {
		if (img.Reference == first) != (img.Broken != nil) {
			t.Errorf("%s: got Broken %v, want it set only on the damaged entry", img.Reference, img.Broken)
		}
	}

	// The healthy image must still be removable, which ggcr's collector was not able to do.
	if err := store.Remove(second); err != nil {
		t.Fatalf("Remove the healthy image: %v", err)
	}
}

// A cached config edited in place keeps its file name, so only the hash tells it from what the pull verified.
func TestACachedConfigThatNoLongerHashesToItsDigestIsRefused(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	dir := t.TempDir()
	store := openStoreAt(t, dir, server)

	pulled := pull(t, store, ref)
	held, err := store.Get(ref)
	if err != nil {
		t.Fatalf("Get before the edit: %v", err)
	}

	manifest, err := v1.ParseManifest(bytes.NewReader(readBlob(t, dir, pulled.Digest)))
	if err != nil {
		t.Fatalf("parse the cached manifest: %v", err)
	}
	cfg, err := v1.ParseConfigFile(bytes.NewReader(readBlob(t, dir, manifest.Config.Digest.String())))
	if err != nil {
		t.Fatalf("parse the cached config: %v", err)
	}
	cfg.Config.Env = append(cfg.Config.Env, "INJECTED=1")
	edited, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("encode the edited config: %v", err)
	}
	writeBlob(t, dir, manifest.Config.Digest.String(), edited)

	if _, err := held.Config(); err == nil || !strings.Contains(err.Error(), "pull it again") {
		t.Errorf("Config of an image read before the edit: got %v, want a refusal", err)
	}
	if _, err := store.Get(ref); err == nil || !strings.Contains(err.Error(), "pull it again") {
		t.Errorf("Get: got %v, want a refusal", err)
	}
}

// The index names the manifest by digest, and the layout reads that file without hashing it.
func TestACachedManifestThatNoLongerHashesToItsDigestIsRefused(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	dir := t.TempDir()
	store := openStoreAt(t, dir, server)

	pulled := pull(t, store, ref)
	writeBlob(t, dir, pulled.Digest, append(readBlob(t, dir, pulled.Digest), '\n'))

	if _, err := store.Get(ref); err == nil || !strings.Contains(err.Error(), "pull it again") {
		t.Errorf("Get: got %v, want a refusal", err)
	}
	images, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(images) != 1 || images[0].Broken == nil {
		t.Errorf("List: got %+v, want the one entry marked broken", images)
	}
}

func blobPath(dir, digest string) string {
	return filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

func readBlob(t *testing.T, dir, digest string) []byte {
	t.Helper()
	raw, err := os.ReadFile(blobPath(dir, digest))
	if err != nil {
		t.Fatalf("read the blob %s: %v", digest, err)
	}

	return raw
}

func writeBlob(t *testing.T, dir, digest string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(blobPath(dir, digest), raw, 0o644); err != nil {
		t.Fatalf("write the blob %s: %v", digest, err)
	}
}

// A public route answers FetchError.Public, so the operator's fix survives and a helper's host path does not.
func TestAFetchErrorNamesOnlyTheRegistrysAnswer(t *testing.T) {
	server, ref := servedImage(t, "app:1.0", map[string]string{"/etc/hostname": "box"})
	emptyDockerConfig(t)

	plain, err := registry.Open(t.TempDir(), registry.WithTransport(server.Client().Transport))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, err = plain.Pull(t.Context(), ref, nil)
	var fetch *registry.FetchError
	if !errors.As(err, &fetch) || !strings.Contains(fetch.Public(), "--insecure-registry "+hostOf(t, server)) {
		t.Errorf("plaintext pull = %v, want a fetch error whose public text names the opt-in", err)
	}

	store := openStoreAt(t, t.TempDir(), server)
	missing := strings.Replace(ref, "app:1.0", "app:no-such-tag", 1)
	_, err = store.Pull(t.Context(), missing, nil)
	if !errors.As(err, &fetch) || fetch.Public() != missing+" is not in its registry; check the image name and tag" {
		t.Errorf("pull of a missing tag = %v, want a fetch error that says the registry has no such image", err)
	}

	helper := &registry.FetchError{Ref: ref, Err: errors.New("error getting credentials: exec /home/op/.docker/bin/docker-credential-desktop: permission denied")}
	if got := helper.Public(); strings.Contains(got, "/home/op") || got != ref+" could not be fetched from its registry; check that the registry is up, then retry" {
		t.Errorf("public text = %q, want the ref alone with no host path", got)
	}
}

// A tag can move after the pull, so only the digest names the files a sandbox stacks over (SHARD-585).
func TestPinnedNamesTheRepositoryAtTheDigest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	for ref, want := range map[string]string{
		"alpine:3.20":                              "index.docker.io/library/alpine@" + digest,
		"index.docker.io/library/alpine:3.20":      "index.docker.io/library/alpine@" + digest,
		"localhost:5000/team/app:v1":               "localhost:5000/team/app@" + digest,
		"index.docker.io/library/alpine@" + digest: "index.docker.io/library/alpine@" + digest,
	} {
		got, err := registry.Pinned(ref, digest)
		if err != nil || got != want {
			t.Errorf("Pinned(%q) = %q, %v, want %q", ref, got, err, want)
		}
	}
}
