//go:build integration

package sysbox_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/provider/sysbox"
)

// TestAStartOverAKeptRegistrationAndAShiftedLayerGivesTheGuestItsOwners starts a sandbox that lost its sysbox-runc state
// while sysbox-mgr kept it registered and its layer chowned into the namespace. The start unshifts the layer, and
// sysbox-mgr's own chown back on unregister must not move it a second time.
func TestAStartOverAKeptRegistrationAndAShiftedLayerGivesTheGuestItsOwners(t *testing.T) {
	h := newHarness(t)
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start: %v", err)
	}
	report, got := h.runToEnd(t, spec.ID, models.ProcessSpec{Name: "write", Argv: []string{"/bin/sh", "-c", "touch /root/mine && touch /root/theirs && chown 1000:1000 /root/theirs && cp /bin/busybox /root/suid && chmod 4755 /root/suid"}})
	if report.Exit == nil || report.Exit.Code != 0 {
		t.Fatalf("write the files: %+v, %s", report, got)
	}

	loseRuncState(t, h, spec)

	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start over the id sysbox-mgr kept: %v", err)
	}
	if log := readFile(t, filepath.Join(spec.StateDir, "output.log")); !strings.Contains(log, "redundant container registration") {
		t.Fatalf("the start never met the registration sysbox-mgr kept:\n%s", log)
	}
	report, got = h.runToEnd(t, spec.ID, models.ProcessSpec{Name: "read", Argv: []string{"/bin/sh", "-c", "stat -c '%u:%g %a' /bin/busybox /root/mine /root/theirs /root/suid"}})
	if report.Exit == nil || report.Exit.Code != 0 {
		t.Fatalf("read the owners: %+v, %s", report, got)
	}
	if want := "0:0 755\n0:0 644\n1000:1000 644\n0:0 4755"; !strings.Contains(got, want) {
		t.Errorf("the guest sees\n%s\nwant\n%s", got, want)
	}
	requireShiftedOnce(t, spec.StateDir)
}

// loseRuncState leaves what a host loses under a running sandbox while sysbox-mgr stays up: PID 1 gone, no sysbox-runc
// state, no overlay, the layer still chowned into the namespace, and sysbox-mgr holding the id as running.
func loseRuncState(t *testing.T, h *harness, spec models.SandboxSpec) {
	t.Helper()

	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.PID == 0 {
		t.Fatalf("the sandbox reads %+v, %v; want its PID 1", status, err)
	}
	if err := syscall.Kill(status.PID, syscall.SIGKILL); err != nil {
		t.Fatalf("kill PID 1: %v", err)
	}
	for deadline := time.Now().Add(waitGrace); ; time.Sleep(50 * time.Millisecond) {
		if err := syscall.Kill(status.PID, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("PID 1 %d outlived its SIGKILL by %s", status.PID, waitGrace)
		}
	}
	if err := os.RemoveAll(filepath.Join(h.runner.Root(), spec.ID)); err != nil {
		t.Fatalf("drop sysbox-runc's state: %v", err)
	}
	b, err := bundle.Open(spec.StateDir)
	if err != nil {
		t.Fatalf("open the bundle: %v", err)
	}
	if err := b.UnmountOverlay(); err != nil {
		t.Fatalf("drop the rootfs: %v", err)
	}
	if owner := ownerOf(t, b.Upper); owner < sysbox.Userns.HostID {
		t.Fatalf("the layer is owned by %d after the loss, want it still chowned into the namespace", owner)
	}
}

// requireShiftedOnce says every file of the running sandbox's layer sits inside the namespace, where one shift puts it.
func requireShiftedOnce(t *testing.T, stateDir string) {
	t.Helper()

	b, err := bundle.Open(stateDir)
	if err != nil {
		t.Fatalf("open the bundle: %v", err)
	}
	low, high := sysbox.Userns.HostID, sysbox.Userns.HostID+sysbox.Userns.Size
	err = filepath.WalkDir(b.Upper, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if owner := ownerOf(t, path); owner < low || owner >= high {
			t.Errorf("%s is owned by %d, outside the namespace's %d to %d", path, owner, low, high)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk the layer: %v", err)
	}
}

func ownerOf(t *testing.T, path string) uint32 {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}

	return info.Sys().(*syscall.Stat_t).Uid
}
