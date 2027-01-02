package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/cgroup"
	fcapi "github.com/presmihaylov/shard/pkg/firecracker"
	"github.com/presmihaylov/shard/services/bundle"
)

// vmmOverheadMiB is what firecracker holds on the host beside the guest's own memory: the vmm, its
// virtio queues, and the host page tables of the guest's mapping, which are ~2 MiB per GiB of guest.
const vmmOverheadMiB = 64

// minPageRoomMiB is the least room a vmm gets for the file pages of its guest's disk writes.
const minPageRoomMiB = 1024

const bytesPerMiB = 1024 * 1024

// captureCgroup holds every vmm while it writes a snapshot, so the file's pages never count against its sandbox's bound; it sits beside bundle.CgroupParent, whose children are all sandboxes.
const captureCgroup = "shard-capture"

// errOutOfBound is a vmm that stays in the capture cgroup, so its guest must not run.
var errOutOfBound = errors.New("the vmm is outside its sandbox's bound")

// MemoryCeiling is memory.max on the vmm's host cgroup: the guest's whole memory, what firecracker
// holds beside it, and room for the pages of its disk writes, which a guest can flush all at once, up
// to its whole memory, faster than the disk takes them. The guest bounds itself 32 MiB under its own memory, so the guest's killer runs
// first on every workload; this one answers only a vmm that runs away, and it protects the host.
func MemoryCeiling(r models.Resources) int64 {
	return (r.MemoryMiB + vmmOverheadMiB + max(r.MemoryMiB, minPageRoomMiB)) * bytesPerMiB
}

// bound makes the host cgroup the jailer puts this sandbox's vmm in. A provider without a cgroup
// root is a test one, on a host that has no cgroup v2 hierarchy: New always names the host's mount.
func (p *Provider) bound(id string, r models.Resources) error {
	if p.cgroupRoot == "" {
		return nil
	}
	_, err := boundVMM(p.cgroupRoot, id, r)

	return err
}

// rebound gives a vmm an older daemon started the ceiling of this one; a failure leaves it the one it has, which no caller should lose a running sandbox over.
func (p *Provider) rebound(id string, r models.Resources) {
	if p.cgroupRoot == "" {
		return
	}
	err := cgroup.SetMemoryMax(cgroupDir(p.cgroupRoot, id), MemoryCeiling(r))
	if err != nil {
		fmt.Fprintf(os.Stderr, "firecracker: sandbox %s keeps its old host memory bound: %v\n", id, err)
	}
}

// noSwap pins the vmm's cgroup to no swap and reads it back, and refuses the pause by the cgroup's name when it cannot (SHARD-450).
func (p *Provider) noSwap(id string) error {
	if p.cgroupRoot == "" {
		return nil
	}

	return pinNoSwap(id, cgroupDir(p.cgroupRoot, id))
}

func pinNoSwap(id, dir string) error {
	if err := cgroup.SetMemorySwapMax(dir, 0); err != nil {
		return fmt.Errorf("sandbox %s: a pause needs cgroup %s to swap nothing: %w", id, dir, err)
	}
	swap, err := cgroup.MemorySwapMax(dir)
	if err != nil {
		return fmt.Errorf("sandbox %s: a pause needs cgroup %s to swap nothing: %w", id, dir, err)
	}
	if swap != 0 {
		return fmt.Errorf("sandbox %s: a pause needs cgroup %s to swap nothing, and its memory.swap.max reads %d", id, dir, swap)
	}

	return nil
}

// enterCapture moves a paused vmm into the capture cgroup; what it already holds stays charged to its sandbox.
func (p *Provider) enterCapture(id string, pid int) error {
	if p.cgroupRoot == "" {
		return nil
	}
	dir := filepath.Join(p.cgroupRoot, captureCgroup)
	if err := cgroup.Ensure(dir); err != nil {
		return err
	}
	// No memory.max or memory.high here: the loop device's worker writes these pages out, and a max has the kernel kill the vmm while a throttle stalls the whole disk.
	if err := pinNoSwap(id, dir); err != nil {
		return err
	}
	if err := cgroup.Add(dir, pid); err != nil {
		return fmt.Errorf("move the vmm of sandbox %s out of its bound for the snapshot: %w", id, err)
	}

	return nil
}

// runVCPUs resumes a paused VM, back under its sandbox's bound first, so no guest ever runs in the capture cgroup.
func (p *Provider) runVCPUs(id string, client *fcapi.Client, pid int) error {
	if err := p.leaveCapture(id, pid); err != nil {
		return fmt.Errorf("%w: %w", errOutOfBound, err)
	}

	return client.Resume()
}

// leaveCapture puts a vmm a capture moved back in its sandbox's cgroup; one no capture moved stays where it is.
func (p *Provider) leaveCapture(id string, pid int) error {
	if p.cgroupRoot == "" {
		return nil
	}
	pids, err := cgroup.Procs(filepath.Join(p.cgroupRoot, captureCgroup))
	if errors.Is(err, cgroup.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !slices.Contains(pids, pid) {
		return nil
	}
	if err := cgroup.Add(cgroupDir(p.cgroupRoot, id), pid); err != nil {
		return fmt.Errorf("move the vmm of sandbox %s back under its bound: %w", id, err)
	}

	return nil
}

// sweep drops the host cgroup of a sandbox that is gone, which nothing else on the host would empty.
// A killed vmm leaves its cgroup a moment after it stops answering, and the kernel refuses to remove
// one that still holds a task, so the sweep waits that moment out.
func (p *Provider) sweep(ctx context.Context, id string) error {
	if p.cgroupRoot == "" {
		return nil
	}

	dir := cgroupDir(p.cgroupRoot, id)
	deadline := time.Now().Add(killGrace)
	for {
		err := cgroup.Remove(dir)
		if err == nil || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sweep the cgroup of sandbox %s: %w", id, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// boundVMM makes the host cgroup a sandbox's vmm is spawned into and returns its path.
func boundVMM(root, id string, r models.Resources) (string, error) {
	parent := filepath.Join(root, bundle.CgroupParent)
	if err := cgroup.EnsureParent(parent); err != nil {
		return "", err
	}
	// Nothing else makes this parent, so the controller it withholds is one no sandbox under it can bound.
	if err := cgroup.Delegate(parent, "memory"); err != nil {
		return "", fmt.Errorf("delegate the memory controller to the sandboxes: %w", err)
	}

	dir := cgroupDir(root, id)
	if err := cgroup.Ensure(dir); err != nil {
		return "", err
	}
	if err := cgroup.SetMemoryMax(dir, MemoryCeiling(r)); err != nil {
		return "", fmt.Errorf("bound the host memory of sandbox %s: %w", id, err)
	}
	// The guest's memory is one anonymous mapping, so a host that may swap it holds the whole VM on disk and the bound stops being one.
	if err := cgroup.SetMemorySwapMax(dir, 0); err != nil {
		return "", fmt.Errorf("pin the swap of sandbox %s to none: %w", id, err)
	}
	// Past the bound the whole sandbox dies, never a part of it, which is what the guest's own bound does too.
	if err := cgroup.SetOOMGroup(dir); err != nil {
		return "", fmt.Errorf("group the OOM kill of sandbox %s: %w", id, err)
	}

	return dir, nil
}

// cgroupDir is where a sandbox's vmm runs, under the one parent every shard sandbox sits in.
func cgroupDir(root, id string) string {
	return filepath.Join(root, bundle.CgroupsPath(id))
}
