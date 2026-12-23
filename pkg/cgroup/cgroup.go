// Package cgroup drives cgroup v2 control files. It knows nothing about sandboxes: which cgroup a
// process lands in, and what its bounds are, is the caller's policy and never this driver's.
package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Root is where a Linux host mounts the cgroup v2 hierarchy.
const Root = "/sys/fs/cgroup"

// ErrNotFound is what a write to a cgroup that is not there returns. Match it with errors.Is.
var ErrNotFound = errors.New("no such cgroup")

// ErrNoController is what a cgroup that exists without the control file returns. A cgroup v1 host,
// and a v2 host whose parent does not delegate the memory controller, both land here.
var ErrNoController = errors.New("the cgroup has no such controller: the host may be cgroup v1, or the controller is not delegated")

// SetMemoryHigh sets the throttle the kernel reclaims against. It is not a ceiling: a cgroup over it
// is put under reclaim pressure and slowed down, never killed. memory.max is the ceiling.
func SetMemoryHigh(dir string, bytes int64) error {
	return write(dir, "memory.high", strconv.FormatInt(bytes, 10))
}

// MemoryHigh reads the throttle back. It answers -1 for the literal "max", which is no throttle.
func MemoryHigh(dir string) (int64, error) {
	return readBound(dir, "memory.high")
}

// SetMemoryMax sets the ceiling the host OOM killer answers. A cgroup over it loses a process.
func SetMemoryMax(dir string, bytes int64) error {
	return write(dir, "memory.max", strconv.FormatInt(bytes, 10))
}

// MemoryMax reads the ceiling the OOM killer answers. It answers -1 for the literal "max", which is
// no ceiling at all.
func MemoryMax(dir string) (int64, error) {
	return readBound(dir, "memory.max")
}

// SetMemorySwapMax bounds what the cgroup may push to swap. Zero pins it to none, which is what
// makes memory.high a wall: a cgroup that can swap reclaims under the throttle and never stops there.
func SetMemorySwapMax(dir string, bytes int64) error {
	return write(dir, "memory.swap.max", strconv.FormatInt(bytes, 10))
}

// MemorySwapMax reads back what the cgroup may push to swap. It answers -1 for the literal "max", which is no bound.
func MemorySwapMax(dir string) (int64, error) {
	return readBound(dir, "memory.swap.max")
}

// SetOOMGroup makes the OOM killer take every process in the cgroup, not the one it would pick.
func SetOOMGroup(dir string) error {
	return write(dir, "memory.oom.group", "1")
}

// Delegate hands a controller down to the cgroup's children, which is what makes its control files
// appear in them. A cgroup whose own parent withheld the controller has none to hand down.
func Delegate(dir, controller string) error {
	return write(dir, "cgroup.subtree_control", "+"+controller)
}

// Add moves a process into the cgroup. Only the pages it faults from here on are charged to it:
// cgroup v2 leaves what a process already holds where it was charged, so a move comes before the work.
func Add(dir string, pid int) error {
	return write(dir, "cgroup.procs", strconv.Itoa(pid))
}

// SetPidsMax caps the processes a cgroup may hold. A cgroup at the cap refuses every new fork.
func SetPidsMax(dir string, limit int64) error {
	return write(dir, "pids.max", strconv.FormatInt(limit, 10))
}

// Events counts what the kernel did to a cgroup. It survives the death of every process in one, so
// it is the only record of why a sandbox is gone once its own processes cannot be asked.
type Events struct {
	// OOM counts the times this cgroup hit its own ceiling and called the OOM killer.
	OOM int64
	// OOMKill counts processes killed here by any OOM killer, this cgroup's or the host's.
	OOMKill int64
	// High counts the times the kernel held this cgroup at memory.high and reclaimed against it.
	High int64
}

// MemoryEvents reads memory.events. A cgroup that is gone answers ErrNotFound, which is the ordinary
// answer for a sandbox that stopped cleanly, because runsc removes its cgroup on delete.
func MemoryEvents(dir string) (Events, error) {
	return memoryEvents(dir, "memory.events")
}

// LocalMemoryEvents reads memory.events.local: what hit this cgroup's own bound, and not a descendant's.
func LocalMemoryEvents(dir string) (Events, error) {
	return memoryEvents(dir, "memory.events.local")
}

func memoryEvents(dir, file string) (Events, error) {
	raw, err := read(dir, file)
	if err != nil {
		return Events{}, err
	}

	var events Events
	for line := range strings.SplitSeq(raw, "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			continue
		}

		count, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return Events{}, fmt.Errorf("read %s: %q counts %q, which is not a number", filepath.Join(dir, file), key, value)
		}

		switch key {
		case "oom":
			events.OOM = count
		case "oom_kill":
			events.OOMKill = count
		case "high":
			events.High = count
		}
	}

	return events, nil
}

// Populated reports whether the cgroup or any under it still holds a process, from the cgroup.events field; it clears only once the last killed task has fully exited, so it says when a cgroup whose cgroup.procs already reads empty is safe to remove (SHARD-440).
func Populated(dir string) (bool, error) {
	raw, err := read(dir, "cgroup.events")
	if errors.Is(err, ErrNotFound) {
		return false, ErrNotFound
	}
	// A test cgroup has no cgroup.events; treat it as idle so the caller can remove it.
	if errors.Is(err, ErrNoController) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	for line := range strings.SplitSeq(raw, "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), " ")
		if found && key == "populated" {
			return value != "0", nil
		}
	}

	return false, nil
}

// Procs lists the processes in a cgroup and in every cgroup under it; a cgroup that is gone answers ErrNotFound, and a child that goes mid-walk is skipped.
func Procs(dir string) ([]int, error) {
	var pids []int
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil && path == dir && errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		// A guest may remove its own child cgroups at any time, so their ENOENT never reads as a cgroup v1 host (SHARD-637).
		if path != dir && vanished(err) {
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return nil
		}

		raw, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if path != dir && vanished(err) {
			return fs.SkipDir
		}
		if err != nil {
			return readFailed(path, "cgroup.procs", err)
		}
		for field := range strings.FieldsSeq(string(raw)) {
			pid, err := strconv.Atoi(field)
			if err != nil {
				return fmt.Errorf("read %s: %q is not a pid", filepath.Join(path, "cgroup.procs"), field)
			}
			pids = append(pids, pid)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return pids, nil
}

// Ensure makes a cgroup exist, and one that already does is fine.
func Ensure(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("make the cgroup %s: %w", dir, err)
	}

	return nil
}

// EnsureParent makes the cgroup every sandbox sits under exist at 0755, and sets that mode on one that already does.
func EnsureParent(dir string) error {
	//nolint:gosec // G301: a sysbox guest's own runc mounts cgroup2 as an unprivileged host uid, which must walk this directory.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("make the cgroup %s: %w", dir, err)
	}
	// MkdirAll keeps the mode an older daemon or a strict umask gave it, and 0750 or 0700 breaks docker in sysbox.
	//nolint:gosec // G302: the same walk as above; the per-sandbox cgroups under it stay 0750.
	if err := os.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf("open the cgroup %s to the sandboxes under it: %w", dir, err)
	}

	return nil
}

// Remove drops an empty cgroup, and one that is already gone counts as dropped.
func Remove(dir string) error {
	err := os.Remove(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove the cgroup %s: %w", dir, err)
	}

	return nil
}

// RemoveTree drops a cgroup and the empty child cgroups a sandbox's own init made inside it, deepest first.
func RemoveTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the cgroup %s: %w", dir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if err := RemoveTree(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}

	return Remove(dir)
}

func write(dir, file, value string) error {
	path := filepath.Join(dir, file)

	err := os.WriteFile(path, []byte(value), 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("write %s: %w", path, missing(dir))
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// readBound reads one memory control file, where the literal "max" means the bound is not set.
func readBound(dir, file string) (int64, error) {
	raw, err := read(dir, file)
	if err != nil {
		return 0, err
	}
	if raw == "max" {
		return -1, nil
	}

	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", filepath.Join(dir, file), err)
	}

	return value, nil
}

func read(dir, file string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return "", readFailed(dir, file, err)
	}

	return strings.TrimSpace(string(raw)), nil
}

func readFailed(dir, file string, err error) error {
	path := filepath.Join(dir, file)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, missing(dir))
	}

	return fmt.Errorf("read %s: %w", path, err)
}

// vanished is how a cgroup removed under a reader fails: ENOENT once it is gone, ENODEV while the kernel tears its files down.
func vanished(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}

// missing tells the two ways a control file goes missing apart, because they need opposite answers:
// a cgroup that is gone is the caller's problem, and a controller that is gone is the host's.
func missing(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}

	return ErrNoController
}
