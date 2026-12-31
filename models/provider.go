package models

import (
	"context"
	"net"
	"net/netip"
	"os"
	"time"
)

// StopGrace is how long a stop, an rm --force or a kill gives a process after SIGTERM before the kill, unless the sandbox or the stop names its own.
const StopGrace = 30 * time.Second

// MaxStopGrace is the longest grace a sandbox or a stop may name, so no client waits on a stop without end.
const MaxStopGrace = 15 * time.Minute

// Provider runs sandboxes on one substrate. Every verb below means the same thing on every substrate,
// and the conformance suite is where that is enforced. It is v0 and still changes with each substrate.
type Provider interface {
	// Name is the substrate: "gvisor", "sysbox", "runc", "firecracker" or "vz". It appears in errors.
	Name() string
	// Capabilities reports the optional verbs this host can run. Probe once in the constructor.
	Capabilities() Capabilities

	// CheckResources refuses a bound this substrate cannot run under, before the orchestrator writes a
	// record: a refusal here leaves nothing behind. Create checks the same bounds again on its spec.
	CheckResources(res Resources) error
	// Create prepares a sandbox in StateCreated. Nothing in the guest runs yet.
	Create(ctx context.Context, spec SandboxSpec) error
	// Start boots shard-init with no process. After a stop it boots again over the writable layer the stop kept, with the
	// address and the netns the orchestrator rebuilt first (SHARD-96).
	Start(ctx context.Context, id string) error
	// Stop ends the sandbox, and nothing else does. It signals, returns once every process exits, and kills them when grace runs out.
	Stop(ctx context.Context, id string, grace time.Duration) error
	// Remove deletes the substrate's own state, not the shard record and not a checkpoint.
	Remove(ctx context.Context, id string) error
	// Snapshot refuses a live source, which could change the files during the copy.
	Snapshot(ctx context.Context, sourceID, dir string) error

	// Exec runs a command in a sandbox that already runs and returns how that command ended. It is
	// never a named process: it has no restart policy, and its exit ends nothing. ExitStatus.Signal is
	// always 0, because a substrate reports an exec's exit code and nothing else.
	Exec(ctx context.Context, id string, spec ExecSpec) (ExitStatus, error)

	// Signal sends one signal to a running exec by the pid ExecSpec.Report gave for it. The pid is
	// whatever handle that provider signals by, so a caller only ever passes back what Report reported.
	Signal(ctx context.Context, id string, pid int, signal string) error
	// HangUp ends a running exec the way a lost ssh connection does: a hangup to the command and what runs in front of it, a kill for what outlives grace.
	// It returns once those are gone; what ignores a hangup or left the session runs on, and left says the command itself does.
	HangUp(ctx context.Context, id string, pid int, grace time.Duration) (left bool, err error)

	// CanHangUp answers ErrOldInit when the sandbox runs a shard-init too old to hang up a command.
	CanHangUp(ctx context.Context, id string) error
	// StartProcess starts one named process under shard-init and returns once it execs; it refuses a name that still runs, and a command that cannot start is a CommandNotStartedError.
	StartProcess(ctx context.Context, id string, spec ProcessSpec) error
	// StopProcess cancels the restarts of one process and terms its group, then kills it once grace runs out; a grace of 0 kills at once. It returns once the process is reaped.
	StopProcess(ctx context.Context, id, name string, grace time.Duration) error
	// Processes reads shard-init's process table. It is a file read, so it answers for a stopped sandbox too: the table its last run left.
	Processes(ctx context.Context, id string) ([]ProcessReport, error)
	// ProcessLogPath names the file one process's output lands in; it outlives the process and the run.
	ProcessLogPath(id, name string) (string, error)
	// Status asks the substrate, because a record saying running can outlive a shard restart.
	Status(ctx context.Context, id string) (Status, error)
	// HeldLogs names the log files a process outside the daemon appends to, which the daemon bounds by copy and truncate.
	HeldLogs(id string) ([]string, error)

	// A checkpoint replaces the runtime, so Status reports a stopped substrate. Optional.
	Pause(ctx context.Context, id string, dir string) error
	// Resume brings the sandbox back from the checkpoint in dir and does not consume it. Optional.
	Resume(ctx context.Context, id string, dir string) error
	// Fork starts one more sandbox from a capture of the running sandbox sourceID, which runs on as it was; never from an older checkpoint (SHARD-457). Optional.
	Fork(ctx context.Context, sourceID string, spec SandboxSpec) error
	// AdoptStaging settles the checkpoint staging a cut pause left beside dir at daemon start: a provider that never reads a staged checkpoint drops it, and vz keeps the one it finishes on the next resume (SHARD-404).
	AdoptStaging(dir string) error

	// CheckRebuild refuses a rebuild the kept paths or the users cannot survive. It changes nothing, so the sandbox may run. Optional.
	CheckRebuild(ctx context.Context, spec RebuildSpec) error
	// Rebuild sets the writable layer of a stopped sandbox aside and lays a fresh one over spec's image, with the kept paths moved across. Optional.
	Rebuild(ctx context.Context, spec RebuildSpec) error
	// RollbackRebuild ends whatever runs and puts the layer set aside back, kept paths included; with none set aside it changes nothing. Optional.
	RollbackRebuild(ctx context.Context, id string) error
	// SettleRebuild deletes the layer set aside, live sandbox or not; with none set aside it changes nothing. Optional.
	SettleRebuild(ctx context.Context, id string) error

	// DialPort opens one TCP connection to port on the guest's own loopback, which a host port forward splices to its client. Optional.
	DialPort(ctx context.Context, id string, port uint16) (net.Conn, error)
}

// HostReleaser is a provider whose stopped sandbox still holds host state a reboot would cut: the runtime's own record,
// the cgroup and the mounts. ReleaseHost lets go of them and keeps the files, so the next Start builds the sandbox again.
type HostReleaser interface {
	ReleaseHost(ctx context.Context, id string) error
}

// Capabilities is one boolean per optional verb. Never pretend providers are equal.
type Capabilities struct {
	Pause  bool `json:"pause"`
	Resume bool `json:"resume"`
	Fork   bool `json:"fork"`
	Port   bool `json:"port"`
	// Swap is a swap file on the guest disk, which only a guest kernel of its own can switch on.
	Swap bool `json:"swap"`
	// DiskGrow is a resize that grows a stopped sandbox's disk and the filesystem on it.
	DiskGrow bool `json:"disk_grow"`
	// Rebuild swaps the image under a sandbox and keeps the paths the caller names.
	Rebuild bool `json:"rebuild"`
}

// Status is what the substrate says now, never what the record says.
type Status struct {
	// Exists is false for an id the substrate never held, and for one it has already forgotten.
	Exists bool
	State  State
	// PID is the sandbox process on the host, never a named process, which has no host pid.
	PID int
	// OOMKilled says the host ended this sandbox for holding too much memory. It is only ever set on
	// a sandbox that is not alive, because the provider reads it from what the dead one left behind.
	// A stop leaves the same leftovers, so a record that says stopped outranks it.
	OOMKilled bool
	// Reason says what missed its probe bound, set only in StateUnresponsive.
	Reason string
	// SupervisorFailed is the reason shard-init gave for its own death, set only on a sandbox that is not alive.
	SupervisorFailed string
	// Unstarted says the runtime holds a container whose start never ran; a VM replaying its adopt reads created without it.
	Unstarted bool
}

// Alive is the assertion the keep-alive default rests on: only Stop and Pause take a sandbox out of it.
func (s Status) Alive() bool { return s.Exists && s.State != StateStopped }

// UserNamespace is a user namespace a sandbox joins, pinned on the host like the netns it owns.
type UserNamespace struct {
	Path string
	// HostID is where guest uid and gid 0 land on the host; Size is how many ids follow it.
	HostID uint32
	Size   uint32
}

// Set reports whether the sandbox joins a user namespace of its own.
func (u UserNamespace) Set() bool { return u.Path != "" }

// SandboxSpec is substrate-neutral: gVisor builds an OCI bundle from it, Firecracker an EROFS disk.
type SandboxSpec struct {
	ID   string
	Name string

	// RootFS is the shared read-only image tree; the provider derives its own writable form from it.
	RootFS string
	// RootDisk is the same image as one ext4 file, for a provider that boots a VM; empty when the image service keeps none.
	RootDisk string
	// BaseDisk is the same image as one read-only EROFS file, for a provider that boots a microVM over an overlay; empty when the image service keeps none.
	BaseDisk string
	// StateDir is the per-sandbox directory whose whole layout belongs to the provider.
	StateDir string

	// Env is KEY=VALUE, resolved against the image by Resolve. It never carries a secret value.
	Env     []string
	WorkDir string
	User    string

	Network   NetworkSpec
	Resources Resources

	// Seed is the files dir of the snapshot the writable layer starts from, empty for a fresh one.
	Seed string

	// ProxyCA is the PEM certificate a fronted sandbox must trust, so the proxy can terminate its TLS; nil fronts nothing.
	ProxyCA []byte
}

// ExecSpec is one unsupervised command in a sandbox that already runs.
type ExecSpec struct {
	Argv []string
	// Env overrides the sandbox's own, which the provider reads back from the sandbox.
	Env     []string
	WorkDir string
	// User is an image-style name or id, resolved by the provider against the sandbox's own rootfs.
	// Empty is the sandbox's own user, which the provider reads back from the sandbox.
	User string
	// TTY says the three files below are one pty replica the caller allocated on the host. A terminal
	// carries one stream, so Stderr is then the same file as Stdout.
	TTY bool
	// The fds the guest process gets. They are files, not pipes, so a pty replica passes straight
	// through; a nil one is /dev/null.
	Stdin  *os.File
	Stdout *os.File
	Stderr *os.File
	// Report gives Signal the provider's process handle after the command launches.
	Report func(pid int)
	// Resizes carries every later window of the terminal, for a provider whose guest has a pty of its own; nil for one that shares the replica.
	Resizes <-chan TerminalSize
}

// TerminalSize is a terminal window in character cells.
type TerminalSize struct {
	Rows uint16
	Cols uint16
}

// ImageConfig is the part of an OCI image config a sandbox is built from. The spec overrides it.
type ImageConfig struct {
	Entrypoint []string
	Cmd        []string
	Env        []string
	WorkDir    string
	User       string
}

// NetworkSpec is allocated before Create, so the provider joins a namespace it did not build.
type NetworkSpec struct {
	NetnsPath string
	// Userns is the user namespace that owns the netns, when the substrate runs the guest in one of
	// its own. The zero value is the host's, which is what gVisor joins.
	Userns  UserNamespace
	Address netip.Prefix
	Gateway netip.Addr
	// HostInterface is the host end of the veth. Netfilter rules target it.
	HostInterface string
	// Nameservers is what the guest resolver reads. Neither substrate resolves a name itself.
	Nameservers []netip.Addr
}

// Resources bounds the sandbox. Firecracker needs both to boot; gVisor may ignore them.
type Resources struct {
	MemoryMiB int64 `json:"memory_mib"`
	VCPUs     int   `json:"vcpus"`
	// DiskMiB bounds the writable layer and /tmp together, as one sparse image the guest fills before the host; 0 takes the default.
	DiskMiB int64 `json:"disk_mib"`
	// SwapMiB is the swap file the guest makes on that disk at each boot, 0 for none.
	SwapMiB int64 `json:"swap_mib"`
}

// ExitStatus is how a process or an exec ended. A sandbox outlives it and has no exit status of its own.
type ExitStatus struct {
	Code int `json:"code"`
	// Signal is a guest signal number, so it is an int: this package must not import syscall.
	Signal int `json:"signal"`
}

// ProcessTable is shard-init's newline-framed record on its status channel: every process, rewritten whole on each change.
type ProcessTable struct {
	Kind      string          `json:"kind"`
	Processes []ProcessReport `json:"processes"`
}

// ProcessTableKind marks the process table, so a reader rejects every other line.
const ProcessTableKind = "processes"

// ExitChannelSize is the sealed memfd a sysbox PID 1 reports on: shard-init fills it from offset 0, the record then NULs.
const ExitChannelSize = 4096

// SupervisorFailedExitCode is shard-init's own exit code when it cannot supervise.
const SupervisorFailedExitCode = 125

// The two codes a shell answers for a command that never ran. A substrate's own code is never one
// of these: runsc says 128 for both, which no shell means anything by.
const (
	CommandNotFoundExitCode      = 127
	CommandNotExecutableExitCode = 126
)

// Environment is the guest environment of a created or stopped sandbox, which a grant, an ungrant, an attach and a resize rewrite for the next start.
type Environment interface {
	// CanSetEnv answers what SetEnv would refuse and writes nothing, so a grant can check before it plants.
	CanSetEnv(name string) error
	// SetEnv adds one variable, and refuses a name the guest already holds.
	SetEnv(name, value string) error
	// RemoveEnv drops every entry of that name. An environment that holds none is the outcome asked for.
	RemoveEnv(name string) error
	// TrustProxy merges the proxy CA into the image roots, so the sandbox trusts the proxy from its next start.
	TrustProxy(proxyCA []byte) error
	// TrustsProxy says whether shard planted this proxy CA in the sandbox, as the provider keeps it apart from the sandbox record.
	TrustsProxy(proxyCA []byte) (bool, error)
	// Resize sets the bounds the next start runs under, and grows the disk to its new bound; it never shrinks one.
	Resize(res Resources) error
	// DiskBound is the disk bound in MiB the substrate holds, which a resize sets before the sandbox record.
	DiskBound() (int64, error)
}
