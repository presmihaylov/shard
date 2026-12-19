package daemon

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// diskTrim gives the host back what each guest freed on a disk the daemon mounted, where discard alone misses it.
type diskTrim struct {
	deps     *deps
	interval time.Duration
}

// diskTrimInterval bounds how long a disk mounted without discard holds what its guest freed; with discard a pass finds nothing.
const diskTrimInterval = time.Minute

func (diskTrim) Name() string { return "disk-trim" }

// diskTrimmer is the one provider verb the task needs; a VM's disk is the guest kernel's, so its substrate has none.
type diskTrimmer interface {
	TrimDisk(id string) error
}

func (t diskTrim) Run(ctx context.Context) error {
	repo, err := t.deps.repo()
	if err != nil {
		return err
	}

	logger := log.New(t.deps.cfg.Out, "", log.LstdFlags)
	failures := sandboxErrors{logger: logger, task: t.Name()}

	ticker := time.NewTicker(t.interval)
	defer ticker.Stop()

	// The first pass runs at once, so a disk an older daemon mounted gives back what it held on the upgrade.
	for {
		sandboxes, err := sandboxstate.ListReadable(repo, t.deps.unreadableLog())
		if err != nil {
			return err
		}
		// A root with no sandbox needs no substrate, so a host without runsc keeps its daemon.
		if len(sandboxes) > 0 {
			provider, err := t.deps.provider()
			if err != nil {
				return err
			}
			trimmer, ok := provider.(diskTrimmer)
			if !ok {
				return nil
			}
			failures.tick(ctx, trimDisks(ctx, trimmer, sandboxes))
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// trimDisks trims every sandbox before it reports a failure, so one disk it cannot trim leaves the others trimmed.
func trimDisks(ctx context.Context, trimmer diskTrimmer, sandboxes []models.Sandbox) error {
	var errs []error
	for _, sb := range sandboxes {
		// A daemon on its way down holds the host lock until this returns, so the rest of the pass waits for the next start.
		if ctx.Err() != nil {
			break
		}
		if err := trimmer.TrimDisk(sb.ID); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
