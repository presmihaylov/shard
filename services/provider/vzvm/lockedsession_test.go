package vzvm_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/vz"
)

// macOS denies a restore while the login session is locked: the refusal says so and what to run, the sandbox stays paused, and a resume once unlocked brings it back.
func TestARestoreDeniedOnALockedMacSaysToUnlockItAndResumeAgain(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	h.provider.SetScreenLocked(func() (bool, bool) { return true, true })
	t.Setenv(fakeRestoreDeniedEnv, "1")

	err := h.provider.Resume(t.Context(), spec.ID, snap)
	locked, ok := errors.AsType[*models.CheckpointLockedSessionError](err)
	if !ok || !locked.Seen || locked.Sandbox != spec.ID || locked.Provider != "vz" {
		t.Fatalf("Resume on a locked Mac = %v, want a CheckpointLockedSessionError that saw the lock", err)
	}
	if !errors.Is(err, vz.ErrRestoreDenied) || !strings.Contains(err.Error(), "Code=12") {
		t.Errorf("Resume on a locked Mac = %v, want the shim's reason under it for the log", err)
	}
	if public := locked.Public(); !strings.Contains(public, "while the login session is locked: unlock the Mac and run shard resume "+spec.ID+" again") {
		t.Errorf("the refusal reads %q, want the lock and the resume that follows an unlock", public)
	}
	// Resume takes only a paused record, so the one that follows the unlock also proves the refusal kept the pause.
	t.Setenv(fakeRestoreDeniedEnv, "")
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatalf("Resume once unlocked = %v, want the sandbox back", err)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || !status.Alive() {
		t.Fatalf("Status after the resume = %+v, %v, want alive", status, err)
	}
}

// A denial with no lock seen, as under a daemon with no console session, still names the lock, as the likely cause.
func TestARestoreDeniedWithNoLockSeenNamesTheLockAsTheLikelyCause(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	h.provider.SetScreenLocked(func() (bool, bool) { return false, false })
	t.Setenv(fakeRestoreDeniedEnv, "1")

	err := h.provider.Resume(t.Context(), spec.ID, snap)
	locked, ok := errors.AsType[*models.CheckpointLockedSessionError](err)
	if !ok || locked.Seen {
		t.Fatalf("Resume with no lock seen = %v, want a CheckpointLockedSessionError that did not see the lock", err)
	}
	if public := locked.Public(); !strings.Contains(public, "permission denied, which it does while the login session is locked") {
		t.Errorf("the refusal reads %q, want the lock named as the likely cause", public)
	}
}
