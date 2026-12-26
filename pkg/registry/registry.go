// Package registry pulls OCI images and keeps them in an OCI image layout on disk.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/presmihaylov/shard/pkg/store"
)

// refAnnotation is how the OCI layout spec names a manifest, so index.json stays our only ref index.
const refAnnotation = "org.opencontainers.image.ref.name"

// ErrNotCached is what every read of an absent image returns. Match it with errors.Is.
var ErrNotCached = errors.New("image not in the local store")

// ErrBadReference is what parseRef returns for a reference that does not parse. Match it with errors.Is.
var ErrBadReference = errors.New("bad image reference")

// ErrNotReclaimed marks a removal that finished but could not free the blobs behind it.
var ErrNotReclaimed = errors.New("the image was removed but its blobs were not reclaimed")

// responseHeaderTimeout bounds a registry that accepts the connection and then says nothing.
const responseHeaderTimeout = 30 * time.Second

// Store is a local OCI image layout. Every write lands atomically, so a killed pull leaves no half blob.
type Store struct {
	path      layout.Path
	platform  v1.Platform
	keychain  authn.Keychain
	transport http.RoundTripper
	// guarded is the transport of a pull WithGuard marked: the same one, with a dialer that refuses a private address.
	guarded  http.RoundTripper
	insecure map[string]bool
	// private is the hosts a guarded pull may still reach on a private address.
	private map[string]bool
	limits  Limits
}

type Option func(*Store)

// WithPlatform picks the image out of a manifest list; the default is linux on the architecture of this host.
func WithPlatform(p v1.Platform) Option {
	return func(s *Store) { s.platform = p }
}

// WithTransport replaces the HTTP transport, which is how the tests reach an in-process registry.
func WithTransport(rt http.RoundTripper) Option {
	return func(s *Store) { s.transport = rt }
}

// WithInsecureRegistries allows plaintext http to these hosts. Every other host is https or nothing.
func WithInsecureRegistries(hosts ...string) Option {
	return func(s *Store) {
		for _, host := range hosts {
			s.insecure[host] = true
		}
	}
}

// Open reads the layout at dir, and creates an empty one if there is none.
func Open(dir string, opts ...Option) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}

	path, err := layout.FromPath(dir)
	if err != nil {
		path, err = layout.Write(dir, empty.Index)
		if err != nil {
			return nil, fmt.Errorf("initialise the layout at %s: %w", dir, err)
		}
	}

	s := &Store{
		path:      path,
		platform:  v1.Platform{OS: "linux", Architecture: runtime.GOARCH},
		keychain:  authn.DefaultKeychain,
		transport: defaultTransport(),
		insecure:  map[string]bool{},
		private:   map[string]bool{},
	}
	for _, opt := range opts {
		opt(s)
	}

	// An insecure registry is a local one the operator already opened, so a guarded pull may reach it too.
	for host := range s.insecure {
		s.private[hostKey(host)] = true
	}

	// Last, so they wrap whatever transport the options settled on and no caller can opt out of either.
	s.guarded = httpsOnly{next: guard(s.transport, s.private), allowed: s.insecure}
	s.transport = httpsOnly{next: s.transport, allowed: s.insecure}
	if s.limits.Manifest > 0 {
		s.transport = manifestCap{next: s.transport, limit: s.limits.Manifest}
		s.guarded = manifestCap{next: s.guarded, limit: s.limits.Manifest}
	}

	return s, nil
}

// remote.DefaultTransport sets a dial and a handshake timeout and nothing else, so a mute registry hangs.
func defaultTransport() http.RoundTripper {
	base, ok := remote.DefaultTransport.(*http.Transport)
	if !ok {
		return remote.DefaultTransport
	}

	rt := base.Clone()
	rt.ResponseHeaderTimeout = responseHeaderTimeout

	return rt
}

// httpsOnly refuses plaintext, because ggcr silently downgrades every RFC1918 and loopback registry.
type httpsOnly struct {
	next    http.RoundTripper
	allowed map[string]bool
}

func (t httpsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "https" || t.allowed[req.URL.Host] {
		return t.next.RoundTrip(req) //nolint:wrapcheck // a RoundTripper returns the transport's error as it is
	}

	return nil, &PlaintextError{Host: req.URL.Host}
}

// PlaintextError is a registry reached over plain http without the opt-in; its text names only the host the ref named.
type PlaintextError struct {
	Host string
}

func (e *PlaintextError) Error() string {
	return fmt.Sprintf("refusing plaintext http to %s: start shard daemon with --insecure-registry %s to allow it", e.Host, e.Host)
}

// Image is one cached image. It carries no layer bytes; ask Layers for those.
type Image struct {
	// Reference is canonical, so alpine:3.20 reads back as index.docker.io/library/alpine:3.20.
	Reference string
	Digest    string
	// Size is the download size, the sum of the compressed layers.
	Size    int64
	Created time.Time
	// Broken is set when the index still names the image but its blobs do not read back.
	Broken error

	img v1.Image
}

// Config is the image config: entrypoint, env and the rest of what the bundle builder needs.
func (i Image) Config() (*v1.ConfigFile, error) {
	if i.Broken != nil {
		return nil, i.Broken
	}

	return verifiedConfig(i.img, i.Reference)
}

// verifiedConfig parses the config only once its bytes hash to the digest the manifest names, as the layout reads a blob by file name alone.
func verifiedConfig(img v1.Image, ref string) (*v1.ConfigFile, error) {
	manifest, err := img.Manifest()
	if err != nil {
		return nil, fmt.Errorf("parse the manifest of %s: %w", ref, err)
	}
	raw, err := img.RawConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read the config of %s: %w", ref, err)
	}
	got, _, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("hash the config of %s: %w", ref, err)
	}
	if got != manifest.Config.Digest {
		return nil, fmt.Errorf("the cached config of %s hashes to %s, not the %s its manifest names: remove the image and pull it again", ref, got, manifest.Config.Digest)
	}

	cfg, err := v1.ParseConfigFile(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse the config of %s: %w", ref, err)
	}

	return cfg, nil
}

// Layers returns the layers bottom up, which is the order they must be applied in.
func (i Image) Layers() ([]v1.Layer, error) {
	if i.Broken != nil {
		return nil, i.Broken
	}

	layers, err := i.img.Layers()
	if err != nil {
		return nil, fmt.Errorf("read the layers of %s: %w", i.Reference, err)
	}

	return layers, nil
}

// Pull fetches ref and caches it, telling progress (nil is quiet); a caller that cannot use the entry rolls it back with Remove.
func (s *Store) Pull(ctx context.Context, ref string, progress Progress) (Image, error) {
	if progress == nil {
		progress = quiet{}
	}

	parsed, err := parseRef(ref)
	if err != nil {
		return Image{}, err
	}

	rt := s.transport
	if Guarded(ctx) {
		rt = s.guarded
	}

	img, err := remote.Image(parsed,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(s.keychain),
		remote.WithTransport(rt),
		remote.WithPlatform(s.platform),
	)
	if err != nil {
		return Image{}, &FetchError{Ref: parsed.Name(), Err: err}
	}

	if err := sha256Named(parsed.Name(), img); err != nil {
		return Image{}, privateFetch(parsed.Name(), err)
	}

	if err := s.limits.checkDeclared(parsed.Name(), img); err != nil {
		return Image{}, err
	}

	if err := announce(parsed.Name(), img, progress); err != nil {
		return Image{}, &FetchError{Ref: parsed.Name(), Err: err}
	}

	if err := s.write(parsed.Name(), img, progress); err != nil {
		return Image{}, privateFetch(parsed.Name(), err)
	}

	// Read back off the layout rather than off the wire, so a pull that reports success is a pull you can use.
	return s.Get(parsed.Name())
}

// privateFetch names a private address met past the manifest, on a redirect or a blob host, as a refused registry is named.
func privateFetch(ref string, err error) error {
	if _, ok := errors.AsType[*PrivateAddressError](err); ok {
		return &FetchError{Ref: ref, Err: err}
	}

	return err
}

// FetchError is a manifest the registry did not hand over; its public text keeps only the registry's answer, since a credential helper's failure can name a host path.
type FetchError struct {
	Ref string
	Err error
}

func (e *FetchError) Error() string { return fmt.Sprintf("fetch %s: %v", e.Ref, e.Err) }

func (e *FetchError) Unwrap() error { return e.Err }

func (e *FetchError) Public() string {
	// Ahead of the plaintext refusal, as ggcr tries http beside https on a private host and reports both.
	if private, ok := errors.AsType[*PrivateAddressError](e.Err); ok {
		return fmt.Sprintf("fetch %s: %s", e.Ref, private.Public())
	}
	if plaintext, ok := errors.AsType[*PlaintextError](e.Err); ok {
		return fmt.Sprintf("fetch %s: %v", e.Ref, plaintext)
	}
	if limit, ok := errors.AsType[*LimitError](e.Err); ok {
		return fmt.Sprintf("fetch %s: %v", e.Ref, limit)
	}

	answer, ok := errors.AsType[*transport.Error](e.Err)
	if !ok {
		return e.Ref + unreachable
	}

	switch {
	case answer.StatusCode == http.StatusUnauthorized, answer.StatusCode == http.StatusForbidden:
		return "the registry refused access to " + e.Ref + "; ask the server administrator to check the registry credentials"
	case answer.StatusCode == http.StatusNotFound, slices.ContainsFunc(answer.Errors, unknown):
		return e.Ref + " is not in its registry; check the image name and tag"
	}

	return e.Ref + unreachable
}

const unreachable = " could not be fetched from its registry; check that the registry is up, then retry"

func unknown(d transport.Diagnostic) bool {
	return d.Code == transport.ManifestUnknownErrorCode || d.Code == transport.NameUnknownErrorCode
}

// Get returns a cached image and never touches the network.
func (s *Store) Get(ref string) (Image, error) {
	matched, _, err := s.split(ref)
	if err != nil {
		return Image{}, err
	}

	return s.image(matched[0])
}

// Orphaned lists the digests no entry would name once ref goes. It reads index.json and no blob.
func (s *Store) Orphaned(ref string) ([]string, error) {
	matched, rest, err := s.split(ref)
	if err != nil {
		return nil, err
	}

	held := make(map[string]bool, len(rest))
	for _, desc := range rest {
		held[desc.Digest.String()] = true
	}

	var orphaned []string
	for _, desc := range matched {
		digest := desc.Digest.String()
		if held[digest] || slices.Contains(orphaned, digest) {
			continue
		}

		orphaned = append(orphaned, digest)
	}

	return orphaned, nil
}

// split partitions the index into what ref names and what it does not, in one read of index.json.
func (s *Store) split(ref string) (matched, rest []v1.Descriptor, err error) {
	parsed, err := parseRef(ref)
	if err != nil {
		return nil, nil, err
	}

	manifests, err := s.manifests()
	if err != nil {
		return nil, nil, err
	}

	// Both halves are non-nil, because an empty index must still encode as [] and never as null.
	matched = make([]v1.Descriptor, 0, len(manifests))
	rest = make([]v1.Descriptor, 0, len(manifests))
	for _, desc := range manifests {
		if names(desc, parsed) {
			matched = append(matched, desc)

			continue
		}

		rest = append(rest, desc)
	}

	if len(matched) == 0 {
		return nil, nil, s.notCached(parsed, manifests)
	}

	return matched, rest, nil
}

// names matches the tag annotation, and the descriptor digest too, so image list output feeds image remove.
func names(d v1.Descriptor, parsed name.Reference) bool {
	if d.Annotations[refAnnotation] == parsed.Name() {
		return true
	}

	digest, ok := parsed.(name.Digest)

	return ok && d.Digest.String() == digest.DigestStr()
}

// notCached names the tags the store does hold for that repository, so a near miss is obvious.
func (s *Store) notCached(parsed name.Reference, manifests []v1.Descriptor) error {
	repository := parsed.Context().Name()

	var held []string
	for _, desc := range manifests {
		ref := desc.Annotations[refAnnotation]
		if strings.HasPrefix(ref, repository+":") || strings.HasPrefix(ref, repository+"@") {
			held = append(held, ref)
		}
	}

	if len(held) == 0 {
		return fmt.Errorf("%s: %w", parsed.Name(), ErrNotCached)
	}

	slices.Sort(held)

	return fmt.Errorf("%s: %w; the store holds %s", parsed.Name(), ErrNotCached, strings.Join(held, ", "))
}

// List returns every cached image, ordered by reference. One unreadable entry no longer hides the rest.
func (s *Store) List() ([]Image, error) {
	manifests, err := s.manifests()
	if err != nil {
		return nil, err
	}

	images := make([]Image, 0, len(manifests))
	for _, desc := range manifests {
		img, err := s.image(desc)
		if err != nil {
			img = Image{Reference: desc.Annotations[refAnnotation], Digest: desc.Digest.String(), Broken: err}
		}

		images = append(images, img)
	}

	slices.SortFunc(images, func(a, b Image) int { return strings.Compare(a.Reference, b.Reference) })

	return images, nil
}

// Remove drops ref from the index and deletes every blob no remaining image references.
func (s *Store) Remove(ref string) error {
	_, rest, err := s.split(ref)
	if err != nil {
		return err
	}

	if err := s.writeIndex(rest); err != nil {
		return err
	}

	// The removal is done at this point, so a collect failure costs disk space and never correctness.
	if err := s.Collect(); err != nil {
		return fmt.Errorf("%w: %w", ErrNotReclaimed, err)
	}

	return nil
}

// Collect deletes every blob the index no longer reaches. A shared blob stays as long as one image needs it.
func (s *Store) Collect() error {
	reachable, err := s.reachable()
	if err != nil {
		return err
	}

	root := filepath.Join(string(s.path), "blobs")
	algorithms, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", root, err)
	}

	for _, algorithm := range algorithms {
		if !algorithm.IsDir() {
			continue
		}

		if err := s.collectAlgorithm(algorithm.Name(), reachable); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) collectAlgorithm(algorithm string, reachable map[v1.Hash]bool) error {
	dir := filepath.Join(string(s.path), "blobs", algorithm)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		// A name that is not a digest is debris from a killed pull. ggcr's own collector chokes on it forever.
		hash, err := v1.NewHash(algorithm + ":" + entry.Name())
		if err == nil && reachable[hash] {
			continue
		}

		path := filepath.Join(dir, entry.Name())
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}

	return nil
}

// reachable is every blob index.json still points at: each manifest, its config and its layers.
func (s *Store) reachable() (map[v1.Hash]bool, error) {
	manifests, err := s.manifests()
	if err != nil {
		return nil, err
	}

	reachable := map[v1.Hash]bool{}
	for _, desc := range manifests {
		reachable[desc.Digest] = true

		// SHARD-91 decided both skips: an entry we cannot parse is already broken, and treating it as
		// reachable would pin its layers and wedge every later rm, which is the fault we are fixing here.
		raw, err := s.path.Bytes(desc.Digest)
		if err != nil {
			continue
		}

		manifest, err := v1.ParseManifest(bytes.NewReader(raw))
		if err != nil {
			continue
		}

		reachable[manifest.Config.Digest] = true
		for _, layer := range manifest.Layers {
			reachable[layer.Digest] = true
		}
	}

	return reachable, nil
}

func (s *Store) write(ref string, img v1.Image, progress Progress) error {
	// The layout writes the config and the manifest with a bare os.Create, so land those two ourselves first.
	if err := s.writeJSONBlob(img.ConfigName, img.RawConfigFile); err != nil {
		return err
	}

	if err := s.writeJSONBlob(img.Digest, img.RawManifest); err != nil {
		return err
	}

	// The layers it does write through a temp file and a rename, and it skips a blob it already has.
	reporting := reportingImage{Image: img, blobs: filepath.Join(string(s.path), "blobs"), progress: progress}
	if err := s.path.WriteImage(reporting); err != nil {
		return fmt.Errorf("write the layers of %s: %w", ref, err)
	}

	desc, err := partial.Descriptor(img)
	if err != nil {
		return fmt.Errorf("describe %s: %w", ref, err)
	}
	desc.Annotations = map[string]string{refAnnotation: ref}

	manifests, err := s.manifests()
	if err != nil {
		return err
	}

	kept := slices.DeleteFunc(slices.Clone(manifests), func(d v1.Descriptor) bool {
		return d.Annotations[refAnnotation] == ref
	})

	return s.writeIndex(append(kept, *desc))
}

// sha256Named refuses an image whose manifest or config is named by another algorithm: write files both under their sha256, so the index would name blobs it never wrote.
func sha256Named(ref string, img v1.Image) error {
	desc, err := partial.Descriptor(img)
	if err != nil {
		return &FetchError{Ref: ref, Err: err}
	}

	manifest, err := img.Manifest()
	if err != nil {
		return &FetchError{Ref: ref, Err: err}
	}

	for _, named := range []struct {
		what   string
		digest v1.Hash
	}{{"manifest", desc.Digest}, {"config", manifest.Config.Digest}} {
		if named.digest.Algorithm != "sha256" {
			return fmt.Errorf("%w: %s resolves to a %s named by %s, and the store keeps sha256 only", ErrBadReference, ref, named.what, named.digest.Algorithm)
		}
	}

	return nil
}

func (s *Store) writeJSONBlob(hash func() (v1.Hash, error), raw func() ([]byte, error)) error {
	h, err := hash()
	if err != nil {
		return fmt.Errorf("digest a blob: %w", err)
	}

	data, err := raw()
	if err != nil {
		return fmt.Errorf("read the blob %s: %w", h, err)
	}

	dir := filepath.Join(string(s.path), "blobs", h.Algorithm)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	return store.WriteFile(filepath.Join(dir, h.Hex), data, 0o644)
}

func (s *Store) manifests() ([]v1.Descriptor, error) {
	index, err := s.path.ImageIndex()
	if err != nil {
		return nil, fmt.Errorf("read the layout index: %w", err)
	}

	manifest, err := index.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("parse the layout index: %w", err)
	}

	return manifest.Manifests, nil
}

func (s *Store) writeIndex(manifests []v1.Descriptor) error {
	index, err := s.path.ImageIndex()
	if err != nil {
		return fmt.Errorf("read the layout index: %w", err)
	}

	manifest, err := index.IndexManifest()
	if err != nil {
		return fmt.Errorf("parse the layout index: %w", err)
	}
	manifest.Manifests = manifests

	raw, err := json.MarshalIndent(manifest, "", "   ")
	if err != nil {
		return fmt.Errorf("encode the layout index: %w", err)
	}

	return store.WriteFile(filepath.Join(string(s.path), "index.json"), raw, 0o644)
}

func (s *Store) image(desc v1.Descriptor) (Image, error) {
	ref := desc.Annotations[refAnnotation]

	img, err := s.path.Image(desc.Digest)
	if err != nil {
		return Image{}, fmt.Errorf("read %s from the store: %w", ref, err)
	}

	// The manifest stays in memory once read, so the hash checked here is the one every later read sees.
	got, err := img.Digest()
	if err != nil {
		return Image{}, fmt.Errorf("hash the manifest of %s: %w", ref, err)
	}
	if got != desc.Digest {
		return Image{}, fmt.Errorf("the cached manifest of %s hashes to %s, not the %s the index names: remove the image and pull it again", ref, got, desc.Digest)
	}

	manifest, err := img.Manifest()
	if err != nil {
		return Image{}, fmt.Errorf("parse the manifest of %s: %w", ref, err)
	}

	var size int64
	for _, layer := range manifest.Layers {
		size += layer.Size
	}

	cfg, err := verifiedConfig(img, ref)
	if err != nil {
		return Image{}, err
	}

	return Image{
		Reference: ref,
		Digest:    desc.Digest.String(),
		Size:      size,
		Created:   cfg.Created.Time,
		img:       img,
	}, nil
}

// Canonical is the reference as the store names it, so alpine:3.20 compares equal to what a pull recorded.
func Canonical(ref string) (string, error) {
	parsed, err := parseRef(ref)
	if err != nil {
		return "", err
	}

	return parsed.Name(), nil
}

// Pinned is ref's repository at digest, so a pull fetches those files whatever a tag in ref names now.
func Pinned(ref, digest string) (string, error) {
	parsed, err := parseRef(ref)
	if err != nil {
		return "", err
	}

	return parsed.Context().Digest(digest).Name(), nil
}

// DigestOf is the digest a by-digest reference names, so a holder found by digest matches an rm by tag.
func DigestOf(ref string) (string, bool) {
	parsed, err := parseRef(ref)
	if err != nil {
		return "", false
	}

	digest, ok := parsed.(name.Digest)
	if !ok {
		return "", false
	}

	return digest.DigestStr(), true
}

// parseRef also rejects what ParseReference accepts and a later path join would not: a . or .. segment.
func parseRef(ref string) (name.Reference, error) {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadReference, err)
	}

	for segment := range strings.SplitSeq(parsed.Context().RepositoryStr(), "/") {
		if segment == "." || segment == ".." {
			return nil, fmt.Errorf("%w: the reference %q has a %q path segment", ErrBadReference, ref, segment)
		}
	}

	// The store files a manifest under its sha256 whatever the reference names, so another algorithm would index a blob it never wrote.
	if digest, ok := parsed.(name.Digest); ok && !strings.HasPrefix(digest.DigestStr(), "sha256:") {
		return nil, fmt.Errorf("%w: the reference %q names a digest that is not sha256", ErrBadReference, ref)
	}

	return parsed, nil
}
