//go:build integration && linux

package firecracker_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/cgroup"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/provider/firecracker"
)

// The guest kernel kills a workload past its memory, so the kill reaches the daemon only over vsock as the stopped reason.
func TestAGuestThatOutgrowsItsBoundIsOOMKilled(t *testing.T) {
	h := newVMHarness(t)

	// The tmpfs is charged to the writer, and its default size sits under the bound, so the remount lifts it first.
	script := "mount -o remount,size=1G /dev/shm && dd if=/dev/zero of=/dev/shm/fill bs=1M; while true; do sleep 1; done"
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runProcess(t, h.provider, spec.ID, "fill", models.RestartSpec{}, "/bin/sh", "-c", script)

	deadline := time.Now().Add(2 * time.Minute)
	for {
		status, err := h.provider.Status(t.Context(), spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State == models.StateStopped {
			if !status.OOMKilled {
				t.Fatalf("the guest stopped without the bound blamed\nprocess log:\n%s", processLog(t, h.provider, spec.ID, "fill"))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the guest is still %s two minutes into the fill", status.State)
		}
		time.Sleep(time.Second)
	}
}

// The host bound answers a vmm that runs away, never the workload: it sits above the guest's whole
// memory, so the guest's own killer always fires first and the daemon hears an OOM, not a death.
func TestTheVMMRunsUnderAHostBound(t *testing.T) {
	h := newVMHarness(t)

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(cgroup.Root, bundle.CgroupsPath(spec.ID))
	max, err := cgroup.MemoryMax(dir)
	if err != nil {
		t.Fatalf("read the ceiling of the vmm: %v", err)
	}
	if want := firecracker.MemoryCeiling(spec.Resources); max != want {
		t.Errorf("the vmm is bounded at %d bytes, want %d", max, want)
	}
	if max <= spec.Resources.MemoryMiB<<20 {
		t.Errorf("the vmm is bounded at %d bytes, which is not above the %d MiB the guest holds", max, spec.Resources.MemoryMiB)
	}
	for file, want := range map[string]string{"memory.swap.max": "0", "memory.oom.group": "1"} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if got := strings.TrimSpace(string(raw)); got != want {
			t.Errorf("%s = %s, want %s", file, got, want)
		}
	}

	pids, err := cgroup.Procs(dir)
	if err != nil {
		t.Fatalf("list the processes of the vmm cgroup: %v", err)
	}
	if len(pids) == 0 {
		t.Error("the cgroup holds no process, so the vmm is charged somewhere else")
	}

	if err := h.provider.Remove(t.Context(), spec.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the cgroup outlived the sandbox: %v", err)
	}
}

// A snapshot is as big as what the guest wrote, twice over on a loop device: none of it may count against the sandbox, or the host kills the vmm.
func TestAForkOfAFullGuestStaysUnderItsBound(t *testing.T) {
	h := newVMHarness(t)

	spec := h.newSpec(t)
	log := h.runTicks(t, spec)
	awaitTicks(t, log, 1)
	if status, out := runIn(t, h.provider, spec.ID, "mount -o remount,size=1G /dev/shm && dd if=/dev/urandom of=/dev/shm/fill bs=1M count=150"); status.Code != 0 {
		t.Fatalf("fill the guest = %+v: %s", status, out)
	}
	home, capture := filepath.Join(cgroup.Root, bundle.CgroupsPath(spec.ID)), filepath.Join(cgroup.Root, "shard-capture")
	before := fileBytes(t, home)

	for range 3 {
		if err := h.provider.Fork(t.Context(), spec.ID, h.forkSpec(t)); err != nil {
			t.Fatalf("Fork: %v", err)
		}
	}

	if grown := fileBytes(t, home) - before; grown > 16<<20 {
		t.Errorf("three forks left %d bytes of file pages on the sandbox, want its snapshots charged elsewhere", grown)
	}
	if got := fileBytes(t, capture); got < 150<<20 {
		t.Errorf("the capture cgroup holds %d bytes of file pages, want at least one snapshot", got)
	}
	events, err := cgroup.MemoryEvents(home)
	if err != nil || events.OOMKill != 0 {
		t.Errorf("memory.events of the source = %+v, %v, want no kill", events, err)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.State != models.StateRunning {
		t.Fatalf("Status of the source = %+v, %v, want running", status, err)
	}
	pids, err := cgroup.Procs(home)
	if err != nil || !slices.Contains(pids, status.PID) {
		t.Errorf("the sandbox's cgroup holds %v, %v, want the vmm %d back in it", pids, err, status.PID)
	}
	if pids, err := cgroup.Procs(capture); err != nil || len(pids) != 0 {
		t.Errorf("the capture cgroup holds %v, %v, want none once the forks are done", pids, err)
	}
}

// fileBytes reads how much page cache a cgroup is charged.
func fileBytes(t *testing.T, dir string) int64 {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(raw)) {
		if value, found := strings.CutPrefix(strings.TrimSpace(line), "file "); found {
			bytes, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatal(err)
			}

			return bytes
		}
	}
	t.Fatalf("memory.stat of %s has no file line", dir)

	return 0
}
