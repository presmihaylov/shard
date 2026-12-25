//go:build integration

package sysbox_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/provider/sysbox"
)

// TestASandboxTheHostRebootedUnderKeepsItsOwners starts one over the layer a reboot leaves: still chowned into the
// namespace, with no sysbox-mgr that remembers it. sysbox-runc then left the image unmapped, and the guest saw it as nobody.
func TestASandboxTheHostRebootedUnderKeepsItsOwners(t *testing.T) {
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
	if err := h.provider.Stop(t.Context(), spec.ID, stopGrace); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if err := h.runner.Delete(t.Context(), spec.ID, true); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	shiftLayer(t, spec.StateDir)

	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start after the reboot: %v", err)
	}
	report, got = h.runToEnd(t, spec.ID, models.ProcessSpec{Name: "read", Argv: []string{"/bin/sh", "-c", "stat -c '%u:%g %a' /bin/busybox /root/mine /root/theirs /root/suid"}})
	if report.Exit == nil || report.Exit.Code != 0 {
		t.Fatalf("read the owners: %+v, %s", report, got)
	}
	want := "0:0 755\n0:0 644\n1000:1000 644\n0:0 4755"
	if !strings.Contains(got, want) {
		t.Errorf("the guest sees\n%s\nwant\n%s", got, want)
	}
}

// shiftLayer chowns the writable layer the way sysbox-runc does at create, which is how a reboot leaves it.
func shiftLayer(t *testing.T, stateDir string) {
	t.Helper()

	b, err := bundle.Open(stateDir)
	if err != nil {
		t.Fatalf("open the bundle: %v", err)
	}
	err = filepath.WalkDir(b.Upper, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Uid >= sysbox.Userns.HostID {
			t.Fatalf("%s is owned by %d before the shift: the delete did not chown the layer back", path, st.Uid)
		}
		if err := os.Lchown(path, int(st.Uid+sysbox.Userns.HostID), int(st.Gid+sysbox.Userns.HostID)); err != nil {
			return err
		}
		if info.Mode()&fs.ModeSetuid != 0 {
			return os.Chmod(path, info.Mode())
		}

		return nil
	})
	if err != nil {
		t.Fatalf("shift the layer: %v", err)
	}
}
