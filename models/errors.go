package models

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrUnsupported is the sentinel behind every refused verb. Match it with errors.Is.
var ErrUnsupported = errors.New("verb not supported")

// ErrExitFileTooLarge is an exit file past any record shard-init writes, which only a guest that reached the file can make.
var ErrExitFileTooLarge = errors.New("the exit file is larger than any exit record")

// ErrExitChannelReplaced is a PID 1 whose fd 0 is no longer the sealed channel create gave it, which only guest root can do.
var ErrExitChannelReplaced = errors.New("exit channel replaced")

// ErrExecLost is a command that started while the substrate lost its wait on it, so how it ended is unknown.
var ErrExecLost = errors.New("the substrate lost its wait on the command")

// ErrOldInit is a sandbox running since before an upgrade, whose shard-init lacks what this release asks of it.
var ErrOldInit = errors.New("its shard-init is from an older release")

// ErrImageGone is an image whose files left the host while a sandbox still stacks over them.
var ErrImageGone = errors.New("its image is gone from the host")

// ErrLostState is a run whose state files say nothing true, since the substrate could not land one of its events.
var ErrLostState = errors.New("lost its lifecycle state")

// CommandNotStartedError is a command a sandbox refused to start, which is no exit code of that
// command: it never ran. Code is what a shell answers for the same refusal.
type CommandNotStartedError struct {
	Sandbox string
	// Command is the program as the caller named it, argv[0]; empty where only the reason reached this side.
	Command string
	// Reason is the substrate's own words for why the command did not start.
	Reason string
	Code   int
}

func (e *CommandNotStartedError) Error() string {
	command := "the command"
	if e.Command != "" {
		command = strconv.Quote(e.Command)
	}

	return fmt.Sprintf("sandbox %s could not run %s: %s", e.Sandbox, command, e.Reason)
}

// Public answers the whole text, which names the caller's command and the kernel's or runtime's reason, never a host path.
func (e *CommandNotStartedError) Public() string { return e.Error() }

// The optional verbs, spelled once here so a refusal and the conformance suite cannot drift apart.
const (
	VerbPause    = "pause"
	VerbResume   = "resume"
	VerbFork     = "fork"
	VerbPort     = "port"
	VerbSwap     = "swap"
	VerbDiskGrow = "disk grow"
	VerbRebuild  = "rebuild"
)

// UnsupportedError names the provider and the verb, because shard refuses rather than downgrades.
type UnsupportedError struct {
	Provider string
	// Verb is one of the Verb constants above, never the Go method name.
	Verb string
}

func Unsupported(provider, verb string) error {
	return &UnsupportedError{Provider: provider, Verb: verb}
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("provider %s does not support %s on this host", e.Provider, e.Verb)
}

func (e *UnsupportedError) Unwrap() error { return ErrUnsupported }

func (e *UnsupportedError) Public() string {
	return fmt.Sprintf("%s; use a server that supports %s", e.Error(), e.Verb)
}

// NotFoundError marks a lookup miss whose text names only what the caller asked for, so a public route may answer it.
type NotFoundError struct {
	Err error
}

// NotFound words a miss as one sentence, while errors.Is still finds sentinel.
func NotFound(sentinel error, text string) error {
	return &NotFoundError{Err: worded{text: text, cause: sentinel}}
}

func (e *NotFoundError) Error() string { return e.Err.Error() }

func (e *NotFoundError) Unwrap() error { return e.Err }

func (e *NotFoundError) Public() string { return e.Err.Error() }

type worded struct {
	text  string
	cause error
}

func (w worded) Error() string { return w.text }

func (w worded) Unwrap() error { return w.cause }

// UnresponsiveError is a verb the substrate refused because the process behind the sandbox missed its probe bound.
type UnresponsiveError struct {
	Sandbox  string
	Provider string
	Verb     string
	// Reason is the words Status.Reason carries for the silent process, so a caller records them without asking again.
	Reason string
}

func (e *UnresponsiveError) Error() string {
	return fmt.Sprintf("sandbox %s is %s on %s: %s takes a running sandbox: %s", e.Sandbox, StateUnresponsive, e.Provider, e.Verb, e.Reason)
}

// LostError is a verb that failed after the substrate had already ended the sandbox, so its record ends failed.
type LostError struct {
	Sandbox string
	Err     error
}

func (e *LostError) Error() string {
	return fmt.Sprintf("sandbox %s is lost: %v", e.Sandbox, e.Err)
}

func (e *LostError) Unwrap() error { return e.Err }

func (e *LostError) Public() string {
	return fmt.Sprintf("sandbox %s is lost; remove it and create another sandbox", e.Sandbox)
}

// CheckpointChange is one thing a resume leans on that differs from what the pause recorded.
type CheckpointChange struct {
	// What names it, the one part a public route answers: the runtime, the host kernel, the host CPU.
	What string
	// Detail is what it was at the pause and what it is now, which can name host configuration.
	Detail string
}

// CheckpointIncompatibleError is a resume refused before it changed anything, because the runtime or the host is no longer the one the pause saved the memory under.
type CheckpointIncompatibleError struct {
	Sandbox  string
	Provider string
	Changes  []CheckpointChange
}

func (e *CheckpointIncompatibleError) Error() string {
	parts := make([]string, 0, len(e.Changes))
	for _, c := range e.Changes {
		parts = append(parts, fmt.Sprintf("the %s changed since its pause (%s)", c.What, c.Detail))
	}

	return fmt.Sprintf("sandbox %s cannot resume on %s: %s: %s", e.Sandbox, e.Provider, strings.Join(parts, ", and "), e.fix())
}

// Public names what changed and leaves out its values, which are host configuration.
func (e *CheckpointIncompatibleError) Public() string {
	whats := make([]string, 0, len(e.Changes))
	for _, c := range e.Changes {
		whats = append(whats, "the "+c.What)
	}

	return fmt.Sprintf("sandbox %s cannot resume on %s: %s changed since its pause: %s", e.Sandbox, e.Provider, joinAnd(whats), e.fix())
}

func (e *CheckpointIncompatibleError) fix() string {
	return fmt.Sprintf("stop it with shard stop %s, then start it with shard start %s, which boots it from its disk without the memory the pause saved", e.Sandbox, e.Sandbox)
}

// CheckpointLockedSessionError is a resume or a fork macOS refused because a locked login session withholds the key that unseals the saved memory.
type CheckpointLockedSessionError struct {
	Sandbox  string
	Provider string
	// Verb is VerbResume or VerbFork; a fork names its source, which runs on, and nothing to stop.
	Verb string
	// Seen is the session found locked after the refusal; without it the lock is only the likely cause.
	Seen bool
	Err  error
}

func (e *CheckpointLockedSessionError) Error() string {
	if e.Err == nil {
		return e.Public()
	}

	return e.Public() + ": " + e.Err.Error()
}

func (e *CheckpointLockedSessionError) Unwrap() error { return e.Err }

// Public says why and what to run, and leaves out the shim's log, which names host paths.
func (e *CheckpointLockedSessionError) Public() string {
	cause := "macOS refused to restore the saved memory with permission denied, which it does while the login session is locked"
	if e.Seen {
		cause = "macOS refuses to restore saved memory while the login session is locked"
	}
	if e.Verb == VerbFork {
		return fmt.Sprintf("sandbox %s cannot be forked on %s: %s: unlock the Mac and run shard fork %s again; sandbox %s runs on as it was, and no fork was made",
			e.Sandbox, e.Provider, cause, e.Sandbox, e.Sandbox)
	}

	return fmt.Sprintf("sandbox %s cannot resume on %s: %s: unlock the Mac and run shard resume %s again, or stop it with shard stop %s, then start it with shard start %s, which boots it from its disk without the memory the pause saved",
		e.Sandbox, e.Provider, cause, e.Sandbox, e.Sandbox, e.Sandbox)
}

// joinAnd lists words as a sentence does: a, b and c.
func joinAnd(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}

	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// ErrProcessRunning is a StartProcess of a name the guest still runs or restarts.
var ErrProcessRunning = errors.New("a process of that name still runs in the sandbox")

// SupervisorTooOldError is a running guest whose shard-init predates named processes; only a stop and a start boot the one that runs them.
type SupervisorTooOldError struct {
	Sandbox string
}

func (e *SupervisorTooOldError) Error() string {
	return fmt.Sprintf("sandbox %s booted a shard-init that predates named processes; stop and start it, then run again", e.Sandbox)
}

func (e *SupervisorTooOldError) Unwrap() error { return ErrUnsupported }

func (e *SupervisorTooOldError) Public() string { return e.Error() }
