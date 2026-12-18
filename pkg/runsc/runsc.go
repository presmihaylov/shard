// Package runsc drives the runsc binary. It knows the flags, the subcommands and the state JSON,
// and nothing about sandboxes: no Docker and no containerd, because gVisor checkpoint and restore
// is unreachable through the containerd shim (containerd#12280).
package runsc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/presmihaylov/shard/pkg/launch"
	"github.com/presmihaylov/shard/pkg/termrelay"
)

// ErrNotFound is what a verb aimed at a container runsc does not hold returns. Match it with errors.Is.
var ErrNotFound = errors.New("no such container")

// ErrNotRunning is what a kill of an already dead sandbox returns, which a stop must not treat as a failure.
var ErrNotRunning = errors.New("the sandbox is not running")

// ErrUnreachable is what a verb returns when a cut-paused sentry's control server refuses the dial, so only a kill of its pids ends it.
var ErrUnreachable = errors.New("the sandbox control server is unreachable")

// runsc reports every missing container through the same load failure, so its text is the only signal.
// waitDelay bounds how long a cancelled call waits for the output pipes after the kill signal.
const waitDelay = 2 * time.Second

// pidPoll is how often reportPID looks for the pid file the guest process writes as it forks.
const pidPoll = 10 * time.Millisecond

// diagnosticTail bounds what a failed create quotes back, because the guest shares that file with it.
const diagnosticTail = 4 << 10

// recordGrace bounds the read of a terminal relay's record once runsc ended, since a lost wait can leave the relay holding its pipe.
const recordGrace = time.Second

// signalBudget bounds the signal a cancelled exec sends into the sandbox, which runs off its own context.
const signalBudget = 5 * time.Second

// settleGrace is how long a create or restore runs on after its caller gives up, because a kill before runsc saves its state orphans the sandbox.
const settleGrace = 30 * time.Second

const (
	notRunningMessage = "sandbox is not running"
	// A wedged sentry's control server refuses the socket, so runsc reports the OS error for the dial.
	controlRefusedMessage = "connection refused"
	// The kernel gives runsc EACCES for a file it may not execute and ENOENT for everything else,
	// a missing interpreter of a script included, which is what a shell answers 126 and 127 for.
	notExecutableMessage = "permission denied"
	// runsc checks the exec's cwd inside the sandbox before it looks the command up.
	workDirMessage = "initial working directory"
	// runsc wraps a refusal in the call that hit it, and only the innermost part of that says why.
	innermostMessage = "failed to "
)

// runsc release-20261214.0 quotes the id in this message, and older releases name none.
var notFoundPattern = regexp.MustCompile(`loading container(?: "[^"]*")?: file does not exist`)

// Status is the container status runsc reports. It is the OCI set, and stopped is the terminal one.
type Status string

const (
	StatusCreating Status = "creating"
	StatusCreated  Status = "created"
	StatusRunning  Status = "running"
	StatusPaused   Status = "paused"
	StatusStopped  Status = "stopped"
)

// State is what runsc state prints. PID is -1 once the container is stopped.
type State struct {
	ID     string `json:"id"`
	Status Status `json:"status"`
	PID    int    `json:"pid"`
	Bundle string `json:"bundle"`
}

// Runner runs one runsc root. Every container under it is reachable from any shard process, so
// nothing here is held in memory between commands.
type Runner struct {
	binary string
	// executable is the binary resolved the way /proc/<pid>/exe names it, so a process can be proved to be this runsc.
	executable string
	root       string
	network    string
	execDir    string
	settle     time.Duration
}

// Option configures a Runner.
type Option func(*Runner)

// WithBinary points at a runsc other than the one on PATH.
func WithBinary(path string) Option {
	return func(r *Runner) { r.binary = path }
}

// WithExecDir keeps each exec's scratch under dir, off the runsc root that runsc scans, so a restarted daemon can sweep it.
func WithExecDir(dir string) Option {
	return func(r *Runner) { r.execDir = dir }
}

// The network modes runsc accepts. Sandbox is netstack over the namespace's interfaces, which is
// what a sandbox with a veth needs; none leaves it with loopback alone.
const (
	NetworkNone    = "none"
	NetworkSandbox = "sandbox"
	NetworkHost    = "host"
)

// WithNetwork picks the sandbox network mode. Sandbox is what a sandbox with an allocated netns needs.
func WithNetwork(mode string) Option {
	return func(r *Runner) { r.network = mode }
}

// New prepares the runsc root, which is /var/lib/shard/runsc on the box.
func New(root string, opts ...Option) (*Runner, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("the runsc root must be an absolute path, got %q", root)
	}

	r := &Runner{binary: "runsc", root: root, network: NetworkNone, settle: settleGrace}
	for _, opt := range opts {
		opt(r)
	}

	path, err := exec.LookPath(r.binary)
	if err != nil {
		return nil, fmt.Errorf("find %s: %w", r.binary, err)
	}
	if r.executable, err = resolve(path); err != nil {
		return nil, fmt.Errorf("resolve %s: %w", r.binary, err)
	}

	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create the runsc root %s: %w", root, err)
	}

	if r.execDir != "" {
		if err := os.MkdirAll(r.execDir, 0o700); err != nil {
			return nil, fmt.Errorf("create the exec directory %s: %w", r.execDir, err)
		}
	}

	return r, nil
}

// Root is where runsc keeps its own container state, which outlives the process that created it.
func (r *Runner) Root() string { return r.root }

// Executable is the runsc file this runner runs, by the path the kernel gives it in /proc/<pid>/exe.
func (r *Runner) Executable() string { return r.executable }

// AllowSUIDRelease is the first runsc release that takes --allow-suid, which every call here passes.
const AllowSUIDRelease = "release-20251006.0"

// CheckFlags asks runsc for its version under the flags every call passes, which a runsc too old for one of them refuses as it would refuse every call.
func (r *Runner) CheckFlags(ctx context.Context) error {
	return r.run(ctx, io.Discard, "--version")
}

// RestoreArgs is the command line Restore gives runsc for the container id, as /proc/<pid>/cmdline publishes it.
func (r *Runner) RestoreArgs(id string, opts RestoreOptions) []string {
	return append(append([]string{r.binary}, r.global()...), restoreArgs(opts.Bundle, opts.Image, id)...)
}

// resolve follows every symlink, because the kernel names a running binary by the file it opened.
func resolve(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}

	return filepath.EvalSymlinks(abs)
}

// CreateOptions carries the fds the guest inherits. runsc create hands them over and exits; the
// sandbox keeps them, which is what makes the guest output stream after the command has returned.
type CreateOptions struct {
	Bundle string
	Stdout *os.File
	Stderr *os.File
	// Stdin is the guest's fd 0. shard-init reports its process table on it, a channel the guest cannot reach.
	Stdin *os.File
}

// Create prepares the container. Nothing in the guest runs until Start.
func (r *Runner) Create(ctx context.Context, id string, opts CreateOptions) error {
	if opts.Bundle == "" {
		return errors.New("no bundle: runsc create has nothing to run")
	}

	// The caller may delete the log the moment this fails, so the diagnostics have to travel in the error.
	start, err := logEnd(opts.Stderr)
	if err != nil {
		return fmt.Errorf("runsc create %s: %w", id, err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("runsc create %s: %w", id, err)
	}

	run, stop := r.settled(ctx)
	defer stop()

	cmd := r.command(run, "create", "--bundle", opts.Bundle, id)
	cmd.Stdout, cmd.Stderr = opts.Stdout, opts.Stderr
	cmd.Stdin = opts.Stdin

	err = cmd.Run()
	if ctx.Err() != nil {
		return discard(ctx, "create", id, err)
	}
	if err != nil {
		return fmt.Errorf("runsc create %s: %w%s", id, err, diagnostics(opts.Stderr, start))
	}

	return nil
}

// ExecOptions is one process in a sandbox that already runs; it is never PID 1, so its exit ends nothing.
type ExecOptions struct {
	// Bundle holds config.json, whose process the exec starts from.
	Bundle  string
	Argv    []string
	Env     []string
	WorkDir string
	// User is uid[:gid], and the caller resolves it: config.json's process user is the supervisor's.
	User string
	// Groups is the supplementary set that goes with User, which runsc gives no process without one.
	Groups []uint32
	// TTY says the three files below are one pty replica, which is the only way the guest gets a terminal.
	TTY bool
	// Relay is the guest path of shard-init, which a terminal exec runs under so the command gets a guest pty.
	Relay string
	// The files the guest process gets. They are files, not pipes, so a pty replica passes straight through.
	Stdin  *os.File
	Stdout *os.File
	Stderr *os.File
	// Report is called once with the guest pid, which is the pid Signal takes to reach this exec.
	Report func(pid int)
}

// Exec returns a command's exit code; a tty shares runsc's stderr with the guest, so there the caller checks the sandbox runs first.
func (r *Runner) Exec(ctx context.Context, id string, opts ExecOptions) (code int, err error) {
	if len(opts.Argv) == 0 {
		return 0, errors.New("no command: runsc exec has nothing to run")
	}
	if opts.Bundle == "" {
		return 0, errors.New("no bundle: runsc exec has no process to start from")
	}

	dir, err := os.MkdirTemp(r.execDir, "shard-exec-")
	if err != nil {
		return 0, fmt.Errorf("create a directory for the exec pid file: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()

	pidFile := filepath.Join(dir, "pid")
	logFile := filepath.Join(dir, "log")
	processFile := filepath.Join(dir, "process.json")
	if err := writeProcess(processFile, opts); err != nil {
		return 0, fmt.Errorf("runsc exec %s: %w", id, err)
	}

	// --log is global, and r.command puts what it is given after its own globals and before the subcommand.
	cmd := r.command(ctx, append([]string{"--log", logFile, "--log-format=json"}, execArgs(id, pidFile, processFile, opts)...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Stdin, opts.Stdout, opts.Stderr

	// runsc writes its own refusals to its stderr, so the guest gets its stderr as fd 3 and never reads them.
	var ownFile string
	if passesStderr(opts) {
		ownFile = filepath.Join(dir, "stderr")
		own, cerr := os.Create(ownFile)
		if cerr != nil {
			return 0, fmt.Errorf("create the stderr of runsc exec %s: %w", id, cerr)
		}
		defer func() { err = errors.Join(err, own.Close()) }()
		cmd.Stderr, cmd.ExtraFiles = own, []*os.File{opts.Stderr}
	}

	record, err := watchRelay(cmd, opts)
	if err != nil {
		return 0, fmt.Errorf("runsc exec %s: %w", id, err)
	}
	defer func() { err = errors.Join(err, record.close()) }()

	// The driver dies with the daemon, so a restart orphans no runsc exec; the guest process lives in the sentry and outlives both.
	cmd.SysProcAttr = execAttr(opts.TTY)

	// The parent-death signal watches the thread that forked, so this goroutine keeps that thread until the driver ends.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Killing runsc exec leaves the guest process running, so a cancellation has to reach into the sandbox.
	cmd.Cancel = func() error { return r.interrupt(cmd, id, pidFile) }

	// The pid lets the caller signal this exec while it runs; the watch ends when the command does.
	if opts.Report != nil {
		var once sync.Once
		report := func(pid int) { once.Do(func() { opts.Report(pid) }) }
		reportCtx, stop := context.WithCancel(ctx)
		defer stop()
		// Under the relay the pid file names the relay as it forks, before its command is known to run.
		go func() {
			select {
			case <-record.started:
				reportPID(reportCtx, pidFile, report)
			case <-reportCtx.Done():
			}
		}()
		// A command that ends inside one poll still forked, and the caller must hear it before Exec returns.
		defer func() {
			if !record.hasStarted() {
				return
			}
			if pid, perr := readPID(pidFile); perr == nil {
				report(pid)
			}
		}()
	}

	runErr := cmd.Run()
	// A cancelled call says nothing about how the command would have ended.
	if runErr != nil && ctx.Err() != nil {
		return 0, fmt.Errorf("runsc exec %s: %w", id, ctx.Err())
	}

	relayErr := record.await()
	if failed, ok := errors.AsType[*launch.NotStartedError](relayErr); ok {
		return 0, relayStartFailure(opts.WorkDir, failed)
	}
	code, err = exitOf(id, runErr, pidFile, logFile, ownFile)
	if err != nil {
		return 0, err
	}
	// A relay with no record never said its command ran, so its exit code is not the command's.
	if relayErr != nil {
		return 0, fmt.Errorf("runsc exec %s exited %d: %w", id, code, relayErr)
	}

	return code, nil
}

// exitOf is runsc's exit as the command's code, or the error that says runsc never saw the command end.
func exitOf(id string, runErr error, pidFile, logFile, ownFile string) (int, error) {
	if runErr == nil {
		return 0, nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](runErr); ok {
		return classifyExit(id, exit, pidFile, logFile, ownFile)
	}

	return 0, fmt.Errorf("runsc exec %s: %w", id, runErr)
}

// relayStartFailure puts the relay's errno in the words and the split of a refusal runsc reports itself.
func relayStartFailure(workDir string, failed *launch.NotStartedError) error {
	if failed.Chdir {
		return &ExecStartError{Reason: launch.WorkDirReason(workDir, failed.Errno), WorkDir: true}
	}

	return &ExecStartError{Reason: failed.Reason(), NotExecutable: !failed.NotFound()}
}

// relayRecord is the terminal relay's word on its command; an exec with no relay started when runsc forked.
type relayRecord struct {
	read, write *os.File
	started     chan struct{}
	result      chan error
}

// watchRelay hands a terminal exec's relay the write end of its record as fd 3, and reads the record as it lands.
func watchRelay(cmd *exec.Cmd, opts ExecOptions) (*relayRecord, error) {
	record := &relayRecord{started: make(chan struct{}), result: make(chan error, 1)}
	if !relays(opts) {
		close(record.started)
		record.result <- nil

		return record, nil
	}

	read, write, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open the record pipe of the terminal relay: %w", err)
	}
	record.read, record.write = read, write
	cmd.ExtraFiles = []*os.File{write}
	go func() { record.result <- termrelay.Await(read, func() { close(record.started) }) }()

	return record, nil
}

func (rec *relayRecord) hasStarted() bool {
	select {
	case <-rec.started:
		return true
	default:
		return false
	}
}

// await is the record once runsc ended; with our write end closed a relay that never wrote reads as EOF.
func (rec *relayRecord) await() error {
	if rec.write == nil {
		return <-rec.result
	}

	err := rec.write.Close()
	rec.write = nil
	if err != nil {
		return fmt.Errorf("close the record pipe of the terminal relay: %w", err)
	}
	if err := rec.read.SetReadDeadline(time.Now().Add(recordGrace)); err != nil {
		return fmt.Errorf("bound the read of the terminal relay's record: %w", err)
	}

	return <-rec.result
}

func (rec *relayRecord) close() error {
	var errs []error
	if rec.write != nil {
		errs = append(errs, rec.write.Close())
	}
	if rec.read != nil {
		errs = append(errs, rec.read.Close())
	}

	return errors.Join(errs...)
}

// classifyExit is the command's exit code, unless runsc refused it, lost its wait on it, or died first.
func classifyExit(id string, exit *exec.ExitError, pidFile, logFile, ownFile string) (int, error) {
	// A driver something else killed says nothing about the guest process, so it is not an exit code.
	if !exit.Exited() {
		return 0, fmt.Errorf("runsc exec %s was ended by a signal: %w", id, exit)
	}

	// The pid file separates a refused start from a lost wait because runsc writes it when the guest forks.
	_, perr := readPID(pidFile)
	reason, rerr := logReason(logFile)
	if perr != nil && rerr == nil {
		return 0, fmt.Errorf("runsc exec %s: %w", id, startFailure(reason))
	}
	if rerr == nil {
		return 0, fmt.Errorf("runsc exec %s: %w", id, &ExecLostError{Reason: reason})
	}

	said, err := ownWords(ownFile)
	if err != nil {
		return 0, fmt.Errorf("runsc exec %s exited %d: %w", id, exit.ExitCode(), err)
	}
	// runsc keeps its stderr for the guest's, so words there with none logged are a runsc that died first.
	if said != "" {
		return 0, fmt.Errorf("runsc exec %s exited %d: %s", id, exit.ExitCode(), said)
	}

	return exit.ExitCode(), nil
}

// ExecStartError is an exec whose command never ran, which runsc reports as its own exit code 128.
type ExecStartError struct {
	// Reason is runsc's own words, taken from the log this one call wrote.
	Reason string
	// NotExecutable separates a command the sandbox found and could not run from one it never found.
	NotExecutable bool
	// WorkDir is a cwd the sandbox could not enter, before any search for the command.
	WorkDir bool
}

func (e *ExecStartError) Error() string { return e.Reason }

// ExecLostError is a command that ran while runsc lost its wait on it, which runsc also reports as its own 128.
type ExecLostError struct {
	// Reason is runsc's own words, taken from the log this one call wrote.
	Reason string
}

func (e *ExecLostError) Error() string { return "runsc lost the command it ran: " + e.Reason }

// startFailure names the refusal the kernel gave runsc, which is all a shell needs to tell a command
// it cannot find from one it may not run.
func startFailure(reason string) error {
	if at := strings.LastIndex(reason, innermostMessage); at >= 0 {
		reason = reason[at:]
	}

	return &ExecStartError{Reason: reason, NotExecutable: strings.Contains(reason, notExecutableMessage), WorkDir: strings.Contains(reason, workDirMessage)}
}

// logReason keeps the last error runsc logged, a copy of the refusal that a tty mixes into the guest's stderr.
func logReason(path string) (string, error) {
	blob, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	var reason string
	for line := range strings.Lines(strings.TrimSpace(string(blob))) {
		var entry struct {
			Message string `json:"msg"`
			Level   string `json:"level"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return "", fmt.Errorf("decode %s: %w", path, err)
		}
		if entry.Level == "error" {
			reason = entry.Message
		}
	}

	if reason == "" {
		return "", errors.New("runsc logged nothing")
	}

	return reason, nil
}

// execArgs spells one runsc exec. The process file holds the command, and runsc refuses one after the id beside it.
func execArgs(id, pidFile, processFile string, opts ExecOptions) []string {
	args := []string{"exec", "--internal-pid-file", pidFile}

	if passesStderr(opts) {
		args = append(args, "--pass-fd", "3:2")
	}
	if relays(opts) {
		args = append(args, "--pass-fd", fmt.Sprintf("%d:%d", termrelay.FD, termrelay.FD))
	}

	return append(args, "--process", processFile, id)
}

// relays says a terminal exec runs under the guest relay, since the host tty runsc hands the guest can be no controlling terminal.
func relays(opts ExecOptions) bool {
	return opts.TTY && opts.Relay != ""
}

// passesStderr says the guest's stderr goes to runsc as fd 3, which a tty cannot: runsc needs all three of its own to be one.
func passesStderr(opts ExecOptions) bool {
	return !opts.TTY && opts.Stderr != nil
}

// ownWords is the tail of what runsc wrote to its own stderr, and empty when it kept the guest's.
func ownWords(path string) (string, error) {
	if path == "" {
		return "", nil
	}

	blob, err := readTail(path, 0)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(blob)), nil
}

// interrupt ends the guest process a cancelled exec started. It is SIGKILL because nothing above this
// can wait out a process that refuses to leave, and it never touches the sandbox: only Stop ends one.
func (r *Runner) interrupt(cmd *exec.Cmd, id, pidFile string) error {
	pid, err := readPID(pidFile)
	// The file lands as soon as the guest process forks, so an unreadable one means none did.
	if err != nil {
		return cmd.Process.Kill()
	}

	ctx, cancel := context.WithTimeout(context.Background(), signalBudget)
	defer cancel()

	if err := r.run(ctx, io.Discard, "kill", "--pid", strconv.Itoa(pid), id, "KILL"); err != nil {
		return errors.Join(err, cmd.Process.Kill())
	}

	return nil
}

// readPID reads the guest pid runsc wrote, which is the only handle a signal into the sandbox has.
func readPID(path string) (int, error) {
	blob, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(blob)))
	if err != nil {
		return 0, fmt.Errorf("the exec pid file %s holds %q: %w", path, blob, err)
	}

	return pid, nil
}

// Signal sends one signal to a running exec by its guest pid, which is what runsc kill --pid takes.
func (r *Runner) Signal(ctx context.Context, id string, pid int, signal string) error {
	sctx, cancel := context.WithTimeout(ctx, signalBudget)
	defer cancel()

	if err := r.run(sctx, io.Discard, "kill", "--pid", strconv.Itoa(pid), id, signal); err != nil {
		return fmt.Errorf("send %s to the exec %d of %s: %w", signal, pid, id, err)
	}

	return nil
}

// reportPID hands the caller the guest pid as soon as the process forks, and gives up if the command
// ends without one, which is how a command that never ran looks.
func reportPID(ctx context.Context, pidFile string, report func(int)) {
	for {
		if pid, err := readPID(pidFile); err == nil {
			report(pid)

			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(pidPoll):
		}
	}
}

// Start runs the container's process, which is the supervisor shard-init.
func (r *Runner) Start(ctx context.Context, id string) error {
	return r.run(ctx, io.Discard, "start", id)
}

// Pause freezes every task in the container. Its memory stays: Checkpoint is what writes it out.
func (r *Runner) Pause(ctx context.Context, id string) error {
	return r.run(ctx, io.Discard, "pause", id)
}

// Resume thaws a paused container. It is the runsc verb, not the shard one, which restores a checkpoint.
func (r *Runner) Resume(ctx context.Context, id string) error {
	return r.run(ctx, io.Discard, "resume", id)
}

// Checkpoint writes the container's state into dir. The sentry exits after the save, taken or not, and runsc says paused until Delete.
func (r *Runner) Checkpoint(ctx context.Context, id, dir string) error {
	if dir == "" {
		return errors.New("no image path: runsc checkpoint has nowhere to write")
	}

	return r.run(ctx, io.Discard, "checkpoint", "--image-path", dir, id)
}

// CheckpointRunning writes the container's state into dir and keeps the same sentry running after the save; a container Pause froze stays frozen until Resume.
func (r *Runner) CheckpointRunning(ctx context.Context, id, dir string) error {
	if dir == "" {
		return errors.New("no image path: runsc checkpoint has nowhere to write")
	}

	return r.run(ctx, io.Discard, "checkpoint", "--leave-running", "--image-path", dir, id)
}

// RestoreOptions is the bundle the container comes back over and the checkpoint it comes back from.
type RestoreOptions struct {
	Bundle string
	Image  string
	Stdout *os.File
	Stderr *os.File
	// Stdin is the guest's fd 0, the exit channel. gVisor re-supplies stdio to the restored sentry.
	Stdin *os.File
}

// Restore brings a container up from a checkpoint, running, as a new container over the bundle. It
// detaches: without that runsc restore blocks for the sandbox's whole life, the way runsc run does.
func (r *Runner) Restore(ctx context.Context, id string, opts RestoreOptions) error {
	if opts.Bundle == "" || opts.Image == "" {
		return errors.New("no bundle or no image path: runsc restore has nothing to bring up")
	}

	start, err := logEnd(opts.Stderr)
	if err != nil {
		return fmt.Errorf("runsc restore %s: %w", id, err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("runsc restore %s: %w", id, err)
	}

	run, stop := r.settled(ctx)
	defer stop()

	cmd := r.command(run, restoreArgs(opts.Bundle, opts.Image, id)...)
	cmd.Stdout, cmd.Stderr = opts.Stdout, opts.Stderr
	cmd.Stdin = opts.Stdin

	err = cmd.Run()
	if ctx.Err() != nil {
		return discard(ctx, "restore", id, err)
	}
	if err != nil {
		return fmt.Errorf("runsc restore %s: %w%s", id, err, diagnostics(opts.Stderr, start))
	}

	return nil
}

// settled outlives ctx by the settle grace, because runsc forks the sandbox before it saves the state that names it.
func (r *Runner) settled(ctx context.Context) (context.Context, context.CancelFunc) {
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(r.settle, cancel) })

	return run, func() { stop(); cancel() }
}

// discard reports a cancelled create or restore and drops no state; the provider's safeDelete sweeps the cgroup then forgets it, so a stored pid is never force-killed after reuse and the state survives a failed sweep (SHARD-440).
func discard(ctx context.Context, verb, id string, err error) error {
	// The caller gave up, so the cancel is the cause, whatever runsc printed on its way out.
	if err != nil {
		return fmt.Errorf("runsc %s %s: %w: %w", verb, id, err, ctx.Err())
	}

	return fmt.Errorf("runsc %s %s: %w", verb, id, ctx.Err())
}

// Kill signals the container. all reaches every process in it; without it only PID 1 is signalled.
func (r *Runner) Kill(ctx context.Context, id, signal string, all bool) error {
	args := []string{"kill"}
	if all {
		args = append(args, "--all")
	}

	return r.run(ctx, io.Discard, append(args, id, signal)...)
}

// State asks the substrate what the container is doing. It never consults a record.
func (r *Runner) State(ctx context.Context, id string) (State, error) {
	var out bytes.Buffer
	if err := r.run(ctx, &out, "state", id); err != nil {
		return State{}, err
	}

	var state State
	if err := json.Unmarshal(out.Bytes(), &state); err != nil {
		return State{}, fmt.Errorf("decode the state of %s: %w", id, err)
	}

	return state, nil
}

// Forget removes runsc's own files for a container and signals nothing, for a teardown that must not hand runsc a stale pid and must not leak what delete --force used to remove (SHARD-440).
func (r *Runner) Forget(id string) error {
	files, err := r.containerFiles(id)
	if err != nil {
		return fmt.Errorf("find the runsc files of %s: %w", id, err)
	}

	for _, file := range files {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("drop the runsc file %s: %w", file, err)
		}
	}

	return nil
}

// containerFiles are runsc's own per-container files under the root: the state and lock named <id>_sandbox:<id>.{state,lock}, and the control socket runsc-<id>.sock, all of which delete --force removed.
func (r *Runner) containerFiles(id string) ([]string, error) {
	var files []string
	for _, pattern := range []string{"*:" + id + ".state", "*:" + id + ".lock", "runsc-" + id + ".sock"} {
		matches, err := filepath.Glob(filepath.Join(r.root, pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}

	return files, nil
}

// run collects stderr so a failure can be classified, and leaves stdout to the caller.
func (r *Runner) run(ctx context.Context, stdout io.Writer, args ...string) error {
	var stderr bytes.Buffer

	cmd := r.command(ctx, args...)
	cmd.Stdout, cmd.Stderr = stdout, &stderr

	if err := cmd.Run(); err != nil {
		// A cancelled call says nothing about the sandbox, so report the context and not what the kill looked like.
		if ctx.Err() != nil {
			return fmt.Errorf("runsc %s: %w", strings.Join(args, " "), ctx.Err())
		}

		message := strings.TrimSpace(stderr.String())

		return fmt.Errorf("runsc %s: %w: %s", strings.Join(args, " "), sentinel(message, err), message)
	}

	return nil
}

func (r *Runner) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.binary, append(r.global(), args...)...)
	// Without this a cancelled call still blocks until every child runsc forked closes the pipes it inherited.
	cmd.WaitDelay = waitDelay

	return cmd
}

// global is the flags every runsc call takes before its verb.
func (r *Runner) global() []string {
	// --overlay2=none because runsc otherwise writes into a filestore it throws away on a stop, and
	// the sandbox's writable layer is the overlayfs mount services/bundle owns.
	// --allow-suid because the sentry ignores every setuid bit without it, so an image's sudo could never work.
	return []string{"--root", r.root, "--network=" + r.network, "--overlay2=none", "--allow-suid"}
}

// restoreArgs is the restore verb and its flags, which Restore runs and RestoreArgs reports.
func restoreArgs(bundle, image, id string) []string {
	return []string{"restore", "--detach", "--bundle", bundle, "--image-path", image, id}
}

// sentinel turns the two failures a caller must act on into errors it can match.
func sentinel(message string, err error) error {
	if notFoundPattern.MatchString(message) {
		return ErrNotFound
	}
	if strings.Contains(message, notRunningMessage) {
		return ErrNotRunning
	}
	if strings.Contains(message, controlRefusedMessage) {
		return ErrUnreachable
	}

	return err
}

// logEnd is where a create's own output begins, because the file it writes to already holds the
// guest's output from an earlier run.
func logEnd(f *os.File) (int64, error) {
	if f == nil {
		return 0, nil
	}

	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", f.Name(), err)
	}

	return info.Size(), nil
}

// diagnostics quotes what a failed create printed, as the suffix of the error that reports it.
func diagnostics(f *os.File, offset int64) string {
	if f == nil {
		return ": shard captured no output from it"
	}

	blob, err := readTail(f.Name(), offset)
	if err != nil {
		return fmt.Sprintf(": its diagnostics were unreadable: %v", err)
	}

	text := strings.TrimSpace(string(blob))
	if text == "" {
		return ": it printed nothing"
	}

	return ": " + text
}

// readTail reads the file from offset, keeping the last diagnosticTail bytes of it.
func readTail(path string, offset int64) (blob []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}

	if info.Size()-offset > diagnosticTail {
		offset = info.Size() - diagnosticTail
	}

	return io.ReadAll(io.NewSectionReader(f, offset, diagnosticTail))
}
