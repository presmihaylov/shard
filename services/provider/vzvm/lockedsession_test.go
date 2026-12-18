package vzvm_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/vz"
	"github.com/presmihaylov/shard/services/provider/vzvm"
)

// macOS denies a restore while the login session is locked: the refusal says so and what to run, the sandbox stays paused, and a resume once unlocked brings it back.
func TestARestoreDeniedOnALockedMacSaysToUnlockItAndResumeAgain(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	h.provider.SetScreenLocked(func() (bool, bool) { return true, true })
	t.Setenv(fakeRestoreDeniedEnv, "1")

	err := h.provider.Resume(t.Context(), spec.ID, snap)
	locked, ok := errors.AsType[*models.CheckpointLockedSessionError](err)
	if !ok || !locked.Seen || locked.Sandbox != spec.ID || locked.Provider != "vz" || locked.Verb != models.VerbResume {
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

// A fork restores the capture as a new sandbox, so a locked Mac refuses it as it refuses a resume: the source runs on, and no fork and no capture are left.
func TestAForkOnALockedMacRunsTheSourceOnAndLeavesNoFork(t *testing.T) {
	h, spec, pid := runningShim(t)
	fork := h.newSpec(t)
	h.provider.SetScreenLocked(func() (bool, bool) { return true, true })
	t.Setenv(fakeRestoreDeniedEnv, "1")

	err := h.provider.Fork(t.Context(), spec.ID, fork)
	locked, ok := errors.AsType[*models.CheckpointLockedSessionError](err)
	if !ok || !locked.Seen || locked.Sandbox != spec.ID || locked.Verb != models.VerbFork {
		t.Fatalf("Fork on a locked Mac = %v, want a CheckpointLockedSessionError that names the source", err)
	}
	if public := locked.Public(); !strings.Contains(public, "unlock the Mac and run shard fork "+spec.ID+" again; sandbox "+spec.ID+" runs on as it was") {
		t.Errorf("the refusal reads %q, want the fork after an unlock and the source running on", public)
	}
	requireRunning(t, h.provider, spec.ID, pid, "the denied fork")
	execOK(t, h.provider, spec.ID, "the denied fork")
	for _, name := range []string{"vm.json", vzvm.CaptureDir} {
		if _, err := os.Stat(filepath.Join(fork.StateDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s of the fork after the denied restore: %v, want none", name, err)
		}
	}
	if status, err := h.provider.Status(t.Context(), fork.ID); err != nil || status.Exists {
		t.Fatalf("Status of the fork after the denied restore = %+v, %v, want none", status, err)
	}

	t.Setenv(fakeRestoreDeniedEnv, "")
	if err := h.provider.Fork(t.Context(), spec.ID, fork); err != nil {
		t.Fatalf("Fork once unlocked = %v, want the fork", err)
	}
	if status, err := h.provider.Status(t.Context(), fork.ID); err != nil || !status.Alive() {
		t.Fatalf("Status of the fork once unlocked = %+v, %v, want alive", status, err)
	}
}
