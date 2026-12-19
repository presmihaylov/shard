package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
)

// fakeTrimmer is a substrate whose disks are host files; it trims every id but the one named to fail.
type fakeTrimmer struct {
	models.Provider

	fail    string
	mu      sync.Mutex
	trimmed []string
	done    chan struct{}
}

func (f *fakeTrimmer) TrimDisk(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if id == f.fail {
		return errors.New("sandbox " + id + ": trim refused")
	}
	f.trimmed = append(f.trimmed, id)
	if f.done != nil && len(f.trimmed) == 1 {
		close(f.done)
	}

	return nil
}

func TestTrimDisksTrimsEverySandboxPastABrokenOne(t *testing.T) {
	trimmer := &fakeTrimmer{fail: "broken"}
	sandboxes := []models.Sandbox{{ID: "one"}, {ID: "broken"}, {ID: "two"}}

	err := trimDisks(t.Context(), trimmer, sandboxes)
	if err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("trimDisks returned %v, want the broken sandbox named", err)
	}
	if !slices.Equal(trimmer.trimmed, []string{"one", "two"}) {
		t.Errorf("trimmed %v, want one and two", trimmer.trimmed)
	}
}

// A stop during a long upgrade pass must not trim the rest of the fleet first, since the daemon holds the host lock until the task returns.
func TestTrimDisksStopsWhenTheDaemonStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	trimmer := &cancelingTrimmer{cancel: cancel}

	if err := trimDisks(ctx, trimmer, []models.Sandbox{{ID: "one"}, {ID: "two"}, {ID: "three"}}); err != nil {
		t.Errorf("trimDisks returned %v, want nil", err)
	}
	if !slices.Equal(trimmer.trimmed, []string{"one"}) {
		t.Errorf("trimmed %v after the stop, want only the disk in flight", trimmer.trimmed)
	}
}

// cancelingTrimmer stops the daemon during its first trim.
type cancelingTrimmer struct {
	cancel  context.CancelFunc
	trimmed []string
}

func (c *cancelingTrimmer) TrimDisk(id string) error {
	c.trimmed = append(c.trimmed, id)
	c.cancel()

	return nil
}

// The first pass runs on start, not one interval later, so an upgrade gives the host its blocks back at once.
func TestDiskTrimPassesOnceAtStart(t *testing.T) {
	d := noRunscDeps(t)
	sb, err := d.repoSvc.Create(models.Sandbox{Image: "alpine", State: models.StateRunning, PID: 42})
	if err != nil {
		t.Fatalf("create the record: %v", err)
	}
	trimmer := &fakeTrimmer{done: make(chan struct{})}
	d.providerSvc = trimmer

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- (diskTrim{deps: d, interval: time.Hour}).Run(ctx) }()

	select {
	case <-trimmer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("no trim within 5s of the start, want the first pass at once")
	}
	cancel()
	if err := <-ended; err != nil {
		t.Errorf("Run = %v, want a quiet end on cancel", err)
	}
	if !slices.Equal(trimmer.trimmed, []string{sb.ID}) {
		t.Errorf("trimmed %v, want %s", trimmer.trimmed, sb.ID)
	}
}

// A VM substrate has no host disk to trim, so the task ends for good instead of asking again every minute.
func TestDiskTrimEndsOnASubstrateWithNoHostDisk(t *testing.T) {
	d := noRunscDeps(t)
	if _, err := d.repoSvc.Create(models.Sandbox{Image: "alpine", State: models.StateRunning, PID: 42}); err != nil {
		t.Fatalf("create the record: %v", err)
	}
	d.providerSvc = struct{ models.Provider }{}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := (diskTrim{deps: d, interval: time.Millisecond}).Run(ctx); err != nil || ctx.Err() != nil {
		t.Errorf("Run = %v (ctx %v), want nil before the deadline", err, ctx.Err())
	}
}

// The task builds the substrate only once a record exists, so a host without runsc keeps its daemon.
func TestDiskTrimAsksForNoSubstrateWithNoSandbox(t *testing.T) {
	d := noRunscDeps(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := (diskTrim{deps: d, interval: time.Millisecond}).Run(ctx); err != nil {
		t.Fatalf("Run = %v, want a quiet end over a root with no sandbox", err)
	}
}
