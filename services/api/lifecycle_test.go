package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// fakeLifecycle answers every verb with err, or with a record named after the reference it was given.
type fakeLifecycle struct {
	err error

	created sandbox.CreateRequest
	// guarded is whether the create's pull would refuse a private address, as one the front forwarded does.
	guarded bool
	// createdID is the id Create answers, so a ?wait re-read can point at a record the test seeded.
	createdID string
	// repo is where a waited create reads the record it settled into.
	repo *sandboxstate.Repository
	// hold is how long Create takes, and heldErr what its context said at the end of it.
	hold    time.Duration
	heldErr error
	// copied is the body a fork sent, resized a resize's, and snapshotted the body a snapshot create sent.
	copied      sandbox.CopyRequest
	resized     sandbox.ResizeRequest
	rebuilt     sandbox.RebuildRequest
	snapshotted sandbox.SnapshotRequest
	ref         string
	// waited is the ref a get with ?wait blocked on.
	waited string
	// granted is the secret the grant or the ungrant named.
	granted string
	// grant is the body a grant sent, and owned the body a set of a sandbox's own secret sent.
	grant sandbox.GrantRequest
	owned sandbox.SandboxSecretRequest
	// attached is the policy the attach named.
	attached string
	force    bool
	// stopped is the body a stop sent.
	stopped sandbox.StopRequest

	// exec is the request the client sent, and input what it typed at the command.
	exec   sandbox.ExecRequest
	input  string
	execID string
	// attachedExec is the exec the client attached to, and resizedExec the one it resized.
	attachedExec string
	// out and errOut are what the command writes on each stream, exit how it ended, and lost what it evicted unread.
	out    string
	errOut string
	exit   models.ExitStatus
	lost   int64
	// stall detaches the client the way the buffer does once it took no output for the bound.
	stall bool
	// execErr is how the command failed, apart from err, which is a refusal before the 101.
	execErr     error
	resizedExec string
	size        sandbox.TerminalSize

	// execState is the state a get reports, and execStatus how a waited or a got exec ended.
	execState  models.ExecState
	execStatus *models.ExitStatus
	// execs is the page a list answers.
	execs []models.Exec
	// killedExec and killSignal are the exec and the signal a kill named; deletedExec the delete's.
	killedExec  string
	killSignal  string
	deletedExec string

	// lines is what the output holds, and stops is what ends a follow, with reason as why.
	lines    []string
	followed bool
	stops    chan struct{}
	reason   string
	// ended is closed when a verb that waited on stops or on the client returns.
	ended chan struct{}
	// pulled is what a create reports to the progress on its context.
	pulled []image.Event

	// ran is what a run asked, named the process a verb named, process what it answers, processes a list's page.
	ran       sandbox.RunRequest
	named     string
	process   models.Process
	processes []models.Process
	// attachErr is how an attach failed after the 101.
	attachErr error

	// file is what a put named and landed, and stat and content what a stat or a get answers.
	file      sandbox.FileWrite
	landed    string
	fileOp    string
	filePath  string
	stat      models.FileStat
	content   string
	bodyErr   error
	closedErr error
	// hangUpErr holds an archive open after its content until the request ends, then reads as the exec the hang-up shut.
	hangUpErr error
	// entries is what an ls answers, listErr how it fails after them; dir is the mkdir's body, recursive the delete's flag.
	entries   []models.FileEntry
	listErr   error
	dir       sandbox.MkdirRequest
	recursive bool
	// archive is what a put of an archive named.
	archive sandbox.ArchiveWrite

	// hostPort and port are what a port put or rm named, and ports what a port list answers.
	hostPort uint16
	port     sandbox.PortRequest
	ports    []models.Port

	// sshID is the id an ssh route's reference resolves to.
	sshID   string
	removed chan struct{}
}

func (f *fakeLifecycle) StatFile(_ context.Context, ref, path string) (models.FileStat, error) {
	f.ref, f.fileOp, f.filePath = ref, "stat", path

	return f.stat, f.err
}

// ReadFile answers content as the body; bodyErr cuts it after the content, the way a guest that died midway does.
func (f *fakeLifecycle) ReadFile(_ context.Context, ref, path string) (models.FileStat, io.ReadCloser, error) {
	f.ref, f.fileOp, f.filePath = ref, "read", path
	if f.err != nil {
		return models.FileStat{}, nil, f.err
	}

	body := io.Reader(strings.NewReader(f.content))
	if f.bodyErr != nil {
		body = io.MultiReader(body, iotest.ErrReader(f.bodyErr))
	}

	return f.stat, fakeBody{Reader: body, err: f.closedErr}, nil
}

func (f *fakeLifecycle) WriteFile(_ context.Context, ref string, req sandbox.FileWrite, src io.Reader) error {
	f.ref, f.fileOp, f.file = ref, "write", req
	if f.err != nil {
		return f.err
	}

	landed, err := io.ReadAll(src)
	f.landed = string(landed)

	return err
}

// ListDir answers entries, then listErr in place of the end when it is set; closedErr is what the close says.
func (f *fakeLifecycle) ListDir(_ context.Context, ref, path string) (sandbox.Listing, error) {
	f.ref, f.fileOp, f.filePath = ref, "ls", path
	if f.err != nil {
		return nil, f.err
	}

	return &fakeListing{entries: f.entries, err: f.listErr, closeErr: f.closedErr}, nil
}

func (f *fakeLifecycle) MakeDir(_ context.Context, ref string, req sandbox.MkdirRequest) error {
	f.ref, f.fileOp, f.dir = ref, "mkdir", req

	return f.err
}

func (f *fakeLifecycle) DeleteFile(_ context.Context, ref, path string, recursive bool) error {
	f.ref, f.fileOp, f.filePath, f.recursive = ref, "delete", path, recursive

	return f.err
}

// ReadArchive answers content as the tar, cut by bodyErr the way ReadFile's is.
func (f *fakeLifecycle) ReadArchive(ctx context.Context, ref, path string) (models.FileStat, io.ReadCloser, error) {
	f.ref, f.fileOp, f.filePath = ref, "pack", path
	if f.err != nil {
		return models.FileStat{}, nil, f.err
	}

	body := io.Reader(strings.NewReader(f.content))
	if f.bodyErr != nil {
		body = io.MultiReader(body, iotest.ErrReader(f.bodyErr))
	}
	if f.hangUpErr != nil {
		body = io.MultiReader(body, untilDone{ctx: ctx, err: f.hangUpErr})
	}

	return f.stat, fakeBody{Reader: body, err: f.closedErr}, nil
}

func (f *fakeLifecycle) WriteArchive(_ context.Context, ref string, req sandbox.ArchiveWrite, src io.Reader) error {
	f.ref, f.fileOp, f.archive = ref, "unpack", req
	if f.err != nil {
		return f.err
	}

	landed, err := io.ReadAll(src)
	f.landed = string(landed)

	return err
}

type fakeListing struct {
	entries  []models.FileEntry
	err      error
	closeErr error
}

func (l *fakeListing) Next() (models.FileEntry, error) {
	if len(l.entries) > 0 {
		entry := l.entries[0]
		l.entries = l.entries[1:]

		return entry, nil
	}
	if l.err != nil {
		return models.FileEntry{}, l.err
	}

	return models.FileEntry{}, io.EOF
}

func (l *fakeListing) Close() error { return l.closeErr }

type fakeBody struct {
	io.Reader
	err error
}

func (b fakeBody) Close() error { return b.err }

// untilDone blocks until ctx ends, then fails with err.
type untilDone struct {
	ctx context.Context
	err error
}

func (u untilDone) Read([]byte) (int, error) {
	<-u.ctx.Done()

	return 0, u.err
}

func (f *fakeLifecycle) Create(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, error) {
	f.created = req
	f.guarded = registry.Guarded(ctx)
	if f.hold > 0 {
		time.Sleep(f.hold)
		f.heldErr = ctx.Err()
	}
	for _, e := range f.pulled {
		image.ProgressFrom(ctx).Add(e)
	}

	id := f.createdID
	if id == "" {
		id = "sandbox1"
	}

	return models.Sandbox{ID: id, Name: req.Name, Image: req.Image, State: models.StatePending}, f.err
}

// CreateAndWait records the id it waited on, then answers the record the test seeded under it.
func (f *fakeLifecycle) CreateAndWait(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, error) {
	sb, err := f.Create(ctx, req)
	if err != nil {
		return models.Sandbox{}, err
	}
	f.waited = sb.ID

	return sandbox.Get(f.repo, sb.ID)
}

// WaitState records the ref a get with ?wait blocked on, and refuses like any verb.
func (f *fakeLifecycle) WaitState(_ context.Context, ref string) error {
	f.waited = ref

	return f.err
}

func (f *fakeLifecycle) Start(_ context.Context, ref string) (models.Sandbox, error) {
	f.ref = ref

	return models.Sandbox{ID: ref, State: models.StateRunning}, f.err
}

func (f *fakeLifecycle) GrantSecret(_ context.Context, ref, name string, req sandbox.GrantRequest) (models.Sandbox, error) {
	f.ref, f.granted, f.grant = ref, name, req

	sb := models.Sandbox{ID: ref, Secrets: []string{name}}
	if req.Env != "" {
		sb.SecretEnv = map[string]string{name: req.Env}
	}

	return sb, f.err
}

func (f *fakeLifecycle) SetSandboxSecret(_ context.Context, ref, name string, req sandbox.SandboxSecretRequest) (sandbox.SecretInfo, error) {
	f.ref, f.granted, f.owned = ref, name, req

	return sandbox.SecretInfo{Name: name, Owner: sandbox.OwnerSandbox, Placeholder: req.Placeholder, Destinations: req.Destinations, Env: req.Env, NoEnv: req.NoEnv}, f.err
}

func (f *fakeLifecycle) SandboxSecrets(_ context.Context, ref string) ([]sandbox.SecretInfo, error) {
	f.ref = ref

	return []sandbox.SecretInfo{
		{Name: "AGENT_KEY", Owner: sandbox.OwnerSandbox, Placeholder: "sys_shardph_agent_key", Destinations: []string{"api.example.com"}, Env: "EKSEC_API_KEY"},
		{Name: "TOKEN", Owner: sandbox.OwnerHost, Placeholder: "mock-TOKEN", Destinations: []string{"api.example.com"}, NoEnv: true},
	}, f.err
}

func (f *fakeLifecycle) UngrantSecret(_ context.Context, ref, name string) (models.Sandbox, error) {
	f.ref, f.granted = ref, name

	return models.Sandbox{ID: ref}, f.err
}

func (f *fakeLifecycle) GrantVPN(_ context.Context, ref, name string) (models.Sandbox, error) {
	f.ref, f.granted = ref, name

	return models.Sandbox{ID: ref, VPNs: []string{name}}, f.err
}

func (f *fakeLifecycle) UngrantVPN(_ context.Context, ref, name string) (models.Sandbox, error) {
	f.ref, f.granted = ref, name

	return models.Sandbox{ID: ref}, f.err
}

func (f *fakeLifecycle) GrantSSHKey(_ context.Context, ref, name string) (models.Sandbox, error) {
	f.ref, f.granted = ref, name

	return models.Sandbox{ID: ref, SSHKeys: []string{name}}, f.err
}

func (f *fakeLifecycle) UngrantSSHKey(_ context.Context, ref, name string) (models.Sandbox, error) {
	f.ref, f.granted = ref, name

	return models.Sandbox{ID: ref}, f.err
}

func (f *fakeLifecycle) AttachPolicy(_ context.Context, ref, name string) (models.Sandbox, error) {
	f.ref, f.attached = ref, name

	return models.Sandbox{ID: ref, Policy: name}, f.err
}

func (f *fakeLifecycle) DetachPolicy(_ context.Context, ref string) (models.Sandbox, error) {
	f.ref, f.attached = ref, ""

	return models.Sandbox{ID: ref}, f.err
}

func (f *fakeLifecycle) AddPort(_ context.Context, ref string, hostPort uint16, req sandbox.PortRequest) (models.Port, error) {
	f.ref, f.hostPort, f.port = ref, hostPort, req

	return models.Port{Sandbox: ref, HostPort: hostPort, GuestPort: req.GuestPort, Public: req.Public, ReachableOn: []models.HostAddress{}}, f.err
}

func (f *fakeLifecycle) RemovePort(_ context.Context, ref string, hostPort uint16) error {
	f.ref, f.hostPort = ref, hostPort

	return f.err
}

func (f *fakeLifecycle) ListPorts(_ context.Context, ref string) ([]models.Port, error) {
	f.ref = ref

	return f.ports, f.err
}

func (f *fakeLifecycle) Stop(_ context.Context, ref string, req sandbox.StopRequest) (models.Sandbox, error) {
	f.ref, f.stopped = ref, req

	return models.Sandbox{ID: ref, State: models.StateStopped}, f.err
}

func (f *fakeLifecycle) Remove(_ context.Context, ref string, force bool) error {
	f.ref, f.force = ref, force

	return f.err
}

func (f *fakeLifecycle) Pause(_ context.Context, ref string) (models.Sandbox, error) {
	f.ref = ref

	return models.Sandbox{ID: ref, State: models.StatePaused}, f.err
}

func (f *fakeLifecycle) Resume(_ context.Context, ref string) (models.Sandbox, error) {
	f.ref = ref

	return models.Sandbox{ID: ref, State: models.StateRunning}, f.err
}

func (f *fakeLifecycle) Fork(_ context.Context, ref string, req sandbox.CopyRequest) (models.Sandbox, error) {
	f.ref, f.copied = ref, req

	return models.Sandbox{ID: "sandbox2", Name: req.Name, State: models.StateRunning}, f.err
}

func (f *fakeLifecycle) Rebuild(_ context.Context, ref string, req sandbox.RebuildRequest) (models.Sandbox, error) {
	f.ref, f.rebuilt = ref, req

	return models.Sandbox{ID: ref, State: models.StateRunning}, f.err
}

func (f *fakeLifecycle) Resize(_ context.Context, ref string, req sandbox.ResizeRequest) (models.Sandbox, error) {
	f.ref, f.resized = ref, req

	return models.Sandbox{ID: ref, State: models.StateStopped}, f.err
}

func (f *fakeLifecycle) CreateSnapshot(_ context.Context, req sandbox.SnapshotRequest) (models.Snapshot, error) {
	f.snapshotted = req

	return models.Snapshot{ID: "snap1", Name: req.Name, Source: req.Sandbox}, f.err
}

func (f *fakeLifecycle) ListSnapshots(context.Context) ([]models.Snapshot, error) {
	return []models.Snapshot{{ID: "snap1"}, {ID: "snap2"}, {ID: "snap3"}}, f.err
}

func (f *fakeLifecycle) InspectSnapshot(_ context.Context, ref string) (models.Snapshot, error) {
	f.ref = ref

	return models.Snapshot{ID: "snap1", Name: "base"}, f.err
}

func (f *fakeLifecycle) RemoveSnapshot(_ context.Context, ref string) error {
	f.ref = ref

	return f.err
}

// CreateExec starts the exec the way the orchestrator does, running from the moment it returns.
func (f *fakeLifecycle) CreateExec(_ context.Context, ref string, req sandbox.ExecRequest) (models.Exec, error) {
	f.ref, f.exec = ref, req

	if f.err != nil {
		return models.Exec{}, f.err
	}

	return f.record(f.execID, models.ExecRunning), nil
}

// record is the exec the fake reports, named after the reference and the request it last saw.
func (f *fakeLifecycle) record(execID string, state models.ExecState) models.Exec {
	return models.Exec{ID: execID, Sandbox: f.ref, Command: f.exec.Command, State: state, ExitStatus: f.execStatus}
}

// ListExecs answers the page the test loaded, the way the orchestrator lists a sandbox's execs.
func (f *fakeLifecycle) ListExecs(_ context.Context, ref string) ([]models.Exec, error) {
	f.ref = ref

	if f.err != nil {
		return nil, f.err
	}

	return f.execs, nil
}

// GetExec answers the record as it stands, and refuses like any verb.
func (f *fakeLifecycle) GetExec(_ context.Context, ref, execID string) (models.Exec, error) {
	f.ref = ref

	if f.err != nil {
		return models.Exec{}, f.err
	}

	return f.record(execID, f.execState), nil
}

// WaitExec answers the record once it has ended, so its state is exited and it carries its status.
func (f *fakeLifecycle) WaitExec(_ context.Context, ref, execID string) (models.Exec, error) {
	f.ref = ref

	if f.err != nil {
		return models.Exec{}, f.err
	}

	return f.record(execID, models.ExecExited), nil
}

// KillExec records the exec and the signal it was sent, and refuses like any verb.
func (f *fakeLifecycle) KillExec(_ context.Context, ref, execID, signal string) error {
	f.ref, f.killedExec, f.killSignal = ref, execID, signal

	return f.err
}

// DeleteExec records the exec it forgot, and refuses like any verb.
func (f *fakeLifecycle) DeleteExec(_ context.Context, ref, execID string) error {
	f.ref, f.deletedExec = ref, execID

	return f.err
}

// Attach answers the client the way the orchestrator does: it starts the session, writes, and then exits.
func (f *fakeLifecycle) Attach(ctx context.Context, ref, execID string, streams sandbox.Streams) (sandbox.Attached, error) {
	f.ref, f.attachedExec = ref, execID

	if f.err != nil {
		return sandbox.Attached{}, f.err
	}

	if streams.Started != nil {
		if err := streams.Started(execID); err != nil {
			return sandbox.Attached{}, err
		}
	}

	// A command that never ran reads nothing, the way the substrate answers one it could not start.
	if f.execErr != nil {
		return sandbox.Attached{}, f.execErr
	}

	if f.stall {
		streams.Detach()

		return sandbox.Attached{}, &sandbox.StalledError{ID: execID}
	}

	if f.out != "" {
		if _, err := streams.Stdout.Write([]byte(f.out)); err != nil {
			return sandbox.Attached{}, err
		}
	}
	if f.errOut != "" {
		if _, err := streams.Stderr.Write([]byte(f.errOut)); err != nil {
			return sandbox.Attached{}, err
		}
	}

	// A command that waits ends the way a cancelled exec does: when the client goes away.
	if f.stops != nil {
		defer close(f.ended)

		select {
		case <-f.stops:
		case <-ctx.Done():
			return sandbox.Attached{}, ctx.Err()
		}
	}

	// A command with no stdin reads none, the way the orchestrator drains what such a client types.
	if f.exec.Stdin && streams.Stdin != nil {
		read, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return sandbox.Attached{}, err
		}
		f.input = string(read)
	}

	return sandbox.Attached{Exit: f.exit, LostBytes: f.lost}, nil
}

func (f *fakeLifecycle) ResizeExec(_ context.Context, ref, execID string, size sandbox.TerminalSize) error {
	f.ref, f.resizedExec, f.size = ref, execID, size

	return f.err
}

func (f *fakeLifecycle) ReadyForSSH(_ context.Context, ref string) (id string, removed <-chan struct{}, err error) {
	f.ref = ref

	return f.sshID, f.removed, f.err
}

func (f *fakeLifecycle) Run(_ context.Context, ref string, req sandbox.RunRequest) (models.Process, error) {
	f.ref, f.ran = ref, req

	if f.err != nil {
		return models.Process{}, f.err
	}

	return f.process, nil
}

func (f *fakeLifecycle) Processes(_ context.Context, ref string) ([]models.Process, error) {
	f.ref = ref

	if f.err != nil {
		return nil, f.err
	}

	return f.processes, nil
}

func (f *fakeLifecycle) Process(_ context.Context, ref, name string) (models.Process, error) {
	f.ref, f.named = ref, name

	if f.err != nil {
		return models.Process{}, f.err
	}

	return f.process, nil
}

func (f *fakeLifecycle) Kill(_ context.Context, ref, name string, force bool) (models.Process, error) {
	f.ref, f.named, f.force = ref, name, force

	if f.err != nil {
		return models.Process{}, f.err
	}

	return f.process, nil
}

func (f *fakeLifecycle) Logs(_ context.Context, ref, name string, w io.Writer) error {
	f.ref, f.named = ref, name

	if f.err != nil {
		return f.err
	}

	return f.write(w)
}

// FollowLogs ends when the process ends or the sandbox stops; this one ends when the test says so, or the client left.
func (f *fakeLifecycle) FollowLogs(ctx context.Context, ref, name string, w io.Writer) (string, error) {
	f.ref, f.named, f.followed = ref, name, true

	if f.err != nil {
		return "", f.err
	}
	if err := f.write(w); err != nil {
		return "", err
	}

	if f.stops != nil {
		defer close(f.ended)

		select {
		case <-f.stops:
		case <-ctx.Done():
			return "", nil
		}
	}

	return f.reason, nil
}

// AttachProcess refuses before the 101 on err; otherwise it writes the lines and ends like the process did, or on the client.
func (f *fakeLifecycle) AttachProcess(ctx context.Context, ref, name string, open func() (io.Writer, error)) (models.Process, error) {
	f.ref, f.named = ref, name

	if f.err != nil {
		return models.Process{}, f.err
	}
	w, err := open()
	if err != nil {
		return models.Process{}, err
	}
	if err := f.write(w); err != nil {
		return models.Process{}, err
	}

	if f.stops != nil {
		defer close(f.ended)

		select {
		case <-f.stops:
		case <-ctx.Done():
			return models.Process{}, ctx.Err()
		}
	}

	return f.process, f.attachErr
}

func (f *fakeLifecycle) write(w io.Writer) error {
	for _, line := range f.lines {
		if _, err := io.WriteString(w, line); err != nil {
			return err
		}
	}

	return nil
}

func head(t *testing.T, server *httptest.Server, path string) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, server.URL+path, nil)
	if err != nil {
		t.Fatalf("HEAD %s: %v", path, err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("HEAD %s: %v", path, err)
	}
	defer resp.Body.Close()

	return resp.StatusCode
}

// send answers with the status and the decoded body, or a nil body on a 204.
func send(t *testing.T, server *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		raw, err := io.ReadAll(resp.Body)
		if err != nil || len(raw) != 0 {
			t.Errorf("%s %s answered 204 with a body %q: %v", method, path, raw, err)
		}

		return resp.StatusCode, nil
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("%s %s: decode the body: %v", method, path, err)
	}

	return resp.StatusCode, decoded
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func TestCreateAnswers201WithTheRecord(t *testing.T) {
	s := seed(t)

	body := `{"image":"alpine:3.20","name":"web","env":["A=1"],"secrets":["TOKEN"],"policy":"locked","resources":{"memory_mib":512,"vcpus":2}}`
	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes", body)
	if status != http.StatusCreated || got["id"] != "sandbox1" || got["state"] != "pending" {
		t.Fatalf("POST /v0/sandboxes answered %d %v, want 201 with the pending record", status, got)
	}

	var want sandbox.CreateRequest
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustJSON(t, s.verbs.created), mustJSON(t, want)) {
		t.Errorf("the orchestrator got %+v, want %+v", s.verbs.created, want)
	}
}

// A create with ?wait=true blocks until the sandbox leaves pending, then answers the record it settled into.
func TestCreateWithWaitAnswersTheSettledRecord(t *testing.T) {
	s := seed(t)
	settled := create(t, s.repo, "cold", models.StateRunning)
	s.verbs.createdID = settled.ID

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes?wait=true", `{"image":"alpine"}`)
	if status != http.StatusCreated || got["state"] != "running" {
		t.Fatalf("POST ?wait answered %d %v, want 201 with the settled record", status, got)
	}
	if s.verbs.waited != settled.ID {
		t.Errorf("the create waited on %q, want the new id %s", s.verbs.waited, settled.ID)
	}
}

// A create that never reaches running settles failed, and ?wait answers that, never the pending record.
func TestCreateWithWaitSurfacesAFailedCreate(t *testing.T) {
	s := seed(t)
	settled := create(t, s.repo, "broken", models.StateFailed)
	s.verbs.createdID = settled.ID

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes?wait=true", `{"image":"alpine"}`)
	if status != http.StatusCreated || got["state"] != "failed" {
		t.Fatalf("POST ?wait on a failing create answered %d %v, want 201 with the failed record", status, got)
	}
}

// An app that never started is refused with the code a shell answers, on a plain create and a waited one alike.
func TestCreateRefusesAnAppThatNeverStarted(t *testing.T) {
	for _, path := range []string{"/v0/sandboxes", "/v0/sandboxes?wait=true"} {
		s := seed(t)
		refused := &models.CommandNotStartedError{Sandbox: "sandbox1", Command: "/no/such/app", Reason: "no such file or directory", Code: models.CommandNotFoundExitCode}
		s.verbs.err = refused

		status, got := send(t, s.server, http.MethodPost, path, `{"image":"alpine"}`)
		refusal := errorOf(t, got)
		if status != http.StatusUnprocessableEntity || refusal.code != string(models.CodeCommandNotStarted) || exitCodeOf(got) != models.CommandNotFoundExitCode {
			t.Errorf("POST %s answered %d %v, want 422 command_not_started with exit_code 127", path, status, got)
		}
		if refusal.message != refused.Error() {
			t.Errorf("POST %s answered the message %q, want %q, which names the command", path, refusal.message, refused.Error())
		}
	}
}

// The streamed create carries the same refusal as its last line, after the pull it already streamed.
func TestCreateStreamsTheRefusalOfAnAppThatNeverStarted(t *testing.T) {
	s := seed(t)
	s.verbs.pulled = []image.Event{{Status: image.StatusCached, Reference: "docker.io/library/alpine:3.20", Path: "/images/alpine"}}
	refused := &models.CommandNotStartedError{Sandbox: "sandbox1", Command: "/srv/app", Reason: "permission denied", Code: models.CommandNotExecutableExitCode}
	s.verbs.err = refused

	status, _, lines := sendStreamed(t, s.server, "/v0/sandboxes?wait=true", `{"image":"alpine:3.20"}`)
	if status != http.StatusCreated || len(lines) != 2 {
		t.Fatalf("the create answered %d with %v, want 201, the event and the refusal", status, lines)
	}
	refusal := errorOf(t, lines[1])
	if refusal.code != string(models.CodeCommandNotStarted) || exitCodeOf(lines[1]) != models.CommandNotExecutableExitCode {
		t.Errorf("the last line is %v, want command_not_started with exit_code 126", lines[1])
	}
	if refusal.message != refused.Error() {
		t.Errorf("the last line carries the message %q, want %q, which names the command", refusal.message, refused.Error())
	}
}

// The wait query picks the waited create, the only one that removes a refused sandbox.
func TestCreatePassesTheWaitToTheOrchestrator(t *testing.T) {
	for path, want := range map[string]bool{"/v0/sandboxes": false, "/v0/sandboxes?wait=true": true} {
		s := seed(t)
		s.verbs.createdID = s.running.ID

		if status, got := send(t, s.server, http.MethodPost, path, `{"image":"alpine"}`); status != http.StatusCreated {
			t.Fatalf("POST %s answered %d %v, want 201", path, status, got)
		}
		if waited := s.verbs.waited != ""; waited != want {
			t.Errorf("POST %s waited %t, want %t", path, waited, want)
		}
	}
}

func exitCodeOf(body map[string]any) int {
	object, ok := body["error"].(map[string]any)
	if !ok {
		return 0
	}
	code, ok := object["exit_code"].(float64)
	if !ok {
		return 0
	}

	return int(code)
}

func TestCreateIs400ForABodyItCannotDecode(t *testing.T) {
	s := seed(t)

	for name, body := range map[string]string{"not json": "{not json", "an unknown field": `{"image":"alpine","imagee":"x"}`} {
		status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes", body)
		if status != http.StatusBadRequest || errorOf(t, got).code != "invalid_request" {
			t.Errorf("POST with %s answered %d %v, want 400 invalid_request", name, status, got)
		}
	}
	if s.verbs.created.Image != "" {
		t.Errorf("a body that did not decode still reached the orchestrator: %+v", s.verbs.created)
	}
}

// 400 for the request, 404 for the reference, 409 for the state, 500 for the host; the code says which refusal.
func TestTheStatusAndTheCodeFollowTheError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
		text   string
	}{
		{"a request error", &sandbox.RequestError{Err: errors.New("secret NOPE does not exist")}, http.StatusBadRequest, "invalid_request", "secret NOPE"},
		{"a body past the cap", &sandbox.RequestError{Err: fmt.Errorf("decode the request body: %w", &http.MaxBytesError{Limit: 1 << 20})}, http.StatusRequestEntityTooLarge, "body_too_large", "exceeds 1 MiB"},
		{"a bad name", &sandboxstate.ValidationError{Reason: "the name is a slash"}, http.StatusBadRequest, "invalid_request", "slash"},
		{"not found", &models.NotFoundError{Err: fmt.Errorf("sandbox ghost: %w", sandboxstate.ErrNotFound)}, http.StatusNotFound, "not_found", "ghost"},
		{"a name taken", &sandboxstate.NameTakenError{Noun: "sandbox", Name: "web", Holder: "quiet-heron-3f0a"}, http.StatusConflict, "name_taken", "taken by sandbox quiet-heron-3f0a"},
		{"not running", &sandbox.StateError{Sandbox: "sandbox1", State: models.StateStopped, Fix: "pause takes a running sandbox", Code: models.CodeSandboxNotRunning}, http.StatusConflict, "sandbox_not_running", "sandbox sandbox1 is stopped: pause takes a running sandbox"},
		{"not stopped", &sandbox.StateError{Sandbox: "sandbox1", State: models.StateRunning, Fix: "stop it first with shard stop sandbox1, or pass --force", Code: models.CodeSandboxNotStopped}, http.StatusConflict, "sandbox_not_stopped", "sandbox sandbox1 is running: stop it first with shard stop sandbox1, or pass --force"},
		{"not paused", &sandbox.StateError{Sandbox: "sandbox1", State: models.StateRunning, Fix: "resume takes a paused sandbox", Code: models.CodeSandboxNotPaused}, http.StatusConflict, "sandbox_not_paused", "resume takes a paused sandbox"},
		{"live", &sandbox.StateError{Sandbox: "sandbox1", State: models.StateRunning, Fix: "stop it first", Code: models.CodeSandboxLive}, http.StatusConflict, "sandbox_live", "stop it first"},
		{"no checkpoint", &sandbox.StateError{Sandbox: "sandbox1", State: models.StatePaused, Fix: "it has no saved state to resume; remove it with shard remove sandbox1 and create another sandbox", Code: models.CodeNoCheckpoint}, http.StatusConflict, "no_checkpoint", "sandbox sandbox1 is paused: it has no saved state to resume; remove it with shard remove sandbox1 and create another sandbox"},
		{"a checkpoint from another host", &models.CheckpointIncompatibleError{Sandbox: "web", Provider: "firecracker", Changes: []models.CheckpointChange{{What: "runtime", Detail: "was firecracker 1.17.0, now firecracker 1.18.0"}}},
			http.StatusConflict, "checkpoint_incompatible", "sandbox web cannot resume on firecracker: the runtime changed since its pause: stop it with shard stop web, then start it with shard start web"},
		{"a restore on a locked Mac", &models.CheckpointLockedSessionError{Sandbox: "web", Provider: "vz", Seen: true, Err: errors.New("boot sandbox quiet-heron-3f0a: restore /var/lib/shard/checkpoints/quiet-heron-3f0a/vm.vzvmstate: permission denied")},
			http.StatusConflict, "checkpoint_locked_session", "sandbox web cannot resume on vz: macOS refuses to restore saved memory while the login session is locked: unlock the Mac and run shard resume web again, or stop it with shard stop web, then start it with shard start web"},
		{"a fork on a locked Mac", &models.CheckpointLockedSessionError{Sandbox: "web", Provider: "vz", Verb: models.VerbFork, Err: errors.New("boot sandbox quiet-heron-3f0a: restore /var/lib/shard/sandboxes/quiet-heron-3f0a/capture/vm.vzvmstate: permission denied")},
			http.StatusConflict, "checkpoint_locked_session", "sandbox web cannot be forked on vz: macOS refused to restore the saved memory with permission denied, which it does while the login session is locked: unlock the Mac and run shard fork web again; sandbox web runs on as it was, and no fork was made"},
		{"gone from the substrate", &sandbox.UnavailableError{Sandbox: "sandbox1", Why: "is gone from gvisor", Fix: "remove it with shard remove sandbox1 and create another sandbox"}, http.StatusConflict, "sandbox_not_running", "gone from gvisor"},
		{"an image gone from the host", &sandbox.ImageGoneError{Sandbox: "sandbox1", Image: "index.docker.io/library/alpine@sha256:0a1b", Verb: "start",
			Err: fmt.Errorf("the image at /var/lib/shard/rootfs/sha256-0a1b is gone: %w", models.ErrImageGone)}, http.StatusNotFound, "not_found", "pull that image, then start"},
		{"an image with no CA bundle", &sandbox.NoCABundleError{Image: "node:22-bookworm-slim", Err: errors.New("the image rootfs /var/lib/shard/rootfs/sha256-0a1b has no CA bundle")},
			http.StatusBadRequest, "invalid_request", "image node:22-bookworm-slim has no CA bundle, which a sandbox with a secret or a policy needs: use an image with ca-certificates"},
		{"an unclaimed verb", models.Unsupported("gvisor", "fork"), http.StatusConflict, "unsupported", "provider gvisor does not support fork on this host; use a server that supports fork"},
		{"a status past its budget", &sandbox.SubstrateTimeoutError{ID: "sandbox1", Op: "stop", Budget: time.Second}, http.StatusGatewayTimeout, "timeout", "did not answer within 1s"},
		{"anything else", errors.New("runsc: boom"), http.StatusInternalServerError, "internal", "the daemon log has the cause"},
		{"a refusal whose cleanup failed", &sandbox.CleanupError{
			Refusal: &models.CheckpointLockedSessionError{Sandbox: "web", Provider: "vz", Verb: models.VerbFork, Seen: true, Err: errors.New("permission denied")},
			Err:     errors.New("release the lease of quiet-heron-3f0a: /var/lib/shard/leases: input/output error"),
			Then:    "giving back what sandbox quiet-heron-3f0a claimed failed, and its netns, veth and address lease are left on the host",
			Fix:     "remove it by its id with shard remove quiet-heron-3f0a",
		}, http.StatusInternalServerError, "internal", "sandbox web cannot be forked on vz: macOS refuses to restore saved memory while the login session is locked: " +
			"unlock the Mac and run shard fork web again; sandbox web runs on as it was, and no fork was made; then giving back what sandbox quiet-heron-3f0a claimed failed, " +
			"and its netns, veth and address lease are left on the host: remove it by its id with shard remove quiet-heron-3f0a"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := seed(t)
			s.verbs.err = c.err

			for _, route := range []struct{ method, path, body string }{
				{http.MethodPost, "/v0/sandboxes", `{"image":"alpine"}`},
				{http.MethodPost, "/v0/sandboxes/sandbox1/start", ""},
				{http.MethodPost, "/v0/sandboxes/sandbox1/stop", ""},
				{http.MethodDelete, "/v0/sandboxes/sandbox1", ""},
				{http.MethodPost, "/v0/sandboxes/sandbox1/pause", ""},
				{http.MethodPost, "/v0/sandboxes/sandbox1/resume", ""},
				{http.MethodPost, "/v0/sandboxes/sandbox1/fork", `{"name":"web-2"}`},
				{http.MethodPost, "/v0/sandboxes/sandbox1/resize", `{"resources":{"memory_mib":1024}}`},
				{http.MethodPost, "/v0/sandboxes/sandbox1/rebuild", `{"image":"debian:13"}`},
				{http.MethodPost, "/v0/snapshots", `{"sandbox":"sandbox1"}`},
				{http.MethodGet, "/v0/snapshots/base", ""},
				{http.MethodDelete, "/v0/snapshots/base", ""},
				{http.MethodPost, "/v0/sandboxes/sandbox1/secrets/TOKEN", ""},
				{http.MethodPut, "/v0/sandboxes/sandbox1/secrets/TOKEN", `{"value":"sk_synthetic_0001"}`},
				{http.MethodGet, "/v0/sandboxes/sandbox1/secrets", ""},
				{http.MethodDelete, "/v0/sandboxes/sandbox1/secrets/TOKEN", ""},
				{http.MethodPut, "/v0/sandboxes/sandbox1/policy", `{"policy":"locked"}`},
				{http.MethodDelete, "/v0/sandboxes/sandbox1/policy", ""},
			} {
				status, got := send(t, s.server, route.method, route.path, route.body)
				if status != c.status || errorOf(t, got).code != c.code || !strings.Contains(errorOf(t, got).message, c.text) {
					t.Errorf("%s %s answered %d %v, want %d %s with %q", route.method, route.path, status, got, c.status, c.code, c.text)
				}
			}
		})
	}
}

func TestGrantAndUngrantNameTheSandboxAndTheSecret(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/web/secrets/TOKEN", "")
	if status != http.StatusOK || s.verbs.ref != "web" || s.verbs.granted != "TOKEN" {
		t.Errorf("the grant answered %d %v over ref %q and secret %q", status, got, s.verbs.ref, s.verbs.granted)
	}

	status, got = send(t, s.server, http.MethodDelete, "/v0/sandboxes/web/secrets/TOKEN", "")
	if status != http.StatusOK || got["secrets"] != nil {
		t.Errorf("the ungrant answered %d %v, want 200 with a record that holds none", status, got)
	}
}

// A grant's body is optional, and when it names a variable the record it answers with says where the placeholder went.
func TestAGrantBodyNamesTheVariable(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/web/secrets/TENANT_A_TOKEN", `{"env":"GITHUB_TOKEN"}`)
	env, _ := got["secret_env"].(map[string]any)
	if status != http.StatusOK || s.verbs.grant.Env != "GITHUB_TOKEN" || env["TENANT_A_TOKEN"] != "GITHUB_TOKEN" {
		t.Errorf("the grant answered %d %v with %+v, want the variable through to the service and back", status, got, s.verbs.grant)
	}

	status, got = send(t, s.server, http.MethodPost, "/v0/sandboxes/web/secrets/TOKEN", `{"no_env":true}`)
	if status != http.StatusOK || !s.verbs.grant.NoEnv {
		t.Errorf("the grant answered %d %v with %+v, want no_env through to the service", status, got, s.verbs.grant)
	}
}

func TestAttachAndDetachNameTheSandboxAndThePolicy(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPut, "/v0/sandboxes/web/policy", `{"policy":"locked"}`)
	if status != http.StatusOK || s.verbs.ref != "web" || s.verbs.attached != "locked" {
		t.Errorf("the attach answered %d %v over ref %q and policy %q", status, got, s.verbs.ref, s.verbs.attached)
	}
	if got["policy"] != "locked" {
		t.Errorf("the attach answered a record that holds %v", got["policy"])
	}

	status, got = send(t, s.server, http.MethodDelete, "/v0/sandboxes/web/policy", "")
	if status != http.StatusOK || got["policy"] != nil {
		t.Errorf("the detach answered %d %v, want 200 with a record that holds none", status, got)
	}
}

// A body the handler cannot read is a 400, and the orchestrator is never asked.
func TestAttachRefusesABodyItCannotRead(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPut, "/v0/sandboxes/web/policy", "{")
	if status != http.StatusBadRequest {
		t.Errorf("the attach answered %d %v, want 400", status, got)
	}
	if s.verbs.ref != "" {
		t.Errorf("the handler asked the orchestrator over ref %q", s.verbs.ref)
	}
}

func TestStartAnswersTheRecord(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/web/start", "")
	if status != http.StatusOK || got["id"] != "web" || got["state"] != "running" {
		t.Errorf("POST /v0/sandboxes/web/start answered %d %v, want 200 with the record", status, got)
	}
	if s.verbs.ref != "web" {
		t.Errorf("the orchestrator got the reference %q, want web", s.verbs.ref)
	}
}

// A start the substrate broke is named in the daemon log, and one it refused stays the client's alone (SHARD-416).
func TestAFailedStartIsLoggedOnlyWhenTheSubstrateBrokeIt(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
		logged bool
	}{
		"broke":   {err: errors.New("shard-init failed at boot with exit 125: mount /dev/vdb on /overlay: read-only file system"), status: http.StatusInternalServerError, logged: true},
		"refused": {err: sandboxstate.ErrNotFound, status: http.StatusNotFound},
	}

	for name, c := range cases {
		s := seed(t)
		s.verbs.err = c.err
		var out bytes.Buffer
		handler := api.NewHandler("v-test", fakeProcess{}, s.repo, nil, s.verbs, s.stores, s.egress, nil, nil, &out)

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v0/sandboxes/web/start", nil))

		if w.Code != c.status {
			t.Errorf("%s: the start answered %d, want %d", name, w.Code, c.status)
		}
		if logged := strings.Contains(out.String(), "start sandbox web: "+c.err.Error()); logged != c.logged {
			t.Errorf("%s: the daemon log holds %q, want the failure logged %t", name, out.String(), c.logged)
		}
	}
}

// A broken start's cause reaches the log through the redactor, like every other raw error (SHARD-550).
func TestTheLogLineOfABrokenStartCarriesNoSecretValue(t *testing.T) {
	s := seed(t)
	s.verbs.err = errors.New("runsc start /var/lib/shard/sandboxes/web: env API_KEY=sk_live_synthetic_0001")
	redact := func(text string) string {
		return strings.ReplaceAll(text, "sk_live_synthetic_0001", "<secret API_KEY>")
	}
	var out bytes.Buffer
	handler := api.NewHandler("v-test", fakeProcess{}, s.repo, nil, s.verbs, s.stores, s.egress, nil, redact, &out)

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v0/sandboxes/web/start", nil))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("the start answered %d, want 500", w.Code)
	}
	if line := out.String(); !strings.Contains(line, "start sandbox web: ") || !strings.Contains(line, "API_KEY=<secret API_KEY>") || strings.Contains(line, "sk_live_synthetic_0001") {
		t.Errorf("the daemon log %q, want the start named with the secret's name and never its value", line)
	}
}

// A pause and a resume act on the sandbox that is there, so each answers 200 with its record.
func TestPauseAndResumeAnswerTheRecord(t *testing.T) {
	cases := map[string]string{"pause": "paused", "resume": "running"}

	for verb, state := range cases {
		s := seed(t)

		status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/web/"+verb, "")
		if status != http.StatusOK || got["id"] != "web" || got["state"] != state {
			t.Errorf("POST /v0/sandboxes/web/%s answered %d %v, want 200 with the record", verb, status, got)
		}
		if s.verbs.ref != "web" {
			t.Errorf("the orchestrator got the reference %q, want web", s.verbs.ref)
		}
	}
}

// A fork makes a sandbox, so it answers 201 with the new record and never the source's.
func TestForkAnswers201WithTheNewRecord(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/fork", `{"name":"web-2"}`)
	if status != http.StatusCreated || got["id"] != "sandbox2" || got["name"] != "web-2" {
		t.Errorf("POST fork answered %d %v, want 201 with the new record", status, got)
	}
	if s.verbs.ref != "sandbox1" || s.verbs.copied.Name != "web-2" {
		t.Errorf("the orchestrator got ref=%q name=%q, want sandbox1 and web-2", s.verbs.ref, s.verbs.copied.Name)
	}

	// A fork with no name is the common one, and an empty body is how the CLI sends it.
	if _, _ = send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/fork", ""); s.verbs.copied.Name != "" {
		t.Errorf("an empty body gave the name %q, want none", s.verbs.copied.Name)
	}
}

func TestForkIs400ForABodyItCannotDecode(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/fork", `{"named":"web-2"}`)
	if status != http.StatusBadRequest || errorOf(t, got).code != "invalid_request" {
		t.Errorf("POST fork with an unknown field answered %d %v, want 400", status, got)
	}
	if s.verbs.ref != "" {
		t.Error("a body that did not decode still reached the orchestrator")
	}
}

// A resize keeps the bounds it is not given absent, so the orchestrator keeps the sandbox's own.
func TestResizeAnswers200WithTheRecordAndPassesOnlyTheBoundsGiven(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/resize", `{"resources":{"memory_mib":2048,"vcpus":0}}`)
	if status != http.StatusOK || got["id"] != "sandbox1" {
		t.Errorf("POST resize answered %d %v, want 200 with the record", status, got)
	}
	res := s.verbs.resized.Resources
	if s.verbs.ref != "sandbox1" || res.MemoryMiB == nil || *res.MemoryMiB != 2048 || res.VCPUs == nil || *res.VCPUs != 0 || res.DiskMiB != nil || res.SwapMiB != nil {
		t.Errorf("the orchestrator got ref=%q %+v, want sandbox1 with 2048 MiB, an explicit 0 vCPUs and nothing else", s.verbs.ref, res)
	}
}

func TestRebuildAnswers200WithTheRecordAndPassesTheImageAndTheKeptPaths(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/rebuild", `{"image":"debian:13","keep":["/home","/srv"]}`)
	if status != http.StatusOK || got["id"] != "sandbox1" {
		t.Errorf("POST rebuild answered %d %v, want 200 with the record", status, got)
	}
	if req := s.verbs.rebuilt; s.verbs.ref != "sandbox1" || req.Image != "debian:13" || !slices.Equal(req.Keep, []string{"/home", "/srv"}) {
		t.Errorf("the daemon rebuilt %q with %+v", s.verbs.ref, req)
	}

	for _, body := range []string{`{}`, `{"image":""}`, `{"image":"debian:13","keep":"/home"}`} {
		if status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/rebuild", body); status != http.StatusBadRequest {
			t.Errorf("POST rebuild %s answered %d %v, want 400", body, status, got)
		}
	}
}

func TestResizeIs400ForABodyItCannotDecode(t *testing.T) {
	s := seed(t)

	for _, body := range []string{`{"resources":{"memory":2048}}`, `{"resources":{"memory_mib":-1}}`} {
		status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/resize", body)
		if status != http.StatusBadRequest || errorOf(t, got).code != "invalid_request" {
			t.Errorf("POST resize %s answered %d %v, want 400", body, status, got)
		}
	}
	if s.verbs.ref != "" {
		t.Error("a body that did not decode still reached the orchestrator")
	}
}

func TestStopAnswers200WithTheRecordForAnEmptyBody(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/stop", "")
	if status != http.StatusOK || got["state"] != "stopped" || s.verbs.ref != "sandbox1" {
		t.Errorf("POST stop answered %d %v for %q, want 200 with the record of sandbox1", status, got, s.verbs.ref)
	}
}

func TestStopPassesTheGraceItWasSent(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/stop", `{"grace_seconds":120}`)
	if status != http.StatusOK || s.verbs.stopped.GraceSeconds == nil || *s.verbs.stopped.GraceSeconds != 120 {
		t.Errorf("POST stop with grace_seconds 120 answered %d %v and passed %+v, want 200 and the grace", status, got, s.verbs.stopped)
	}
}

// A grace outside 0 to 900 seconds is refused before the orchestrator, and the refusal names the field.
func TestStopIs400ForAGraceOutOfRange(t *testing.T) {
	for _, body := range []string{`{"grace_seconds":-1}`, `{"grace_seconds":901}`} {
		s := seed(t)

		status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/stop", body)
		refusal := errorOf(t, got)
		if status != http.StatusBadRequest || refusal.code != "invalid_request" || !strings.Contains(refusal.message, "grace_seconds") {
			t.Errorf("POST stop with %s answered %d %v, want 400 naming grace_seconds", body, status, got)
		}
		if s.verbs.ref != "" {
			t.Errorf("a stop with %s still reached the orchestrator", body)
		}
	}
}

func TestCreateIs400ForAStopGraceOutOfRange(t *testing.T) {
	for _, body := range []string{`{"image":"alpine:3.20","stop_grace_seconds":-1}`, `{"image":"alpine:3.20","stop_grace_seconds":901}`} {
		s := seed(t)

		status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes", body)
		refusal := errorOf(t, got)
		if status != http.StatusBadRequest || refusal.code != "invalid_request" || !strings.Contains(refusal.message, "stop_grace_seconds") {
			t.Errorf("POST create with %s answered %d %v, want 400 naming stop_grace_seconds", body, status, got)
		}
		if s.verbs.created.Image != "" {
			t.Errorf("a create with %s still reached the orchestrator", body)
		}
	}
}

func TestStopIs400ForAnUnknownField(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPost, "/v0/sandboxes/sandbox1/stop", `{"bogus":1}`)
	refusal := errorOf(t, got)
	if status != http.StatusBadRequest || refusal.code != "invalid_request" || !strings.Contains(refusal.message, "body.bogus") {
		t.Errorf("POST stop with an unknown field answered %d %v, want 400 naming it", status, got)
	}
	if s.verbs.ref != "" {
		t.Error("a stop with an unknown field still reached the orchestrator")
	}
}

func TestDeleteAnswers204AndPassesForce(t *testing.T) {
	s := seed(t)

	status, _ := send(t, s.server, http.MethodDelete, "/v0/sandboxes/sandbox1?force=true", "")
	if status != http.StatusNoContent {
		t.Fatalf("DELETE answered %d, want 204", status)
	}
	if s.verbs.ref != "sandbox1" || !s.verbs.force {
		t.Errorf("the orchestrator got ref=%q force=%v, want sandbox1 true", s.verbs.ref, s.verbs.force)
	}

	send(t, s.server, http.MethodDelete, "/v0/sandboxes/sandbox1", "")
	if s.verbs.force {
		t.Error("a bare delete gave force=true, want false")
	}
}

func TestDeleteIs400ForAQueryItCannotRead(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodDelete, "/v0/sandboxes/sandbox1?force=yes", "")
	if status != http.StatusBadRequest || errorOf(t, got).code != "invalid_request" {
		t.Errorf("DELETE ?force=yes answered %d %v, want 400", status, got)
	}
	if s.verbs.ref != "" {
		t.Error("a query that did not parse still reached the orchestrator")
	}
}

// A set names the sandbox by id or name, carries its body through, and answers the secret with no value.
func TestSetSandboxSecretNamesTheSandboxAndAnswersNoValue(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodPut, "/v0/sandboxes/web/secrets/AGENT_KEY",
		`{"value":"sk_synthetic_0001","destinations":["api.example.com"],"placeholder":"sys_shardph_agent_key","env":"EKSEC_API_KEY"}`)

	if status != http.StatusOK || s.verbs.ref != "web" || s.verbs.granted != "AGENT_KEY" {
		t.Fatalf("the set answered %d %v over ref %q and secret %q", status, got, s.verbs.ref, s.verbs.granted)
	}
	want := sandbox.SandboxSecretRequest{Value: "sk_synthetic_0001", Destinations: []string{"api.example.com"}, Placeholder: "sys_shardph_agent_key", Env: "EKSEC_API_KEY"}
	if !reflect.DeepEqual(s.verbs.owned, want) {
		t.Errorf("the service got %+v, want %+v", s.verbs.owned, want)
	}
	if got["owner"] != "sandbox" || got["env"] != "EKSEC_API_KEY" {
		t.Errorf("the set answered %v", got)
	}
	if _, carries := got["value"]; carries {
		t.Errorf("the set answered a value: %v", got)
	}
}

// A body with no value is the caller's fault, and the refusal never quotes the body.
func TestSetSandboxSecretWithNoValueIsABadRequest(t *testing.T) {
	for _, body := range []string{"", `{}`, `{"value":""}`, `{"no_env":true,"destinations":["sk_synthetic_0002"]}`} {
		s := seed(t)

		status, got := send(t, s.server, http.MethodPut, "/v0/sandboxes/web/secrets/AGENT_KEY", body)

		if status != http.StatusBadRequest || errorOf(t, got).code != string(models.CodeInvalidRequest) {
			t.Errorf("a set with the body %q answered %d %v, want 400 invalid_request", body, status, got)
		}
		if strings.Contains(errorOf(t, got).message, "sk_synthetic") {
			t.Errorf("the refusal quotes the body: %v", got)
		}
		if s.verbs.granted != "" {
			t.Errorf("the service ran on a refused body: %q", s.verbs.granted)
		}
	}
}

func TestSandboxSecretsListsTheSandboxsSecretsUnderOneKey(t *testing.T) {
	s := seed(t)

	status, got := send(t, s.server, http.MethodGet, "/v0/sandboxes/web/secrets", "")

	if status != http.StatusOK || s.verbs.ref != "web" {
		t.Fatalf("the list answered %d %v over ref %q", status, got, s.verbs.ref)
	}
	listed, ok := got["secrets"].([]any)
	if !ok || len(listed) != 2 {
		t.Fatalf("the list answered %v, want two secrets under secrets", got)
	}
	first, _ := listed[0].(map[string]any)
	second, _ := listed[1].(map[string]any)
	if first["owner"] != "sandbox" || first["env"] != "EKSEC_API_KEY" || second["owner"] != "host" || second["no_env"] != true {
		t.Errorf("the list answered %v", listed)
	}
}
