package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

func TestPauseWritesTheCheckpointAndRecordsIt(t *testing.T) {
	r := &recorder{}
	source := running()
	source.Name = "web"
	source.Processes = []models.Process{exitedProcess()}
	svc, l := newService(t, r, source)

	sb, err := svc.Pause(t.Context(), "web")
	if err != nil {
		t.Fatalf("pause: %v", err)
	}

	if sb.ID != "sandbox1" || sb.State != models.StatePaused || sb.PID != 0 || sb.Checkpoint != "/checkpoints/sandbox1" {
		t.Errorf("pause answered %+v, want sandbox1 paused with pid 0 and its checkpoint", sb)
	}
	if l.provider.checkpointDir != "/checkpoints/sandbox1" {
		t.Errorf("the provider was told to write %q, want the repository's checkpoint directory", l.provider.checkpointDir)
	}
	// The processes are part of the run the checkpoint froze.
	if !reflect.DeepEqual(sb.Processes, source.Processes) {
		t.Errorf("the record holds the processes %+v, want %+v", sb.Processes, source.Processes)
	}

	// The mark goes on before the provider writes, and comes off with the paused state after it.
	if got := keep(r.calls, "provider.Pause", "repo.Update"); !slices.Equal(got, []string{"repo.Update", "provider.Pause", "repo.Update"}) {
		t.Errorf("the pause and the record ran as %v, want the mark, the pause, then the record", got)
	}
	if sb.Pausing {
		t.Error("the paused record kept the mark of its pause")
	}
}

func TestPauseRefusesASandboxThatIsNotRunning(t *testing.T) {
	for _, state := range []models.State{models.StateStopped, models.StateCreated, models.StatePaused} {
		sb := running()
		sb.State = state
		svc, l := newService(t, &recorder{}, sb)

		_, err := svc.Pause(t.Context(), "sandbox1")
		if err == nil || !strings.Contains(err.Error(), string(state)) {
			t.Errorf("pause of a %s sandbox returned %v, want a refusal that names the state", state, err)
		}
		if l.provider.paused {
			t.Errorf("pause of a %s sandbox reached the provider", state)
		}
	}
}

// A pause into a silent process records it at once, and spends the one probe bound the provider already spent (SHARD-424).
func TestPauseIntoASilentProcessRecordsItUnresponsiveWithoutAskingAgain(t *testing.T) {
	r := &recorder{}
	var reports []string
	svc, l := newService(t, r, running(), func(cfg *sandbox.Config) {
		cfg.Report = func(line string) { reports = append(reports, line) }
	})
	l.provider.status = silentShim()
	l.provider.pauseErr = &models.UnresponsiveError{Sandbox: "sandbox1", Provider: "fake", Verb: models.VerbPause, Reason: silentShim().Reason}

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "is unresponsive: "+silentShim().Reason) {
		t.Errorf("pause into a silent process returned %v, want the refusal with the reason", err)
	}
	if slices.Contains(r.calls, "provider.Status") {
		t.Errorf("pause asked the substrate again after its refusal: %v", r.calls)
	}

	sb := l.repo.sb
	if sb.State != models.StateUnresponsive || sb.UnresponsiveReason != silentShim().Reason || sb.PID != running().PID {
		t.Errorf("the record is %s with the reason %q and pid %d, want unresponsive with the reason and its pid", sb.State, sb.UnresponsiveReason, sb.PID)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "pid 42") {
		t.Errorf("the pause reported %v, want one line naming the shim", reports)
	}
}

// An unresponsive record refuses a pause with the reason it holds, without reaching the provider.
func TestPauseRefusesAnUnresponsiveSandboxWithItsReason(t *testing.T) {
	svc, l := newService(t, &recorder{}, unresponsive())

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "is unresponsive: "+silentShim().Reason+": pause takes a running sandbox") {
		t.Errorf("pause of an unresponsive sandbox returned %v, want the refusal with the reason", err)
	}
	if l.provider.paused {
		t.Error("pause of an unresponsive sandbox reached the provider")
	}
}

func TestPauseKeepsTheRecordRunningWhenTheSandboxStillIs(t *testing.T) {
	svc, l := newService(t, &recorder{fail: []string{"provider.Pause"}}, running())

	if _, err := svc.Pause(t.Context(), "sandbox1"); err == nil {
		t.Fatal("pause returned no error")
	}

	if sb := l.repo.sb; sb.State != models.StateRunning || sb.Checkpoint != "" || sb.Pausing {
		t.Errorf("the record is %s with checkpoint %q and mark %v after a failed pause, want running with neither", sb.State, sb.Checkpoint, sb.Pausing)
	}
}

// A checkpoint an earlier pause and resume left must not pass for a pause that failed after the guest died (SHARD-366).
func TestAFailedPauseNeverTakesTheCheckpointAnEarlierPauseLeft(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "checkpoint.img")
	if err := os.WriteFile(stale, []byte("an earlier pause"), 0o600); err != nil {
		t.Fatal(err)
	}

	resumed := running()
	resumed.Checkpoint = dir
	svc, l := newService(t, &recorder{fail: []string{"provider.Pause"}}, resumed)
	l.repo.checkpointDir = dir
	l.provider.status = models.Status{}

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("pause returned %v, want the failure and that the sandbox is gone", err)
	}

	if sb := l.repo.sb; sb.State != models.StateStopped || sb.Pausing {
		t.Errorf("the record is %s with mark %v, want stopped with none: a resume would restore the older run", sb.State, sb.Pausing)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old checkpoint is still there: %v", err)
	}
}

// The old checkpoint goes before the mark, so a mark never stands over a checkpoint an earlier pause wrote.
func TestPauseRemovesTheOldCheckpointBeforeItMarksTheRecord(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "checkpoint.img")
	if err := os.WriteFile(stale, []byte("an earlier pause"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := &recorder{fail: []string{"repo.Update#1"}}
	svc, l := newService(t, r, running())
	l.repo.checkpointDir = dir

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "mark the pause") {
		t.Fatalf("pause returned %v, want the mark that failed", err)
	}

	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mark was written before the old checkpoint went: %v", err)
	}
	if slices.Contains(r.calls, "provider.Pause") {
		t.Errorf("a pause with no mark reached the provider: %v", r.calls)
	}
}

// A pause that lost the sandbox on the way must say so, or rm refuses a record that says running.
func TestPauseRecordsASandboxTheProviderLost(t *testing.T) {
	svc, l := newService(t, &recorder{fail: []string{"provider.Pause"}}, running())
	l.provider.status = models.Status{}

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("pause returned %v, want the failure and that the sandbox is gone", err)
	}

	if sb := l.repo.sb; sb.State != models.StateStopped || sb.PID != 0 {
		t.Errorf("the record is %s with pid %d, want stopped with pid 0", sb.State, sb.PID)
	}
}

// A client that hangs up mid-checkpoint must not cut the save, because the guest does not survive one that broke off.
func TestPauseOutlivesTheClientThatAskedForIt(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	sb, err := svc.Pause(ctx, "sandbox1")
	if err != nil {
		t.Fatalf("pause: %v", err)
	}

	if l.provider.pauseCtxErr != nil {
		t.Errorf("the provider paused under a context that said %v, want one the client cannot cancel", l.provider.pauseCtxErr)
	}
	if sb.State != models.StatePaused {
		t.Errorf("the record is %s, want paused", sb.State)
	}
}

// A pause that lost the guest leaves nothing to stop or resume, so the record ends failed with the reason.
func TestPauseThatLostTheGuestEndsTheRecordFailed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	svc, l := newService(t, &recorder{}, running())
	l.repo.checkpointDir = dir
	l.provider.lose = true

	_, err := svc.Pause(t.Context(), "sandbox1")
	var lost *models.LostError
	if !errors.As(err, &lost) {
		t.Fatalf("pause returned %v, want the lost sandbox", err)
	}

	// The checkpoint an earlier pause left must not pass for this one.
	sb := l.repo.sb
	if sb.State != models.StateFailed || sb.PID != 0 || !strings.Contains(sb.FailedReason, "no space left on device") || sb.Pausing {
		t.Errorf("the record is %s with pid %d, reason %q and mark %v, want failed with pid 0, the checkpoint's reason and no mark", sb.State, sb.PID, sb.FailedReason, sb.Pausing)
	}
}

// A delete that spends the pause budget after a good checkpoint leaves the pause context done, and the record must still say paused.
func TestPauseThatSpentItsBudgetStillRecordsTheCheckpoint(t *testing.T) {
	dir := t.TempDir()
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.PauseBudget = 50 * time.Millisecond })
	l.repo.checkpointDir = dir
	l.provider.spendBudget = true

	_, err := svc.Pause(t.Context(), "sandbox1")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "is paused") {
		t.Fatalf("pause returned %v, want the deadline and that the sandbox is paused", err)
	}

	if sb := l.repo.sb; sb.State != models.StatePaused || sb.PID != 0 || sb.Checkpoint != dir || sb.Pausing {
		t.Errorf("the record is %s with pid %d, checkpoint %q and mark %v, want paused with pid 0, %s and no mark", sb.State, sb.PID, sb.Checkpoint, sb.Pausing, dir)
	}
}

// A complete checkpoint outranks a failed host cleanup: the record must say paused, or start throws it away.
func TestPauseRecordsAPausedSandboxWhoseCleanupFailed(t *testing.T) {
	dir := t.TempDir()
	svc, l := newService(t, &recorder{}, running())
	l.repo.checkpointDir = dir
	l.provider.cleanupFails = true

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "is paused") {
		t.Fatalf("pause returned %v, want the failure and that the sandbox is paused", err)
	}

	if sb := l.repo.sb; sb.State != models.StatePaused || sb.Checkpoint != dir || sb.Pausing {
		t.Errorf("the record is %s with checkpoint %q and mark %v, want paused with %s and no mark", sb.State, sb.Checkpoint, sb.Pausing, dir)
	}
}

// A delete that fails after the swap leaves the sentry frozen beside a complete checkpoint, which the pause must release (SHARD-366).
func TestPauseReleasesASandboxItsCleanupLeftFrozen(t *testing.T) {
	dir := t.TempDir()
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.repo.checkpointDir = dir
	l.provider.cleanupFreezes = true

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "is paused") {
		t.Fatalf("pause returned %v, want the failure and that the sandbox is paused", err)
	}

	if sb := l.repo.sb; sb.State != models.StatePaused || sb.PID != 0 || sb.Checkpoint != dir || sb.Pausing {
		t.Errorf("the record is %s with pid %d, checkpoint %q and mark %v, want paused with pid 0, %s and no mark", sb.State, sb.PID, sb.Checkpoint, sb.Pausing, dir)
	}
	if !slices.Contains(r.snapshot(), "provider.Release") {
		t.Errorf("the calls were %v, want the frozen sandbox released: a resume refuses a live one", r.snapshot())
	}
}

// A release that fails keeps the mark over the checkpoint, so the liveness tick finishes the pause later.
func TestPauseKeepsItsMarkWhenTheReleaseFails(t *testing.T) {
	dir := t.TempDir()
	svc, l := newService(t, &recorder{fail: []string{"provider.Release"}}, running())
	l.repo.checkpointDir = dir
	l.provider.cleanupFreezes = true

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "release sandbox sandbox1") {
		t.Fatalf("pause returned %v, want the failed release", err)
	}

	if sb := l.repo.sb; sb.State != models.StateRunning || sb.Checkpoint != "" || !sb.Pausing {
		t.Errorf("the record is %s with checkpoint %q and mark %v, want running with no checkpoint and the mark", sb.State, sb.Checkpoint, sb.Pausing)
	}
}

// unreleasing is a substrate with no release, the way Firecracker is: its embedded interface hides the fake's Release.
type unreleasing struct{ models.Provider }

// A substrate that cannot release keeps its guest frozen beside the checkpoint, so the failed pause must keep the mark that names it.
func TestPauseKeepsItsMarkOverAFrozenSandboxTheSubstrateCannotRelease(t *testing.T) {
	dir := t.TempDir()
	r := &recorder{}
	svc, l := newService(t, r, running(), func(c *sandbox.Config) { c.Provider = unreleasing{c.Provider} })
	l.repo.checkpointDir = dir
	l.provider.cleanupFreezes = true

	_, err := svc.Pause(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "keeps the pause mark") {
		t.Fatalf("pause returned %v, want the failure and that the record keeps its mark", err)
	}

	if sb := l.repo.sb; sb.State != models.StateRunning || sb.Checkpoint != "" || !sb.Pausing {
		t.Errorf("the record is %s with checkpoint %q and mark %v, want running with no checkpoint and the mark", sb.State, sb.Checkpoint, sb.Pausing)
	}
	if slices.Contains(r.snapshot(), "provider.Release") {
		t.Errorf("the calls were %v, want no release from a substrate that has none", r.snapshot())
	}
}

// A stop ends the sandbox, so its checkpoint's memory and disk copy go with it rather than leak until rm (SHARD-592).
func TestStopDropsTheCheckpointOfAPausedSandbox(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}

	paused := pausedSandbox()
	paused.Checkpoint = dir
	svc, l := newService(t, &recorder{}, paused)
	l.repo.checkpointDir = dir

	sb, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{})
	if err != nil {
		t.Fatalf("stop: %v", err)
	}

	if sb.State != models.StateStopped || sb.Checkpoint != "" {
		t.Errorf("the record is %s with checkpoint %q, want stopped with none", sb.State, sb.Checkpoint)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the checkpoint directory survived the stop: %v", err)
	}
}

// A stop whose drop failed wrote a stopped record, so the next stop retries the drop rather than leak the checkpoint (SHARD-592).
func TestStopRetriesTheCheckpointDropAfterItsFirstFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a directory's contents whatever its mode says, so no drop fails")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Mode 0500 denies the removal of the directory's contents, so the first drop fails.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	paused := pausedSandbox()
	paused.Checkpoint = dir
	svc, l := newService(t, &recorder{}, paused)
	l.repo.checkpointDir = dir

	_, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("first stop = %v, want the drop's permission error", err)
	}
	if l.repo.sb.State != models.StateStopped {
		t.Fatalf("the record is %s, want stopped after the failed drop", l.repo.sb.State)
	}
	if _, err := os.Stat(filepath.Join(dir, "checkpoint.img")); err != nil {
		t.Fatalf("the memory copy must remain after the refused drop: %v", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sb, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{})
	if err != nil {
		t.Fatalf("retry stop: %v", err)
	}
	if sb.State != models.StateStopped || sb.Checkpoint != "" {
		t.Errorf("the record is %s with checkpoint %q, want stopped with none", sb.State, sb.Checkpoint)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the checkpoint directory survived the retry: %v", err)
	}
}

func TestResumeRunsAPausedSandboxAgain(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, pausedSandbox())
	l.provider.status = models.Status{}

	sb, err := svc.Resume(t.Context(), "web")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}

	if sb.ID != "sandbox1" || sb.State != models.StateRunning || sb.PID != 7 {
		t.Errorf("resume answered %+v, want sandbox1 running with pid 7", sb)
	}
	if l.provider.checkpointDir != "/checkpoints/sandbox1" {
		t.Errorf("the provider was told to read %q, want the checkpoint the record holds", l.provider.checkpointDir)
	}

	// gVisor took the address into the guest at create, so the netns is built again before the restore.
	if !l.net.allocated || slices.Index(r.calls, "net.Allocate") > slices.Index(r.calls, "provider.Resume") {
		t.Errorf("the network was not built again before the resume: %v", r.calls)
	}
	// The host rules are the policy of record, and the restored guest holds none of its own.
	if slices.Index(r.calls, "net.Reapply") < slices.Index(r.calls, "provider.Resume") {
		t.Errorf("the host rules were not applied again after the resume: %v", r.calls)
	}

	// The resumed run is the one the pause froze, so a process that had already exited still has.
	if !reflect.DeepEqual(sb.Processes, pausedSandbox().Processes) {
		t.Errorf("the record holds the processes %+v, want the ones the pause froze", sb.Processes)
	}
	// A resume does not consume the checkpoint: the next one reads it again.
	if sb.Checkpoint != "/checkpoints/sandbox1" {
		t.Errorf("the record lost its checkpoint: %q", sb.Checkpoint)
	}
}

// A resume is no start, so ls counts UPTIME from the first one, while liveness still sees a new run (SHARD-770).
func TestResumeKeepsTheFirstStart(t *testing.T) {
	paused := pausedSandbox()
	paused.StartedAt = time.Now().Add(-time.Hour).UTC()
	paused.RunStartedAt = paused.StartedAt
	svc, l := newService(t, &recorder{}, paused)
	l.provider.status = models.Status{}

	sb, err := svc.Resume(t.Context(), "web")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}

	if !sb.StartedAt.Equal(paused.StartedAt) {
		t.Errorf("the resume moved the start to %s, want the first start %s", sb.StartedAt, paused.StartedAt)
	}
	if !sb.RunStartedAt.After(paused.RunStartedAt) {
		t.Errorf("the resumed run began at %s, want later than the frozen run's %s", sb.RunStartedAt, paused.RunStartedAt)
	}
}

func TestResumeRefusesASandboxThatIsNotPaused(t *testing.T) {
	for _, state := range []models.State{models.StateRunning, models.StateStopped, models.StateCreated} {
		sb := pausedSandbox()
		sb.State = state
		svc, l := newService(t, &recorder{}, sb)

		_, err := svc.Resume(t.Context(), "sandbox1")
		if err == nil || !strings.Contains(err.Error(), string(state)) {
			t.Errorf("resume of a %s sandbox returned %v, want a refusal that names the state", state, err)
		}
		if l.provider.resumed {
			t.Errorf("resume of a %s sandbox reached the provider", state)
		}
	}
}

func TestResumeRefusesARecordWithNoCheckpoint(t *testing.T) {
	sb := pausedSandbox()
	sb.Checkpoint = ""
	svc, l := newService(t, &recorder{}, sb)

	_, err := svc.Resume(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "no saved state to resume") {
		t.Errorf("resume returned %v, want a refusal that says there is no saved state", err)
	}
	if l.net.allocated {
		t.Error("resume built the network for a sandbox it could not resume")
	}
}

func TestResumeKeepsTheRecordPausedWhenTheProviderFails(t *testing.T) {
	svc, l := newService(t, &recorder{fail: []string{"provider.Resume"}}, pausedSandbox())
	l.provider.status = models.Status{}

	if _, err := svc.Resume(t.Context(), "sandbox1"); err == nil {
		t.Fatal("resume returned no error")
	}

	if sb := l.repo.sb; sb.State != models.StatePaused || sb.Checkpoint == "" {
		t.Errorf("the record is %s with checkpoint %q after a failed resume, want paused with its checkpoint", sb.State, sb.Checkpoint)
	}
}

// A checkpoint the host can no longer load is refused by type, the sandbox stays paused, and a stop and a start bring it back cold.
func TestAResumeRefusedForAChangedHostKeepsThePauseAndAStopAndStartBringItBack(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	paused := pausedSandbox()
	paused.Checkpoint = dir
	r := &recorder{}
	svc, l := newService(t, r, paused)
	l.repo.checkpointDir = dir
	l.provider.status = models.Status{}
	l.provider.checkResumeErr = &models.CheckpointIncompatibleError{Sandbox: "sandbox1", Provider: "fake", Changes: []models.CheckpointChange{{What: "host kernel", Detail: "was 6.1.0-28-amd64, now 6.1.0-31-amd64"}}}

	_, err := svc.Resume(t.Context(), "web")
	refused, ok := errors.AsType[*models.CheckpointIncompatibleError](err)
	if !ok {
		t.Fatalf("resume = %v, want a CheckpointIncompatibleError", err)
	}
	if refused.Sandbox != "web" || !strings.Contains(err.Error(), "shard stop web, then start it with shard start web") {
		t.Errorf("the refusal %q names %q, want the name the caller knows", err, refused.Sandbox)
	}
	if sb := l.repo.sb; sb.State != models.StatePaused || sb.Checkpoint != dir {
		t.Fatalf("the record is %s with checkpoint %q after the refusal, want paused with its checkpoint", sb.State, sb.Checkpoint)
	}
	// The refusal comes before the network is built again and before any probe, so nothing changed under the pause.
	for _, call := range r.snapshot() {
		if strings.HasPrefix(call, "net.") || strings.HasPrefix(call, "provider.") || strings.HasPrefix(call, "repo.Update") {
			t.Errorf("the refused resume made the call %s, want none to the network, the substrate or the record", call)
		}
	}

	if _, err := svc.Stop(t.Context(), "web", sandbox.StopRequest{}); err != nil {
		t.Fatalf("stop of the paused sandbox: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the checkpoint survived the stop: %v", err)
	}
	sb, err := svc.Start(t.Context(), "web")
	if err != nil {
		t.Fatalf("start after the stop: %v", err)
	}
	if sb.State != models.StateRunning || !l.provider.started {
		t.Errorf("start answered %s with the provider started %v, want a cold start of the substrate", sb.State, l.provider.started)
	}
}

// A restore macOS denied on a locked Mac names the sandbox as the caller knows it in every verb it suggests, and the pause stays for a resume after the unlock.
func TestARestoreDeniedOnALockedMacKeepsThePauseAndNamesTheSandbox(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	paused := pausedSandbox()
	paused.Checkpoint = dir
	svc, l := newService(t, &recorder{}, paused)
	l.repo.checkpointDir = dir
	// vz reports a paused sandbox as stopped, since its shim ends with the save.
	l.provider.status = models.Status{Exists: true, State: models.StateStopped}
	l.provider.resumeErr = &models.CheckpointLockedSessionError{Sandbox: "sandbox1", Provider: "fake", Seen: true, Err: errors.New("the shim exited before its socket answered")}

	_, err := svc.Resume(t.Context(), "web")
	locked, ok := errors.AsType[*models.CheckpointLockedSessionError](err)
	if !ok || locked.Sandbox != "web" {
		t.Fatalf("resume = %v, want a CheckpointLockedSessionError that names web", err)
	}
	if public, _ := sandbox.PublicText(err); !strings.Contains(public, "shard resume web again, or stop it with shard stop web, then start it with shard start web") {
		t.Errorf("the public text is %q, want every verb to name web", public)
	}
	if sb := l.repo.sb; sb.State != models.StatePaused || sb.Checkpoint != dir {
		t.Errorf("the record is %s with checkpoint %q after the refusal, want paused with its checkpoint", sb.State, sb.Checkpoint)
	}
}

// A reconcile that fails after a locked refusal outranks it, since the refusal's resume again assumed the sandbox stayed paused.
func TestARestoreDeniedOnALockedMacWhoseReconcileFailsSaysTheRecordMayBeStale(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	paused := pausedSandbox()
	paused.Checkpoint = dir
	svc, l := newService(t, &recorder{fail: []string{"provider.Status"}}, paused)
	l.repo.checkpointDir = dir
	l.provider.resumeErr = &models.CheckpointLockedSessionError{Sandbox: "sandbox1", Provider: "fake", Seen: true, Err: errors.New("the shim exited before its socket answered")}

	_, err := svc.Resume(t.Context(), "web")
	if _, ok := errors.AsType[*sandbox.CleanupError](err); !ok {
		t.Fatalf("resume = %v, want a CleanupError over the refusal", err)
	}
	want := "run shard resume web again, or stop it with shard stop web, then start it with shard start web, which boots it from its disk without the memory the pause saved; " +
		"then checking sandbox web against its provider failed, so its record may not match what runs: " +
		"shard inspect web shows the saved record, which may be stale, so check its live state with the provider before you retry"
	if public, _ := sandbox.PublicText(err); !strings.HasSuffix(public, want) {
		t.Errorf("the public text is %q, want it to end %q", public, want)
	}
}

// A host that changed between the check and the load is refused by the load, which reconciles nothing and names the sandbox as the caller knows it.
func TestARefusalFromTheLoadItselfNamesTheSandboxAsTheCallerKnowsIt(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, pausedSandbox())
	l.provider.status = models.Status{}
	l.provider.resumeErr = &models.CheckpointIncompatibleError{Sandbox: "sandbox1", Provider: "fake", Changes: []models.CheckpointChange{{What: "runtime", Detail: "was fake 1, now fake 2"}}}

	_, err := svc.Resume(t.Context(), "web")
	if refused, ok := errors.AsType[*models.CheckpointIncompatibleError](err); !ok || refused.Sandbox != "web" {
		t.Fatalf("resume = %v, want a CheckpointIncompatibleError that names web", err)
	}
	if sb := l.repo.sb; sb.State != models.StatePaused {
		t.Errorf("the record is %s after the refusal, want paused", sb.State)
	}
	// The load refused before it touched anything, so there is nothing for a reconcile to probe.
	if calls := r.snapshot(); calls[len(calls)-1] != "provider.Resume" {
		t.Errorf("the refused resume went on to %v, want it to end at provider.Resume", calls[slices.Index(calls, "provider.Resume")+1:])
	}
}

// The sandbox is up when the rules fail, and only stop ends one, so the record must say running.
func TestResumeRecordsTheSandboxWhenTheRulesFail(t *testing.T) {
	svc, l := newService(t, &recorder{fail: []string{"net.Reapply"}}, pausedSandbox())
	l.provider.status = models.Status{}

	_, err := svc.Resume(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "rules were not applied again") {
		t.Fatalf("resume returned %v, want the failure and that the sandbox runs without its rules", err)
	}

	sb := l.repo.sb
	if sb.State != models.StateRunning || sb.PID != 7 {
		t.Errorf("the record is %s with pid %d, want running with pid 7", sb.State, sb.PID)
	}
	if len(sb.Processes) != 1 || sb.Checkpoint == "" {
		t.Errorf("the record lost its processes or its checkpoint: %+v", sb)
	}
}

// A resume that failed after the substrate came up leaves a live sandbox, and only stop ends one.
func TestResumeRecordsASandboxThatCameUpUnderAFailedResume(t *testing.T) {
	svc, l := newService(t, &recorder{fail: []string{"provider.Resume"}}, pausedSandbox())
	l.provider.status = models.Status{Exists: true, State: models.StateRunning, PID: 9}

	_, err := svc.Resume(t.Context(), "sandbox1")
	if err == nil || !strings.Contains(err.Error(), "may be running") {
		t.Fatalf("resume returned %v, want the failure and the warning that the sandbox stays", err)
	}
	want := "then its provider reports sandbox web running anyway, and its record now says so: check it with shard inspect web, and stop it with shard stop web if it should not run"
	if public, _ := sandbox.PublicText(err); !strings.HasSuffix(public, want) {
		t.Errorf("the public text is %q, want it to end %q", public, want)
	}

	if sb := l.repo.sb; sb.State != models.StateRunning || sb.PID != 9 || len(sb.Processes) != 1 {
		t.Errorf("the record is %s with pid %d and processes %+v, want running with pid 9 and its processes kept", sb.State, sb.PID, sb.Processes)
	}
}

func TestForkStartsANewSandboxFromACaptureOfTheRunningSource(t *testing.T) {
	r := &recorder{}
	source := forkSource()
	source.Image = "docker.io/library/alpine:3.20"
	source.Resources = models.Resources{MemoryMiB: 256}
	svc, l := newService(t, r, source)

	sb, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	if sb.ID != "sandbox2" || sb.Name != "web-2" {
		t.Errorf("fork answered %+v, want the new id under the new name", sb)
	}
	if l.provider.forkedFrom != "sandbox1" {
		t.Errorf("the provider was told to capture %q, want the running source", l.provider.forkedFrom)
	}
	if l.provider.spec.ID != "sandbox2" || l.provider.spec.Name != "web-2" || l.provider.spec.StateDir != "/state/sandbox2" {
		t.Errorf("the provider was handed %+v, want the fork's own id, name and state directory", l.provider.spec)
	}
	if l.provider.spec.Resources != source.Resources {
		t.Errorf("the fork was bound to %+v, want the source's %+v", l.provider.spec.Resources, source.Resources)
	}

	// The fork has its own netns, and the host rules go on again once the guest is up in it.
	want := []string{"net.Allocate", "provider.Fork", "net.Reapply"}
	if got := keep(r.calls, want...); !slices.Equal(got, want) {
		t.Errorf("the network was driven as %v, want %v", got, want)
	}

	if sb.Image != source.Image || sb.Resources != source.Resources {
		t.Errorf("the fork's record is %+v, want the source's image and bound", sb)
	}
	if sb.State != models.StateRunning || sb.PID != 7 {
		t.Errorf("the fork's record is %s with pid %d, want running with pid 7", sb.State, sb.PID)
	}
	if sb.NetnsPath != "/run/netns/sandbox2" || sb.HostInterface != "shardv2" {
		t.Errorf("the fork's record holds the network %+v, want its own netns and interface", sb)
	}
	// The capture carries the source's run, so a process that had already exited has in the fork too.
	if !reflect.DeepEqual(sb.Processes, source.Processes) {
		t.Errorf("the fork's record holds the processes %+v, want the source's", sb.Processes)
	}

	// The source runs on: its record is as it was.
	if l.repo.sb.State != models.StateRunning || l.repo.sb.PID != 42 {
		t.Errorf("the source's record changed to %+v", l.repo.sb)
	}
	if l.repo.deleted {
		t.Error("a fork that succeeded deleted a record")
	}
}

// A copy the root has no room for is the request's fault, and its text names no bound a fork could set (SHARD-750, SHARD-751).
func TestForkTheRootHasNoRoomForIsABadRequest(t *testing.T) {
	svc, l := newService(t, &recorder{}, forkSource())
	l.provider.forkErr = fmt.Errorf("copy the checkpoint disk for sandbox sandbox2 on fake: %w", &bundle.NoRoomError{Bound: 4096 << 20, Copy: true})

	_, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})

	if _, ok := errors.AsType[*sandbox.RequestError](err); !ok {
		t.Fatalf("fork = %v, want a request error", err)
	}
	if public, _ := sandbox.PublicText(err); strings.Contains(public, "sandbox2") || !strings.HasSuffix(public, "; remove a sandbox") {
		t.Errorf("public text = %q, want the refusal alone, ending on the fix", public)
	}
}

// A memory the root has no room for refuses the pause as the request's fault, not as a broken daemon (SHARD-750).
func TestPauseTheRootHasNoRoomForIsABadRequest(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.pauseErr = fmt.Errorf("sandbox sandbox1 on fake: %w", &bundle.NoRoomError{Bound: 1024 << 20, Memory: true})

	_, err := svc.Pause(t.Context(), "sandbox1")

	if _, ok := errors.AsType[*sandbox.RequestError](err); !ok {
		t.Fatalf("pause = %v, want a request error", err)
	}
	if public, _ := sandbox.PublicText(err); !strings.HasPrefix(public, "the 1024 MiB of sandbox memory to save does not fit") {
		t.Errorf("public text = %q, want the memory refusal", public)
	}
	if sb := l.repo.sb; sb.State != models.StateRunning || sb.Pausing {
		t.Errorf("the record is %s with mark %v, want running and unmarked", sb.State, sb.Pausing)
	}
}

// A refused pause whose reconcile did not settle the sandbox broke the daemon, whatever the refusal was (SHARD-750).
func TestPauseTheRootHasNoRoomForStaysInternalWhenTheSandboxIsGone(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.pauseErr = fmt.Errorf("sandbox sandbox1 on fake: %w", &bundle.NoRoomError{Bound: 1024 << 20, Memory: true})
	l.provider.status = models.Status{}

	_, err := svc.Pause(t.Context(), "sandbox1")

	if _, ok := errors.AsType[*sandbox.RequestError](err); ok {
		t.Fatalf("pause = %v, want no request error over a sandbox that is gone", err)
	}
	if err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Errorf("pause = %v, want the refusal and that the sandbox is gone", err)
	}
}

// A fork captures the source as it runs now, so a source that does not run is refused before anything is claimed (SHARD-457).
// A fork runs the source's guest, so it keeps the source's memory and never takes a VM's default.
func TestForkOnAVMKeepsTheSourceMemory(t *testing.T) {
	source := forkSource()
	source.Resources = models.Resources{MemoryMiB: 256}
	sizer := &memoryProvider{}
	svc, l := newService(t, &recorder{}, source, withMemory(sizer))

	sb, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	if sb.Resources.MemoryMiB != 256 || l.provider.spec.Resources.MemoryMiB != 256 {
		t.Errorf("the fork's record holds memory %d and its guest ran with %d, want the source's 256", sb.Resources.MemoryMiB, l.provider.spec.Resources.MemoryMiB)
	}
}

func TestForkRefusesASourceThatDoesNotRun(t *testing.T) {
	for _, state := range []models.State{models.StatePaused, models.StateStopped, models.StateUnresponsive} {
		r := &recorder{}
		sb := forkSource()
		sb.State = state
		svc, _ := newService(t, r, sb)

		_, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{})
		var refused *sandbox.StateError
		if !errors.As(err, &refused) || refused.Code != models.CodeSandboxNotRunning || !strings.Contains(err.Error(), "fork takes a running sandbox") {
			t.Errorf("fork of a %s sandbox returned %v, want a not-running refusal", state, err)
		}
		if slices.Contains(r.calls, "repo.Create") || slices.Contains(r.calls, "provider.Fork") {
			t.Errorf("the refusal of a %s source came after a record or a capture: %v", state, r.calls)
		}
	}
}

// A bad name is the caller's spelling, so the API answers it 400, never 500. (SHARD-736)
func TestForkRefusesABadName(t *testing.T) {
	svc, _ := newService(t, &recorder{}, forkSource())

	for _, name := range []string{"Web 2", "brave-otter-1a2b"} {
		var invalid *sandboxstate.ValidationError
		if _, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{Name: name}); !errors.As(err, &invalid) {
			t.Errorf("fork named %q got %T %v, want a ValidationError", name, err, err)
		}
	}
}

// Everything claimed before the restore goes back when it fails, and the source is left alone.
func TestForkGivesBackWhatItClaimedWhenTheRestoreFails(t *testing.T) {
	r := &recorder{fail: []string{"provider.Fork"}}
	svc, l := newService(t, r, forkSource())

	if _, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{}); err == nil {
		t.Fatal("fork reported success when the restore failed")
	}

	want := []string{"provider.Fork", "provider.Remove", "net.Release", "repo.Delete"}
	if got := keep(r.calls, want...); !slices.Equal(got, want) {
		t.Errorf("the teardown ran as %v, want %v", got, want)
	}
	if l.repo.sb.State != models.StateRunning {
		t.Errorf("the source's record changed to %s", l.repo.sb.State)
	}
}

// A restore macOS denied on a locked Mac names the source as the caller knows it, gives back the fork's claims, and leaves the source running.
func TestAForkDeniedOnALockedMacNamesTheSourceAndGivesBackWhatItClaimed(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, forkSource())
	l.provider.forkErr = &models.CheckpointLockedSessionError{Sandbox: "sandbox1", Provider: "fake", Verb: models.VerbFork, Seen: true, Err: errors.New("the shim exited before its socket answered")}

	_, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	locked, ok := errors.AsType[*models.CheckpointLockedSessionError](err)
	if !ok || locked.Sandbox != "web" {
		t.Fatalf("fork = %v, want a CheckpointLockedSessionError that names web", err)
	}
	if public, _ := sandbox.PublicText(err); !strings.Contains(public, "run shard fork web again; sandbox web runs on as it was") {
		t.Errorf("the public text is %q, want the source named web", public)
	}
	want := []string{"provider.Fork", "provider.Remove", "net.Release", "repo.Delete"}
	if got := keep(r.calls, want...); !slices.Equal(got, want) {
		t.Errorf("the teardown ran as %v, want %v", got, want)
	}
	if l.repo.sb.State != models.StateRunning || l.repo.sb.PID != 42 {
		t.Errorf("the source's record changed to %+v", l.repo.sb)
	}
}

// A give-back that fails after a locked refusal outranks it: the caller reads that the fork's claims are left, and how to free them, before any retry meets its name.
func TestAForkDeniedOnALockedMacWhoseTeardownFailsSaysWhatIsLeft(t *testing.T) {
	r := &recorder{fail: []string{"net.Release"}}
	svc, l := newService(t, r, forkSource())
	l.provider.forkErr = &models.CheckpointLockedSessionError{Sandbox: "sandbox1", Provider: "fake", Verb: models.VerbFork, Seen: true, Err: errors.New("the shim exited before its socket answered")}

	_, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if _, ok := errors.AsType[*sandbox.CleanupError](err); !ok {
		t.Fatalf("fork = %v, want a CleanupError over the refusal", err)
	}
	if _, ok := errors.AsType[*models.CheckpointLockedSessionError](err); !ok {
		t.Errorf("fork = %v, want the refusal kept under the cleanup for the log", err)
	}
	public, _ := sandbox.PublicText(err)
	want := "run shard fork web again; sandbox web runs on as it was, and no fork was made; then giving back what sandbox sandbox2 claimed failed, " +
		"and its netns, veth and address lease, its record and state directory are left on the host: remove it by its id with shard remove sandbox2"
	if !strings.HasSuffix(public, want) {
		t.Errorf("the public text is %q, want it to end %q", public, want)
	}
	if got := keep(r.calls, "provider.Remove", "net.Release", "repo.Delete"); !slices.Equal(got, []string{"provider.Remove", "net.Release"}) {
		t.Errorf("the teardown ran as %v, want it to stop at net.Release", got)
	}
	if l.repo.sb.State != models.StateRunning || l.repo.sb.PID != 42 {
		t.Errorf("the source's record changed to %+v", l.repo.sb)
	}
}

// A record delete drops the name first, so a copy whose delete then fails is named by its id: another sandbox may already hold web-2.
func TestAForkWhoseRecordDeleteFailsAfterItsNameWentNamesTheCopyByItsID(t *testing.T) {
	repo, err := forkOverAStuckDelete(t, (*sandboxstate.Repository).CheckpointDir)

	public, _ := sandbox.PublicText(err)
	at := strings.LastIndex(public, "shard remove ")
	if at < 0 {
		t.Fatalf("the public text is %q, want it to name the copy to remove", public)
	}
	target := public[at+len("shard remove "):]

	replacement, err := repo.Create(models.Sandbox{Name: "web-2", Provider: "fake", State: models.StateRunning})
	if err != nil {
		t.Fatalf("a new sandbox could not take the name the failed delete dropped: %v", err)
	}

	id, err := repo.Resolve(target)
	if err != nil {
		t.Fatalf("resolve %s: %v", target, err)
	}
	if id == replacement.ID {
		t.Fatalf("shard remove %s reaches the new sandbox %s, want the copy the fork left", target, replacement.ID)
	}
	if left, err := repo.Get(id); err != nil || left.ForkedFrom == "" {
		t.Errorf("shard remove %s reaches %+v (%v), want the copy the fork left", target, left, err)
	}
}

// A delete that fails once the record's directory moved leaves nothing a verb can name, so the caller is sent to the log, never to an rm that finds nothing.
func TestAForkWhoseRecordDeleteFailsOnceTheRecordIsGoneSaysNoCommandReachesIt(t *testing.T) {
	repo, err := forkOverAStuckDelete(t, (*sandboxstate.Repository).Dir)

	public, _ := sandbox.PublicText(err)
	want := "failed partway, so what is left of its state directory stays on the host: " +
		"no shard command reaches it once the record is gone: ask the server administrator to check the daemon log, which names it"
	if !strings.HasSuffix(public, want) || strings.Contains(public, "shard remove") {
		t.Errorf("the public text is %q, want it to end %q and name no rm", public, want)
	}
	if left, err := repo.List(); err != nil || len(left) != 1 || left[0].Name != "web" {
		t.Errorf("the repository holds %+v (%v), want only the source", left, err)
	}
}

// forkOverAStuckDelete forks web into web-2 on a real repository, and the copy's delete meets a directory it cannot empty in the one stuck names.
func forkOverAStuckDelete(t *testing.T, stuck func(*sandboxstate.Repository, string) (string, error)) (*sandboxstate.Repository, error) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root unlinks what the mode bits refuse")
	}

	root := t.TempDir()
	// The mode bits that stall the delete would stall the removal of the temp dir too.
	t.Cleanup(func() { unstick(t, root) })

	repo, err := sandboxstate.New(root)
	if err != nil {
		t.Fatalf("sandboxstate.New: %v", err)
	}
	source, err := repo.Create(models.Sandbox{Name: "web", Provider: "fake", State: models.StateRunning, PID: 42})
	if err != nil {
		t.Fatalf("create the source: %v", err)
	}

	svc, l := newService(t, &recorder{}, forkSource(), func(c *sandbox.Config) {
		c.Repo = stuckDelete{Repository: repo, stuck: stuck}
	})
	l.provider.forkErr = &models.CheckpointLockedSessionError{Sandbox: source.ID, Provider: "fake", Verb: models.VerbFork, Seen: true, Err: errors.New("the shim exited before its socket answered")}

	_, err = svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if _, ok := errors.AsType[*sandbox.CleanupError](err); !ok {
		t.Fatalf("fork = %v, want a CleanupError over the refusal", err)
	}

	return repo, err
}

// stuckDelete is a real repository whose delete meets a directory it cannot empty, as on a disk that refuses an unlink.
type stuckDelete struct {
	*sandboxstate.Repository
	stuck func(*sandboxstate.Repository, string) (string, error)
}

func (s stuckDelete) Delete(id string) error {
	dir, err := s.stuck(s.Repository, id)
	if err != nil {
		return err
	}
	inner := filepath.Join(dir, "stuck")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inner, "file"), nil, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(inner, 0o500); err != nil {
		return err
	}

	return s.Repository.Delete(id)
}

func unstick(t *testing.T, root string) {
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}

		return os.Chmod(path, 0o700)
	})
	if err != nil {
		t.Errorf("give the mode bits under %s back: %v", root, err)
	}
}

// A cancel during the source's capture lands before any restore, so nothing runs under the fork's claims and they all go back (SHARD-457).
func TestAForkCutBeforeItsRestoreGivesBackWhatItClaimed(t *testing.T) {
	r := &recorder{fail: []string{"provider.Fork"}}
	svc, l := newService(t, r, forkSource())
	ctx, cancel := context.WithCancel(t.Context())
	l.provider.onFork = func() {
		cancel()
		l.provider.status = models.Status{}
	}

	_, err := svc.Fork(ctx, "sandbox1", sandbox.CopyRequest{})
	if err == nil || strings.Contains(err.Error(), "stays on the host") {
		t.Fatalf("fork = %v, want the cut reported and nothing kept", err)
	}

	want := []string{"provider.Fork", "provider.Status", "provider.Remove", "net.Release", "repo.Delete"}
	if got := keep(r.calls, want...); !slices.Equal(got[len(got)-len(want):], want) {
		t.Errorf("the cut fork ran %v, want %v at the end", got, want)
	}
	for _, step := range []string{"provider.Remove", "net.Release"} {
		if !r.live[step] {
			t.Errorf("%s ran on the cancelled context, so it could not give anything back", step)
		}
	}
}

// A cancel can cut the restore after it started the guest, so a fork the substrate reports alive is kept (SHARD-457).
func TestAForkCutInItsRestoreKeepsAForkThatRuns(t *testing.T) {
	r := &recorder{fail: []string{"provider.Fork"}}
	svc, l := newService(t, r, forkSource())
	ctx, cancel := context.WithCancel(t.Context())
	l.provider.onFork = cancel

	_, err := svc.Fork(ctx, "sandbox1", sandbox.CopyRequest{})
	if err == nil || !strings.Contains(err.Error(), "sandbox2") || !strings.Contains(err.Error(), "stays on the host") {
		t.Fatalf("fork = %v, want the kept fork named", err)
	}

	for _, step := range []string{"provider.Remove", "net.Release", "repo.Delete"} {
		if slices.Contains(r.calls, step) {
			t.Errorf("ran %s after a cut restore; the fork may already run", step)
		}
	}
}

// The copy is half-built while it is given back, so the teardown runs under its lock and no verb sees it.
func TestAFailedForkUnwindsBeforeItLetsTheCopyGo(t *testing.T) {
	r := &recorder{fail: []string{"provider.Fork"}}
	svc, l := newService(t, r, forkSource())

	reached := make(chan struct{})
	l.provider.onRemove = func() {
		go func() {
			_, _ = svc.Pause(t.Context(), "sandbox2")
			close(reached)
		}()

		select {
		case <-reached:
			t.Error("a verb reached the copy while the fork was still giving it back")
		case <-time.After(50 * time.Millisecond):
		}
	}

	if _, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{}); err == nil {
		t.Fatal("fork reported success when the restore failed")
	}

	// The same lock must be free once the fork is done, or every later verb on the copy hangs.
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the copy's lock was never released")
	}
}

// An rm can take the copy's lock before the fork does, so the fork finds no record and claims nothing more (SHARD-582).
func TestAForkWhoseCopyWasRemovedFirstClaimsNothingMore(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, forkSource())
	l.repo.onCreate = func(id string) {
		l.provider.status = models.Status{}
		if err := svc.Remove(t.Context(), id, false); err != nil {
			t.Fatalf("rm of the copy: %v", err)
		}
	}

	_, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{})
	if err == nil || !errors.Is(err, sandboxstate.ErrNotFound) || strings.Contains(err.Error(), "left on the host") {
		t.Fatalf("fork = %v, want the copy reported removed and nothing reported left", err)
	}

	if got := keep(r.calls, "net.Allocate", "provider.Fork"); len(got) != 0 {
		t.Errorf("the fork went on to %v for a copy an rm had freed", got)
	}
}

// The fork is live once the restore returns, so a failure after it keeps the sandbox and its record.
func TestForkKeepsTheSandboxWhenTheRulesFail(t *testing.T) {
	r := &recorder{fail: []string{"net.Reapply"}}
	svc, l := newService(t, r, forkSource())

	if _, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{}); err == nil {
		t.Fatal("fork reported success when the rules failed")
	}

	if slices.Contains(r.calls, "provider.Remove") || slices.Contains(r.calls, "repo.Delete") {
		t.Errorf("a live fork was torn down: %v", r.calls)
	}
	// The record must name the netns and the interface, or a later rm cannot give them back.
	made := l.repo.made
	if made == nil || made.NetnsPath != "/run/netns/sandbox2" || made.Address.String() != "10.0.0.2/24" {
		t.Errorf("the fork's record holds the network %+v, want the one it was allocated", made)
	}
	if made.State != models.StateRunning || made.PID != 7 {
		t.Errorf("the fork's record is %s with pid %d, want running with its pid", made.State, made.PID)
	}
}

func TestForkCarriesThePolicyAndTellsTheHostBeforeTheRestore(t *testing.T) {
	r := &recorder{}
	source := forkSource()
	source.Policy = "locked"
	svc, l := newService(t, r, source)

	sb, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	want := []string{"net.Allocate", "net.Reapply", "provider.Fork", "net.Reapply"}
	if got := keep(r.calls, "net.Allocate", "net.Reapply", "provider.Fork"); !slices.Equal(got, want) {
		t.Errorf("the network was driven as %v, want %v", got, want)
	}
	if sb.Policy != "locked" || l.repo.created.Policy != "locked" {
		t.Errorf("the fork names policy %q, want the source's", sb.Policy)
	}
	if got := l.provider.spec.Network.Nameservers; !slices.Equal(got, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
		t.Errorf("the fork resolves through %v, want the gateway", got)
	}
}

// copyRunState is every record field a copy does not take from its source: its own identity, its run, what the substrate reports, and the host ports, which stay the source's.
var copyRunState = []string{"ID", "Name", "Provider", "State", "StoppedReason", "FailedReason", "FailedPublic", "UnresponsiveReason", "OOM", "Checkpoint", "Pausing", "Snapshot",
	"PID", "NetnsPath", "Address", "HostInterface", "ExitChannel",
	"StoppedByOperator", "LogStarts", "StartedAt", "RunStartedAt", "CreatedAt", "ForkedFrom", "Ports"}

// withEveryPolicy sets every field a copy carries, so a field it drops shows up as a difference.
func withEveryPolicy(sb models.Sandbox) models.Sandbox {
	sb.Image = "docker.io/library/alpine:3.20"
	sb.Digest = fakeDigest
	sb.Resources = models.Resources{MemoryMiB: 256, VCPUs: 2, DiskMiB: 1024}
	sb.Secrets = []string{"api-token"}
	sb.SecretEnv = map[string]string{"api-token": "API_KEY"}
	sb.Policy = "locked"
	sb.Processes = []models.Process{proc("web", models.RestartOnFailure), exitedProcess()}
	// No create asks for it, but a fork runs the source's memory image and so its kernel (SHARD-745).
	sb.Kernel = "kernel-6.12.110-3"
	sb.Links = []models.Link{{Target: "db1", TargetID: "sandbox2", Address: netip.MustParseAddr("10.86.0.1")}}
	// The fork runs the source's processes, so they keep the grace they were given.
	sb.StopGraceSeconds = new(300)

	return sb
}

// Inspect reads the source of a fork from the record, and the fork's own first start is its own (SHARD-768).
func TestForkNamesItsSourceAndStartsItsOwnRun(t *testing.T) {
	source := forkSource()
	source.StartedAt = time.Now().Add(-time.Hour).UTC()
	svc, _ := newService(t, &recorder{}, source)

	sb, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	if sb.ForkedFrom != "sandbox1" {
		t.Errorf("the fork names its source %q, want sandbox1", sb.ForkedFrom)
	}
	if !sb.StartedAt.After(source.StartedAt) || !sb.StartedAt.Equal(sb.RunStartedAt) {
		t.Errorf("the fork started at %s and its run at %s, want both now, after the source's %s", sb.StartedAt, sb.RunStartedAt, source.StartedAt)
	}
}

func TestForkCarriesEveryPolicyField(t *testing.T) {
	source := withEveryPolicy(forkSource())
	svc, _ := newService(t, &recorder{}, source)
	sb, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	src, copied := reflect.ValueOf(source), reflect.ValueOf(sb)
	for _, field := range reflect.VisibleFields(src.Type()) {
		if slices.Contains(copyRunState, field.Name) {
			continue
		}
		// A field the source leaves zero would pass whether or not the copy carries it.
		if src.FieldByIndex(field.Index).IsZero() {
			t.Errorf("the source leaves %s zero, so the test proves nothing about it: set it in withEveryPolicy", field.Name)
			continue
		}
		if want, got := src.FieldByIndex(field.Index).Interface(), copied.FieldByIndex(field.Index).Interface(); !reflect.DeepEqual(got, want) {
			t.Errorf("the fork holds %s %v, want the source's %v", field.Name, got, want)
		}
	}
}

// A host port carries to one sandbox, so the fork starts with none and the source keeps its own.
func TestForkStartsWithNoForwardsAndTheSourceKeepsItsOwn(t *testing.T) {
	source := forkSource()
	source.Ports = []models.PortForward{{HostPort: 9000, GuestPort: 8100}}
	svc, l := newService(t, &recorder{}, source)

	sb, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	if len(sb.Ports) != 0 || len(l.repo.created.Ports) != 0 {
		t.Errorf("the fork forwards %v, want none", sb.Ports)
	}
	if !slices.Equal(l.repo.sb.Ports, source.Ports) {
		t.Errorf("the source forwards %v after the fork, want %v", l.repo.sb.Ports, source.Ports)
	}
}

// A resume over an image an rm deleted names the pull that brings it back, and the record stays paused (SHARD-585).
func TestResumeOverAGoneImageNamesThePullThatBringsItBack(t *testing.T) {
	svc, l := newService(t, &recorder{fail: []string{"provider.Resume"}, cause: goneImage()}, withImage(pausedSandbox()))
	l.provider.status = models.Status{}

	_, err := svc.Resume(t.Context(), "sandbox1")

	imageGone(t, err, "resume")
	if l.repo.sb.State != models.StatePaused {
		t.Errorf("the record is %s after the refused resume, want paused", l.repo.sb.State)
	}
}

// A fork mounts the source's image afresh, so one an rm deleted names the pull that brings it back (SHARD-585).
func TestForkOverAGoneImageNamesThePullThatBringsItBack(t *testing.T) {
	svc, _ := newService(t, &recorder{fail: []string{"provider.Fork"}, cause: goneImage()}, withImage(forkSource()))

	_, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{})

	imageGone(t, err, "fork")
}
