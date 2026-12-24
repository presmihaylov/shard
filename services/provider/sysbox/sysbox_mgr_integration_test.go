//go:build integration

package sysbox_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
)

// TestAStartFreesTheIDACutCreateLeftWithSysboxMgr starts a sandbox over what a create cut short leaves: sysbox-mgr
// holds the id as running, while sysbox-runc kept no state and the rootfs is down. sysbox-mgr refuses that create.
func TestAStartFreesTheIDACutCreateLeftWithSysboxMgr(t *testing.T) {
	h := newHarness(t)
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatalf("Create: %v", err)
	}

	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.PID == 0 {
		t.Fatalf("the created sandbox reads %+v, %v; want its PID 1", status, err)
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
	if err := os.RemoveAll(filepath.Join(h.runcRoot, spec.ID)); err != nil {
		t.Fatalf("drop sysbox-runc's state: %v", err)
	}
	b, err := bundle.Open(spec.StateDir)
	if err != nil {
		t.Fatalf("open the bundle: %v", err)
	}
	if err := b.UnmountOverlay(); err != nil {
		t.Fatalf("drop the rootfs: %v", err)
	}

	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start over the id sysbox-mgr kept: %v", err)
	}
	if status, err := h.provider.Status(t.Context(), spec.ID); err != nil || status.State != models.StateRunning {
		t.Errorf("the sandbox reads %+v, %v after the start; want running", status, err)
	}
}
