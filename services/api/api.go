// Package api is the REST surface the daemon serves over its unix socket; the rules live in services/.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/sandboxtoken"
	"github.com/presmihaylov/shard/services/secret"
	"github.com/presmihaylov/shard/services/sshd"
	"github.com/presmihaylov/shard/services/sshkey"
	"github.com/presmihaylov/shard/services/vpn"
)

// Lifecycle is the part of sandbox.Service the routes that change a sandbox call.
type Lifecycle interface {
	Create(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, error)
	// CreateAndWait answers once the sandbox leaves pending, so a refusal the create meets after the pull reaches the caller.
	CreateAndWait(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, error)
	// WaitState blocks until the sandbox leaves pending, so a get with ?wait sees running or failed.
	WaitState(ctx context.Context, ref string) error
	Start(ctx context.Context, ref string) (models.Sandbox, error)
	Stop(ctx context.Context, ref string, req sandbox.StopRequest) (models.Sandbox, error)
	Remove(ctx context.Context, ref string, force bool) error
	Pause(ctx context.Context, ref string) (models.Sandbox, error)
	Resume(ctx context.Context, ref string) (models.Sandbox, error)
	Fork(ctx context.Context, ref string, req sandbox.CopyRequest) (models.Sandbox, error)
	Resize(ctx context.Context, ref string, req sandbox.ResizeRequest) (models.Sandbox, error)
	Rebuild(ctx context.Context, ref string, req sandbox.RebuildRequest) (models.Sandbox, error)
	CreateSnapshot(ctx context.Context, req sandbox.SnapshotRequest) (models.Snapshot, error)
	ListSnapshots(ctx context.Context) ([]models.Snapshot, error)
	InspectSnapshot(ctx context.Context, ref string) (models.Snapshot, error)
	RemoveSnapshot(ctx context.Context, ref string) error
	CreateExec(ctx context.Context, ref string, req sandbox.ExecRequest) (models.Exec, error)
	Attach(ctx context.Context, ref, execID string, streams sandbox.Streams) (sandbox.Attached, error)
	ListExecs(ctx context.Context, ref string) ([]models.Exec, error)
	GetExec(ctx context.Context, ref, execID string) (models.Exec, error)
	WaitExec(ctx context.Context, ref, execID string) (models.Exec, error)
	KillExec(ctx context.Context, ref, execID, signal string) error
	DeleteExec(ctx context.Context, ref, execID string) error
	ResizeExec(ctx context.Context, ref, execID string, size sandbox.TerminalSize) error
	// ReadyForSSH answers the id of a sandbox a command can run in, so an ssh upgrade is refused before its 101; removed closes once the sandbox is removed.
	ReadyForSSH(ctx context.Context, ref string) (id string, removed <-chan struct{}, err error)
	StatFile(ctx context.Context, ref, path string) (models.FileStat, error)
	ReadFile(ctx context.Context, ref, path string) (models.FileStat, io.ReadCloser, error)
	WriteFile(ctx context.Context, ref string, req sandbox.FileWrite, src io.Reader) error
	ListDir(ctx context.Context, ref, path string) (sandbox.Listing, error)
	MakeDir(ctx context.Context, ref string, req sandbox.MkdirRequest) error
	DeleteFile(ctx context.Context, ref, path string, recursive bool) error
	ReadArchive(ctx context.Context, ref, path string) (models.FileStat, io.ReadCloser, error)
	WriteArchive(ctx context.Context, ref string, req sandbox.ArchiveWrite, src io.Reader) error
	Run(ctx context.Context, ref string, req sandbox.RunRequest) (models.Process, error)
	Processes(ctx context.Context, ref string) ([]models.Process, error)
	Process(ctx context.Context, ref, name string) (models.Process, error)
	Kill(ctx context.Context, ref, name string, force bool) (models.Process, error)
	Logs(ctx context.Context, ref, name string, w io.Writer) error
	FollowLogs(ctx context.Context, ref, name string, w io.Writer) (string, error)
	AttachProcess(ctx context.Context, ref, name string, open func() (io.Writer, error)) (models.Process, error)
	GrantSecret(ctx context.Context, ref, name string, req sandbox.GrantRequest) (models.Sandbox, error)
	UngrantSecret(ctx context.Context, ref, name string) (models.Sandbox, error)
	GrantSSHKey(ctx context.Context, ref, name string) (models.Sandbox, error)
	UngrantSSHKey(ctx context.Context, ref, name string) (models.Sandbox, error)
	GrantVPN(ctx context.Context, ref, name string) (models.Sandbox, error)
	UngrantVPN(ctx context.Context, ref, name string) (models.Sandbox, error)
	SetSandboxSecret(ctx context.Context, ref, name string, req sandbox.SandboxSecretRequest) (sandbox.SecretInfo, error)
	SandboxSecrets(ctx context.Context, ref string) ([]sandbox.SecretInfo, error)
	AttachPolicy(ctx context.Context, ref, name string) (models.Sandbox, error)
	DetachPolicy(ctx context.Context, ref string) (models.Sandbox, error)
	AddPort(ctx context.Context, ref string, hostPort uint16, req sandbox.PortRequest) (models.Port, error)
	RemovePort(ctx context.Context, ref string, hostPort uint16) error
	// ListPorts answers the forwards of one sandbox, or of every sandbox when ref is empty, in host port order.
	ListPorts(ctx context.Context, ref string) ([]models.Port, error)
}

// EgressLog is what shard policy logs prints: the newest decisions made for one sandbox, oldest first.
type EgressLog interface {
	// Read returns the newest records and how many older ones it left out.
	Read(sb models.Sandbox) ([]egress.Record, int, error)
	// Follow yields the newest records the log holds and then every one appended after, until ctx ends.
	Follow(ctx context.Context, sb models.Sandbox, yield func(egress.Record) error) error
}

// EgressCutHeader counts the older records an egress log read left out, and is absent when it left out none.
const EgressCutHeader = "Shard-Egress-Cut"

// Daemon is what GET /v0/daemon answers: the process on this socket, its substrate, its proxy ports and its tasks.
type Daemon struct {
	Version      string              `json:"version"`
	PID          int                 `json:"pid"`
	StartedAt    time.Time           `json:"started_at"`
	Socket       string              `json:"socket"`
	Provider     string              `json:"provider"`
	Capabilities models.Capabilities `json:"capabilities"`
	Proxy        Proxy               `json:"proxy"`
	Tasks        []TaskState         `json:"tasks"`
}

// TaskState is one supervised background task: whether it runs, how many times it restarted, and its last error.
type TaskState struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Restarts  int    `json:"restarts"`
	LastError string `json:"last_error,omitempty"`
}

// Proxy is where the egress proxy listens on the bridge gateway.
type Proxy struct {
	PlainPort int `json:"plain_port"`
	TLSPort   int `json:"tls_port"`
}

// Process is what the daemon says about itself, less the version the handler holds; it needs the provider.
type Process interface {
	Daemon() (Daemon, error)
}

// Handler answers the routes over one repository, the rules the host enforces, and the one orchestrator.
type Handler struct {
	version   string
	process   Process
	repo      sandbox.Reader
	enforcer  sandbox.Enforcer
	lifecycle Lifecycle
	stores    Stores
	egressLog EgressLog
	ssh       SSHServer
	log       *log.Logger
	// redact puts a secret's name in place of its value in a line the log keeps; nil keeps the line, which only a test does.
	redact func(string) string
	// followers counts the log follows that hold a stream open, per sandbox and in all.
	followers *followers
	// tokens is nil when the daemon keeps no sandbox tokens, which refuses each one.
	tokens *sandboxtoken.Store
}

// Option tunes a handler past what NewHandler requires.
type Option func(*Handler)

// WithFollowLimits caps the log follows one sandbox, and the whole daemon, hold open at once; a zero cap is the default.
func WithFollowLimits(perSandbox, all int) Option {
	return func(h *Handler) {
		h.followers = newFollowers(perSandbox, all)
	}
}

// WithTokens serves the sandbox tokens store keeps.
func WithTokens(store *sandboxtoken.Store) Option {
	return func(h *Handler) {
		h.tokens = store
	}
}

// NewHandler builds the mux; out takes what a handler cannot return: a write the client hung up on, and the cause behind a public text.
func NewHandler(version string, process Process, repo sandbox.Reader, enforcer sandbox.Enforcer, lifecycle Lifecycle, stores Stores, egressLog EgressLog, ssh SSHServer, redact func(string) string, out io.Writer, opts ...Option) http.Handler {
	h := &Handler{
		version:   version,
		process:   process,
		repo:      repo,
		enforcer:  enforcer,
		lifecycle: lifecycle,
		stores:    stores,
		egressLog: egressLog,
		ssh:       ssh,
		log:       log.New(out, "", log.LstdFlags),
		redact:    redact,
		followers: newFollowers(0, 0),
	}
	for _, opt := range opts {
		opt(h)
	}

	mux := http.NewServeMux()
	h.register(mux)

	return mux
}

// Class says who reaches a route: the TCP front forwards a public one, and only the daemon socket reaches a local one.
type Class string

const (
	Public Class = "public"
	Local  Class = "local"
)

// Scope is the one coarse right a token needs for a public route; the front enforces it and the spec names it.
type Scope string

const (
	// AnyToken is a route every valid token reaches whatever its scopes, so a client can learn what it speaks to before it acts.
	AnyToken      Scope = "any"
	SandboxRead   Scope = models.ScopeSandboxRead
	SandboxWrite  Scope = models.ScopeSandboxWrite
	SandboxDelete Scope = models.ScopeSandboxDelete
	Exec          Scope = models.ScopeExec
	SSH           Scope = models.ScopeSSH
	Secret        Scope = models.ScopeSecret
	Policy        Scope = models.ScopePolicy
	PortRead      Scope = models.ScopePortRead
	PortWrite     Scope = models.ScopePortWrite
	TokenWrite    Scope = models.ScopeTokenWrite
)

// Route is one method and pattern the daemon serves, and the scope a public one needs; a local one needs none.
type Route struct {
	Method  string
	Pattern string
	Class   Class
	Scope   Scope
	// Reach is what a sandbox token gets of a public route.
	Reach Reach
}

type localKey struct{}

// markLocal tells the error path a request came in on a local route, so it answers the whole cause.
func markLocal(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		next(w, r.WithContext(context.WithValue(r.Context(), localKey{}, true)))
	}
}

// isLocal says r came in on a local route; an unmarked request is public, so a path that misses the mark leaks nothing.
func isLocal(r *http.Request) bool {
	return r.Context().Value(localKey{}) != nil
}

// routeEntry binds a route to what serves it: a public one to the operation the spec names, a local one to a plain handler.
type routeEntry struct {
	Route
	op      huma.Operation
	serve   endpoint
	handler http.HandlerFunc
}

func public(method, pattern string, scope Scope, op huma.Operation, serve endpoint) routeEntry {
	return routeEntry{Route: Route{Method: method, Pattern: pattern, Class: Public, Scope: scope}, op: op, serve: serve}
}

// perSandbox opens a route to the sandbox tokens that name the sandbox in its path.
func perSandbox(e routeEntry) routeEntry {
	e.Reach = ReachSandbox

	return e
}

// unlimited opens a route to every sandbox token, as its answer names no sandbox or its handler filters it.
func unlimited(e routeEntry) routeEntry {
	e.Reach = ReachAll

	return e
}

func local(method, pattern string, handler http.HandlerFunc) routeEntry {
	return routeEntry{Route: Route{Method: method, Pattern: pattern, Class: Local}, handler: handler}
}

// routeTable is the single source of the daemon's routes, less the catch-all that answers an unknown path.
func (h *Handler) routeTable() []routeEntry {
	return []routeEntry{
		unlimited(public("GET", "/v0/version", AnyToken, operation("meta", "get-version", "Read the daemon and API versions", 0), typed(h.getVersion))),
		unlimited(public("GET", "/v0/capabilities", AnyToken, operation("meta", "get-capabilities", "List the lifecycle verbs and whether this server supports each", 0), typed(h.getCapabilities))),
		unlimited(public("GET", "/v0/scopes", AnyToken, operation("meta", "list-scopes", "List the scopes a token can carry", 0), typed(h.getScopes))),
		local("GET", "/v0/daemon", h.getDaemon),
		local("POST", "/v0/daemon/park", h.park),
		unlimited(public("GET", "/v0/sandboxes", SandboxRead, operation("sandboxes", "list-sandboxes", "List active sandboxes", 0), typed(h.listSandboxes))),
		perSandbox(public("GET", "/v0/sandboxes/{id}", SandboxRead, operation("sandboxes", "get-sandbox", "Read a sandbox and the egress rules the host enforces for it", 0), typed(h.getSandbox))),
		public("POST", "/v0/sandboxes", SandboxWrite, operation("sandboxes", "create-sandbox", "Create a sandbox", http.StatusCreated), documented(describeCreate, typed(h.createSandbox))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/start", SandboxWrite, operation("sandboxes", "start-sandbox", "Start a stopped sandbox with its saved files", 0), typed(h.startSandbox))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/stop", SandboxWrite, operation("sandboxes", "stop-sandbox", "Stop a sandbox and preserve its files", 0), typed(h.stopSandbox))),
		perSandbox(public("DELETE", "/v0/sandboxes/{id}", SandboxDelete, operation("sandboxes", "remove-sandbox", "Remove a sandbox and its files", 0), typed(h.removeSandbox))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/pause", SandboxWrite, operation("sandboxes", "pause-sandbox", "Save a sandbox's state and suspend it", 0), typed(h.pauseSandbox))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/resume", SandboxWrite, operation("sandboxes", "resume-sandbox", "Resume a paused sandbox from its saved state", 0), typed(h.resumeSandbox))),
		public("POST", "/v0/sandboxes/{id}/fork", SandboxWrite, operation("sandboxes", "fork-sandbox", "Create a sandbox from a running sandbox's memory and files", http.StatusCreated), typed(h.forkSandbox)),
		public("POST", "/v0/sandboxes/{id}/resize", SandboxWrite, operation("sandboxes", "resize-sandbox", "Change the memory, vCPU, disk or swap bounds of a stopped sandbox", 0), typed(h.resizeSandbox)),
		public("POST", "/v0/sandboxes/{id}/rebuild", SandboxWrite, operation("sandboxes", "rebuild-sandbox", "Move a running or stopped sandbox to another image and start it, or put it back on its old image", 0), typed(h.rebuildSandbox)),
		perSandbox(public("POST", "/v0/sandboxes/{id}/exec", Exec, operation("exec", "create-exec", "Execute a command in a running sandbox", http.StatusCreated), typed(h.createExec))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/exec", Exec, operation("exec", "list-execs", "List the execs of a sandbox", 0), typed(h.listExecs))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/exec/{exec}", Exec, operation("exec", "get-exec", "Read, wait for or attach to an exec", 0), raw[getExecInput](h.getExec, describeGetExec))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/ssh", SSH, operation("exec", "open-ssh", "Open an ssh connection into a running sandbox", http.StatusSwitchingProtocols), raw[sandboxPath](h.openSSH, describeSSH))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/exec/{exec}/kill", Exec, operation("exec", "kill-exec", "Send a signal to a running exec", 0), typed(h.killExec))),
		perSandbox(public("DELETE", "/v0/sandboxes/{id}/exec/{exec}", Exec, operation("exec", "delete-exec", "Forget an exec that ended", 0), typed(h.deleteExec))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/exec/{exec}/resize", Exec, operation("exec", "resize-exec", "Resize the terminal of an exec", 0), typed(h.resizeExec))),
		perSandbox(public("PUT", "/v0/sandboxes/{id}/files", Exec, operation("files", "write-file", "Copy a file into a running sandbox", http.StatusNoContent), raw[writeFileInput](h.putFile, describeWriteFile))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/files", Exec, operation("files", "read-file", "Copy a file out of a running sandbox", 0), raw[filePath](h.getFile, describeReadFile))),
		// A GET pattern also serves HEAD, so the stat needs its own, more specific one.
		perSandbox(public("HEAD", "/v0/sandboxes/{id}/files", Exec, operation("files", "stat-file", "Read the type, size and mode of a path", 0), raw[filePath](h.statFile, describeStatFile))),
		perSandbox(public("DELETE", "/v0/sandboxes/{id}/files", Exec, operation("files", "delete-file", "Delete a path", 0), typed(h.deleteFile))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/ls", Exec, operation("files", "list-dir", "List a directory", 0), raw[filePath](h.listDir, describeListDir))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/mkdir", Exec, operation("files", "make-dir", "Make a directory", 0), typed(h.makeDir))),
		perSandbox(public("PUT", "/v0/sandboxes/{id}/archive", Exec, operation("files", "write-archive", "Copy a directory into a running sandbox", http.StatusNoContent), raw[archiveInput](h.putArchive, describeWriteArchive))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/archive", Exec, operation("files", "read-archive", "Copy a directory out of a running sandbox", 0), raw[filePath](h.getArchive, describeReadArchive))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/processes", Exec, operation("processes", "run-process", "Run a named process under supervision in a running sandbox", http.StatusCreated), typed(h.runProcess))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/processes", SandboxRead, operation("processes", "list-processes", "List the processes of a sandbox", 0), typed(h.listProcesses))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/processes/{name}", SandboxRead, operation("processes", "get-process", "Read a process", 0), typed(h.getProcess))),
		perSandbox(public("POST", "/v0/sandboxes/{id}/processes/{name}/kill", Exec, operation("processes", "kill-process", "End a process and cancel its restarts", 0), typed(h.killProcess))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/processes/{name}/logs", SandboxRead, operation("processes", "get-process-logs", "Read or follow the output of a process", 0), raw[processLogsInput](h.processLogs, describeLogs))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/processes/{name}/attach", SandboxRead, operation("processes", "attach-process", "Wait for or attach to a process until its restart policy ends it", 0), raw[processPath](h.attachProcess, describeAttachProcess))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/egress-log", SandboxRead, operation("sandboxes", "get-sandbox-egress-log", "Read or follow the egress decisions of a sandbox", 0), raw[followInput](h.sandboxEgressLog, describeEgressLog))),
		perSandbox(public("GET", "/v0/sandboxes/{id}/secrets", Secret, operation("sandboxes", "list-sandbox-secrets", "List the secrets of a sandbox, never their values", 0), typed(h.listSandboxSecrets))),
		public("POST", "/v0/sandboxes/{id}/secrets/{name}", Secret, operation("sandboxes", "grant-secret", "Grant a secret to a sandbox", 0), typed(h.grantSecret)),
		perSandbox(public("PUT", "/v0/sandboxes/{id}/secrets/{name}", Secret, operation("sandboxes", "set-sandbox-secret", "Set or rotate a secret the sandbox owns", 0), documented(describeSetSandboxSecret, typed(h.setSandboxSecret)))),
		perSandbox(public("DELETE", "/v0/sandboxes/{id}/secrets/{name}", Secret, operation("sandboxes", "ungrant-secret", "Take a secret off a sandbox", 0), documented(describeUngrantSecret, typed(h.ungrantSecret)))),
		public("PUT", "/v0/sandboxes/{id}/policy", Policy, operation("sandboxes", "attach-policy", "Attach a policy to a sandbox", 0), typed(h.attachPolicy)),
		public("DELETE", "/v0/sandboxes/{id}/policy", Policy, operation("sandboxes", "detach-policy", "Detach the policy of a sandbox", 0), typed(h.detachPolicy)),
		public("GET", "/v0/ports", PortRead, operation("ports", "list-ports", "List the host ports forwarded into every sandbox", 0), typed(h.listPorts)),
		public("GET", "/v0/sandboxes/{id}/ports", PortRead, operation("ports", "list-sandbox-ports", "List the host ports forwarded into a sandbox", 0), typed(h.listSandboxPorts)),
		public("PUT", "/v0/sandboxes/{id}/ports/{host_port}", PortWrite, operation("ports", "put-port", "Forward a host port into a sandbox, or change that forward", 0), documented(describePutPort, typed(h.putPort))),
		public("DELETE", "/v0/sandboxes/{id}/ports/{host_port}", PortWrite, operation("ports", "remove-port", "Remove the forward on a host port", 0), typed(h.removePort)),
		public("POST", "/v0/snapshots", SandboxWrite, operation("snapshots", "create-snapshot", "Snapshot a sandbox", http.StatusCreated), typed(h.createSnapshot)),
		public("GET", "/v0/snapshots", SandboxRead, operation("snapshots", "list-snapshots", "List snapshots", 0), typed(h.listSnapshots)),
		public("GET", "/v0/snapshots/{ref}", SandboxRead, operation("snapshots", "get-snapshot", "Read a snapshot", 0), typed(h.getSnapshot)),
		public("DELETE", "/v0/snapshots/{ref}", SandboxDelete, operation("snapshots", "remove-snapshot", "Remove a snapshot", 0), typed(h.removeSnapshot)),
		public("GET", "/v0/policies", Policy, operation("policies", "list-policies", "List policies", 0), typed(h.listPolicies)),
		public("GET", "/v0/policies/{name}", Policy, operation("policies", "get-policy", "Read a policy", 0), typed(h.getPolicy)),
		public("PUT", "/v0/policies/{name}", Policy, operation("policies", "put-policy", "Create or replace a policy", 0), typed(h.putPolicy)),
		public("DELETE", "/v0/policies/{name}", Policy, operation("policies", "remove-policy", "Remove a policy", 0), typed(h.removePolicy)),
		public("GET", "/v0/secrets", Secret, operation("secrets", "list-secrets", "List secrets, never their values", 0), typed(h.listSecrets)),
		public("PUT", "/v0/secrets/{name}", Secret, operation("secrets", "put-secret", "Create or rotate a secret", 0), typed(h.putSecret)),
		public("DELETE", "/v0/secrets/{name}", Secret, operation("secrets", "remove-secret", "Remove a secret", 0), typed(h.removeSecret)),
		public("POST", "/v0/ssh-host-keys/scan", Secret, operation("ssh keys", "scan-ssh-host-key", "Ask a server for its host key", 0), typed(h.scanSSHHost)),
		public("GET", "/v0/ssh-keys", Secret, operation("ssh keys", "list-ssh-keys", "List ssh keys, never their private halves", 0), typed(h.listSSHKeys)),
		public("GET", "/v0/ssh-keys/{name}", Secret, operation("ssh keys", "get-ssh-key", "Read an ssh key, its servers and the sandboxes that hold it", 0), typed(h.getSSHKey)),
		public("POST", "/v0/ssh-keys", Secret, operation("ssh keys", "create-ssh-key", "Make an ssh key on the host and answer its public half", http.StatusCreated), typed(h.createSSHKey)),
		public("PUT", "/v0/ssh-keys/{name}", Secret, operation("ssh keys", "put-ssh-key", "Store or replace an ssh key", 0), typed(h.putSSHKey)),
		public("DELETE", "/v0/ssh-keys/{name}", Secret, operation("ssh keys", "remove-ssh-key", "Remove an ssh key", 0), typed(h.removeSSHKey)),
		public("PUT", "/v0/ssh-keys/{name}/servers", Secret, operation("ssh keys", "allow-ssh-server", "Log in to a server with an ssh key and allow it", 0), typed(h.allowSSHServer)),
		public("DELETE", "/v0/ssh-keys/{name}/servers", Secret, operation("ssh keys", "disallow-ssh-server", "Take a server off an ssh key", 0), typed(h.disallowSSHServer)),
		public("PUT", "/v0/sandboxes/{id}/ssh-keys/{name}", Secret, operation("sandboxes", "grant-ssh-key", "Let a sandbox log in with an ssh key", 0), typed(h.grantSSHKey)),
		public("DELETE", "/v0/sandboxes/{id}/ssh-keys/{name}", Secret, operation("sandboxes", "ungrant-ssh-key", "Take an ssh key off a sandbox", 0), typed(h.ungrantSSHKey)),
		public("GET", "/v0/vpns", Secret, operation("vpns", "list-vpns", "List VPNs, never what they sign in with", 0), typed(h.listVPNs)),
		public("GET", "/v0/vpns/{name}", Secret, operation("vpns", "get-vpn", "Read a VPN, what is behind it and the sandboxes that hold it", 0), typed(h.getVPN)),
		public("PUT", "/v0/vpns/{name}", Secret, operation("vpns", "put-vpn", "Store or replace a VPN and connect it", 0), typed(h.putVPN)),
		public("PUT", "/v0/vpns/{name}/owner", Secret, operation("vpns", "put-vpn-owner", "Say whose VPN it is, without reconnecting it", 0), typed(h.putVPNOwner)),
		public("DELETE", "/v0/vpns/{name}", Secret, operation("vpns", "remove-vpn", "Disconnect and remove a VPN", 0), typed(h.removeVPN)),
		public("PUT", "/v0/sandboxes/{id}/vpns/{name}", Secret, operation("sandboxes", "grant-vpn", "Let a sandbox use a VPN", 0), typed(h.grantVPN)),
		public("DELETE", "/v0/sandboxes/{id}/vpns/{name}", Secret, operation("sandboxes", "ungrant-vpn", "Take a VPN off a sandbox", 0), typed(h.ungrantVPN)),
		public("POST", "/v0/tokens", TokenWrite, operation("tokens", "create-token", "Create a token limited to given sandboxes", http.StatusCreated), documented(describeCreateToken, typed(h.createToken))),
		public("DELETE", "/v0/tokens/{id}", TokenWrite, operation("tokens", "revoke-token", "Revoke a token made over the API", 0), documented(describeRevokeToken, typed(h.revokeToken))),
		local("POST", "/v0/tokens/use", h.useToken),
		local("POST", "/v0/tokens/live", h.liveTokens),
		local("GET", "/v0/images", h.listImages),
		local("POST", "/v0/images/pull", h.pullImage),
		local("POST", "/v0/images/load", h.loadImage),
		local("POST", "/v0/images/prune", h.pruneImages),
		// An image reference carries slashes, so it is the rest of the path and not one segment of it.
		local("DELETE", "/v0/images/{ref...}", h.removeImage),
	}
}

// Routes lists every route the daemon serves, which the front and the spec both read.
func Routes() []Route {
	// The zero Handler is enough: Routes reads only each method and pattern, never a handler.
	var h Handler
	entries := h.routeTable()
	routes := make([]Route, 0, len(entries))
	for _, e := range entries {
		routes = append(routes, e.Route)
	}

	return routes
}

// APIVersion is the path prefix of every route, which a client checks before it trusts the shape of an answer.
const APIVersion = "v0"

type versionResponse struct {
	Version    string `json:"version"`
	APIVersion string `json:"api_version"`
}

// Capabilities is every lifecycle verb, swap and disk grow, and whether this server supports each, the same thirteen keys for every provider.
type Capabilities struct {
	Create bool `json:"create"`
	Start  bool `json:"start"`
	Stop   bool `json:"stop"`
	Remove bool `json:"remove"`
	Pause  bool `json:"pause"`
	Resume bool `json:"resume"`
	Fork   bool `json:"fork"`
	// Snapshot is the copy of a stopped sandbox's files, which every provider makes.
	Snapshot bool `json:"snapshot" doc:"Whether a stopped sandbox's files can be saved as a snapshot."`
	Port     bool `json:"port"`
	// Swap is a swap file on the sandbox's own disk, which only a VM provider makes.
	Swap bool `json:"swap" doc:"Whether a sandbox can have a swap file, which only firecracker and vz make."`
	// Resize changes a stopped sandbox's memory, vCPU and swap bounds, which every provider does. Optional, as a daemon from before it omits it.
	Resize bool `json:"resize" required:"false" doc:"Whether a stopped sandbox's memory, vCPU and swap bounds can change. Older daemons leave it out."`
	// DiskGrow is a resize that grows the disk, which every provider does. Optional, as a daemon from before it omits it.
	DiskGrow bool `json:"disk_grow" required:"false" doc:"Whether a resize can grow the disk. Older daemons leave it out."`
	// Rebuild moves a sandbox to another image, which a VM provider does not do. Optional, as a daemon from before it omits it.
	Rebuild bool `json:"rebuild" required:"false" doc:"Whether a sandbox can move to another image and keep chosen folders. Older daemons leave it out."`
}

// ScopesResponse lists every scope a token can carry, never the caller's own.
type ScopesResponse struct {
	Scopes []models.Scope `json:"scopes"`
}

// sandboxesResponse is the page: the rows, the cursor of the next page or null, and what could not be read.
type sandboxesResponse struct {
	Sandboxes []Sandbox `json:"sandboxes"`
	Next      *string   `json:"next"`
	// Warnings names the records the daemon could not read, one string each, beside the ones it could.
	Warnings []string `json:"warnings,omitempty"`
}

// ErrorObject is a code for a program, a line for a human, the holders an in_use names, and the shell code a command_not_started carries.
type ErrorObject struct {
	Code     models.Code `json:"code" doc:"What a program matches on: invalid_request, body_too_large, not_found, sandbox_not_running, sandbox_not_stopped, sandbox_not_paused, sandbox_live, sandbox_failed, no_checkpoint, checkpoint_incompatible, checkpoint_locked_session, unsupported, in_use, name_taken, exec_exited, exec_running, exec_limit, no_process, process_limit, unauthorized, forbidden, connection_limit, token_limit, timeout, command_not_started, vpn_overlap, vpn_key_in_use, vpn_join_failed, vpn_limit, vpn_host_full or internal. A later daemon may add a code, so a client must take one it does not know."`
	Message  string      `json:"message" doc:"A line for a human; match on code, never on this text."`
	Holders  []string    `json:"holders,omitempty" doc:"The sandboxes or snapshots that hold the resource, with in_use."`
	ExitCode int         `json:"exit_code,omitempty" doc:"The exit code of the command that never started, with command_not_started."`
}

func (h *Handler) getVersion(context.Context, *struct{}) (*reply[versionResponse], error) {
	return answer(versionResponse{Version: h.version, APIVersion: APIVersion}, nil)
}

func (h *Handler) getCapabilities(context.Context, *struct{}) (*reply[Capabilities], error) {
	d, err := h.process.Daemon()
	if err != nil {
		return nil, fail(err)
	}

	return answer(capabilitiesOf(d.Capabilities), nil)
}

func (h *Handler) getScopes(context.Context, *struct{}) (*reply[ScopesResponse], error) {
	return answer(ScopesResponse{Scopes: models.Scopes}, nil)
}

// capabilitiesOf answers true for the verbs every provider runs, and the provider's own answer for the optional ones.
func capabilitiesOf(c models.Capabilities) Capabilities {
	return Capabilities{Create: true, Start: true, Stop: true, Remove: true, Pause: c.Pause, Resume: c.Resume, Fork: c.Fork, Snapshot: true, Port: c.Port, Swap: c.Swap, Resize: true, DiskGrow: c.DiskGrow, Rebuild: c.Rebuild}
}

func (h *Handler) getDaemon(w http.ResponseWriter, r *http.Request) {
	d, err := h.process.Daemon()
	if err != nil {
		h.writeError(w, r, err)

		return
	}
	d.Version = h.version

	h.writeJSON(w, http.StatusOK, d)
}

// Parker is a lifecycle that can park every sandbox for a host shutdown.
type Parker interface {
	Park(ctx context.Context, report func(string)) (sandbox.ParkResult, error)
}

// park stops every running sandbox for a host shutdown; only the shutdown unit on this host calls it, over the socket.
func (h *Handler) park(w http.ResponseWriter, r *http.Request) {
	parker, ok := h.lifecycle.(Parker)
	if !ok {
		h.writeError(w, r, models.ErrUnsupported)

		return
	}

	result, err := parker.Park(r.Context(), func(line string) { h.log.Print(line) })
	// A sandbox that would not park is counted and logged already; an error is a list that failed, so the sweep is
	// incomplete whatever it parked before, and the unit must fail. The counts are in the log either way.
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, http.StatusOK, result)
}

type listSandboxesInput struct {
	All    bool   `query:"all" doc:"List stopped sandboxes too."`
	Limit  int    `query:"limit" minimum:"1" doc:"The most items on a page; absent returns the whole list."`
	Cursor string `query:"cursor" doc:"The next value of the previous page; this page starts after it."`
}

func (h *Handler) listSandboxes(ctx context.Context, in *listSandboxesInput) (*reply[sandboxesResponse], error) {
	q, err := paged(in.Limit, in.Cursor, sandboxstate.ValidID)
	if err != nil {
		return nil, fail(err)
	}

	sandboxes, unreadable := sandbox.List(h.repo, in.All)

	// A record that does not read may be any sandbox's, so a sandbox token hears of none.
	if token, limited := limitOf(ctx); limited {
		unreadable = nil
		sandboxes = slices.DeleteFunc(sandboxes, func(sb models.Sandbox) bool { return !token.Reaches(sb) })
	}

	warnings, err := partial[*sandboxstate.UnreadableError](unreadable, h.warning)
	if err != nil {
		return nil, fail(err)
	}

	sandboxes, next := page(sandboxes, q, func(sb models.Sandbox) string { return sb.ID })

	rows := make([]Sandbox, 0, len(sandboxes))
	for _, sb := range sandboxes {
		rows = append(rows, PublicSandbox(sb))
	}

	return answer(sandboxesResponse{Sandboxes: rows, Next: next, Warnings: warnings}, nil)
}

type getSandboxInput struct {
	ID   string `path:"id" doc:"The sandbox id or name."`
	Wait bool   `query:"wait" doc:"Wait until a pending create finishes, then answer."`
}

// getSandbox answers the public record two ways: wait blocks until a pending create lands, the default reads now.
func (h *Handler) getSandbox(ctx context.Context, in *getSandboxInput) (*reply[Inspection], error) {
	if in.Wait {
		if err := h.lifecycle.WaitState(ctx, in.ID); err != nil {
			return nil, fail(err)
		}
	}

	insp, err := sandbox.Inspect(h.repo, h.enforcer, in.ID)
	if err != nil {
		return nil, fail(err)
	}

	return answer(PublicInspection(insp), nil)
}

func (h *Handler) sandboxEgressLog(w http.ResponseWriter, r *http.Request) {
	id, err := h.repo.Resolve(r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	sb, err := h.repo.Get(id)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	// This handler reads the log around the Service, so it repeats the guard the lifecycle verbs get for free.
	if err := sandbox.FailedGuard(id, sb); err != nil {
		h.writeError(w, r, err)

		return
	}

	follow, err := boolQuery(r, "follow")
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	if follow {
		h.followEgressLog(w, r, sb)

		return
	}

	records, cut, err := h.egressLog.Read(sb)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	if cut > 0 {
		w.Header().Set(EgressCutHeader, strconv.Itoa(cut))
	}
	h.writeJSON(w, http.StatusOK, listOf(records))
}

// describeEgressLog names the three answers of sandboxEgressLog: the decisions, a line each with follow, or a message each over a WebSocket.
func describeEgressLog(registry huma.Registry, op *huma.Operation) {
	op.Responses["200"] = &huma.Response{
		Description: "The egress decisions, oldest first; with follow one decision per line until the sandbox stops, fails or is removed.",
		Headers:     map[string]*huma.Header{EgressCutHeader: {Description: "The older decisions the read left out; absent when it left out none.", Schema: &huma.Schema{Type: huma.TypeInteger}}},
		Content: map[string]*huma.MediaType{
			"application/json":     {Schema: schemaOf[[]egress.Record](registry)},
			"application/x-ndjson": {Schema: schemaOf[egress.Record](registry)},
		},
	}
	op.Responses["101"] = upgrade("A WebSocket follow with follow=true: one egress decision per text message, until the sandbox stops, fails or is removed.", nil)
}

type grantInput struct {
	ID   string `path:"id" doc:"The sandbox id or name."`
	Name string `path:"name" doc:"The secret name."`
}

// grantBody is a grant's input; no body puts the placeholder in a variable of the secret's name.
type grantBody struct {
	ID   string `path:"id" doc:"The sandbox id or name."`
	Name string `path:"name" doc:"The secret name."`
	Body *sandbox.GrantRequest
}

func (h *Handler) grantSecret(ctx context.Context, in *grantBody) (*reply[Sandbox], error) {
	var req sandbox.GrantRequest
	if in.Body != nil {
		req = *in.Body
	}

	return publicReply(h.lifecycle.GrantSecret(ctx, in.ID, in.Name, req))
}

func (h *Handler) ungrantSecret(ctx context.Context, in *grantInput) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.UngrantSecret(ctx, in.ID, in.Name))
}

// sandboxSecretBody is a set's input; the value is required, so Huma refuses a body without one.
type sandboxSecretBody struct {
	ID   string `path:"id" doc:"The sandbox id or name."`
	Name string `path:"name" doc:"The secret name."`
	Body sandbox.SandboxSecretRequest
}

func (h *Handler) setSandboxSecret(ctx context.Context, in *sandboxSecretBody) (*reply[sandbox.SecretInfo], error) {
	info, err := h.lifecycle.SetSandboxSecret(ctx, in.ID, in.Name, in.Body)
	info.Destinations = listOf(info.Destinations)

	return answer(info, err)
}

// sandboxSecretsResponse is every secret one sandbox holds, its own and its grants, never with a value.
type sandboxSecretsResponse struct {
	Secrets []sandbox.SecretInfo `json:"secrets"`
}

func (h *Handler) listSandboxSecrets(ctx context.Context, in *sandboxPath) (*reply[sandboxSecretsResponse], error) {
	infos, err := h.lifecycle.SandboxSecrets(ctx, in.ID)
	for i := range infos {
		infos[i].Destinations = listOf(infos[i].Destinations)
	}

	return answer(sandboxSecretsResponse{Secrets: listOf(infos)}, err)
}

// describeSetSandboxSecret says what a set may change on a live sandbox, which the schema cannot.
func describeSetSandboxSecret(_ huma.Registry, op *huma.Operation) {
	op.Description = "The sandbox owns the secret: its value lives on the host, never in the guest, and goes when the sandbox is removed. Another sandbox may use the same name and placeholder. A new value or destinations take effect on the next request in any state. A new secret with no_env goes into a running or paused sandbox the proxy already fronts; a new secret with a variable, or a new placeholder or variable, takes a created or stopped sandbox, and is otherwise 409 sandbox_live."
}

// describeUngrantSecret says the one route takes both kinds of secret off.
func describeUngrantSecret(_ huma.Registry, op *huma.Operation) {
	op.Description = "Takes off a grant of a host secret, or a secret the sandbox owns together with its value. A name the sandbox does not hold answers 200 with the record as it is. Only a secret with no variable comes off a running or paused sandbox; one with a variable takes a created or stopped sandbox. A sandbox still pending refuses it with 409, since its create has not stored the secret yet."
}

func (h *Handler) attachPolicy(ctx context.Context, in *sandboxRequest[sandbox.PolicyAttachRequest]) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.AttachPolicy(ctx, in.ID, in.Body.Policy))
}

func (h *Handler) detachPolicy(ctx context.Context, in *sandboxPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.DetachPolicy(ctx, in.ID))
}

// publicReply answers the record a verb returns, less its host side.
func publicReply(sb models.Sandbox, err error) (*reply[Sandbox], error) {
	if err != nil {
		return nil, fail(err)
	}

	return &reply[Sandbox]{Body: PublicSandbox(sb)}, nil
}

type createInput struct {
	Wait bool `query:"wait" doc:"Answer once the sandbox leaves pending; with Accept: application/x-ndjson the pull streams first."`
	Body sandbox.CreateRequest
}

// createSandbox checks the scopes before anything is created, then answers in one of the two shapes describeCreate names.
func (h *Handler) createSandbox(ctx context.Context, in *createInput) (*rawReply, error) {
	req := in.Body
	if err := checkCreateScopes(ctx, req); err != nil {
		return nil, fail(err)
	}

	return &rawReply{Body: func(hctx huma.Context) {
		r, w := humago.Unwrap(hctx)
		h.create(w, guardRemote(r), in.Wait, req)
	}}, nil
}

// guardRemote marks a create the front forwarded, so its pull keeps to the daemon's registries and never reaches a private address.
func guardRemote(r *http.Request) *http.Request {
	if _, stamped := r.Context().Value(scopesKey{}).([]string); !stamped {
		return r
	}

	return r.WithContext(registry.WithGuard(r.Context()))
}

// create answers the new record at once, or with wait once it leaves pending, streaming the pull when asked.
func (h *Handler) create(w http.ResponseWriter, r *http.Request, wait bool, req sandbox.CreateRequest) {
	if wait && streamed(r) {
		streamProgress(h, w, r, http.StatusCreated, "create", createLines, func(ctx context.Context) (CreateLine, error) {
			sb, err := h.lifecycle.CreateAndWait(ctx, req)
			if err != nil {
				return CreateLine{}, err
			}
			out := PublicSandbox(sb)

			return CreateLine{Sandbox: &out}, nil
		})

		return
	}

	create := h.lifecycle.Create
	if wait {
		create = h.lifecycle.CreateAndWait
	}

	sb, err := create(r.Context(), req)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, http.StatusCreated, PublicSandbox(sb))
}

// describeCreate names both shapes of the 201: the record, or the pull's events and then the record, one JSON line each.
func describeCreate(registry huma.Registry, op *huma.Operation) {
	op.Description = "A create that names secrets, ssh keys or vpns, or sets sandbox_secrets, also needs the secret:* scope, one that names a policy needs policy:*, and one that forwards ports needs port:write; without it the answer is 403 forbidden."
	op.Responses["201"] = &huma.Response{Description: "The sandbox, or with wait and Accept: application/x-ndjson one CreateLine per pull event and then the sandbox. An error after the first line ends the stream with a CreateLine whose error is set, and no sandbox.", Content: map[string]*huma.MediaType{
		"application/json":     {Schema: schemaOf[Sandbox](registry)},
		"application/x-ndjson": {Schema: schemaOf[CreateLine](registry)},
	}}
}

// ScopesHeader carries the token's scopes from the TCP front to the daemon. The front stamps it on every request it forwards and strips any client copy; a request with no such header reached the socket directly.
const ScopesHeader = "X-Shard-Scopes"

// scopeError maps an unauthorized named or copied grant to 403.
type scopeError struct {
	scope  Scope
	named  string
	action string
}

func (e *scopeError) Error() string {
	return fmt.Sprintf("the token does not carry the %q scope, which a %s a %s needs; use a token that carries it", e.scope, e.action, e.named)
}

func (e *scopeError) Public() string { return e.Error() }

// checkCreateScopes refuses a create that names a secret or a policy, or forwards a port, the stamped scopes do not reach. No header means the request reached the daemon socket directly, which keeps every right.
func checkCreateScopes(ctx context.Context, req sandbox.CreateRequest) error {
	if err := checkGrantScopes(ctx, "create that names", append(slices.Clone(req.Secrets), ownedNames(req.SandboxSecrets)...), req.SSHKeys, req.VPNs, req.Policy); err != nil {
		return err
	}

	scopes, stamped := ctx.Value(scopesKey{}).([]string)
	if stamped && len(req.Ports) > 0 && !scopesCover(scopes, PortWrite) {
		return &scopeError{scope: PortWrite, named: "host port", action: "create that forwards"}
	}

	return nil
}

// ownedNames is the names of the secrets a create gives the sandbox, which need the secret scope as a grant does.
func ownedNames(specs []sandbox.SandboxSecretSpec) []string {
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}

	return names
}

func checkGrantScopes(ctx context.Context, action string, secrets, sshKeys, vpns []string, policy string) error {
	scopes, stamped := ctx.Value(scopesKey{}).([]string)
	if !stamped {
		return nil
	}

	if len(secrets) > 0 && !scopesCover(scopes, Secret) {
		return &scopeError{scope: Secret, named: "secret", action: action}
	}
	if len(sshKeys) > 0 && !scopesCover(scopes, Secret) {
		return &scopeError{scope: Secret, named: "ssh key", action: action}
	}
	if len(vpns) > 0 && !scopesCover(scopes, Secret) {
		return &scopeError{scope: Secret, named: "vpn", action: action}
	}
	if policy != "" && !scopesCover(scopes, Policy) {
		return &scopeError{scope: Policy, named: "policy", action: action}
	}

	return nil
}

// stampedScopes reads the scopes the front stamped; stamped is false when no header is present, the local socket.
func stampedScopes(header http.Header) ([]string, bool) {
	values, ok := header[http.CanonicalHeaderKey(ScopesHeader)]
	if !ok {
		return nil, false
	}

	var scopes []string
	for _, value := range values {
		for s := range strings.SplitSeq(value, ",") {
			if s = strings.TrimSpace(s); s != "" {
				scopes = append(scopes, s)
			}
		}
	}

	return scopes, true
}

// scopesCover reports whether the stamped scopes reach need; no scopes, or a "*" scope, reaches every one, as the front's covers() does.
func scopesCover(scopes []string, need Scope) bool {
	if len(scopes) == 0 {
		return true
	}

	for _, s := range scopes {
		if s == models.ScopeAll || s == string(need) {
			return true
		}
	}

	return false
}

func (h *Handler) startSandbox(ctx context.Context, in *sandboxPath) (*reply[Sandbox], error) {
	sb, err := h.lifecycle.Start(ctx, in.ID)
	// A start the substrate broke, not one it refused, is named in the daemon log beside the client's answer (SHARD-416).
	if status, _ := classify(err); err != nil && status >= http.StatusInternalServerError {
		h.logCause("start sandbox "+in.ID, err)
	}

	return publicReply(sb, err)
}

func (h *Handler) stopSandbox(ctx context.Context, in *sandboxBody[sandbox.StopRequest]) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.Stop(ctx, in.ID, value(in.Body)))
}

type removeInput struct {
	ID    string `path:"id" doc:"The sandbox id or name."`
	Force bool   `query:"force" doc:"Stop the sandbox first if it is running or paused."`
}

func (h *Handler) removeSandbox(ctx context.Context, in *removeInput) (*struct{}, error) {
	return done(h.lifecycle.Remove(ctx, in.ID, in.Force))
}

func (h *Handler) pauseSandbox(ctx context.Context, in *sandboxPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.Pause(ctx, in.ID))
}

func (h *Handler) resumeSandbox(ctx context.Context, in *sandboxPath) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.Resume(ctx, in.ID))
}

func (h *Handler) resizeSandbox(ctx context.Context, in *sandboxRequest[sandbox.ResizeRequest]) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.Resize(ctx, in.ID, in.Body))
}

func (h *Handler) rebuildSandbox(ctx context.Context, in *sandboxRequest[sandbox.RebuildRequest]) (*reply[Sandbox], error) {
	return publicReply(h.lifecycle.Rebuild(ctx, in.ID, in.Body))
}

func (h *Handler) forkSandbox(ctx context.Context, in *sandboxBody[sandbox.CopyRequest]) (*reply[Sandbox], error) {
	checked := sandbox.WithForkCheck(ctx, func(source models.Sandbox) error {
		return checkGrantScopes(ctx, "fork that copies", append(slices.Clone(source.Secrets), source.SandboxSecrets...), source.SSHKeys, source.VPNs, source.Policy)
	})
	return publicReply(h.lifecycle.Fork(checked, in.ID, value(in.Body)))
}

// classify maps what a typed error refused to the status and the code that say so; anything untyped broke.
func classify(err error) (int, models.Code) {
	var invalid *sandboxstate.ValidationError
	var request *sandbox.RequestError
	var nameTaken *sandboxstate.NameTakenError
	var state *sandbox.StateError
	var unavailable *sandbox.UnavailableError
	var held *sandbox.HeldError
	var attached *sandbox.AttachedError
	var execExited *sandbox.ExecExitedError
	var execRunning *sandbox.ExecRunningError
	var execLimit *sandbox.ExecLimitError
	var followLimit *FollowLimitError
	var sshLimit *sshd.LimitError
	var substrateTimeout *sandbox.SubstrateTimeoutError
	var tooLarge *http.MaxBytesError
	var scope *scopeError
	var reach *reachError
	var tokenLimit *sandboxtoken.LimitError
	var registryRefused *image.RegistryNotAllowedError
	var fileNotFound *sandbox.FileNotFoundError
	var notStarted *models.CommandNotStartedError
	var fileInvalid *sandbox.FileInvalidError
	var imageGone *sandbox.ImageGoneError
	var noCABundle *sandbox.NoCABundleError
	var portNotFound *sandbox.PortNotFoundError
	var portInUse *sandbox.PortInUseError
	var incompatible *models.CheckpointIncompatibleError
	var lockedSession *models.CheckpointLockedSessionError
	var cleanup *sandbox.CleanupError
	var parked *sandbox.ParkedError
	var sshUnreachable *sshproxy.UnreachableError
	var sshHostKey *sshproxy.HostKeyError
	var sshRefused *sshproxy.RefusedError
	var vpnOverlap *sandbox.VPNOverlapError
	var vpnKey *vpn.KeyInUseError
	var vpnJoin *vpn.JoinError
	var vpnLimit *vpn.LimitError
	var vpnFull *vpn.HostFullError

	switch {
	// A cleanup that failed broke the daemon, and it outranks the refusal it followed, whose status would invite a retry.
	case errors.As(err, &cleanup):
		return http.StatusInternalServerError, models.CodeInternal
	case errors.As(err, &scope), errors.As(err, &reach), errors.As(err, &registryRefused):
		return http.StatusForbidden, models.CodeForbidden
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, models.CodeBodyTooLarge
	case errors.As(err, &invalid), errors.As(err, &request), errors.As(err, &fileInvalid), errors.As(err, &noCABundle), errors.Is(err, image.ErrBadReference):
		return http.StatusBadRequest, models.CodeInvalidRequest
	case errors.Is(err, sandboxstate.ErrNotFound), errors.Is(err, sandboxstate.ErrSnapshotNotFound), errors.Is(err, egress.ErrNotFound),
		errors.Is(err, secret.ErrNotFound), errors.Is(err, sshkey.ErrNotFound), errors.Is(err, vpn.ErrNotFound), errors.Is(err, image.ErrNotFound), errors.As(err, &fileNotFound), errors.As(err, &imageGone), errors.As(err, &portNotFound), errors.Is(err, sandboxtoken.ErrNotFound):
		return http.StatusNotFound, models.CodeNotFound
	case errors.As(err, &nameTaken), errors.Is(err, sshkey.ErrExists):
		return http.StatusConflict, models.CodeNameTaken
	// A process name the sandbox never ran is a missing resource, so it answers 404 with its own code.
	case errors.As(err, &state) && state.Code == models.CodeNoProcess:
		return http.StatusNotFound, models.CodeNoProcess
	case errors.As(err, &state):
		return http.StatusConflict, state.Code
	case errors.As(err, &unavailable):
		return http.StatusConflict, models.CodeSandboxNotRunning
	case errors.As(err, &incompatible):
		return http.StatusConflict, models.CodeCheckpointIncompatible
	case errors.As(err, &lockedSession):
		return http.StatusConflict, models.CodeCheckpointLockedSession
	case errors.As(err, &execExited):
		return http.StatusConflict, models.CodeExecExited
	case errors.As(err, &execRunning):
		return http.StatusConflict, models.CodeExecRunning
	case errors.As(err, &execLimit):
		return http.StatusTooManyRequests, models.CodeExecLimit
	case errors.As(err, &tokenLimit):
		return http.StatusTooManyRequests, models.CodeTokenLimit
	case errors.As(err, &followLimit), errors.As(err, &sshLimit):
		return http.StatusTooManyRequests, models.CodeConnectionLimit
	// A parked daemon holds the host for its shutdown, which no client can wait out on this daemon.
	case errors.As(err, &held), errors.As(err, &attached), errors.As(err, &portInUse), errors.As(err, &parked):
		return http.StatusConflict, models.CodeInUse
	case errors.Is(err, models.ErrUnsupported):
		return http.StatusConflict, models.CodeUnsupported
	case errors.As(err, &substrateTimeout):
		return http.StatusGatewayTimeout, models.CodeTimeout
	case errors.As(err, &sshUnreachable):
		return http.StatusUnprocessableEntity, models.CodeSSHUnreachable
	case errors.As(err, &sshHostKey):
		return http.StatusUnprocessableEntity, models.CodeSSHHostKeyMismatch
	case errors.As(err, &sshRefused):
		return http.StatusUnprocessableEntity, models.CodeSSHLoginRefused
	case errors.As(err, &vpnOverlap):
		return http.StatusConflict, models.CodeVPNOverlap
	case errors.As(err, &vpnKey):
		return http.StatusConflict, models.CodeVPNKeyInUse
	case errors.As(err, &vpnJoin):
		return http.StatusUnprocessableEntity, models.CodeVPNJoinFailed
	case errors.As(err, &vpnLimit):
		return http.StatusUnprocessableEntity, models.CodeVPNLimit
	case errors.As(err, &vpnFull):
		return http.StatusConflict, models.CodeVPNHostFull
	case errors.As(err, &notStarted):
		return http.StatusUnprocessableEntity, models.CodeCommandNotStarted
	default:
		return http.StatusInternalServerError, models.CodeInternal
	}
}

// maxBody caps a JSON body, which the decoder holds whole; no route needs more than a few KiB.
const maxBody = 1 << 20

var bodyTooLarge = fmt.Sprintf("the request body exceeds %d MiB; send a smaller JSON body", maxBody>>20)

// decode reads a JSON body into out. An empty body is the zero value; a field no route knows is refused.
func decode(w http.ResponseWriter, r *http.Request, out any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()

	err := dec.Decode(out)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return &sandbox.RequestError{Err: fmt.Errorf("decode the request body: %w", err)}
	}

	// The decoder stops after one value, so the rest is read to its end and padding meets the cap before a verb runs.
	err = dec.Decode(&json.RawMessage{})
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return &sandbox.RequestError{Err: fmt.Errorf("decode the request body: %w", err)}
	}

	return &sandbox.RequestError{Err: errors.New("decode the request body: it holds more than one JSON value")}
}

// boolQuery reads a flag like ?all=true. An absent flag is false; a value that is not a bool is refused.
func boolQuery(r *http.Request, name string) (bool, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return false, nil
	}

	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, &sandbox.RequestError{Err: fmt.Errorf("the query %s=%q is not a boolean", name, raw)}
	}

	return value, nil
}

// partial turns a list's joined error into one warning per record of type U it could not read, each through warn; anything else failed the list itself.
func partial[U error](err error, warn func(error) string) ([]string, error) {
	if err == nil {
		return nil, nil
	}

	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}

	warnings := make([]string, 0, len(errs))
	for _, e := range errs {
		if _, ok := errors.AsType[U](e); !ok {
			return nil, err
		}
		warnings = append(warnings, warn(e))
	}

	return warnings, nil
}

// warning is a public list's line for a record it could not read: what its type made public, with the cause in the log.
func (h *Handler) warning(err error) string {
	public := publicText(models.CodeInternal, err)
	if public != err.Error() {
		h.logCause("a list warning", err)
	}

	return public
}

// writeError answers err with the status and the code its type says, and the holders when a store entry is held.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	body := h.errorBody(r, err)
	h.writeJSON(w, body.status, body)
}

// errorBody is what err answers on r's route, with the cause in the log; a stream that already sent its status writes only the object.
func (h *Handler) errorBody(r *http.Request, err error) *apiError {
	body := refusal(err, isLocal(r))
	h.logCause(r.Method+" "+r.URL.Path, body.cause)

	return body
}

// refusal is the status and the object err answers: the whole of it on a local route, else only what its type made public, and the cause it left out.
func refusal(err error, local bool) *apiError {
	status, code := classify(err)
	message := err.Error()
	if !local {
		message = publicText(code, err)
	}

	body := &apiError{status: status, Object: ErrorObject{Code: code, Message: message}}
	if message != err.Error() {
		body.cause = err
	}

	var held *sandbox.HeldError
	if errors.As(err, &held) {
		body.Object.Holders = held.Users
	}

	var notStarted *models.CommandNotStartedError
	if errors.As(err, &notStarted) {
		body.Object.ExitCode = notStarted.Code
	}

	return body
}

// internalText is what a public route answers for a failure no error type made public.
const internalText = "the daemon could not complete the request; the daemon log has the cause"

// genericText answers a refusal whose error made nothing public; a code it lacks answers internalText.
var genericText = map[models.Code]string{
	models.CodeInvalidRequest: "the request is not valid",
	models.CodeBodyTooLarge:   "the request body is larger than the route accepts",
	models.CodeNotFound:       "what the request names does not exist",
	models.CodeForbidden:      "the token does not cover this request",
	models.CodeUnsupported:    "the provider does not support this verb",
}

// message is what the caller reads about err: the whole of it on a local route, else only what its type made public, with the cause in the log.
func (h *Handler) message(r *http.Request, code models.Code, err error) string {
	if isLocal(r) {
		return err.Error()
	}

	public := publicText(code, err)
	if public != err.Error() {
		h.logCause(r.Method+" "+r.URL.Path, err)
	}

	return public
}

// publicText is what err's type made public, else the fixed text its code answers.
func publicText(code models.Code, err error) string {
	if code == models.CodeBodyTooLarge {
		return bodyTooLarge
	}
	if public, ok := sandbox.PublicText(err); ok {
		return public
	}
	if public, ok := genericText[code]; ok {
		return public
	}

	return internalText
}

// logCause keeps what a public text left out, less every secret value; a nil cause left nothing out.
func (h *Handler) logCause(what string, cause error) {
	if cause == nil {
		return
	}

	h.log.Printf("api: %s: %s", what, h.redacted(cause.Error()))
}

func (h *Handler) redacted(text string) string {
	if h.redact == nil {
		return text
	}

	return h.redact(text)
}

// writeJSON encodes first, so a value that cannot be encoded never leaves a 200 with half a body.
func (h *Handler) writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		h.log.Printf("api: encode the response: %v", err)
		body = fmt.Appendf(nil, `{"error":{"code":%q,"message":%q}}`, models.CodeInternal, internalText)
		status = http.StatusInternalServerError
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is on its way, so the one thing left to do with a client that hung up is to say so.
	if _, err := w.Write(body); err != nil {
		h.log.Printf("api: write the response: %v", err)
	}
}
