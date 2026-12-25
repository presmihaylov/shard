// Package image pulls OCI images and unpacks them into the shared read-only rootfs a sandbox layers over.
package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/pkg/archive"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/erofs"
	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/pkg/store"
)

// ErrNotFound is what a read of an image shard never pulled returns. Match it with errors.Is.
var ErrNotFound = registry.ErrNotCached

// ErrBadReference is what a pull or a create of a reference that does not parse returns. Match it with errors.Is.
var ErrBadReference = registry.ErrBadReference

// ErrNotReclaimed marks a removal that finished but could not free the blobs behind it.
var ErrNotReclaimed = registry.ErrNotReclaimed

// ErrBadArchive is a load of something that is not a docker save tarball this host can run. Match it with errors.Is.
var ErrBadArchive = registry.ErrBadArchive

// stagingPrefix names the tree an unpack builds before it renames it into place under the digest.
const stagingPrefix = ".unpack-"

// artifactDirs are the shapes one digest unpacks into, each under its own directory of the root.
var artifactDirs = []string{"rootfs", "disks", "erofs"}

// Service owns the image tree: the layout under blobs, and one unpacked rootfs per image.
type Service struct {
	root  string
	store *registry.Store
	// disks builds one ext4 image per digest beside the rootfs tree, for a provider that boots a VM.
	disks bool
	// erofs builds one read-only EROFS image per digest, for a provider that boots a microVM over an overlay.
	erofs    bool
	registry []registry.Option
	limits   Limits
	// allowed is the registries a guarded create may name, as registry.NormalRegistry writes them; empty allows every one.
	allowed []string

	// write serializes the writers of the tree. reclaim sweeps it by reachability, so without it one
	// pull's rollback deletes the blobs another pull has written but not yet indexed.
	write chan struct{}
	// removal holds a cache hit back while a removal is past its check, so a create never gets a rootfs that is going.
	removal sync.RWMutex
}

// Image is one pulled image, unpacked and ready for a bundle. It crosses the daemon socket as JSON.
type Image struct {
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
	// RootFS is shared and read-only. Every sandbox gets its own writable layer over it.
	RootFS string `json:"rootfs"`
	// Disk is the same tree as one ext4 image, the base every VM sandbox clones. Empty on a host without disks.
	Disk string `json:"disk,omitempty"`
	// Erofs is the same tree as one read-only EROFS image, the base a microVM sandbox mounts under its overlay. Empty on a host without them.
	Erofs string `json:"erofs,omitempty"`
	// Size is the download size, not the size on disk after the unpack.
	Size    int64              `json:"size"`
	Created time.Time          `json:"created"`
	Config  models.ImageConfig `json:"config"`
	// Broken says why the blobs of an image the index still names do not read back.
	Broken string `json:"broken,omitempty"`
}

// Option configures the service.
type Option func(*Service)

// WithRegistry passes options to the registry transport under the store.
func WithRegistry(opts ...registry.Option) Option {
	return func(s *Service) { s.registry = append(s.registry, opts...) }
}

// WithAllowedRegistries limits a guarded create to images on these registries; none leaves every registry open.
func WithAllowedRegistries(hosts ...string) Option {
	return func(s *Service) {
		for _, host := range hosts {
			s.allowed = append(s.allowed, registry.NormalRegistry(host))
		}
	}
}

// WithDisks makes every pull also build the ext4 image a VM provider boots from.
func WithDisks() Option {
	return func(s *Service) { s.disks = true }
}

// WithErofs makes every pull also build the EROFS image a microVM provider boots from; the host needs mkfs.erofs.
func WithErofs() Option {
	return func(s *Service) { s.erofs = true }
}

// WithLimits replaces the caps of every pull it sets; a zero field keeps its DefaultLimits value.
func WithLimits(l Limits) Option {
	return func(s *Service) { s.limits = l.or(s.limits) }
}

// New prepares the image tree under root, which is /var/lib/shard/images on the box.
func New(root string, opts ...Option) (*Service, error) {
	s := &Service{root: root, write: make(chan struct{}, 1), limits: DefaultLimits()}
	for _, opt := range opts {
		opt(s)
	}

	store, err := registry.Open(filepath.Join(root, "layout"), append(s.registry, registry.WithLimits(s.limits.registry()))...)
	if err != nil {
		return nil, err
	}
	s.store = store

	for _, dir := range artifactDirs {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
			return nil, fmt.Errorf("create the %s directory under %s: %w", dir, root, err)
		}
	}

	return s, nil
}

// Pull fetches ref and unpacks it. A second pull of the same reference needs no network.
func (s *Service) Pull(ctx context.Context, ref string) (Image, error) {
	// The cache is read before the lock, so a pulled image still runs while another pull downloads.
	s.removal.RLock()
	img, found, err := s.cached(ref)
	s.removal.RUnlock()
	if err != nil {
		return Image{}, err
	}
	if found {
		ProgressFrom(ctx).Add(landed(StatusCached, img))

		return img, nil
	}

	unlock, err := s.lock(ctx)
	if err != nil {
		return Image{}, err
	}
	defer unlock()

	return s.pullLocked(ctx, ref)
}

// Claim pulls ref and runs record before it lets go of the tree, so a removal that sweeps by
// reachability cannot delete a rootfs whose sandbox record is still on its way to disk.
func (s *Service) Claim(ctx context.Context, ref string, record func(Image) error) (Image, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return Image{}, err
	}
	defer unlock()

	img, err := s.pullLocked(ctx, ref)
	if err != nil {
		return Image{}, err
	}

	if err := record(img); err != nil {
		return Image{}, err
	}

	return img, nil
}

func (s *Service) pullLocked(ctx context.Context, ref string) (Image, error) {
	progress := ProgressFrom(ctx)

	// Whoever held the lock may have been pulling this very reference.
	img, found, err := s.cached(ref)
	if err != nil {
		return Image{}, err
	}
	if found {
		progress.Add(landed(StatusCached, img))

		return img, nil
	}

	if err := s.sweepStaging(); err != nil {
		return Image{}, err
	}

	// A held tag is never resolved again, so the format this provider lacks comes from its layers, and a failed build leaves it held.
	held, err := s.store.Get(ref)
	if err == nil {
		if err := s.unpack(ctx, held); err != nil {
			return Image{}, err
		}

		return s.finish(progress, held)
	}
	if !errors.Is(err, registry.ErrNotCached) {
		return Image{}, err
	}

	pulled, err := s.store.Pull(ctx, ref, pullReport{p: progress})
	if err != nil {
		return Image{}, errors.Join(err, s.reclaim())
	}

	// index.json is the record of what the store holds, so an image with no rootfs must not stay in it.
	if err := s.unpack(ctx, pulled); err != nil {
		return Image{}, errors.Join(err, s.store.Remove(ref))
	}

	return s.finish(progress, pulled)
}

// Load reads a docker save tarball from src and unpacks every image in it, so a create of its tag needs no registry.
func (s *Service) Load(ctx context.Context, src io.Reader, tag string) (images []Image, err error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := s.sweepStaging(); err != nil {
		return nil, err
	}

	// A staging name, so the tarball a killed load leaves is debris the next sweep drops.
	spool, err := os.CreateTemp(filepath.Join(s.root, "rootfs"), stagingPrefix+"load-*.tar")
	if err != nil {
		return nil, fmt.Errorf("spool the image archive: %w", err)
	}
	defer func() {
		if removed := os.Remove(spool.Name()); removed != nil {
			images, err = nil, errors.Join(err, fmt.Errorf("remove the spooled image archive: %w", removed))
		}
	}()

	_, copyErr := io.Copy(spool, src)
	if err := errors.Join(copyErr, spool.Close()); err != nil {
		return nil, fmt.Errorf("receive the image archive: %w", err)
	}

	loaded, err := s.store.Load(spool.Name(), tag, nil, s.withinLimits)
	if err != nil {
		return nil, errors.Join(err, s.reclaim())
	}

	images = make([]Image, 0, len(loaded))
	for _, held := range loaded {
		if err := s.unpack(ctx, held); err != nil {
			return nil, errors.Join(err, s.store.Remove(held.Reference))
		}

		img, err := s.describe(held)
		if err != nil {
			return nil, err
		}
		images = append(images, img)
	}

	return images, nil
}

func (s *Service) finish(progress *Progress, unpacked registry.Image) (Image, error) {
	img, err := s.describe(unpacked)
	if err != nil {
		return Image{}, err
	}
	progress.Add(landed(StatusPulled, img))

	return img, nil
}

// cached answers with the image the store already holds unpacked. A tag we hold is not re-resolved:
// shard image remove is how you ask for the newer one.
func (s *Service) cached(ref string) (Image, bool, error) {
	held, err := s.store.Get(ref)
	if errors.Is(err, registry.ErrNotCached) {
		return Image{}, false, nil
	}
	if err != nil {
		return Image{}, false, err
	}

	if !s.unpacked(held) {
		return Image{}, false, nil
	}

	img, err := s.describe(held)

	return img, err == nil, err
}

// Lookup answers with the image the store holds for ref and never pulls, so a create from a snapshot runs over the layer it was copied from or not at all.
func (s *Service) Lookup(ref string) (Image, bool, error) {
	s.removal.RLock()
	defer s.removal.RUnlock()

	return s.cached(ref)
}

// Cached says whether ref is pulled and unpacked, so a create can start it now instead of in the background.
// A ref that does not parse is not in the store, and the create path is what rejects it, not this read.
func (s *Service) Cached(ref string) (bool, error) {
	if _, err := Canonical(ref); err != nil {
		return false, nil
	}

	_, found, err := s.cached(ref)

	return found, err
}

// Admit refuses a guarded create of an image on a registry the allow list leaves out, cached or not; an unguarded one may name any.
func (s *Service) Admit(ctx context.Context, ref string) error {
	if len(s.allowed) == 0 || !registry.Guarded(ctx) {
		return nil
	}

	host, err := registry.RegistryHost(ref)
	if err != nil {
		return err
	}
	if slices.Contains(s.allowed, host) {
		return nil
	}

	return &RegistryNotAllowedError{Ref: ref, Registry: host}
}

// RegistryNotAllowedError is a remote create of an image on a registry the daemon does not allow.
type RegistryNotAllowedError struct {
	Ref      string
	Registry string
}

func (e *RegistryNotAllowedError) Error() string {
	return fmt.Sprintf("refusing %s: a remote create may not pull from %s: start shard daemon with --allowed-registry %s to allow it", e.Ref, e.Registry, e.Registry)
}

func (e *RegistryNotAllowedError) Public() string { return e.Error() }

// reclaim drops the blobs a failed pull left behind, which nothing else reaches once the index misses them.
func (s *Service) reclaim() error {
	if err := s.store.Collect(); err != nil {
		return fmt.Errorf("reclaim the blobs of the failed pull: %w", err)
	}

	return nil
}

// Canonical names the image the way a sandbox record does, so a reference an operator typed compares to it.
func Canonical(ref string) (string, error) {
	return registry.Canonical(ref)
}

// Pinned names ref's repository at digest, the reference a pull restores one image's exact files from.
func Pinned(ref, digest string) (string, error) {
	return registry.Pinned(ref, digest)
}

// DigestOf is the digest a by-digest reference names, empty when the reference names a tag.
func DigestOf(ref string) (string, bool) {
	return registry.DigestOf(ref)
}

// List returns every pulled image, ordered by reference.
func (s *Service) List() ([]Image, error) {
	cached, err := s.store.List()
	if err != nil {
		return nil, err
	}

	images := make([]Image, 0, len(cached))
	for _, c := range cached {
		img, err := s.describe(c)
		if err != nil {
			return nil, err
		}

		images = append(images, img)
	}

	return images, nil
}

// lock takes the write lock, or gives up when ctx ends first, so an rm of a pending create is not held by another pull.
func (s *Service) lock(ctx context.Context) (func(), error) {
	select {
	case s.write <- struct{}{}:
		return func() { <-s.write }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for the image write in flight: %w", ctx.Err())
	}
}

// Orphaned names the digests whose rootfs a Remove of ref would delete.
func (s *Service) Orphaned(ref string) ([]string, error) {
	return s.store.Orphaned(ref)
}

// Remove deletes ref and the rootfs nothing else in the index names, once free says no sandbox needs it.
func (s *Service) Remove(ctx context.Context, ref string, free func() error) error {
	// The removal reclaims by reachability too, so it waits for a pull the same way a pull waits.
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	removed := s.unindex(ref, free)
	if removed != nil && !errors.Is(removed, ErrNotReclaimed) {
		return removed
	}

	// The staged trees go after the removal lock, so a big image remove never stalls a cached create.
	if err := s.sweepStaging(); err != nil {
		return errors.Join(removed, fmt.Errorf("%w: %w", ErrNotReclaimed, err))
	}

	return removed
}

// unindex checks, moves the artifacts of what only ref needs to staging names, and drops ref from the index.
func (s *Service) unindex(ref string, free func() error) error {
	// A create writes its record before it pulls, so free sees that record or the create's cache hit waits for the end.
	s.removal.Lock()
	defer s.removal.Unlock()

	if err := free(); err != nil {
		return err
	}

	// Orphaned reads index.json only, so an image whose blobs are damaged is still removable.
	orphaned, err := s.store.Orphaned(ref)
	if err != nil {
		return err
	}

	// The artifacts go first: index.json is the record of what the store holds, so it changes last.
	moved, err := s.stageRemoval(orphaned)
	if err != nil {
		return errors.Join(err, restoreRemoval(moved))
	}
	err = s.store.Remove(ref)
	if err == nil || errors.Is(err, ErrNotReclaimed) {
		return err
	}

	// The index rename can succeed before its directory sync fails.
	_, indexErr := s.store.Orphaned(ref)
	if errors.Is(indexErr, ErrNotFound) {
		return err
	}

	return errors.Join(err, indexErr, restoreRemoval(moved))
}

func (s *Service) describe(img registry.Image) (Image, error) {
	described := Image{
		Reference: img.Reference,
		Digest:    img.Digest,
		RootFS:    s.rootfsDir(img.Digest),
		Size:      img.Size,
		Created:   img.Created,
	}
	if s.disks {
		described.Disk = s.diskPath(img.Digest)
	}
	if s.erofs {
		described.Erofs = s.erofsPath(img.Digest)
	}
	if img.Broken != nil {
		described.Broken = img.Broken.Error()

		return described, nil
	}

	cfg, err := img.Config()
	if err != nil {
		return Image{}, err
	}

	described.Config = models.ImageConfig{
		Entrypoint: cfg.Config.Entrypoint,
		Cmd:        cfg.Config.Cmd,
		Env:        cfg.Config.Env,
		WorkDir:    cfg.Config.WorkingDir,
		User:       cfg.Config.User,
	}

	return described, nil
}

// rootfsDir is keyed by digest, not by tag, so two tags of one image unpack once.
func (s *Service) rootfsDir(digest string) string {
	return filepath.Join(s.root, "rootfs", strings.ReplaceAll(digest, ":", "-"))
}

// diskPath is keyed like rootfsDir; the two are one tree in two shapes.
func (s *Service) diskPath(digest string) string {
	return filepath.Join(s.root, "disks", strings.ReplaceAll(digest, ":", "-")+".ext4")
}

// erofsPath is the third shape of the same tree, read-only by construction.
func (s *Service) erofsPath(digest string) string {
	return filepath.Join(s.root, "erofs", strings.ReplaceAll(digest, ":", "-")+".erofs")
}

func (s *Service) unpacked(img registry.Image) bool {
	info, err := os.Stat(s.rootfsDir(img.Digest))
	if err != nil || !info.IsDir() {
		return false
	}
	if s.disks {
		if _, err := os.Stat(s.diskPath(img.Digest)); err != nil {
			return false
		}
	}
	if s.erofs {
		if _, err := os.Stat(s.erofsPath(img.Digest)); err != nil {
			return false
		}
	}

	return true
}

// sweepStaging drops what a removal staged and the tree a killed pull left mid-unpack. It runs under the lock and never in
// New, because a staging tree another writer holds is a live unpack rather than debris.
func (s *Service) sweepStaging() error {
	for _, dir := range artifactDirs {
		parent := filepath.Join(s.root, dir)

		entries, err := os.ReadDir(parent)
		if err != nil {
			return fmt.Errorf("read %s: %w", parent, err)
		}

		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), stagingPrefix) {
				continue
			}

			path := filepath.Join(parent, entry.Name())
			if err := os.RemoveAll(path); err != nil {
				return fmt.Errorf("remove the stale staging tree %s: %w", path, err)
			}
		}
	}

	return nil
}

// unpack applies the layers into a temporary directory and renames it, so a half unpack never looks done.
func (s *Service) unpack(ctx context.Context, img registry.Image) error {
	if s.unpacked(img) {
		return nil
	}

	layers, err := img.Layers()
	if err != nil {
		return err
	}
	if err := s.unpackDir(ctx, img, layers); err != nil {
		return err
	}
	if s.disks {
		if err := s.unpackDisk(ctx, img, layers); err != nil {
			return err
		}
	}
	if !s.erofs {
		return nil
	}

	return s.unpackErofs(ctx, img)
}

func (s *Service) unpackDir(ctx context.Context, img registry.Image, layers []v1.Layer) error {
	dir := s.rootfsDir(img.Digest)
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}

	parent := filepath.Dir(dir)

	// The temp directory is a sibling of the final one so that the rename stays on one filesystem.
	tmp, err := os.MkdirTemp(parent, stagingPrefix)
	if err != nil {
		return fmt.Errorf("create a temporary directory under %s: %w", parent, err)
	}
	defer os.RemoveAll(tmp)

	// The unpacked directory is the guest root, so a non-root user in the sandbox must be able to traverse it.
	if err := os.Chmod(tmp, 0o755); err != nil { // #nosec G302
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}

	progress := ProgressFrom(ctx)
	progress.Add(Event{Status: StatusUnpacking, Reference: img.Reference, Digest: img.Digest, Layers: len(layers)})
	spent := &budget{limits: s.limits, ref: img.Reference}
	for i, layer := range layers {
		if err := applyLayer(ctx, tmp, layer, spent); err != nil {
			return fmt.Errorf("apply layer %d of %s: %w", i, img.Reference, err)
		}

		digest, err := layer.Digest()
		if err != nil {
			return fmt.Errorf("read the digest of layer %d of %s: %w", i, img.Reference, err)
		}
		progress.Add(Event{Status: StatusUnpacked, Digest: digest.String(), Layer: i + 1, Layers: len(layers)})
	}

	// A host crash after the rename must not leave a torn tree that unpacked() then trusts (SHARD-355).
	if err := store.SyncFS(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}

	return store.SyncDir(parent)
}

// unpackDisk builds the ext4 image from the layer tars, which keep the owners a directory unpack loses without root.
func (s *Service) unpackDisk(ctx context.Context, img registry.Image, layers []v1.Layer) error {
	disk := s.diskPath(img.Digest)
	if _, err := os.Stat(disk); err == nil {
		return nil
	}

	ProgressFrom(ctx).Add(Event{Status: StatusBuilding, Path: disk})

	return stageFile(disk, func(tmp string) error {
		if err := buildDisk(ctx, tmp, layers); err != nil {
			return fmt.Errorf("build the disk of %s: %w", img.Reference, err)
		}

		return nil
	})
}

// unpackErofs builds the EROFS image from the unpacked tree, so it runs after unpackDir and needs the root that unpack ran as.
func (s *Service) unpackErofs(ctx context.Context, img registry.Image) error {
	path := s.erofsPath(img.Digest)
	if _, err := os.Stat(path); err == nil {
		return nil
	}

	ProgressFrom(ctx).Add(Event{Status: StatusBuilding, Path: path})

	return stageFile(path, func(tmp string) error {
		if err := erofs.Build(ctx, tmp, s.rootfsDir(img.Digest)); err != nil {
			return fmt.Errorf("build the erofs image of %s: %w", img.Reference, err)
		}

		return nil
	})
}

// stageFile builds one file under a staging name beside path and renames it, the same way the tree lands.
func stageFile(path string, build func(tmp string) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), stagingPrefix)
	if err != nil {
		return fmt.Errorf("create a staging file under %s: %w", filepath.Dir(path), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmp.Name(), err)
	}
	defer os.Remove(tmp.Name())

	if err := build(tmp.Name()); err != nil {
		return err
	}
	if err := syncFile(tmp.Name()); err != nil {
		return err
	}

	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("rename %s: %w", tmp.Name(), err)
	}

	return store.SyncDir(filepath.Dir(path))
}

// syncFile flushes what an outside tool wrote to path, since only an fd of our own can fsync it.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync %s: %w", path, err), f.Close())
	}

	return f.Close()
}

func applyLayer(ctx context.Context, dir string, layer v1.Layer, spent *budget) (err error) {
	rc, err := layer.Uncompressed()
	if err != nil {
		return fmt.Errorf("open the layer: %w", err)
	}
	defer func() {
		// The close is what checks the digest of what we just applied, so it decides the result too.
		if cerr := rc.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close the layer: %w", cerr)
		}
	}()

	_, err = archive.Apply(ctx, dir, rc, append(applyOpts(), archive.WithFilter(spent.admit))...)

	return err
}

// applyOpts keeps the image's own uid and gid, which only root can set. A developer Mac unpacks as itself.
func applyOpts() []archive.ApplyOpt {
	if os.Geteuid() == 0 {
		return nil
	}

	return []archive.ApplyOpt{archive.WithNoSameOwner()}
}
