package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// execOf is one exec over the fakes, created and then attached, with the streams a test reads back.
func execOf(t *testing.T, _ layers, svc *sandbox.Service, ref string, req sandbox.ExecRequest, stdin string) (models.ExitStatus, *bytes.Buffer, *bytes.Buffer, error) {
	t.Helper()

	var out, errOut bytes.Buffer

	streams := sandbox.Streams{Stdout: &out, Stderr: &errOut}
	if stdin != "" {
		streams.Stdin = strings.NewReader(stdin)
		req.Stdin = true
	}

	exec, err := svc.CreateExec(t.Context(), ref, req)
	if err != nil {
		return models.ExitStatus{}, &out, &errOut, err
	}

	attached, err := svc.Attach(t.Context(), ref, exec.ID, streams)

	return attached.Exit, &out, &errOut, err
}

// attach is the second step alone, for a test that holds the exec id itself.
func attach(t *testing.T, svc *sandbox.Service, ref, execID string, streams sandbox.Streams) (models.ExitStatus, error) {
	t.Helper()

	attached, err := svc.Attach(t.Context(), ref, execID, streams)

	return attached.Exit, err
}

// notifyWriter closes wrote the first time it is written to, so a test can wait for the replay to land.
type notifyWriter struct {
	buf   bytes.Buffer
	once  sync.Once
	wrote chan struct{}
}

func (w *notifyWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.wrote) })

	return w.buf.Write(p)
}

// The command starts the moment the create returns, whether or not a client ever attaches.
func TestCreateExecStartsTheCommandAndNamesIt(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	if exec.ID == "" {
		t.Fatal("the exec was never named")
	}
	if exec.Sandbox != "sandbox1" {
		t.Errorf("the exec names sandbox %q, want sandbox1", exec.Sandbox)
	}
	if exec.State != models.ExecRunning {
		t.Errorf("the exec is %q, want running", exec.State)
	}

	got, err := svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec: %v", err)
	}
	if got.State != models.ExecRunning {
		t.Errorf("the exec is %q with no client attached, want running", got.State)
	}

	close(l.provider.execWaits)
}

// The command runs and can be waited on with nobody ever attaching to it.
func TestAnExecRunsWithNoClientAttached(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})
	l.provider.execExit = models.ExitStatus{Code: 5}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	close(l.provider.execWaits)

	done, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("WaitExec: %v", err)
	}
	if done.State != models.ExecExited {
		t.Errorf("the exec is %q, want exited", done.State)
	}
	if done.ExitStatus == nil || done.ExitStatus.Code != 5 {
		t.Errorf("the exec ended with %+v, want code 5", done.ExitStatus)
	}
}

func TestAttachRefusesAnExecNobodyCreated(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.Name = "web"
	svc, _ := newService(t, r, sb)

	_, err := attach(t, svc, "sandbox1", "1a2b3c4d5e6f7a8b", sandbox.Streams{})
	if !errors.Is(err, sandboxstate.ErrNotFound) || !strings.Contains(err.Error(), "in sandbox web") {
		t.Fatalf("Attach returned %v, want an exec that is not found in the sandbox by its name", err)
	}
	if slices.Contains(r.calls, "provider.Exec") {
		t.Error("the attach reached the provider for an exec nobody created")
	}
}

// One attach per exec: the second finds it taken. After the command ends, an attach replays it instead.
func TestAttachRefusesASecondAttach(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	attached := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		streams := sandbox.Streams{Stdout: io.Discard, Started: func(string) error {
			close(attached)

			return nil
		}}
		_, err := attach(t, svc, "sandbox1", exec.ID, streams)
		first <- err
	}()

	<-attached

	_, err = attach(t, svc, "sandbox1", exec.ID, sandbox.Streams{})

	var inUse *sandbox.AttachedError
	if !errors.As(err, &inUse) || inUse.ID != exec.ID {
		t.Errorf("the second attach returned %v, want the exec named as attached", err)
	}

	close(l.provider.execWaits)

	if err := <-first; err != nil {
		t.Errorf("the first attach returned %v", err)
	}

	// The command is over, but the record stays, so an attach now replays it and answers the exit.
	if _, err := attach(t, svc, "sandbox1", exec.ID, sandbox.Streams{}); err != nil {
		t.Errorf("an attach after the end returned %v, want a replay and the exit", err)
	}
}

func TestExecRunsTheCommandAndReportsItsExitStatus(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execExit = models.ExitStatus{Code: 7}
	l.provider.execOut = "hello\n"
	l.provider.execErrOut = "careful\n"

	req := sandbox.ExecRequest{Command: []string{"sh", "-c", "exit 7"}, Env: []string{"A=1"}, WorkDir: "/srv", User: "app"}

	status, out, errOut, err := execOf(t, l, svc, "sandbox1", req, "typed\n")
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if status.Code != 7 {
		t.Errorf("exit code = %d, want 7", status.Code)
	}
	if out.String() != "hello\n" || errOut.String() != "careful\n" {
		t.Errorf("stdout = %q, stderr = %q", out, errOut)
	}
	if l.provider.execInput != "typed\n" {
		t.Errorf("the command read %q, want typed", l.provider.execInput)
	}
	if want := []string{"sh", "-c", "exit 7"}; !slices.Equal(l.provider.execSpec.Argv, want) {
		t.Errorf("argv = %v, want %v", l.provider.execSpec.Argv, want)
	}
	if l.provider.execSpec.WorkDir != "/srv" || l.provider.execSpec.User != "app" {
		t.Errorf("workDir = %q, user = %q, want /srv and app", l.provider.execSpec.WorkDir, l.provider.execSpec.User)
	}
}

// Without stdin the command reads nothing, and the substrate must be given no descriptor for it.
func TestExecWithoutStdinGivesTheCommandNone(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())

	if _, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, ""); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if l.provider.execSpec.Stdin != nil {
		t.Error("the command was given stdin, and nobody asked for it")
	}
}

func TestExecRefusesARequestWithNoCommand(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{}, "")
	if err == nil || !strings.Contains(err.Error(), "no command") {
		t.Fatalf("Exec of nothing returned %v, want a refusal", err)
	}
	if slices.Contains(r.calls, "provider.Exec") {
		t.Error("exec reached the provider with no command to run")
	}
}

// A user the guest's tree cannot resolve is the caller's to fix: a request error in the guest's words, never the host rootfs (SHARD-648).
func TestExecAsAUserTheTreeCannotResolveIsARequestError(t *testing.T) {
	for _, tc := range []struct {
		name string
		user string
		// guest makes the tree's etc/passwd what a guest with root in it left there.
		guest func(passwd string) error
		want  string
	}{
		{name: "an image with no passwd", user: "nobody", guest: func(string) error { return nil }, want: `resolve the user "nobody": the image has no passwd`},
		{name: "a passwd that links out of the tree", user: "nobody", guest: func(passwd string) error { return os.Symlink("/etc/shadow", passwd) }, want: "/etc/passwd is a symbolic link"},
		{name: "a numeric id over a passwd that links out", user: "65534", guest: func(passwd string) error { return os.Symlink("/etc/shadow", passwd) }, want: "/etc/passwd is a symbolic link"},
		{name: "an etc that links out of the tree", user: "nobody", guest: func(passwd string) error {
			etc := filepath.Dir(passwd)
			if err := os.Remove(etc); err != nil {
				return err
			}
			return os.Symlink("/etc", etc)
		}, want: "/etc is a symbolic link"},
		{name: "a passwd that is a fifo", user: "nobody", guest: func(passwd string) error { return syscall.Mkfifo(passwd, 0o600) }, want: "/etc/passwd is a named pipe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootfs := t.TempDir()
			if err := os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := tc.guest(filepath.Join(rootfs, "etc/passwd")); err != nil {
				t.Fatal(err)
			}
			svc, l := newService(t, &recorder{}, running())
			l.provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
				if _, err := bundle.ResolveUser(rootfs, spec.User); err != nil {
					return models.ExitStatus{}, fmt.Errorf("sandbox sandbox1: %w", err)
				}
				t.Errorf("the exec resolved the user %q", spec.User)

				return models.ExitStatus{Code: 1}, nil
			}

			_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"id"}, User: tc.user}, "")
			refused, ok := errors.AsType[*sandbox.RequestError](err)
			if !ok || !strings.HasPrefix(refused.Public(), tc.want) || strings.Contains(refused.Public(), rootfs) {
				t.Fatalf("exec as %s = %v, want a request error that starts %q and never names the host rootfs", tc.user, err, tc.want)
			}
		})
	}
}

// The keep-alive rule: the entrypoint exits, the sandbox stays running, and exec still works on it.
func TestExecRunsInASandboxWhoseEntrypointHasExited(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.status = models.Status{Exists: true, State: models.StateRunning}

	if _, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, ""); err != nil {
		t.Fatalf("Exec: %v", err)
	}
}

func TestExecRefusesASandboxTheRecordDoesNotHold(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.repo.missing = true

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Fatalf("Exec returned %v, want a sandbox that is not found", err)
	}
	if slices.Contains(r.calls, "provider.Exec") {
		t.Error("exec reached the provider for a sandbox shard does not hold")
	}
}

// A stop that tore the runtime down under an in-flight exec answers sandbox_not_running, never a 500 internal (SHARD-563).
func TestExecThatRacesAStopAnswersSandboxNotRunning(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.serve = func(models.ExecSpec) (models.ExitStatus, error) {
		l.repo.sb.State = models.StateStopped
		return models.ExitStatus{}, errors.New("the runtime ended before the launch shim was ready")
	}

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo", "hi"}})
	var state *sandbox.StateError
	if !errors.As(err, &state) || state.Code != models.CodeSandboxNotRunning {
		t.Fatalf("CreateExec answered %v, want a StateError with code %s", err, models.CodeSandboxNotRunning)
	}
}

// A remove that deleted the record under an in-flight exec answers not_found, never a 500 internal (SHARD-563).
func TestExecThatRacesARemoveAnswersNotFound(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.serve = func(models.ExecSpec) (models.ExitStatus, error) {
		l.repo.missing = true
		return models.ExitStatus{}, errors.New("connecting to control server")
	}

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo", "hi"}})
	if !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Fatalf("CreateExec answered %v, want a not-found error", err)
	}
}

// A teardown that holds the lock past the budget leaves the record unread, so the launch error is a 504 timeout, never a raw 500 (SHARD-563).
func TestExecThatRacesAHeldTeardownAnswersTimeout(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running(), func(cfg *sandbox.Config) { cfg.ExecStartBudget = 20 * time.Millisecond })
	l.provider.serve = func(models.ExecSpec) (models.ExitStatus, error) {
		return models.ExitStatus{}, errors.New("the runtime ended before the launch shim was ready")
	}

	unlock, err := svc.Hold(t.Context(), "sandbox1")
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	defer unlock()

	_, err = svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo", "hi"}})
	timeout, ok := errors.AsType[*sandbox.SubstrateTimeoutError](err)
	if !ok || timeout.Op != "exec" {
		t.Fatalf("CreateExec answered %v, want a SubstrateTimeoutError for exec", err)
	}
}

// A user who named the sandbox knows it by that name, never by the id shard gave it.
func TestExecOfAStoppedSandboxNamesItAsTheUserDid(t *testing.T) {
	svc, l := newService(t, &recorder{}, stopped())

	_, _, _, err := execOf(t, l, svc, "web", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.HasSuffix(err.Error(), "start it again with shard start web") {
		t.Fatalf("Exec of the stopped sandbox web returned %v, want the start hint by its name", err)
	}
}

// A record that says stopped outranks the oom count the cgroup kept: the user stopped this one.
func TestExecRefusesAStoppedSandboxWithoutTheProvider(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.State = models.StateStopped
	svc, l := newService(t, r, sb)
	l.provider.status = models.Status{Exists: true, State: models.StateStopped, OOMKilled: true}

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.Contains(err.Error(), "shard start sandbox1") {
		t.Fatalf("Exec of a stopped sandbox returned %v, want the start hint", err)
	}
	if strings.Contains(err.Error(), "memory") {
		t.Errorf("the refusal is %q, and the user stopped this sandbox", err)
	}
	if slices.Contains(r.calls, "provider.Exec") {
		t.Error("exec reached the provider for a stopped sandbox")
	}
}

// The provider holds nothing of a paused sandbox, so the refusal points at resume and not at gone.
func TestExecRefusesAPausedSandboxWithTheResumeHint(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.State = models.StatePaused
	svc, l := newService(t, r, sb)
	l.provider.status = models.Status{}

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.Contains(err.Error(), "shard resume sandbox1") {
		t.Fatalf("Exec of a paused sandbox returned %v, want the resume hint", err)
	}
}

// A pause ends the substrate's run before its record says paused, so an exec in that window reads paused and never stopped (SHARD-478).
func TestExecInsideAPauseNamesThePauseAndNeverAStop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
		// land is what the pause writes between the exec's read of the record and its ask of the substrate.
		land func(sb *models.Sandbox)
	}{
		{name: "the checkpoint is in and the record still says running", marked: true},
		{name: "the mark lands after the read", land: func(sb *models.Sandbox) { sb.Pausing = true }},
		{name: "the record says paused after the read", land: func(sb *models.Sandbox) { sb.State = models.StatePaused }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			r := &recorder{}
			sb := running()
			sb.Pausing = tc.marked
			svc, l := newService(t, r, sb)
			l.repo.checkpointDir = dir
			l.provider.status = models.Status{Exists: true, State: models.StateStopped}
			if tc.land != nil {
				l.provider.onStatus = func() { tc.land(&l.repo.sb) }
			}

			_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
			if err == nil || !strings.Contains(err.Error(), "is paused: resume it with shard resume sandbox1") {
				t.Fatalf("Exec inside a pause returned %v, want the pause and the resume hint", err)
			}
			if slices.Contains(r.calls, "provider.Exec") {
				t.Error("exec reached the provider inside a pause")
			}
		})
	}
}

// errLostWait is what a substrate answers once its wait on a command that ran failed under it.
var errLostWait = fmt.Errorf("sandbox sandbox1: %w: waiting on pid 7: EOF", models.ErrExecLost)

// Each layer meets a pause at its own moment, and every one of them refuses in the words a paused record gives (SHARD-482).
func TestEveryPauseRefusalReadsOneText(t *testing.T) {
	const want = "sandbox sandbox1 is paused: resume it with shard resume sandbox1"
	frozen := &models.CommandNotStartedError{Sandbox: "sandbox1", Reason: "a pause holds the sandbox frozen, and nothing starts in it until that ends: run the command again", Code: models.CommandNotExecutableExitCode}

	for _, tc := range []struct {
		name    string
		state   models.State
		pausing bool
		status  models.Status
		// execErr is what the substrate or the guest answers the command.
		execErr error
		// fail is the step that errors, as a status asked after the pause removed the substrate's state.
		fail []string
		// ran says the command started, so only a wait the pause cut can refuse it.
		ran bool
	}{
		{name: "the record says paused", state: models.StatePaused, status: alive(42)},
		{name: "the substrate lost its state to the pause", state: models.StateRunning, pausing: true, fail: []string{"provider.Status"}},
		{name: "the checkpoint is in and the substrate stopped", state: models.StateRunning, pausing: true, status: models.Status{Exists: true, State: models.StateStopped}},
		{name: "the frozen guest refuses the command", state: models.StateRunning, pausing: true, status: alive(42), execErr: frozen},
		{name: "the substrate refuses its paused VM", state: models.StateRunning, pausing: true, status: alive(42), execErr: errors.New("sandbox sandbox1 is paused on vz, so nothing can run in it")},
		{name: "the pause cut the substrate's wait on a command that ran", state: models.StateRunning, pausing: true, status: alive(42), execErr: errLostWait, ran: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "checkpoint.img"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			sb := running()
			sb.State, sb.Pausing = tc.state, tc.pausing
			svc, l := newService(t, &recorder{fail: tc.fail}, sb)
			l.repo.checkpointDir = dir
			l.provider.status = tc.status
			l.provider.execPID = 7
			l.provider.execNoPID, l.provider.execErr = !tc.ran, tc.execErr

			_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
			if err == nil || err.Error() != want {
				t.Fatalf("Exec inside a pause returned %v, want %q", err, want)
			}
		})
	}
}

// Only a pause takes the pause's words: a fork's freeze, and a command that already ran, keep their own.
func TestARefusalOutsideAPauseKeepsItsOwnWords(t *testing.T) {
	forkFrozen := &models.CommandNotStartedError{Sandbox: "sandbox1", Reason: "a fork holds the sandbox frozen, and nothing starts in it until that ends: run the command again", Code: models.CommandNotExecutableExitCode}

	for _, tc := range []struct {
		name    string
		pausing bool
		noPID   bool
		execErr error
		fail    []string
	}{
		{name: "a fork holds the guest frozen", noPID: true, execErr: forkFrozen},
		{name: "the command ran before the pause cut it", pausing: true, execErr: errors.New("the exec connection dropped")},
		{name: "the substrate fails its status with no pause", execErr: errors.New("forced failure at provider.Status"), fail: []string{"provider.Status"}},
		{name: "the substrate lost its wait with no pause", execErr: errLostWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := running()
			sb.Pausing = tc.pausing
			svc, l := newService(t, &recorder{fail: tc.fail}, sb)
			l.provider.status = alive(42)
			l.provider.execPID = 7
			l.provider.execNoPID, l.provider.execErr = tc.noPID, tc.execErr

			want := tc.execErr.Error()
			if notStarted, ok := errors.AsType[*models.CommandNotStartedError](tc.execErr); ok {
				want = notStarted.Reason
			}

			_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
			if err == nil || strings.Contains(err.Error(), "is paused") || !strings.Contains(err.Error(), want) {
				t.Fatalf("Exec returned %v, want the substrate's own %q", err, want)
			}
		})
	}
}

// A mark with no checkpoint under it is a pause that lost the sandbox before its save, so the stop stands.
func TestExecInsideAPauseThatSavedNothingReportsTheStop(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.Pausing = true
	svc, l := newService(t, r, sb)
	l.repo.checkpointDir = t.TempDir()
	l.provider.status = models.Status{Exists: true, State: models.StateStopped}

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.Contains(err.Error(), "is stopped: start it again with shard start sandbox1") {
		t.Fatalf("Exec inside a pause that saved nothing returned %v, want the stop and the start hint", err)
	}
}

// A record outlives a host restart, so the substrate is the one that answers for the state.
func TestExecRefusesASandboxTheProviderNoLongerHolds(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.status = models.Status{}

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.Contains(err.Error(), "gone from fake") {
		t.Fatalf("Exec returned %v, want a sandbox the substrate no longer holds", err)
	}
}

// A silent substrate process is asked again on each exec, so the refusal names it and lifts once it answers (SHARD-421).
func TestExecRefusesAnUnresponsiveSandboxUntilItAnswers(t *testing.T) {
	r := &recorder{}
	sb := unresponsive()
	svc, l := newService(t, r, sb)
	l.provider.status = silentShim()

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.Contains(err.Error(), "is unresponsive: "+silentShim().Reason) || !strings.Contains(err.Error(), "shard stop sandbox1") {
		t.Fatalf("Exec of an unresponsive sandbox returned %v, want the reason and the stop hint", err)
	}

	l.provider.status = alive(42)
	if _, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, ""); err != nil {
		t.Fatalf("Exec once the sandbox answers again: %v", err)
	}
}

// An exec that finds the process silent moves a running record to unresponsive at once, not at the next tick (SHARD-424).
func TestExecIntoASilentProcessRecordsItUnresponsive(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.status = silentShim()

	if _, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, ""); err == nil {
		t.Fatal("Exec into a silent process returned no error")
	}

	sb := l.repo.sb
	if sb.State != models.StateUnresponsive || sb.UnresponsiveReason != silentShim().Reason || sb.PID != running().PID {
		t.Errorf("the record is %s with the reason %q and pid %d, want unresponsive with the reason and its pid", sb.State, sb.UnresponsiveReason, sb.PID)
	}
}

// The exit file records a 137 for an oom kill and for a plain kill -9, so the reason is named here.
func TestExecNamesTheMemoryTheSandboxRanOutOf(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.status = models.Status{OOMKilled: true}

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || !strings.Contains(err.Error(), "ran out of memory") {
		t.Fatalf("Exec returned %v, want the memory named", err)
	}
	// The sandbox keeps its files after an OOM and the daemon starts it again, so the refusal names no rm (SHARD-786).
	if !strings.Contains(err.Error(), "the daemon starts it again") || strings.Contains(err.Error(), "shard remove") {
		t.Errorf("the refusal is %q, want the start again named and no rm", err)
	}
}

// A command the substrate refused to start is the caller's to turn into a shell's exit code.
func TestExecReportsACommandThatNeverRan(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execErr = &models.CommandNotStartedError{Sandbox: "sandbox1", Reason: "failed to load /bin/nope: no such file or directory", Code: 127}

	_, _, _, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"/bin/nope"}}, "")

	var notStarted *models.CommandNotStartedError
	if !errors.As(err, &notStarted) {
		t.Fatalf("Exec returned %v, want a command that never ran", err)
	}
	if notStarted.Code != 127 {
		t.Errorf("code = %d, want 127", notStarted.Code)
	}
}

// A command the substrate refuses to start writes its own diagnostic to the guest's stderr, but that raw
// line duplicates the wrapped error, so an attach drops it and answers with the error alone. (SHARD-183)
func TestAnExecThatCannotStartDropsTheRawError(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	// A start-failure reports no pid, so the buffer never opens and the raw line is held then dropped.
	l.provider.execNoPID = true
	l.provider.execErrOut = "executing command /bin/nope: no such file or directory\n"
	l.provider.execErr = &models.CommandNotStartedError{Sandbox: "sandbox1", Reason: "no such file or directory", Code: 127}

	_, out, errOut, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"/bin/nope"}}, "")

	var notStarted *models.CommandNotStartedError
	if !errors.As(err, &notStarted) {
		t.Fatalf("Exec returned %v, want a command that never ran", err)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("the client saw stdout %q and stderr %q, want the raw substrate error dropped", out, errOut)
	}
}

// A command with no launch report past its budget is cancelled and refused, and nothing holds it after.
func TestALaunchPastItsBudgetIsCancelledAndRefused(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecStartBudget = 20 * time.Millisecond })
	l.provider.execNoPID = true
	l.provider.execBegan = make(chan struct{})
	l.provider.execWaits = make(chan struct{})

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "60"}})

	var timeout *sandbox.SubstrateTimeoutError
	if !errors.As(err, &timeout) {
		t.Fatalf("CreateExec returned %v, want a substrate timeout", err)
	}
	if l.provider.execCtx.Err() == nil {
		t.Error("the provider's exec was not cancelled")
	}
	if held := svc.ExecsHeld("sandbox1"); held != 0 {
		t.Errorf("the service holds %d execs after the refusal, want none", held)
	}
}

// A provider that ignores the cancel keeps its hidden exec held until it ends, so a stop still finds it.
func TestALaunchThatIgnoresItsCancelStaysHeldUntilItEnds(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) {
		cfg.ExecStartBudget, cfg.ExecCleanupGrace = 20*time.Millisecond, 20*time.Millisecond
	})
	release := make(chan struct{})
	l.provider.serve = func(models.ExecSpec) (models.ExitStatus, error) {
		<-release
		return models.ExitStatus{}, nil
	}

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "60"}})

	var timeout *sandbox.SubstrateTimeoutError
	if !errors.As(err, &timeout) {
		t.Fatalf("CreateExec returned %v, want a substrate timeout", err)
	}
	if held := svc.ExecsHeld("sandbox1"); held != 1 {
		t.Errorf("the service holds %d execs while the command runs on, want 1", held)
	}
	if listed := waitForExecCount(t, svc, "sandbox1", 0); listed != 0 {
		t.Errorf("%d execs are listed, want the refused one hidden", listed)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for svc.ExecsHeld("sandbox1") != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if held := svc.ExecsHeld("sandbox1"); held != 0 {
		t.Errorf("the service holds %d execs after the command ended, want none", held)
	}
}

// A client that goes before the launch is decided never lifts its budget, so an unconfirmed command is still cancelled.
func TestADisconnectedCreateKeepsTheLaunchBudget(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecStartBudget = 500 * time.Millisecond })
	l.provider.execNoPID = true
	l.provider.execBegan = make(chan struct{})
	l.provider.execWaits = make(chan struct{})

	ctx, cancel := context.WithCancel(t.Context())
	created := make(chan error, 1)
	go func() {
		_, err := svc.CreateExec(ctx, "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "60"}})
		created <- err
	}()
	<-l.provider.execBegan
	cancel()
	if err := <-created; !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateExec returned %v, want the client's own cancel", err)
	}

	select {
	case <-l.provider.execCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the provider's exec was never cancelled after its launch budget")
	}
}

// A client that goes after the launch leaves the command running.
func TestADisconnectAfterTheLaunchLeavesTheCommandRunning(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecStartBudget = 20 * time.Millisecond })
	l.provider.execPID = 7
	l.provider.execBegan = make(chan struct{})
	l.provider.execWaits = make(chan struct{})
	t.Cleanup(func() { close(l.provider.execWaits) })

	ctx, cancel := context.WithCancel(t.Context())
	if _, err := svc.CreateExec(ctx, "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "60"}}); err != nil {
		t.Fatalf("CreateExec: %v", err)
	}
	cancel()
	<-l.provider.execBegan

	time.Sleep(100 * time.Millisecond)
	if err := l.provider.execCtx.Err(); err != nil {
		t.Errorf("the launched command's context ended with %v, want it running", err)
	}
}

// A substrate that refuses a command inside a pause writes its own words to the guest's stderr, and the pause text is the whole answer (SHARD-486).
func TestAPauseRefusalDropsTheSubstratesRawWords(t *testing.T) {
	sb := running()
	sb.Pausing = true
	svc, l := newService(t, &recorder{}, sb)
	l.provider.status = alive(42)
	l.provider.execNoPID = true
	l.provider.execErrOut = "cannot exec in a paused container\n"
	l.provider.execErr = errors.New("cannot exec in a paused container")

	_, out, errOut, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}, "")
	if err == nil || err.Error() != "sandbox sandbox1 is paused: resume it with shard resume sandbox1" {
		t.Fatalf("Exec inside a pause returned %v, want the pause text", err)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("the client saw stdout %q and stderr %q, want the substrate's raw words dropped", out, errOut)
	}
}

// The attach names the exec to the client before it replays anything, so a resize reaches the pty by it.
func TestAttachNamesTheExecBeforeTheReplay(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	var named string
	streams := sandbox.Streams{Started: func(execID string) error {
		named = execID

		return nil
	}}

	if _, err := attach(t, svc, "sandbox1", exec.ID, streams); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if named != exec.ID {
		t.Fatalf("the exec was named %q, want %s", named, exec.ID)
	}
	if l.provider.execID != "sandbox1" {
		t.Errorf("the provider was given id %q, want sandbox1", l.provider.execID)
	}
}

// A client that cannot be answered ends its own attach, and the command it left runs on regardless.
func TestAttachEndsWhenTheClientCannotBeAnswered(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})
	l.provider.execExit = models.ExitStatus{Code: 9}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	streams := sandbox.Streams{Started: func(string) error { return errors.New("the client is gone") }}
	if _, err := attach(t, svc, "sandbox1", exec.ID, streams); err == nil {
		t.Fatal("the attach answered a client that had gone")
	}

	got, err := svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec: %v", err)
	}
	if got.State != models.ExecRunning {
		t.Errorf("the command is %q after the client left, want running", got.State)
	}

	close(l.provider.execWaits)

	done, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("WaitExec: %v", err)
	}
	if done.ExitStatus == nil || done.ExitStatus.Code != 9 {
		t.Errorf("the command ended with %+v, want code 9", done.ExitStatus)
	}
}

// A client that drops leaves the command running, and the next attach replays the output and the exit.
func TestAttachReplaysAfterADropAndReturnsTheExit(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})
	l.provider.execOut = "live\n"
	l.provider.execExit = models.ExitStatus{Code: 4}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	out1 := &notifyWriter{wrote: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := svc.Attach(ctx1, "sandbox1", exec.ID, sandbox.Streams{Stdout: out1})
		first <- err
	}()

	<-out1.wrote
	cancel1()

	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("the dropped attach returned %v, want a cancelled context", err)
	}

	got, err := svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec: %v", err)
	}
	if got.State != models.ExecRunning {
		t.Errorf("the command is %q after the client dropped, want running", got.State)
	}

	var out2 bytes.Buffer
	second := make(chan error, 1)
	status := make(chan models.ExitStatus, 1)
	go func() {
		attached, err := svc.Attach(t.Context(), "sandbox1", exec.ID, sandbox.Streams{Stdout: &out2})
		status <- attached.Exit
		second <- err
	}()

	close(l.provider.execWaits)

	if err := <-second; err != nil {
		t.Fatalf("the re-attach returned %v", err)
	}
	if exit := <-status; exit.Code != 4 {
		t.Errorf("the re-attach answered code %d, want 4", exit.Code)
	}
	if out2.String() != "live\n" {
		t.Errorf("the re-attach replayed %q, want live", out2.String())
	}
}

func TestGetExecAnswersTheRecordThenTheExit(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})
	l.provider.execExit = models.ExitStatus{Code: 2}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	got, err := svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec: %v", err)
	}
	if got.State != models.ExecRunning || got.ExitStatus != nil {
		t.Errorf("the running exec is %+v, want running with no exit", got)
	}

	close(l.provider.execWaits)

	if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("WaitExec: %v", err)
	}

	got, err = svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec after the end: %v", err)
	}
	if got.State != models.ExecExited || got.ExitStatus == nil || got.ExitStatus.Code != 2 {
		t.Errorf("the ended exec is %+v, want exited with code 2", got)
	}
}

func TestGetExecRefusesAnExecNobodyCreated(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())

	if _, err := svc.GetExec(t.Context(), "sandbox1", "1a2b3c4d5e6f7a8b"); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Fatalf("GetExec returned %v, want an exec that is not found", err)
	}
}

func TestListExecsAnswersEverySandboxExec(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())

	first, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}
	second, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	execs, err := svc.ListExecs(t.Context(), "sandbox1")
	if err != nil {
		t.Fatalf("ListExecs: %v", err)
	}
	if len(execs) != 2 {
		t.Fatalf("the list holds %d execs, want 2", len(execs))
	}
	if !slices.IsSortedFunc(execs, func(a, b models.Exec) int { return strings.Compare(a.ID, b.ID) }) {
		t.Errorf("the list is not sorted by id: %v", execs)
	}

	ids := []string{execs[0].ID, execs[1].ID}
	if !slices.Contains(ids, first.ID) || !slices.Contains(ids, second.ID) {
		t.Errorf("the list %v is missing one of %s and %s", ids, first.ID, second.ID)
	}
}

func TestListExecsRefusesASandboxTheRecordDoesNotHold(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.repo.missing = true

	if _, err := svc.ListExecs(t.Context(), "sandbox1"); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Fatalf("ListExecs returned %v, want a sandbox that is not found", err)
	}
}

// A kill waits for the pid the provider reported, then signals it, and the default signal is TERM.
func TestKillExecSignalsTheRunningCommand(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.signaled = make(chan struct{})
	l.provider.execPID = 4242
	l.provider.execExit = models.ExitStatus{Code: 143}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	if err := svc.KillExec(t.Context(), "sandbox1", exec.ID, ""); err != nil {
		t.Fatalf("KillExec: %v", err)
	}

	done, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("WaitExec: %v", err)
	}
	if done.ExitStatus == nil || done.ExitStatus.Code != 143 {
		t.Errorf("the killed command ended with %+v, want code 143", done.ExitStatus)
	}
	if l.provider.signalGot != "TERM" {
		t.Errorf("the provider was sent %q, want TERM", l.provider.signalGot)
	}
	if l.provider.signalPID != 4242 {
		t.Errorf("the provider signalled pid %d, want 4242", l.provider.signalPID)
	}
}

func TestKillExecRefusesAnExecThatHasExited(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("WaitExec: %v", err)
	}

	err = svc.KillExec(t.Context(), "sandbox1", exec.ID, "TERM")

	var exited *sandbox.ExecExitedError
	if !errors.As(err, &exited) || exited.ID != exec.ID {
		t.Errorf("the kill of an ended exec returned %v, want the exec named as exited", err)
	}
}

func TestKillExecRefusesAnEndedHandleWhileAChildHoldsOutput(t *testing.T) {
	for _, cause := range []error{os.ErrProcessDone, syscall.ESRCH} {
		t.Run(cause.Error(), func(t *testing.T) {
			svc, l := newService(t, &recorder{}, running())
			child := exec.Command("sleep", "60")
			l.provider.signalErr = fmt.Errorf("the provider handle ended: %w", cause)
			l.provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
				child.Stdout = spec.Stdout
				if err := child.Start(); err != nil {
					return models.ExitStatus{}, err
				}
				spec.Report(7)
				return models.ExitStatus{Code: 0}, nil
			}
			record, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Error(err)
				}
				var exit *exec.ExitError
				if err := child.Wait(); err != nil && !errors.As(err, &exit) {
					t.Error(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := svc.WaitExec(ctx, "sandbox1", record.ID); err != nil {
					t.Error(err)
				}
			})
			current, err := svc.GetExec(t.Context(), "sandbox1", record.ID)
			if err != nil {
				t.Fatal(err)
			}
			if current.State != models.ExecRunning {
				t.Fatalf("the held output marked the exec %s, want running", current.State)
			}
			err = svc.KillExec(t.Context(), "sandbox1", record.ID, "KILL")
			var exited *sandbox.ExecExitedError
			if !errors.As(err, &exited) || exited.ID != record.ID {
				t.Fatalf("the ended handle returned %v, want the public exec ID", err)
			}
			if err := child.Process.Signal(syscall.Signal(0)); err != nil {
				t.Fatalf("the child that held output received the signal: %v", err)
			}
		})
	}
}

func TestKillExecRefusesAnUnknownSignal(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	err = svc.KillExec(t.Context(), "sandbox1", exec.ID, "HUP")
	if err == nil || !strings.Contains(err.Error(), "TERM or KILL") {
		t.Fatalf("the kill with an unknown signal returned %v, want a refusal", err)
	}
	if slices.Contains(r.snapshot(), "provider.Signal") {
		t.Error("an unknown signal still reached the provider")
	}

	close(l.provider.execWaits)
}

func TestDeleteExecRefusesAnExecStillRunning(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	err = svc.DeleteExec(t.Context(), "sandbox1", exec.ID)

	var runningErr *sandbox.ExecRunningError
	if !errors.As(err, &runningErr) || runningErr.ID != exec.ID {
		t.Errorf("the delete of a running exec returned %v, want the exec named as running", err)
	}

	close(l.provider.execWaits)
}

func TestDeleteExecForgetsAnExecThatHasEnded(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("WaitExec: %v", err)
	}

	if err := svc.DeleteExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("DeleteExec: %v", err)
	}

	if _, err := svc.GetExec(t.Context(), "sandbox1", exec.ID); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Errorf("a get after the delete returned %v, want an exec that is not found", err)
	}
}

// The daemon keeps only the last execBufferCap bytes, and a replay that lost bytes is marked truncated.
func TestExecKeepsTheLastBytesAndMarksItTruncated(t *testing.T) {
	const cap = 8 << 20

	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execOut = strings.Repeat("a", cap+(1<<20))

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	// The command ends first, so the buffer holds only its evicted tail and an attach replays that.
	if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("WaitExec: %v", err)
	}

	var out bytes.Buffer
	if _, err := svc.Attach(t.Context(), "sandbox1", exec.ID, sandbox.Streams{Stdout: &out}); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	if out.Len() > cap {
		t.Errorf("the replay is %d bytes, want no more than the %d byte cap", out.Len(), cap)
	}
	if out.Len() <= cap-(1<<20) {
		t.Errorf("the replay is %d bytes, want the buffer kept close to its %d byte cap", out.Len(), cap)
	}

	got, err := svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec: %v", err)
	}
	if !got.Truncated {
		t.Error("the record is not marked truncated, and the replay lost its oldest bytes")
	}
	if got.LostBytes != int64(cap+(1<<20)-out.Len()) {
		t.Errorf("the record says %d bytes lost, want the %d no client took", got.LostBytes, cap+(1<<20)-out.Len())
	}
}

// A create that says a client attaches next holds the output for it, so a command that writes more than
// the buffer holds still reaches that client byte for byte.
func TestExecHoldsTheOutputForTheAttachThatFollows(t *testing.T) {
	const cap = 8 << 20

	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execOut = strings.Repeat("0123456789abcdef", (cap+(1<<20))/16)

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"cat", "big"}, Attach: true})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	var out bytes.Buffer
	attached, err := svc.Attach(t.Context(), "sandbox1", exec.ID, sandbox.Streams{Stdout: &out})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	if out.String() != l.provider.execOut {
		t.Errorf("the attach got %d bytes, want all %d the command wrote, byte for byte", out.Len(), len(l.provider.execOut))
	}
	if attached.LostBytes != 0 {
		t.Errorf("the attach reports %d bytes lost, want none", attached.LostBytes)
	}
}

// A command with stdin reads nothing until a client attaches and types, then ends the input.
func TestExecStdinReachesTheCommandOnlyThroughAnAttach(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execExit = models.ExitStatus{Code: 5}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"cat"}, Stdin: true})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	got, err := svc.GetExec(t.Context(), "sandbox1", exec.ID)
	if err != nil {
		t.Fatalf("GetExec: %v", err)
	}
	if got.State != models.ExecRunning {
		t.Errorf("the command is %q with no client attached, want running on a stdin it cannot read yet", got.State)
	}

	streams := sandbox.Streams{Stdin: strings.NewReader("hi\n"), Stdout: io.Discard}
	attached, err := svc.Attach(t.Context(), "sandbox1", exec.ID, streams)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if status := attached.Exit; status.Code != 5 {
		t.Errorf("the command ended with code %d, want 5", status.Code)
	}
	if l.provider.execInput != "hi\n" {
		t.Errorf("the command read %q, want hi", l.provider.execInput)
	}
}

// A resize of an exec nobody created, and of one that runs on pipes, is a resize of nothing. A real
// terminal needs Linux, so the resize of a running terminal is proven in the integration suite.
func TestResizeExecRefusesAnExecWithNoTerminal(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})

	if err := svc.ResizeExec(t.Context(), "sandbox1", "1a2b3c4d5e6f7a8b", sandbox.TerminalSize{Rows: 24, Cols: 80}); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Fatalf("ResizeExec of an unknown exec returned %v, want an exec that is not found", err)
	}

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	if err := svc.ResizeExec(t.Context(), "sandbox1", exec.ID, sandbox.TerminalSize{Rows: 24, Cols: 80}); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Errorf("ResizeExec of a pipe exec returned %v, want an exec with no terminal", err)
	}

	close(l.provider.execWaits)
}

// A stop takes the sandbox's execs with it, so a get after the stop finds nothing.
func TestStopForgetsTheSandboxExecs(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, running())
	l.provider.execWaits = make(chan struct{})

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}

	if _, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{}); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if _, err := svc.GetExec(t.Context(), "sandbox1", exec.ID); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Errorf("a get after the stop returned %v, want an exec that is not found", err)
	}
}

// runExecToItsEnd creates one exec and waits for its exit, so a test changes the substrate under no running command.
func runExecToItsEnd(t *testing.T, svc *sandbox.Service) {
	t.Helper()

	exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}
	if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
		t.Fatalf("WaitExec: %v", err)
	}
}

// rm --force of a paused sandbox drops its execs, or their buffers stay in the daemon for good (SHARD-362); a plain rm refuses it (SHARD-281).
func TestRemoveOfAPausedSandboxForgetsItsExecs(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	runExecToItsEnd(t, svc)

	if _, err := svc.Pause(t.Context(), "sandbox1"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	// runsc deletes the sandbox once its checkpoint is written.
	l.provider.status = gone()

	if err := svc.Remove(t.Context(), "sandbox1", true); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if held := svc.ExecsHeld("sandbox1"); held != 0 {
		t.Errorf("the daemon still holds %d execs of the removed sandbox, want none", held)
	}
}

// rm of a dead sandbox runs no stop, so it drops the execs itself or their buffers stay in the daemon for good (SHARD-362).
func TestRemoveOfADeadSandboxForgetsItsExecs(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	runExecToItsEnd(t, svc)
	l.provider.status = gone()

	if err := svc.Remove(t.Context(), "sandbox1", false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if held := svc.ExecsHeld("sandbox1"); held != 0 {
		t.Errorf("the daemon still holds %d execs of the removed sandbox, want none", held)
	}
}

// A sandbox that died or that the host killed for its memory takes its execs with it, as a stop does (SHARD-362).
func TestLivenessForgetsTheExecsOfASandboxThatEnded(t *testing.T) {
	cases := []struct {
		name   string
		sb     models.Sandbox
		status models.Status
	}{
		{"died", running(), gone()},
		{"oom killed", running(), oomKilled()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lab := newLivenessLab(t, tc.sb, alive(42))
			runExecToItsEnd(t, lab.svc)
			lab.l.provider.status = tc.status

			if err := lab.tick(t, tc.sb); err != nil {
				t.Fatalf("Liveness: %v", err)
			}
			if held := lab.svc.ExecsHeld("sandbox1"); held != 0 {
				t.Errorf("the daemon still holds %d execs of the sandbox that ended, want none", held)
			}
		})
	}
}

// A sandbox that runs many execs does not grow without a bound, even when no later create runs. The cap
// runs when each exec exits, so retention settles at the cap on its own and the oldest answers not-found.
func TestManyExecsEvictTheOldestNotTheNewest(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())

	const runs = 100
	ids := make([]string, 0, runs)
	for i := range runs {
		exec, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})
		if err != nil {
			t.Fatalf("CreateExec %d: %v", i, err)
		}
		if _, err := svc.WaitExec(t.Context(), "sandbox1", exec.ID); err != nil {
			t.Fatalf("WaitExec %d: %v", i, err)
		}
		ids = append(ids, exec.ID)
	}

	// The cap runs in each exec's own goroutine as it exits, so retention settles a moment after the waits.
	held := waitForExecCount(t, svc, "sandbox1", sandbox.ExitedExecCap)
	if held != sandbox.ExitedExecCap {
		t.Errorf("the sandbox holds %d of the %d runs, want the cap %d", held, runs, sandbox.ExitedExecCap)
	}

	// The oldest run is evicted and answers not-found, the newest is kept: eviction drops the oldest.
	if _, err := svc.GetExec(t.Context(), "sandbox1", ids[0]); !errors.Is(err, sandboxstate.ErrNotFound) {
		t.Errorf("the oldest exec answered %v, want not found after eviction", err)
	}
	if _, err := svc.GetExec(t.Context(), "sandbox1", ids[runs-1]); err != nil {
		t.Errorf("the newest exec answered %v, want it kept", err)
	}
}

// waitForExecCount polls until the sandbox holds want execs, or the deadline passes, and answers the last count.
func waitForExecCount(t *testing.T, svc *sandbox.Service, ref string, want int) int {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for {
		list, err := svc.ListExecs(t.Context(), ref)
		if err != nil {
			t.Fatalf("ListExecs: %v", err)
		}
		if len(list) == want || time.Now().After(deadline) {
			return len(list)
		}

		time.Sleep(time.Millisecond)
	}
}

// A sandbox runs at most MaxRunningExecsPerSandbox execs at once, and the one past it never reaches the substrate (SHARD-550).
func TestAnExecPastTheSandboxBoundIsRefusedBeforeItStarts(t *testing.T) {
	r := &recorder{}
	sb := running()
	sb.Name = "web"
	svc, l := newService(t, r, sb)
	l.provider.execWaits = make(chan struct{})
	holdRunningExecs(t, svc, sandbox.MaxRunningExecsPerSandbox)

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}})

	var limit *sandbox.ExecLimitError
	if !errors.As(err, &limit) || limit.Daemon || limit.Limit != sandbox.MaxRunningExecsPerSandbox || limit.Sandbox != "web" {
		t.Fatalf("the create past the bound returned %v, want the exec limit of the sandbox by its name", err)
	}
	if launched := callsTo(r, "provider.Exec"); launched != sandbox.MaxRunningExecsPerSandbox {
		t.Errorf("the substrate ran %d execs, want %d and none for the refused create", launched, sandbox.MaxRunningExecsPerSandbox)
	}

	close(l.provider.execWaits)
	waitForRunningExecs(t, svc, 0)
	if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}); err != nil {
		t.Errorf("a create once the commands ended returned %v, want it admitted", err)
	}
}

// The daemon runs at most MaxRunningExecs execs across all sandboxes, so a sandbox under its own bound is still refused (SHARD-550).
func TestAnExecPastTheDaemonBoundIsRefused(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())
	for i := range sandbox.MaxRunningExecs {
		if err := svc.AdmitExec(fmt.Sprintf("other%d", i/sandbox.MaxRunningExecsPerSandbox)); err != nil {
			t.Fatalf("AdmitExec %d: %v", i, err)
		}
	}

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})

	var limit *sandbox.ExecLimitError
	if !errors.As(err, &limit) || !limit.Daemon || limit.Limit != sandbox.MaxRunningExecs {
		t.Fatalf("the create past the daemon bound returned %v, want the daemon's exec limit", err)
	}
	if launched := callsTo(r, "provider.Exec"); launched != 0 {
		t.Errorf("the substrate ran %d execs, want none for the refused create", launched)
	}

	svc.ReleaseExec("other0")
	if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}}); err != nil {
		t.Errorf("a create once a slot freed returned %v, want it admitted", err)
	}
}

// A stop ends every running exec of the sandbox, so their slots free with them (SHARD-550).
func TestStopFreesTheRunningExecSlots(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.execWaits = make(chan struct{})
	holdRunningExecs(t, svc, sandbox.MaxRunningExecsPerSandbox)

	if _, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{}); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	waitForRunningExecs(t, svc, 0)
}

// A create whose command never launches frees its slot, so failed launches never fill the bound (SHARD-550).
func TestAFailedLaunchFreesItsExecSlot(t *testing.T) {
	cases := []struct {
		name    string
		tune    func(*sandbox.Config)
		arrange func(*fakeProvider)
	}{
		{"never started", func(*sandbox.Config) {}, func(p *fakeProvider) {
			p.execNoPID = true
			p.execErr = &models.CommandNotStartedError{Sandbox: "sandbox1", Reason: "no such file or directory", Code: 127}
		}},
		{"past its budget", func(cfg *sandbox.Config) { cfg.ExecStartBudget = 20 * time.Millisecond }, func(p *fakeProvider) {
			p.execNoPID = true
			p.execWaits = make(chan struct{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, l := newService(t, &recorder{}, running(), tc.tune)
			tc.arrange(l.provider)

			if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"/bin/nope"}}); err == nil {
				t.Fatal("CreateExec admitted a command that never launched")
			}

			waitForRunningExecs(t, svc, 0)
		})
	}
}

// holdRunningExecs creates n execs in sandbox1 whose commands run until the test releases them.
func holdRunningExecs(t *testing.T, svc *sandbox.Service, n int) {
	t.Helper()

	for i := range n {
		if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"sleep", "600"}}); err != nil {
			t.Fatalf("CreateExec %d: %v", i, err)
		}
	}
}

// waitForRunningExecs polls until sandbox1, the one sandbox the test runs execs in, holds want running slots, as each frees in its exec's goroutine.
func waitForRunningExecs(t *testing.T, svc *sandbox.Service, want int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for {
		held, all := svc.RunningExecs("sandbox1")
		if held == want && all == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandbox1 holds %d running exec slots and the daemon %d, want %d", held, all, want)
		}

		time.Sleep(time.Millisecond)
	}
}

// callsTo counts the calls the recorder saw to one name.
func callsTo(r *recorder, name string) int {
	calls := 0
	for _, call := range r.snapshot() {
		if call == name {
			calls++
		}
	}

	return calls
}

// A failed sandbox accepts only a delete of the sandbox itself, so every exec verb answers
// sandbox_failed. The guard runs before the exec lookup, so a made-up exec id still gets refused.
func TestExecVerbsRefuseAFailedSandbox(t *testing.T) {
	sb := running()
	sb.State = models.StateFailed
	sb.FailedReason = "the image pull failed"
	svc, _ := newService(t, &recorder{}, sb)

	var size sandbox.TerminalSize
	var streams sandbox.Streams
	verbs := map[string]func() error{
		"GetExec":    func() error { _, err := svc.GetExec(t.Context(), "sandbox1", "exec1"); return err },
		"WaitExec":   func() error { _, err := svc.WaitExec(t.Context(), "sandbox1", "exec1"); return err },
		"ListExecs":  func() error { _, err := svc.ListExecs(t.Context(), "sandbox1"); return err },
		"KillExec":   func() error { return svc.KillExec(t.Context(), "sandbox1", "exec1", "TERM") },
		"DeleteExec": func() error { return svc.DeleteExec(t.Context(), "sandbox1", "exec1") },
		"ResizeExec": func() error { return svc.ResizeExec(t.Context(), "sandbox1", "exec1", size) },
		"Attach":     func() error { _, err := svc.Attach(t.Context(), "sandbox1", "exec1", streams); return err },
	}

	for name, call := range verbs {
		var refused *sandbox.StateError
		if err := call(); !errors.As(err, &refused) || refused.Code != models.CodeSandboxFailed {
			t.Errorf("%s of a failed sandbox = %v, want %s", name, err, models.CodeSandboxFailed)
		}
	}
}

// A create past the bound is refused before the readiness probe, which on gVisor and runc runs a runtime process per call.
func TestAnExecPastTheBoundProbesNothing(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())
	for range sandbox.MaxRunningExecsPerSandbox {
		if err := svc.AdmitExec("sandbox1"); err != nil {
			t.Fatal(err)
		}
	}
	probes := callsTo(r, "provider.Status")

	_, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"true"}})

	var limit *sandbox.ExecLimitError
	if !errors.As(err, &limit) {
		t.Fatalf("the create past the bound returned %v, want the exec limit", err)
	}
	if got := callsTo(r, "provider.Status"); got != probes {
		t.Errorf("the refused create probed the runtime %d times, want none", got-probes)
	}
}

// File operations have their own pool, so execs that fill theirs never hold up a stat.
func TestAStatRunsWhileExecsFillTheirBound(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())
	for range sandbox.MaxRunningExecsPerSandbox {
		if err := svc.AdmitExec("sandbox1"); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err := svc.StatFile(ctx, "sandbox1", "/etc/hostname")

	if _, limited := errors.AsType[*sandbox.ExecLimitError](err); limited {
		t.Fatalf("a stat with every exec slot taken was refused: %v", err)
	}
	if callsTo(r, "provider.Exec") == 0 {
		t.Error("the stat never reached the substrate")
	}
}

// A write past the file pool is refused before it reaches the substrate.
func TestAFileWritePastTheBoundIsRefused(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())
	for range sandbox.MaxRunningExecsPerSandbox {
		if err := svc.AdmitFile("sandbox1"); err != nil {
			t.Fatal(err)
		}
	}

	err := svc.WriteFile(t.Context(), "sandbox1", sandbox.FileWrite{Path: "/tmp/x", Size: 1}, strings.NewReader("x"))

	limit, ok := errors.AsType[*sandbox.ExecLimitError](err)
	if !ok || !limit.Files {
		t.Fatalf("a write past the file bound returned %v, want the file operations limit", err)
	}
	if got := callsTo(r, "provider.Exec"); got != 0 {
		t.Errorf("the refused write reached the substrate %d times", got)
	}
}

// A stat past the file pool waits for a slot instead of answering 429, which an older client reads as a missing path.
func TestAStatPastTheBoundWaitsForASlot(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, running())
	for range sandbox.MaxRunningExecsPerSandbox {
		if err := svc.AdmitFile("sandbox1"); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	statted := make(chan error, 1)
	go func() {
		_, err := svc.StatFile(ctx, "sandbox1", "/etc/hostname")
		statted <- err
	}()

	select {
	case err := <-statted:
		t.Fatalf("the stat past the bound returned %v before a slot freed, want it to wait", err)
	case <-time.After(100 * time.Millisecond):
	}
	if got := callsTo(r, "provider.Exec"); got != 0 {
		t.Fatalf("the waiting stat reached the substrate %d times", got)
	}

	svc.ReleaseFile("sandbox1")
	deadline := time.Now().Add(3 * time.Second)
	for callsTo(r, "provider.Exec") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the stat never ran once a slot freed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-statted; err != nil {
		if _, limited := errors.AsType[*sandbox.ExecLimitError](err); limited {
			t.Fatalf("the stat answered the limit: %v", err)
		}
	}
}

// An operator's caps replace the defaults.
func TestTheExecCapsTakeTheConfiguredValues(t *testing.T) {
	svc, _ := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.MaxExecsPerSandbox, cfg.MaxExecs = 2, 3 })
	for range 2 {
		if err := svc.AdmitExec("sandbox1"); err != nil {
			t.Fatal(err)
		}
	}
	var limit *sandbox.ExecLimitError
	if err := svc.AdmitExec("sandbox1"); !errors.As(err, &limit) || limit.Limit != 2 || limit.Daemon {
		t.Fatalf("a third exec in the sandbox returned %v, want its limit of 2", err)
	}
	if err := svc.AdmitExec("other"); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdmitExec("other2"); !errors.As(err, &limit) || limit.Limit != 3 || !limit.Daemon {
		t.Fatalf("a fourth exec in all returned %v, want the daemon's limit of 3", err)
	}
}

// Exited execs keep their output for a replay, but past the budget the oldest is dropped as if deleted, so finished commands cannot hold the daemon's memory.
// An exec created to be attached keeps its output for that first attach even past the budget, so create then attach never meets a 404.
func TestACompletedExecOutlivesTheBudgetUntilItsFirstAttach(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecOutputBudget = 1 })
	l.provider.execOut = strings.Repeat("o", 10)

	first, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo"}, Attach: true})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}
	waitForRunningExecs(t, svc, 0)
	// A second exit runs the budget again with the first still unattached.
	if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo"}}); err != nil {
		t.Fatalf("CreateExec: %v", err)
	}
	waitForRunningExecs(t, svc, 0)

	var out bytes.Buffer
	if _, err := attach(t, svc, "sandbox1", first.ID, sandbox.Streams{Stdout: &out}); err != nil {
		t.Fatalf("the first attach to a completed exec failed: %v", err)
	}
	if out.String() != strings.Repeat("o", 10) {
		t.Errorf("the first attach read %q, want the whole output", out.String())
	}
}

// A process the command left behind that holds the output quietly cannot keep the exec open, and the cut is told on stderr.
func TestAHeldOutputIsCutAndTheCutIsReported(t *testing.T) {
	svc, l := newService(t, &recorder{}, running())
	l.provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
		spec.Report(42)
		fd, err := syscall.Dup(int(spec.Stderr.Fd()))
		if err != nil {
			return models.ExitStatus{}, err
		}
		held := os.NewFile(uintptr(fd), "held")
		t.Cleanup(func() { held.Close() })
		_, err = spec.Stdout.WriteString("done\n")

		return models.ExitStatus{}, err
	}

	exit, out, errOut, err := execOf(t, l, svc, "sandbox1", sandbox.ExecRequest{Command: []string{"sh"}, Attach: true}, "")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if exit.Code != 0 || out.String() != "done\n" {
		t.Errorf("the exec ended %+v with %q, want 0 and its output", exit, out.String())
	}
	if !strings.Contains(errOut.String(), "output cut") {
		t.Errorf("stderr reads %q, want the cut named", errOut.String())
	}
}

func TestExitedExecsPastTheOutputBudgetDropTheOldest(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecOutputBudget = 25 })
	l.provider.execOut = strings.Repeat("o", 10)

	var ids []string
	for range 4 {
		ex, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo"}})
		if err != nil {
			t.Fatalf("CreateExec: %v", err)
		}
		ids = append(ids, ex.ID)
		waitForRunningExecs(t, svc, 0)
	}
	if got := waitForExecCount(t, svc, "sandbox1", 2); got != 2 {
		t.Fatalf("the sandbox keeps %d exited execs of 10 bytes each under a 25 byte budget, want 2", got)
	}
	list, err := svc.ListExecs(t.Context(), "sandbox1")
	if err != nil {
		t.Fatal(err)
	}
	for _, ex := range list {
		if ex.ID == ids[0] || ex.ID == ids[1] {
			t.Errorf("exec %s, one of the two oldest, outlived the budget", ex.ID)
		}
	}
}

// Once the first attach has read the output, the budget runs again with no other exec to start it.
func TestAnAwaitedExecPastTheBudgetGoesOnceItsFirstAttachEnds(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecOutputBudget = 1 })
	l.provider.execOut = strings.Repeat("o", 10)

	ex, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo"}, Attach: true})
	if err != nil {
		t.Fatalf("CreateExec: %v", err)
	}
	waitForRunningExecs(t, svc, 0)
	var out bytes.Buffer
	if _, err := attach(t, svc, "sandbox1", ex.ID, sandbox.Streams{Stdout: &out}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if out.String() != strings.Repeat("o", 10) {
		t.Errorf("the first attach read %q, want the whole output", out.String())
	}

	if got := waitForExecCount(t, svc, "sandbox1", 0); got != 0 {
		t.Errorf("the sandbox keeps %d exited execs past a 1 byte budget after the first attach, want 0", got)
	}
}

// An awaited exec nobody attaches to keeps its output only for the handoff, then the budget drops it on its own, on
// the pipe path and the terminal path alike.
func TestAnAwaitedExecPastTheBudgetGoesWhenTheHandoffEnds(t *testing.T) {
	for _, tty := range []bool{false, true} {
		t.Run(fmt.Sprintf("tty=%v", tty), func(t *testing.T) {
			svc, l := newService(t, &recorder{}, running(), func(cfg *sandbox.Config) { cfg.ExecOutputBudget = 1 })
			svc.SetExecHandoff(50 * time.Millisecond)
			l.provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
				spec.Report(42)
				_, err := spec.Stdout.WriteString(strings.Repeat("o", 10))
				// A macOS pty drops what the master has not read when the replica closes, so the copier gets a moment first.
				time.Sleep(20 * time.Millisecond)

				return models.ExitStatus{}, err
			}

			if _, err := svc.CreateExec(t.Context(), "sandbox1", sandbox.ExecRequest{Command: []string{"echo"}, Attach: true, TTY: tty}); err != nil {
				t.Fatalf("CreateExec: %v", err)
			}
			waitForRunningExecs(t, svc, 0)

			if got := waitForExecCount(t, svc, "sandbox1", 0); got != 0 {
				t.Errorf("the sandbox keeps %d exited execs past a 1 byte budget after the handoff, want 0", got)
			}
		})
	}
}
