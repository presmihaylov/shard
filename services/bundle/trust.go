package bundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/presmihaylov/shard/services/runspec"
	"github.com/presmihaylov/shard/services/supervisor"
)

// TrustEnv names the variables a fronted sandbox has pointed at its merged CA bundle, so the guest's
// libraries trust the proxy; curl reads CURL_CA_BUNDLE first, and the official curl image sets its own.
var TrustEnv = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE"}

// TrustPath is shard's own copy of the merged bundle, which TrustEnv names: no package tool rebuilds it, as one rebuilds the image's.
const TrustPath = "/" + trustRel

const trustRel = "etc/shard/ca-certificates.crt"

// trustAnnotation keeps the image's bundle a plant read, because TrustEnv names shard's copy from then on.
const trustAnnotation = "dev.shard.trust"

// trustedCAAnnotation is the fingerprint of the proxy CA planted last, which an older shard keeps while it drops the CA's name from the sandbox record.
const trustedCAAnnotation = "dev.shard.trust.ca"

// anchors is where each family's rebuild of its bundle reads a local CA from, so apt, apk or update-ca-trust keeps the proxy CA in.
var anchors = map[string]string{
	"/etc/ssl/certs/ca-certificates.crt": "/usr/local/share/ca-certificates/shard-proxy-ca.crt",
	"/etc/pki/tls/certs/ca-bundle.crt":   "/etc/pki/ca-trust/source/anchors/shard-proxy-ca.pem",
	"/etc/ssl/ca-bundle.pem":             "/etc/pki/trust/anchors/shard-proxy-ca.pem",
}

// ErrNoCABundle is an image tree with none of the roots the proxy CA joins, so no fronted sandbox can run on it.
var ErrNoCABundle = errors.New("no CA bundle")

// rootPaths is where the common image families keep their CA bundle, relative to the rootfs.
var rootPaths = []string{"etc/ssl/certs/ca-certificates.crt", "etc/pki/tls/certs/ca-bundle.crt", "etc/ssl/ca-bundle.pem"}

// TrustsUser refuses a user environment that points a TLS client away from the merged bundle, because
// the proxy would then fail every request the sandbox was fronted for.
func TrustsUser(env []string) error {
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains(TrustEnv, key) {
			return fmt.Errorf("--env %s cannot be set on a fronted sandbox: the proxy CA is planted there", key)
		}
	}

	return nil
}

// Store is the trust store of a fronted sandbox: the merged roots, the guest path the image reads them from, and the variables that point at shard's copy.
type Store struct {
	Path  string
	Roots []byte
	Env   []string
	// Anchor is where the image's own tool reads CA back in when it rebuilds Path, and empty for a bundle no known tool rebuilds.
	Anchor string
	CA     []byte
}

// Guest is the store as a VM's shard-init writes it at every boot, and as a plant writes it into a layer.
func (s Store) Guest() *supervisor.Trust {
	t := &supervisor.Trust{Path: s.Path, Roots: s.Roots}
	if s.Path != TrustPath {
		t.Copy = TrustPath
	}
	if s.Anchor != "" {
		t.Anchor = &supervisor.TrustFile{Path: s.Anchor, Data: s.CA}
	}

	return t
}

// Roots is the CA bundle a tree holds before the proxy CA joins it, and its path there; no path is a tree with none.
type Roots struct {
	Path string `json:"path,omitempty"`
	PEM  []byte `json:"pem,omitempty"`
}

// ReadRoots reads the tree's own CA bundle; a tree with none answers empty roots, which only a fronted sandbox refuses.
func ReadRoots(rootfs string, env []string) (Roots, error) {
	rel, roots, err := imageRoots(rootfs, rootCandidates(env, ""))
	if errors.Is(err, ErrNoCABundle) {
		return Roots{}, nil
	}
	if err != nil {
		return Roots{}, err
	}

	return Roots{Path: "/" + rel, PEM: roots}, nil
}

// Trust merges the proxy CA into the image's own roots, read first at planted when an earlier plant took them from there; a substrate with no upper layer hands it to the guest to write.
func Trust(rootfs, planted string, env []string, proxyCA []byte) (Store, error) {
	return trustIn(rootfs, "the image rootfs "+rootfs, rootCandidates(env, planted), proxyCA)
}

// trustIn merges the proxy CA into the roots of tree, which a refusal calls name.
func trustIn(tree, name string, candidates []string, proxyCA []byte) (Store, error) {
	rel, roots, err := imageRoots(tree, candidates)
	if err != nil {
		return Store{}, fmt.Errorf("%s: %w", name, err)
	}

	return Roots{Path: "/" + rel, PEM: roots}.Trust(proxyCA)
}

// Trust adds the proxy CA to the roots once: a tree a fronted sandbox left, as a snapshot keeps it, holds the CA already.
func (r Roots) Trust(proxyCA []byte) (Store, error) {
	if len(r.PEM) == 0 {
		return Store{}, fmt.Errorf("the sandbox's tree has %w to add the proxy CA to", ErrNoCABundle)
	}

	merged := slices.Clone(r.PEM)
	if !bytes.Contains(r.PEM, bytes.TrimSpace(proxyCA)) {
		if merged[len(merged)-1] != '\n' {
			merged = append(merged, '\n')
		}
		merged = append(merged, proxyCA...)
	}

	trust := make([]string, 0, len(TrustEnv))
	for _, key := range TrustEnv {
		trust = append(trust, key+"="+TrustPath)
	}

	return Store{Path: r.Path, Roots: merged, Env: trust, Anchor: anchors[r.Path], CA: proxyCA}, nil
}

// plantTrust writes the merged store into layer, and says which variables point every client at it.
func plantTrust(layer string, trust Store, shift idShift) ([]string, error) {
	for _, file := range trust.Guest().Files() {
		if err := writeLayer(layer, filepath.FromSlash(strings.TrimPrefix(file.Path, "/")), file.Data, shift); err != nil {
			return nil, err
		}
	}

	return trust.Env, nil
}

// imageRoots reads the tree's own CA bundle from the first path that holds one, inside the tree only.
func imageRoots(rootfs string, candidates []string) (string, []byte, error) {
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return "", nil, fmt.Errorf("open %s: %w", rootfs, err)
	}
	defer root.Close() //nolint:errcheck // a read-only handle has nothing left to flush

	for _, rel := range candidates {
		roots, err := root.ReadFile(rel)
		if errors.Is(err, fs.ErrNotExist) || len(roots) == 0 && err == nil {
			continue
		}
		if err != nil {
			return "", nil, fmt.Errorf("read the CA bundle /%s: %w", rel, err)
		}

		return rel, roots, nil
	}

	return "", nil, fmt.Errorf("%w to add the proxy CA to; tried /%s", ErrNoCABundle, strings.Join(candidates, ", /"))
}

// rootCandidates is where a tree may keep its CA bundle: the one SSL_CERT_FILE names first, or once that is shard's copy, the one a plant read, with the copy last.
func rootCandidates(env []string, planted string) []string {
	candidates := slices.Clone(rootPaths)
	named := relative(envValue(env, "SSL_CERT_FILE"))
	if named == trustRel {
		named = relative(planted)
		candidates = append(candidates, trustRel)
	}
	if named == "" || named == trustRel {
		return candidates
	}

	return append([]string{named}, candidates...)
}

// relative is a guest path under the top, cleaned, and empty for none.
func relative(guestPath string) string {
	return strings.TrimPrefix(path.Clean("/"+guestPath), "/")
}

func envValue(env []string, name string) string {
	for _, entry := range slices.Backward(env) {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key == name {
			return value
		}
	}

	return ""
}

// TrustProxy plants the proxy CA in a built bundle, over the roots the sandbox holds now, once.
func (b Bundle) TrustProxy(proxyCA []byte) error {
	if len(proxyCA) == 0 {
		return errors.New("no proxy CA: there is nothing for the sandbox to trust")
	}

	spec, err := b.readSpec()
	if err != nil {
		return err
	}

	rootfs := spec.Annotations[rootfsAnnotation]
	if rootfs == "" {
		return fmt.Errorf("%s names no image rootfs, so the image roots cannot be read", b.configPath())
	}

	var (
		trust   []string
		planted string
	)
	err = b.withDisk(func() error {
		layer, err := b.lateLayer()
		if err != nil {
			return err
		}
		shift, err := b.layerShift()
		if err != nil {
			return err
		}
		// A mounted overlay shows the merged view itself; a bare upper layer shows it only over the image (SHARD-784).
		layers := []string{layer}
		if layer == b.Upper {
			layers = append(layers, rootfs)
		}
		candidates := rootCandidates(spec.Process.Env, spec.Annotations[trustAnnotation])
		store, err := layeredTrust(layers, "the sandbox's files over the image rootfs "+rootfs, candidates, proxyCA)
		if err != nil {
			return err
		}
		planted = store.Path
		trust, err = plantTrust(layer, store, shift)

		return err
	})
	if err != nil {
		return err
	}

	// shard owns the trust store of a fronted sandbox, so a variable the image set is pointed at the merged bundle.
	spec.Process.Env = runspec.MergeEnv(spec.Process.Env, trust)
	spec.Annotations[trustAnnotation] = planted
	spec.Annotations[trustedCAAnnotation] = fingerprint(proxyCA)

	return b.writeSpec(spec)
}

// TrustsProxy reads the plant from config.json and never from the layer, which the guest writes.
func (b Bundle) TrustsProxy(proxyCA []byte) (bool, error) {
	spec, err := b.readSpec()
	if err != nil {
		return false, err
	}

	return spec.Annotations[trustedCAAnnotation] == fingerprint(proxyCA), nil
}

func fingerprint(proxyCA []byte) string {
	sum := sha256.Sum256(bytes.TrimSpace(proxyCA))

	return hex.EncodeToString(sum[:])
}

// layeredTrust merges the proxy CA into the roots the overlay of layers shows, which a refusal calls name.
func layeredTrust(layers []string, name string, candidates []string, proxyCA []byte) (Store, error) {
	tree, err := layeredTree(layers, candidates)
	if err != nil {
		return Store{}, err
	}
	trust, err := trustIn(tree, name, candidates, proxyCA)

	return trust, errors.Join(err, os.RemoveAll(tree))
}
