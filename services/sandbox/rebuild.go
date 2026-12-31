package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
)

// RebuildRequest names the image a sandbox moves to and the folders that move with it.
type RebuildRequest struct {
	Image string   `json:"image" minLength:"1" doc:"The image the sandbox moves to. Name a digest or a new tag: a tag this host already holds is not looked up again."`
	Keep  []string `json:"keep,omitempty" doc:"Absolute guest paths whose changes move to the new image. Every other change to the filesystem is deleted."`
}

// Rebuild moves a sandbox to another image, keeps the paths the request names, and starts it; one that does not start goes back to its old image.
func (s *Service) Rebuild(ctx context.Context, ref string, req RebuildRequest) (models.Sandbox, error) {
	if err := requireVerb(s.cfg.Provider, models.VerbRebuild); err != nil {
		return models.Sandbox{}, err
	}
	if req.Image == "" {
		return models.Sandbox{}, &RequestError{Err: errors.New("the rebuild names no image; set image")}
	}
	if err := bundle.CheckKeep(req.Keep); err != nil {
		return models.Sandbox{}, rebuildRefused(err)
	}
	canonical, err := image.Canonical(req.Image)
	if err != nil {
		return models.Sandbox{}, &RequestError{Err: err}
	}

	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()

	if sb.State != models.StateRunning && sb.State != models.StateStopped {
		return models.Sandbox{}, wrongState(id, sb, fmt.Sprintf("rebuild takes a running or a stopped sandbox: stop it first with shard stop %s", nameOf(id, sb)), models.CodeSandboxNotStopped)
	}
	if sb, err = s.finishRebuild(ctx, id, sb); err != nil {
		return models.Sandbox{}, err
	}

	spec, img, err := s.prepareRebuild(ctx, id, sb, canonical, req.Keep)
	if err != nil {
		// Nothing has changed yet, so the journal goes and the sandbox runs on.
		return models.Sandbox{}, errors.Join(err, s.journal(id, sb.Rebuild))
	}

	// A client that hangs up past this point must not leave the sandbox between two images.
	return s.swapImage(context.WithoutCancel(ctx), id, sb, spec, img)
}

// prepareRebuild does everything that may refuse or take long while the sandbox still runs.
func (s *Service) prepareRebuild(ctx context.Context, id string, sb models.Sandbox, ref string, keep []string) (models.RebuildSpec, image.Image, error) {
	was, err := s.ownImage(id, sb)
	if err != nil {
		return models.RebuildSpec{}, image.Image{}, err
	}

	// Before the pull, so a prune that lands during it finds the new image held.
	if err := s.journal(id, &models.Rebuild{Phase: models.RebuildPreparing, Image: ref}); err != nil {
		return models.RebuildSpec{}, image.Image{}, err
	}
	pullCtx, forget := s.cancellable(ctx, id)
	defer forget()
	img, err := s.pull(pullCtx, CreateRequest{Image: ref})
	if ended, ok := errors.AsType[*cancelledError](err); ok {
		return models.RebuildSpec{}, image.Image{}, &RequestError{Err: fmt.Errorf("the rebuild was cancelled by %s", ended.verb)}
	}
	if err != nil {
		return models.RebuildSpec{}, image.Image{}, err
	}

	dir, err := s.cfg.Repo.Dir(id)
	if err != nil {
		return models.RebuildSpec{}, image.Image{}, err
	}
	spec := models.RebuildSpec{
		SandboxSpec: models.SandboxSpec{ID: id, Name: sb.Name, RootFS: img.RootFS, StateDir: dir, Resources: sb.Resources},
		From:        was.Config,
		To:          img.Config,
		Keep:        keep,
		Users:       processUsers(sb),
	}
	if egress.Fronted(sb) {
		if spec.ProxyCA, err = s.proxyCA(proxy.CurrentCA); err != nil {
			return models.RebuildSpec{}, image.Image{}, err
		}
	}
	if err := s.cfg.Provider.CheckRebuild(ctx, spec); err != nil {
		return models.RebuildSpec{}, image.Image{}, rebuildRefused(noCABundle(ref, userRefused(err)))
	}

	return spec, img, nil
}

// ownImage is the image the sandbox runs on now, whose config tells what create set from what the image did.
func (s *Service) ownImage(id string, sb models.Sandbox) (image.Image, error) {
	refs := []string{sb.Image}
	if sb.Digest != "" {
		pinned, err := image.Pinned(sb.Image, sb.Digest)
		if err != nil {
			return image.Image{}, err
		}
		refs = append(refs, pinned)
	}

	for _, ref := range refs {
		img, found, err := s.cfg.Images.Lookup(ref)
		if err != nil {
			return image.Image{}, err
		}
		if found && img.Digest == sb.Digest {
			return img, nil
		}
	}

	pull := refs[len(refs)-1]

	return image.Image{}, &RequestError{Err: fmt.Errorf("sandbox %s runs on %s, which this host no longer holds, so a rebuild could not go back to it: run shard pull %s first", nameOf(id, sb), pull, pull)}
}

func processUsers(sb models.Sandbox) []string {
	var users []string
	for _, p := range sb.Processes {
		if p.User != "" && !slices.Contains(users, p.User) {
			users = append(users, p.User)
		}
	}

	return users
}

// rebuildRefused makes the request's fault a rebuild the image or the kept paths rule out.
func rebuildRefused(err error) error {
	if refused, ok := errors.AsType[*models.RebuildRefusedError](err); ok {
		return &RequestError{Err: refused}
	}

	return err
}

// swapImage stops the sandbox, rebuilds it and starts it, and takes every failure back to the old image.
func (s *Service) swapImage(ctx context.Context, id string, sb models.Sandbox, spec models.RebuildSpec, img image.Image) (models.Sandbox, error) {
	ref := img.Reference
	wasRunning := sb.State == models.StateRunning || sb.Rebuild.StartOwed()
	if err := s.journal(id, &models.Rebuild{Phase: models.RebuildSwapping, Image: ref, Digest: img.Digest, WasRunning: wasRunning}); err != nil {
		return models.Sandbox{}, errors.Join(err, s.journal(id, sb.Rebuild))
	}

	if sb.State == models.StateRunning {
		// The mark stays off, as no operator asked for the sandbox to stay down.
		err := s.stopAs(ctx, id, false, sb.StopGrace(), func(*models.Sandbox) error { return nil })
		if err != nil && s.stillRuns(ctx, id) {
			failed := &CauseError{Text: fmt.Sprintf("sandbox %s did not stop, so it still runs on its old image %s", nameOf(id, sb), sb.Image), Err: err}

			return models.Sandbox{}, errors.Join(failed, s.journal(id, nil))
		}
		if err != nil {
			return models.Sandbox{}, s.goBack(ctx, id, sb, ref, err)
		}
	}

	if err := s.replaceLayer(ctx, id, sb, spec); err != nil {
		return models.Sandbox{}, s.goBack(ctx, id, sb, ref, err)
	}

	// The commit point: from here the old layer is garbage, and the journal holds the old image until it is gone.
	err := s.cfg.Repo.Update(id, func(rec *models.Sandbox) error {
		rec.Image, rec.Digest = ref, img.Digest
		// The new layer trusts the current CA, and no process of the sandbox ran on it yet.
		rec.ProxyCA = proxy.CurrentCA
		// The snapshot's files went with the old layer, so nothing of it is left to name.
		rec.Snapshot = ""
		rec.StoppedByOperator = false
		rec.Rebuild = &models.Rebuild{Phase: models.RebuildSettling, Image: sb.Image, Digest: sb.Digest}

		return nil
	})
	if err != nil {
		return s.uncertainSwap(ctx, id, sb, ref, err)
	}
	s.bringUp(ctx, id, sb)

	return s.settle(ctx, id, sb, ref)
}

// settle drops the old layer of a sandbox that runs on the new image and answers its record.
func (s *Service) settle(ctx context.Context, id string, sb models.Sandbox, ref string) (models.Sandbox, error) {
	rec, err := s.cfg.Repo.Get(id)
	if err != nil {
		return models.Sandbox{}, err
	}
	// The sandbox runs on the new image whatever the cleanup does, and the next daemon start tries it again.
	if _, err := s.finishRebuild(ctx, id, rec); err != nil {
		s.report(fmt.Sprintf("sandbox %s runs on %s, but its old layer still takes disk space until the daemon starts again: %v", nameOf(id, sb), ref, err))
	}

	return s.record(id)
}

// uncertainSwap ends a rebuild whose commit failed: the record can name the new image even so, when only its directory sync failed.
func (s *Service) uncertainSwap(ctx context.Context, id string, sb models.Sandbox, ref string, cause error) (models.Sandbox, error) {
	rec, err := s.cfg.Repo.Get(id)
	if err != nil {
		return models.Sandbox{}, errors.Join(fmt.Errorf("rebuild sandbox %s on %s: %w", nameOf(id, sb), ref, cause), err)
	}
	if rec.Rebuild == nil || rec.Rebuild.Phase != models.RebuildSettling {
		return models.Sandbox{}, s.goBack(ctx, id, sb, ref, cause)
	}

	s.bringUp(ctx, id, sb)
	// Until a write is synced, a power cut can bring the old record back, and its rollback deletes what the sandbox wrote since.
	if err := s.journal(id, rec.Rebuild); err != nil {
		return models.Sandbox{}, &CauseError{
			Text: fmt.Sprintf("sandbox %s runs on %s, but the host could not sync its record: a power cut may take it back to its old image %s and lose files written since", nameOf(id, sb), ref, sb.Image),
			Err:  errors.Join(cause, err),
		}
	}

	return s.settle(ctx, id, sb, ref)
}

// replaceLayer builds the sandbox over the new image and starts it there.
func (s *Service) replaceLayer(ctx context.Context, id string, sb models.Sandbox, spec models.RebuildSpec) error {
	net, err := s.cfg.Network.Allocate(ctx, id)
	if err != nil {
		return err
	}
	spec.Network = resolvedThrough(net, sb.Policy)
	if err := s.cfg.Provider.Rebuild(ctx, spec); err != nil {
		return rebuildRefused(diskRefused(err))
	}

	return s.startBounded(ctx, id)
}

// stillRuns reports a sandbox a failed stop left up; one that does not answer counts as up, as no rollback could move its layer.
func (s *Service) stillRuns(ctx context.Context, id string) bool {
	status, err := s.status(ctx, id, "rebuild")

	return err != nil || status.Alive()
}

// goBack puts the sandbox back on its old image after cause, and starts it if it ran before.
func (s *Service) goBack(ctx context.Context, id string, sb models.Sandbox, ref string, cause error) error {
	name := nameOf(id, sb)
	failed := fmt.Errorf("rebuild sandbox %s on %s: %w", name, ref, cause)

	rec, err := s.cfg.Repo.Get(id)
	if err != nil {
		return errors.Join(failed, err)
	}
	if rec, err = s.finishRebuild(ctx, id, rec); err != nil {
		return &CleanupError{
			Refusal: failed,
			Err:     err,
			Then:    fmt.Sprintf("putting sandbox %s back on its old image failed, and its files are kept", name),
			Fix:     fmt.Sprintf("run shard start %s, which tries that again first", name),
		}
	}
	if !rec.Rebuild.StartOwed() {
		return &CauseError{Text: fmt.Sprintf("sandbox %s is back on its old image %s and stopped, as before, because it could not run on %s", name, sb.Image, ref), Err: cause}
	}
	if err := s.start(ctx, id); err != nil {
		return &CleanupError{
			Refusal: failed,
			Err:     err,
			Then:    fmt.Sprintf("sandbox %s went back to its old image with its files, but did not start there", name),
			Fix:     fmt.Sprintf("run shard start %s", name),
		}
	}
	s.bringUp(ctx, id, sb)

	return &CauseError{Text: fmt.Sprintf("sandbox %s is back on its old image %s and running, because it could not run on %s", name, sb.Image, ref), Err: cause}
}

// bringUp opens the ports and starts the processes of a sandbox that runs already, so a failure in them is reported and changes nothing.
func (s *Service) bringUp(ctx context.Context, id string, sb models.Sandbox) {
	if err := errors.Join(s.openPorts(id), s.launch(ctx, id, operatorStart, nil)); err != nil {
		s.report(fmt.Sprintf("sandbox %s: %v", nameOf(id, sb), err))
	}
}

// journal records how far a rebuild came; nil ends it.
func (s *Service) journal(id string, step *models.Rebuild) error {
	err := s.cfg.Repo.Update(id, func(rec *models.Sandbox) error {
		rec.Rebuild = step

		return nil
	})
	if err != nil {
		return fmt.Errorf("record the rebuild of sandbox %s: %w", id, err)
	}

	return nil
}

// finishRebuild ends a rebuild that was cut: one that runs on the new image drops the old layer, any other goes back to it.
func (s *Service) finishRebuild(ctx context.Context, id string, sb models.Sandbox) (models.Sandbox, error) {
	if sb.Rebuild == nil || sb.Rebuild.StartOwed() {
		return sb, nil
	}

	switch sb.Rebuild.Phase {
	case models.RebuildSettling:
		// The write that named the new image may have failed its sync, and the old layer is the way back until one holds.
		if err := s.journal(id, sb.Rebuild); err != nil {
			return sb, err
		}
		if err := s.cfg.Provider.SettleRebuild(ctx, id); err != nil {
			return sb, err
		}
	case models.RebuildSwapping:
		return s.rollBack(ctx, id, sb)
	}
	if err := s.journal(id, nil); err != nil {
		return sb, err
	}

	return s.cfg.Repo.Get(id)
}

func (s *Service) rollBack(ctx context.Context, id string, sb models.Sandbox) (models.Sandbox, error) {
	if err := s.cfg.Provider.RollbackRebuild(ctx, id); err != nil {
		return sb, err
	}
	// Only the old layer can say this, so it waits for the rollback, and shares its write so no start runs between the two.
	dropped, err := s.droppedProxyCA(id, sb)
	if err != nil {
		return sb, fmt.Errorf("tell which proxy CA the old layer of sandbox %s trusts: %w", id, err)
	}
	err = s.cfg.Repo.Update(id, func(rec *models.Sandbox) error {
		if dropped {
			rec.ProxyCA = proxy.CurrentCA
		}
		// The rollback ended whatever ran.
		if rec.State.Live() {
			rec.State = models.StateStopped
			rec.PID = 0
			rec.Processes = endProcesses(rec.Processes)
		}
		rec.Rebuild = nil
		if sb.Rebuild.WasRunning {
			rec.Rebuild = &models.Rebuild{Phase: models.RebuildStartOwed}
		}

		return nil
	})
	if err != nil {
		return sb, fmt.Errorf("record sandbox %s back on its old image: %w", id, err)
	}

	return s.cfg.Repo.Get(id)
}

// undoCutRebuild puts a sandbox whose layers are half swapped back on its old image, before any verb reads or starts them.
func (s *Service) undoCutRebuild(ctx context.Context, id string, sb models.Sandbox) (models.Sandbox, error) {
	if sb.Rebuild == nil || sb.Rebuild.Phase != models.RebuildSwapping {
		return sb, nil
	}

	return s.finishRebuild(ctx, id, sb)
}

// recoverRebuilds undoes every rebuild a daemon restart cut, before the records are checked; the old layers of finished ones wait for Autostart.
func (s *Service) recoverRebuilds(ctx context.Context, sandboxes []models.Sandbox, report func(string)) []models.Sandbox {
	out := slices.Clone(sandboxes)
	for i, sb := range out {
		if sb.Rebuild == nil || sb.Rebuild.Phase == models.RebuildSettling || sb.Rebuild.StartOwed() {
			continue
		}
		rec, err := s.finishRebuild(ctx, sb.ID, sb)
		if err != nil {
			report(fmt.Sprintf("sandbox %s: the daemon restarted during its rebuild, and going back to its old image failed; its next start tries again: %v", nameOf(sb.ID, sb), err))

			continue
		}
		out[i] = rec
		report(fmt.Sprintf("sandbox %s: the daemon restarted during its rebuild, so it is back on its old image %s", nameOf(sb.ID, sb), sb.Image))
	}

	return out
}
