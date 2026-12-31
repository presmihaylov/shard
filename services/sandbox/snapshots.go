package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/size"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// SnapshotRequest names the stopped sandbox a snapshot copies. It is the JSON body of POST /v0/snapshots.
type SnapshotRequest struct {
	Sandbox string `json:"sandbox" minLength:"1"`
	Name    string `json:"name,omitempty"`
}

// DefaultSnapshotBudget is the host bytes all snapshots may take together when the daemon names no budget.
const DefaultSnapshotBudget = 100 << 30

// snapshotLock keys a snapshot in the sandbox lock table; an id never holds a slash, so it never meets a sandbox id.
func snapshotLock(id string) string { return "snapshot/" + id }

// CreateSnapshot copies the files a stopped sandbox kept into a snapshot that outlives it.
func (s *Service) CreateSnapshot(ctx context.Context, req SnapshotRequest) (models.Snapshot, error) {
	if req.Sandbox == "" {
		return models.Snapshot{}, &RequestError{Err: errors.New("the request names no sandbox")}
	}
	if req.Name != "" {
		if err := sandboxstate.ValidSnapshotName(req.Name); err != nil {
			return models.Snapshot{}, err
		}
	}

	id, err := s.cfg.Repo.Resolve(req.Sandbox)
	if err != nil {
		return models.Snapshot{}, err
	}

	// A start under the copy would write the layer it reads.
	unlock, err := s.lock(ctx, id)
	if err != nil {
		return models.Snapshot{}, err
	}
	defer unlock()

	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return models.Snapshot{}, err
	}
	if err := FailedGuard(id, sb); err != nil {
		return models.Snapshot{}, err
	}
	if sb, err = s.undoCutRebuild(ctx, id, sb); err != nil {
		return models.Snapshot{}, err
	}
	if sb.State != models.StateStopped {
		return models.Snapshot{}, wrongState(id, sb, fmt.Sprintf("stop it first with shard stop %s: a snapshot copies what a stop kept", nameOf(id, sb)), models.CodeSandboxNotStopped)
	}

	img, found, err := s.cfg.Images.Lookup(sb.Image)
	if err != nil {
		return models.Snapshot{}, err
	}
	if !found {
		return models.Snapshot{}, &RequestError{Err: fmt.Errorf("sandbox %s was created from %s, which this host no longer holds, so a snapshot of it could never start: run shard pull %s first", nameOf(id, sb), sb.Image, sb.Image)}
	}
	// A create from the snapshot looks the tag up, so a tag that moved would mount the layer over another image.
	if img.Digest != sb.Digest {
		return models.Snapshot{}, &RequestError{Err: fmt.Errorf("sandbox %s was created from %s at %s, and this host now holds that tag at %s, so a snapshot of it could never start; snapshot a sandbox created from the current %s instead", nameOf(id, sb), sb.Image, sb.Digest, img.Digest, sb.Image)}
	}

	disk, err := s.diskBound(id, sb)
	if err != nil {
		return models.Snapshot{}, err
	}
	hold, err := s.reserveSnapshot(nameOf(id, sb), disk*size.MiB)
	if err != nil {
		return models.Snapshot{}, err
	}
	defer s.releaseSnapshot(hold)

	return s.cfg.Snapshots.Create(models.Snapshot{
		Name:       req.Name,
		Source:     id,
		SourceName: sb.Name,
		Image:      sb.Image,
		Digest:     sb.Digest,
		Provider:   s.cfg.Provider.Name(),
		DiskMiB:    disk,
		MemoryMiB:  sb.Resources.MemoryMiB,
		ProxyCA:    sb.ProxyCA,
		CreatedAt:  time.Now().UTC(),
	}, func(snapID, files string) error {
		s.bindSnapshot(hold, snapID)

		return s.cfg.Provider.Snapshot(ctx, id, files)
	})
}

// ListSnapshots answers every snapshot, ordered by id.
func (s *Service) ListSnapshots(_ context.Context) ([]models.Snapshot, error) {
	return s.cfg.Snapshots.List()
}

// InspectSnapshot answers one snapshot by its id or its name.
func (s *Service) InspectSnapshot(_ context.Context, ref string) (models.Snapshot, error) {
	id, err := s.cfg.Snapshots.Resolve(ref)
	if err != nil {
		return models.Snapshot{}, err
	}

	return s.cfg.Snapshots.Get(id)
}

// RemoveSnapshot deletes a snapshot. A sandbox made from it holds its own copy, so nothing refuses it.
func (s *Service) RemoveSnapshot(ctx context.Context, ref string) error {
	id, err := s.cfg.Snapshots.Resolve(ref)
	if err != nil {
		return err
	}

	// A create copying out of it holds this lock until its copy is done.
	unlock, err := s.lock(ctx, snapshotLock(id))
	if err != nil {
		return err
	}
	defer unlock()

	return s.cfg.Snapshots.Delete(id)
}

// seeded is a snapshot a create reads, held under its lock until unlock.
type seeded struct {
	req   CreateRequest
	id    string
	img   image.Image
	files string
	// proxyCA is the CA the snapshot's own files may hold, in a Java keystore for one, so the new sandbox trusts the same.
	proxyCA string
	unlock  func()
}

// seed checks the snapshot a create names and fills the request from it: its image, and its disk and memory unless the request bounds them.
func (s *Service) seed(ctx context.Context, ref string, req CreateRequest) (seeded, error) {
	id, err := s.cfg.Snapshots.Resolve(ref)
	if err != nil {
		return seeded{}, err
	}

	unlock, err := s.lock(ctx, snapshotLock(id))
	if err != nil {
		return seeded{}, err
	}

	seed, err := s.readSeed(id, req)
	if err != nil {
		unlock()

		return seeded{}, err
	}
	seed.unlock = unlock

	return seed, nil
}

func (s *Service) readSeed(id string, req CreateRequest) (seeded, error) {
	snap, err := s.cfg.Snapshots.Get(id)
	if err != nil {
		return seeded{}, err
	}

	// The layer holds files only the substrate that wrote it knows how to mount.
	if snap.Provider != s.cfg.Provider.Name() {
		return seeded{}, &RequestError{Err: fmt.Errorf("snapshot %s was made on provider %s, and this server runs %s; create from it on a server that runs %s", id, snap.Provider, s.cfg.Provider.Name(), snap.Provider)}
	}

	// A create from a snapshot never pulls: a pull could bring another image than the one the layer sits over.
	img, found, err := s.cfg.Images.Lookup(snap.Image)
	if err != nil {
		return seeded{}, err
	}
	if !found {
		return seeded{}, &RequestError{Err: fmt.Errorf("snapshot %s was taken from %s at %s, which this host no longer holds, and a create from a snapshot never pulls; pull %s again if its tag still names %s, then retry, or create a new snapshot", id, snap.Image, snap.Digest, snap.Image, snap.Digest)}
	}
	if img.Digest != snap.Digest {
		return seeded{}, &RequestError{Err: fmt.Errorf("snapshot %s was taken from %s at %s, and this host now holds that tag at %s, and the snapshot fits only the image it was taken from; create a new snapshot from a sandbox created from the current %s", id, snap.Image, snap.Digest, img.Digest, snap.Image)}
	}

	if req.Resources.DiskMiB == 0 {
		req.Resources.DiskMiB = snap.DiskMiB
	}
	if req.Resources.MemoryMiB == nil {
		req.Resources.MemoryMiB = new(snap.MemoryMiB)
	}
	// A microVM substrate grows the copy of the disk file, and a shrink could cut off blocks the snapshot's files sit on.
	_, grows := s.cfg.Provider.(diskAdmitter)
	if grows && req.Resources.DiskMiB < snap.DiskMiB {
		return seeded{}, &RequestError{Err: fmt.Errorf("resources.disk_mib is %d MiB, smaller than the %d MiB disk of snapshot %s, and a disk only grows; omit it or set it to %d MiB or more", req.Resources.DiskMiB, snap.DiskMiB, id, snap.DiskMiB)}
	}
	// Every other substrate copies the files onto a new disk, which fails late inside the copy when too small; the source's own bound held them.
	bound, need := bundle.DiskBound(req.Resources.bounds()), (snap.Size+1<<20-1)>>20
	if !grows && bound < snap.DiskMiB && bound < need {
		return seeded{}, &RequestError{Err: fmt.Errorf("resources.disk_mib is %d MiB, smaller than the %d MiB the files of snapshot %s take; omit it or set it to %d MiB or more", req.Resources.DiskMiB, need, id, need)}
	}

	files, err := s.cfg.Snapshots.Files(id)
	if err != nil {
		return seeded{}, err
	}

	req.Image = snap.Image

	return seeded{req: req, id: id, img: img, files: files, proxyCA: snap.ProxyCA}, nil
}

// diskBound is the larger of the disk the substrate holds and the one the record names, since a resize grows the
// substrate first and a record update it could not finish leaves the record short.
func (s *Service) diskBound(id string, sb models.Sandbox) (int64, error) {
	env, err := s.environment(id)
	if err != nil {
		return 0, err
	}
	held, err := env.DiskBound()
	if err != nil {
		return 0, fmt.Errorf("read the disk bound of sandbox %s: %w", nameOf(id, sb), err)
	}

	return max(held, bundle.DiskBound(sb.Resources)), nil
}

// snapshotHold is one running copy's claim on the budget; id is its snapshot once Create names one.
type snapshotHold struct {
	bytes int64
	id    string
}

// reserveSnapshot holds bytes, the most a copy of source can write, against the budget until releaseSnapshot. A copy
// that could pass the budget is refused before it starts, and no snapshot is ever removed to make room.
func (s *Service) reserveSnapshot(source string, bytes int64) (*snapshotHold, error) {
	budget := cmp.Or(s.cfg.SnapshotBudget, DefaultSnapshotBudget)

	s.snapMu.Lock()
	defer s.snapMu.Unlock()

	snaps, err := s.cfg.Snapshots.List()
	if err != nil {
		return nil, err
	}
	var used int64
	held := map[string]bool{}
	for hold := range s.snapHolds {
		used += hold.bytes
		if hold.id != "" {
			held[hold.id] = true
		}
	}
	// A record its copy still holds counts once, at the hold, until the copy's create returns.
	for _, snap := range snaps {
		if !held[snap.ID] {
			used += snap.Size
		}
	}
	if used+bytes > budget {
		return nil, &RequestError{Err: fmt.Errorf("a snapshot of %s can take up to %s, its disk bound, and snapshots already take %s of the %s budget: remove one with shard snapshot remove, or raise the daemon's --snapshot-max-total-size", source, size.Show(bytes/size.MiB), size.Show(used/size.MiB), size.Show(budget/size.MiB))}
	}
	hold := &snapshotHold{bytes: bytes}
	s.snapHolds[hold] = struct{}{}

	return hold, nil
}

// bindSnapshot ties a hold to the snapshot its copy fills, so that snapshot's record is not counted beside it.
func (s *Service) bindSnapshot(hold *snapshotHold, id string) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	hold.id = id
}

func (s *Service) releaseSnapshot(hold *snapshotHold) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	delete(s.snapHolds, hold)
}
