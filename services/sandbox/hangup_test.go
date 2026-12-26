package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

func sshExec(t *testing.T, svc *sandbox.Service) models.Exec {
	t.Helper()
	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}, SSH: true})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	return exec
}

// A command can end before what it started does, and its slot is free only once both are gone.
func TestAHangUpHoldsTheSlotUntilEverythingItReachesIsGone(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.execPID = 4242
	l.provider.execWaits = make(chan struct{})
	begun, gone := make(chan struct{}), make(chan struct{})
	l.provider.hangUp = func() (bool, error) {
		close(begun)
		<-gone

		return false, nil
	}
	exec := sshExec(t, svc)

	hung := make(chan error, 1)
	go func() { hung <- svc.HangUpExec(t.Context(), "sandbox1", exec.ID) }()
	<-begun
	close(l.provider.execWaits)
	if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("WaitExec: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if held, _ := svc.RunningExecs("sandbox1"); held != 1 {
		t.Errorf("the sandbox holds %d slots while a child of the command still runs, want 1", held)
	}

	close(gone)
	if err := <-hung; err != nil {
		t.Fatalf("HangUpExec: %v", err)
	}
	waitForRunningExecs(t, svc, 0)
	if l.provider.hungPID != 4242 {
		t.Errorf("the provider hung up pid %d, want 4242", l.provider.hungPID)
	}
	forgotten(t, svc, exec.ID)
}

func TestACommandThatIgnoresTheHangUpRunsOnAndKeepsItsSlot(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.execWaits = make(chan struct{})
	l.provider.hangUp = func() (bool, error) { return true, nil }
	exec := sshExec(t, svc)

	if err := svc.HangUpExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("HangUpExec: %v", err)
	}
	if held, _ := svc.RunningExecs("sandbox1"); held != 1 {
		t.Errorf("the sandbox holds %d slots for a command that runs on, want 1", held)
	}

	close(l.provider.execWaits)
	waitForRunningExecs(t, svc, 0)
	forgotten(t, svc, exec.ID)
}

func TestAFailedHangUpKillsTheCommand(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.signaled = make(chan struct{})
	failed := errors.New("the guest knows no hangup")
	l.provider.hangUp = func() (bool, error) { return false, failed }
	exec := sshExec(t, svc)

	if err := svc.HangUpExec(t.Context(), "sandbox1", exec.ID); !errors.Is(err, failed) {
		t.Errorf("HangUpExec = %v, want the provider's own failure", err)
	}
	waitForRunningExecs(t, svc, 0)
	if l.provider.signalGot != "KILL" {
		t.Errorf("the provider was sent %q, want KILL", l.provider.signalGot)
	}
}

func TestAHangUpOfACommandThatJustEndedIsNoFailure(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.execWaits = make(chan struct{})
	l.provider.hangUp = func() (bool, error) { return false, fmt.Errorf("the handle ended: %w", os.ErrProcessDone) }
	exec := sshExec(t, svc)

	if err := svc.HangUpExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Errorf("HangUpExec = %v, want nil", err)
	}
	close(l.provider.execWaits)
	waitForRunningExecs(t, svc, 0)
}

// The caller's own bound ends its wait and nothing else, so a command is never left half ended.
func TestAHangUpOutlivesItsCaller(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.execWaits = make(chan struct{})
	gone := make(chan struct{})
	l.provider.hangUp = func() (bool, error) {
		<-gone

		return false, nil
	}
	exec := sshExec(t, svc)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := svc.HangUpExec(ctx, "sandbox1", exec.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("HangUpExec = %v, want the caller's own deadline", err)
	}
	close(l.provider.execWaits)
	close(gone)
	waitForRunningExecs(t, svc, 0)
}

func TestSSHTakesAtMostHalfOfASandboxsExecSlots(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.Name = "web"
	svc, l := newService(t, r, sb)
	l.provider.execWaits = make(chan struct{})
	const share = sandbox.MaxRunningExecsPerSandbox / 2
	for range share {
		sshExec(t, svc)
	}

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}, SSH: true})
	limit, ok := errors.AsType[*sandbox.ExecLimitError](err)
	if !ok || !limit.SSH || limit.Daemon || limit.Limit != share || limit.Sandbox != "web" {
		t.Fatalf("the ssh session past its share returned %v, want ssh's own limit of the sandbox by its name", err)
	}
	holdRunningExecs(t, svc, sandbox.MaxRunningExecsPerSandbox-share)

	close(l.provider.execWaits)
	waitForRunningExecs(t, svc, 0)
	sshExec(t, svc)
}

func TestSSHTakesAtMostHalfOfTheDaemonsExecSlots(t *testing.T) {
	svc, _ := newService(t, &recorder{}, running())
	const share = sandbox.MaxRunningExecs / 2
	for i := range share {
		if err := svc.AdmitSSHExec(fmt.Sprintf("other%d", i/(sandbox.MaxRunningExecsPerSandbox/2))); err != nil {
			t.Fatalf("AdmitSSHExec %d: %v", i, err)
		}
	}

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}, SSH: true})
	limit, ok := errors.AsType[*sandbox.ExecLimitError](err)
	if !ok || !limit.SSH || !limit.Daemon || limit.Limit != share {
		t.Fatalf("the ssh session past the daemon's share returned %v, want ssh's limit of the daemon", err)
	}
	if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}); err != nil {
		t.Errorf("an API exec with ssh's share full returned %v, want it admitted", err)
	}
}

// A kill of the command alone would leave its children, so ssh starts nothing there until the sandbox has this release's shard-init.
func TestSSHRefusesACommandUnderAnOldShardInitUntilARestart(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.Name = "web"
	svc, l := newService(t, r, sb)
	l.provider.canHangUp = fmt.Errorf("sandbox sandbox1: %w", models.ErrOldInit)

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}, SSH: true})
	refused, ok := errors.AsType[*models.CommandNotStartedError](err)
	if !ok || refused.Sandbox != "web" || !strings.Contains(refused.Reason, "stop and start it") {
		t.Fatalf("CreateExec = %v, want a refusal that says to stop and start the sandbox", err)
	}
	if held, _ := svc.RunningExecs("sandbox1"); held != 0 {
		t.Errorf("the refusal holds %d slots, want 0", held)
	}
	if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}); err != nil {
		t.Errorf("an API exec returned %v, want it to run as before", err)
	}

	l.provider.canHangUp = nil
	sshExec(t, svc)
	sshExec(t, svc)
	if l.provider.canHangUps != 2 {
		t.Errorf("the provider was asked %d times, want once per refusal and once for good", l.provider.canHangUps)
	}
}

func forgotten(t *testing.T, svc *sandbox.Service, execID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := svc.GetExec(t.Context(), "sandbox1", execID)
		if _, gone := errors.AsType[*models.NotFoundError](err); gone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GetExec after the command ended = %v, want the exec forgotten", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The write end the provider got meets a broken pipe, and the exec ends as its command does.
func TestABrokenOutputFailsTheNextWrite(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	broken := make(chan struct{})
	l.provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
		spec.Report(4242)
		<-broken
		if _, err := spec.Stdout.WriteString("more"); !errors.Is(err, syscall.EPIPE) {
			return models.ExitStatus{}, fmt.Errorf("the write after the break gave %w, want a broken pipe", err)
		}

		return models.ExitStatus{Code: 141}, nil
	}
	exec := sshExec(t, svc)

	if err := svc.BreakExecOutput(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("BreakExecOutput: %v", err)
	}
	close(broken)
	ended, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("WaitExec: %v", err)
	}
	if ended.ExitStatus == nil || ended.ExitStatus.Code != 141 {
		t.Errorf("the exec ended as %+v, want exit 141", ended)
	}
}
