package bundle_test

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/supervisor"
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

const ownRoots = "-----BEGIN CERTIFICATE-----\nthe-image's-own\n-----END CERTIFICATE-----\n"

// rebuild leaves only the distro's roots and its local anchors in the bundle, as update-ca-certificates does.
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

// frontedImage builds a fronted bundle over an image that holds files, by path under its top, and sets env.
func frontedImage(t *testing.T, files map[string]string, env ...string) (bundle.Bundle, []string) {
	t.Helper()

	spec := newSpec(t)
	for rel, content := range files {
		if err := os.MkdirAll(filepath.Join(spec.RootFS, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(spec.RootFS, rel), content)
	}
	spec.ProxyCA = []byte(proxyCA)
	b, got := build(t, spec, models.ImageConfig{Env: env})

	return b, got.Process.Env
}

// trustsTheProxy checks that every trust variable names a file in the layer that holds the proxy CA.
func trustsTheProxy(t *testing.T, upper string, env []string) {
	t.Helper()

	for _, key := range bundle.TrustEnv {
		named := envOf(t, env, key)
		if store := readFile(t, filepath.Join(upper, named)); !strings.Contains(store, proxyCA) {
			t.Errorf("$%s names %s, which does not hold the proxy CA:\n%s", key, named, store)
		}
	}
}

// holds checks that each guest path in the layer reads want.
func holds(t *testing.T, upper, want string, guestPaths ...string) {
	t.Helper()

	for _, guestPath := range guestPaths {
		if got := readFile(t, filepath.Join(upper, guestPath)); got != want {
			t.Errorf("%s is:\n%s\nwant:\n%s", guestPath, got, want)
		}
	}
}

// An agent's apt-get install ca-certificates or apk add curl rebuilds the image's bundle, and every client must still trust the proxy after it.
func TestARebuiltBundleStillTrustsTheProxy(t *testing.T) {
	for name, f := range families {
		t.Run(name, func(t *testing.T) {
			b, env := frontedImage(t, map[string]string{f.bundle: imageRoots})

			if rebuilt := rebuild(t, b.Upper, f); !strings.Contains(rebuilt, proxyCA) {
				t.Errorf("the rebuilt %s lost the proxy CA, so a client that reads only the system store fails:\n%s", f.bundle, rebuilt)
			}
			trustsTheProxy(t, b.Upper, env)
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

	holds(t, b.Upper, rebuilt, f.bundle, bundle.TrustPath)
	if strings.Count(rebuilt, proxyCA) != 1 {
		t.Errorf("the rebuilt bundle holds the proxy CA %d times", strings.Count(rebuilt, proxyCA))
	}
}

// A later grant reads the bundle the image's SSL_CERT_FILE named, though the variable now names shard's copy and a default bundle may sit beside it.
func TestALaterGrantKeepsTheBundleTheImageNamed(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"alone":                   {"opt/certs/roots.pem": ownRoots},
		"beside a default bundle": {"opt/certs/roots.pem": ownRoots, "etc/ssl/certs/ca-certificates.crt": imageRoots},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := frontedImage(t, files, "SSL_CERT_FILE=/opt/certs/roots.pem")

			if err := b.TrustProxy([]byte(proxyCA)); err != nil {
				t.Fatalf("a later TrustProxy: %v", err)
			}

			holds(t, b.Upper, ownRoots+proxyCA, "opt/certs/roots.pem", bundle.TrustPath)
			trustsTheProxy(t, b.Upper, runtimeEnv(t, b))
		})
	}
}

// No known tool rebuilds a bundle the image names itself, so nothing lands in another family's anchor directory.
func TestABundleOfItsOwnGetsNoAnchor(t *testing.T) {
	store, err := bundle.Roots{Path: "/opt/certs/roots.pem", PEM: []byte(imageRoots)}.Trust([]byte(proxyCA))
	if err != nil {
		t.Fatalf("Trust: %v", err)
	}

	var paths []string
	for _, file := range store.Guest().Files() {
		paths = append(paths, file.Path)
	}
	if want := []string{"/opt/certs/roots.pem", bundle.TrustPath}; strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Errorf("the store writes %v, want %v", paths, want)
	}
}

// A VM's setup is one message under supervisor.MaxPayload, so the merged roots cross it once however many paths they go to.
func TestAVMSetupCarriesALargeBundleOnce(t *testing.T) {
	large := strings.Repeat(imageRoots, (400<<10)/len(imageRoots))
	store, err := bundle.Roots{Path: "/etc/ssl/certs/ca-certificates.crt", PEM: []byte(large)}.Trust([]byte(proxyCA))
	if err != nil {
		t.Fatalf("Trust: %v", err)
	}

	setup := supervisor.Setup{Trust: store.Guest()}
	if err := supervisor.WriteMessage(io.Discard, supervisor.Message{Kind: supervisor.KindSetup, Setup: &setup}); err != nil {
		t.Errorf("the setup of a %d KiB bundle: %v", len(large)>>10, err)
	}
	if len(setup.Trust.Files()) != 3 {
		t.Errorf("the setup writes %d files, want the bundle, shard's copy and the anchor", len(setup.Trust.Files()))
	}
}
