package bundle_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
)

// family is one distro's trust store: the bundle its tool rebuilds, and the directory of local CAs that tool reads back in.
type family struct {
	bundle, anchors string
}

var families = map[string]family{
	"debian and alpine": {"etc/ssl/certs/ca-certificates.crt", "usr/local/share/ca-certificates"},
	"fedora and rhel":   {"etc/pki/tls/certs/ca-bundle.crt", "etc/pki/ca-trust/source/anchors"},
	"suse":              {"etc/ssl/ca-bundle.pem", "etc/pki/trust/anchors"},
}

// rebuild does what update-ca-certificates and update-ca-trust do to the upper layer: the bundle becomes the
// distro's roots and every local CA, and nothing else that was in it before.
func rebuild(t *testing.T, upper string, f family) string {
	t.Helper()

	var rebuilt strings.Builder
	rebuilt.WriteString(imageRoots)
	entries, err := os.ReadDir(filepath.Join(upper, f.anchors))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		rebuilt.WriteString(readFile(t, filepath.Join(upper, f.anchors, entry.Name())))
	}
	write(t, filepath.Join(upper, f.bundle), rebuilt.String())

	return rebuilt.String()
}

// An agent's apt-get install ca-certificates or apk add curl rebuilds the image's bundle, and every client must still trust the proxy after it.
func TestARebuiltBundleStillTrustsTheProxy(t *testing.T) {
	for name, f := range families {
		t.Run(name, func(t *testing.T) {
			spec := newSpec(t)
			if err := os.MkdirAll(filepath.Join(spec.RootFS, filepath.Dir(f.bundle)), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(spec.RootFS, f.bundle), imageRoots)
			spec.ProxyCA = []byte(proxyCA)
			b, got := build(t, spec, models.ImageConfig{})

			rebuilt := rebuild(t, b.Upper, f)

			if !strings.Contains(rebuilt, proxyCA) {
				t.Errorf("the rebuilt %s lost the proxy CA, so a client that reads only the system store fails:\n%s", f.bundle, rebuilt)
			}
			for _, key := range bundle.TrustEnv {
				named := envOf(t, got.Process.Env, key)
				if store := readFile(t, filepath.Join(b.Upper, named)); !strings.Contains(store, proxyCA) {
					t.Errorf("$%s names %s, which the rebuild left without the proxy CA:\n%s", key, named, store)
				}
			}
		})
	}
}

// A grant after a rebuild reads the rebuilt bundle, so shard's copy takes a CA the guest added, and the proxy CA stays in once.
func TestAGrantAfterARebuildReadsTheRebuiltBundle(t *testing.T) {
	f := families["debian and alpine"]
	b := built(t)
	if err := b.TrustProxy([]byte(proxyCA)); err != nil {
		t.Fatalf("TrustProxy: %v", err)
	}
	const added = "-----BEGIN CERTIFICATE-----\nthe-guest's-own\n-----END CERTIFICATE-----\n"
	write(t, filepath.Join(b.Upper, f.anchors, "own.crt"), added)
	rebuilt := rebuild(t, b.Upper, f)

	if err := b.TrustProxy([]byte(proxyCA)); err != nil {
		t.Fatalf("TrustProxy after the rebuild: %v", err)
	}

	for _, store := range []string{f.bundle, bundle.TrustPath} {
		got := readFile(t, filepath.Join(b.Upper, store))
		if got != rebuilt {
			t.Errorf("%s after the grant is:\n%s\nwant the rebuilt bundle:\n%s", store, got, rebuilt)
		}
		if strings.Count(got, proxyCA) != 1 {
			t.Errorf("%s holds the proxy CA %d times", store, strings.Count(got, proxyCA))
		}
	}
}

// An image whose only bundle is the one its SSL_CERT_FILE names loses that name to shard's copy, so a later grant reads the copy.
func TestAGrantOnAnImageWithABundleOfItsOwnReadsShardsCopy(t *testing.T) {
	spec := newSpec(t)
	if err := os.MkdirAll(filepath.Join(spec.RootFS, "opt/certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(spec.RootFS, "opt/certs/roots.pem"), imageRoots)
	spec.ProxyCA = []byte(proxyCA)
	b, _ := build(t, spec, models.ImageConfig{Env: []string{"SSL_CERT_FILE=/opt/certs/roots.pem"}})

	if err := b.TrustProxy([]byte(proxyCA)); err != nil {
		t.Fatalf("TrustProxy: %v", err)
	}

	if got := envOf(t, runtimeEnv(t, b), "SSL_CERT_FILE"); got != bundle.TrustPath {
		t.Errorf("SSL_CERT_FILE = %q, want %s", got, bundle.TrustPath)
	}
	for _, store := range []string{"opt/certs/roots.pem", bundle.TrustPath} {
		if got := readFile(t, filepath.Join(b.Upper, store)); got != imageRoots+proxyCA {
			t.Errorf("%s is:\n%s", store, got)
		}
	}
}

// No known tool rebuilds a bundle the image names itself, so nothing lands in another family's anchor directory.
func TestABundleOfItsOwnGetsNoAnchor(t *testing.T) {
	store, err := bundle.Roots{Path: "/opt/certs/roots.pem", PEM: []byte(imageRoots)}.Trust([]byte(proxyCA))
	if err != nil {
		t.Fatalf("Trust: %v", err)
	}

	var paths []string
	for _, file := range store.Files() {
		paths = append(paths, file.Path)
	}
	if want := []string{"/opt/certs/roots.pem", bundle.TrustPath}; strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Errorf("the store writes %v, want %v", paths, want)
	}
}
