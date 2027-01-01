package firecracker_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/hostmem"
	"github.com/presmihaylov/shard/services/provider/firecracker"
)

// bounded gives the provider a cgroup root of the test's own, and answers the cgroup.procs of the sandbox's cgroup and of the capture one, neither of which exists until a vmm is moved.
func (h *harness) bounded(t *testing.T, spec models.SandboxSpec) (home, capture string) {
	t.Helper()

	root := t.TempDir()
	dir, err := firecracker.BoundVMM(root, spec.ID, spec.Resources)
	if err != nil {
		t.Fatal(err)
	}
	h.provider.SetCgroupRoot(root)
	t.Cleanup(func() { h.provider.SetCgroupRoot("") })

	return filepath.Join(dir, "cgroup.procs"), filepath.Join(root, "shard-capture", "cgroup.procs")
}

func assertMoved(t *testing.T, procs string, pid int) {
	t.Helper()

	got, err := os.ReadFile(procs)
	if err != nil || string(got) != strconv.Itoa(pid) {
		t.Errorf("%s = %q, %v, want the vmm %d moved there", procs, got, err, pid)
	}
}

func assertNotMoved(t *testing.T, procs string) {
	t.Helper()

	if got, err := os.ReadFile(procs); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s = %q, %v, want no vmm moved there", procs, got, err)
	}
}

// The snapshot file is as big as the guest, so its pages are charged to the capture cgroup, and the source is back under its own bound before it runs.
func TestAForkWritesItsSnapshotOutsideTheSandboxsBound(t *testing.T) {
	h := newHarness(t)
	spec, pid := h.runLong(t)
	home, capture := h.bounded(t, spec)
	hold := filepath.Join(spec.StateDir, holdSnapshotFile)
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fork, forked := h.forkSpec(t), make(chan error, 1)
	go func() { forked <- h.provider.Fork(t.Context(), spec.ID, fork) }()
	awaitFile(t, filepath.Join(spec.StateDir, heldSnapshotFile), forked)

	assertMoved(t, capture, pid)
	assertNotMoved(t, home)
	total, err := hostmem.Total()
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"memory.high": strconv.FormatInt(total/4, 10), "memory.swap.max": "0"} {
		if got, err := os.ReadFile(filepath.Join(filepath.Dir(capture), file)); err != nil || string(got) != want {
			t.Errorf("%s of the capture cgroup = %q, %v, want %s", file, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(capture), "memory.max")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("memory.max of the capture cgroup: %v, want it never set, as the loop worker's pages would end the vmm there", err)
	}

	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if err := <-forked; err != nil {
		t.Fatalf("Fork: %v", err)
	}
	assertMoved(t, home, pid)
}

func TestAFailedCapturePutsTheSourceBackUnderItsBound(t *testing.T) {
	h := newHarness(t)
	spec, pid := h.runLong(t)
	home, capture := h.bounded(t, spec)
	if err := os.WriteFile(filepath.Join(spec.StateDir, refuseSnapshotFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.provider.Pause(t.Context(), spec.ID, t.TempDir()); err == nil || !strings.Contains(err.Error(), "No space left") {
		t.Fatalf("Pause over a refused snapshot = %v, want the refusal", err)
	}
	assertMoved(t, capture, pid)
	assertMoved(t, home, pid)
}

// A daemon that dies inside a capture leaves the vmm in the capture cgroup, and the next one moves it before it runs the guest.
func TestACutCaptureIsPutBackUnderItsBoundByTheNextDaemon(t *testing.T) {
	h := newHarness(t)
	spec, pid := h.runLong(t)
	home, capture := h.bounded(t, spec)
	if err := h.provider.CaptureCut(t.Context(), spec.ID, t.TempDir()); err != nil {
		t.Fatalf("CaptureCut: %v", err)
	}
	assertMoved(t, capture, pid)
	assertNotMoved(t, home)
	h.reopen(t)
	h.provider.SetCgroupRoot(filepath.Dir(filepath.Dir(capture)))

	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.State != models.StateRunning {
		t.Fatalf("Status of the cut capture's source = %+v, %v, want it running again", status, err)
	}
	assertMoved(t, home, pid)
}

// A vmm that cannot go back under its bound stays paused, and runs once a later lookup moves it.
func TestAVMMThatCannotGoBackUnderItsBoundStaysPaused(t *testing.T) {
	h := newHarness(t)
	spec, pid := h.runLong(t)
	home, _ := h.bounded(t, spec)
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}

	err := h.provider.Fork(t.Context(), spec.ID, h.forkSpec(t))
	if err == nil || !strings.Contains(err.Error(), "back under its bound") {
		t.Fatalf("Fork over a bound that takes no vmm = %v, want the move named", err)
	}
	if status, err := h.provider.Status(t.Context(), spec.ID); err == nil {
		t.Fatalf("Status while the vmm cannot go back = %+v, want the move named", status)
	}
	if err := os.Remove(home); err != nil {
		t.Fatal(err)
	}

	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.State != models.StateRunning || status.PID != pid {
		t.Fatalf("Status once the bound takes it = %+v, %v, want running as pid %d", status, err, pid)
	}
	assertMoved(t, home, pid)
}
