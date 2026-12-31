package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/secret"
	"github.com/presmihaylov/shard/services/supervisor"
)

// recorder is the shared log of what the fakes were asked to do and in which order.
type recorder struct {
	// mu guards calls: an exec's pipes record from their own goroutine while a handler records from its.
	mu    sync.Mutex
	fail  []string
	calls []string
	live  map[string]bool
}

func (r *recorder) record(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls = append(r.calls, name)

	if slices.Contains(r.fail, name) {
		return fmt.Errorf("forced failure at %s", name)
	}

	return nil
}

// seen answers a copy of the calls so far, which a test reads while an exec's goroutine may still record.
func (r *recorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.calls)
}

func (r *recorder) forget() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls = nil
}

// fakeImages hands a create through the daemon a rootfs without a registry.
type fakeImages struct {
	imageService
	r *recorder
	// pulled is what a pull reports to the progress on its context.
	pulled []image.Event
}

func (f fakeImages) Pull(ctx context.Context, ref string) (image.Image, error) {
	if err := f.r.record("images.Pull"); err != nil {
		return image.Image{}, err
	}
	for _, e := range f.pulled {
		image.ProgressFrom(ctx).Add(e)
	}

	return image.Image{Reference: ref, RootFS: "/images/alpine"}, nil
}

func (f fakeImages) Lookup(ref string) (image.Image, bool, error) {
	if err := f.r.record("images.Lookup"); err != nil {
		return image.Image{}, false, err
	}

	return image.Image{Reference: ref, RootFS: "/images/alpine", Digest: "sha256:alpine"}, true, nil
}

// fakeLifecycleRepo answers for one sandbox, so a test says what the record held before the verb ran.
type fakeLifecycleRepo struct {
	r  *recorder
	sb models.Sandbox
	// left is what List answers with.
	left []models.Sandbox
	// unreadable is the error List answers beside the sandboxes it could read.
	unreadable error
	missing    bool
	deleted    bool
	// checkpointDir and stateDir replace the fixed paths when a test needs the directory to exist on disk.
	checkpointDir string
	stateDir      string
	deletedID     string
	// created is the record Create was handed, which a fork fills in from the source.
	created models.Sandbox
}

func (f *fakeLifecycleRepo) Get(id string) (models.Sandbox, error) {
	if err := f.r.record("repo.Get"); err != nil {
		return models.Sandbox{}, err
	}
	if f.missing {
		return models.Sandbox{}, fmt.Errorf("sandbox %s: %w", id, sandboxstate.ErrNotFound)
	}
	if id == f.created.ID && id != "" {
		return f.created, nil
	}

	return f.sb, nil
}

func (f *fakeLifecycleRepo) Resolve(ref string) (string, error) {
	if f.sb.Name != "" && ref == f.sb.Name {
		return f.sb.ID, nil
	}

	return ref, nil
}

func (f *fakeLifecycleRepo) List() ([]models.Sandbox, error) {
	if err := f.r.record("repo.List"); err != nil {
		return nil, err
	}

	return f.left, f.unreadable
}

func (f *fakeLifecycleRepo) Update(id string, mutate func(*models.Sandbox) error) error {
	if err := f.r.record("repo.Update"); err != nil {
		return err
	}
	if id == f.created.ID && id != "" {
		return mutate(&f.created)
	}

	return mutate(&f.sb)
}

// Create hands out the id of the fork, and the record is kept beside the source's for the test to read.
func (f *fakeLifecycleRepo) Create(sb models.Sandbox, _ ...func(dir string) error) (models.Sandbox, error) {
	if err := f.r.record("repo.Create"); err != nil {
		return models.Sandbox{}, err
	}

	sb.ID = "sandbox2"
	f.created = sb

	return sb, nil
}

func (f *fakeLifecycleRepo) Dir(id string) (string, error) {
	if err := f.r.record("repo.Dir"); err != nil {
		return "", err
	}
	if f.stateDir != "" {
		return f.stateDir, nil
	}

	return "/state/" + id, nil
}

func (f *fakeLifecycleRepo) CheckpointDir(id string) (string, error) {
	if f.checkpointDir != "" {
		return f.checkpointDir, nil
	}

	return "/checkpoints/" + id, nil
}

func (f *fakeLifecycleRepo) Delete(id string) error {
	if err := f.r.record("repo.Delete"); err != nil {
		return err
	}
	f.deleted = true
	f.deletedID = id

	return nil
}

type fakeLifecycleNet struct {
	r         *recorder
	allocated bool
	released  bool
	reapplied bool
}

func (f *fakeLifecycleNet) Allocate(_ context.Context, id string) (models.NetworkSpec, error) {
	if err := f.r.record("net.Allocate"); err != nil {
		return models.NetworkSpec{}, err
	}
	f.allocated = true

	return models.NetworkSpec{NetnsPath: "/run/netns/" + id, Address: netip.MustParsePrefix("10.0.0.2/24"), HostInterface: "veth-" + id}, nil
}

func (f *fakeLifecycleNet) Reapply(context.Context, string) error {
	if err := f.r.record("net.Reapply"); err != nil {
		return err
	}
	f.reapplied = true

	return nil
}

func (f *fakeLifecycleNet) ReapplyAll(context.Context) error {
	if err := f.r.record("net.ReapplyAll"); err != nil {
		return err
	}
	f.reapplied = true

	return nil
}

func (f *fakeLifecycleNet) Release(context.Context, string) error {
	if err := f.r.record("net.Release"); err != nil {
		return err
	}
	f.released = true

	return nil
}

type fakeLifecycleProvider struct {
	models.Provider

	r      *recorder
	status models.Status

	grace   time.Duration
	started bool
	stopped bool
	removed bool
	// checkpoint is the directory the pause was told to write, or the resume or fork was told to read.
	checkpoint string
	forked     models.SandboxSpec
	created    models.SandboxSpec
	// snapshotFrom is the source Snapshot copied.
	snapshotFrom string
	// noPause, noResume, noFork and noPort take a verb out of what the provider claims.
	noPause, noResume, noFork, noPort bool
	// logPath is the file logs reads, which a test writes into.
	logPath string

	// execOut is what the command writes, and execInput what it read; execExit is how it ended.
	execOut   string
	execInput string
	execExit  models.ExitStatus
	execErr   error
	execSpec  models.ExecSpec
	// execID is the sandbox the exec ran in, so a test says which id a name resolved to.
	execID string
	// serve stands in for the guest end of an exec, as a files exec needs.
	serve func(spec models.ExecSpec) (models.ExitStatus, error)

	// procMu guards shard-init's table, which an attach polls while a test ends a process.
	procMu  sync.Mutex
	reports []models.ProcessReport
	specs   []models.ProcessSpec
	// kills is the grace of every StopProcess, in order.
	kills []time.Duration
	// endOnStart is the exit every process ends with as it starts, nil to leave it running.
	endOnStart *models.ExitStatus
	// output is what every process writes to logPath as it starts.
	output string
	// startProcessErr is what StartProcess answers, as a guest that never ran the command does.
	startProcessErr error
	// startErr is what Start answers, as a substrate whose app never ran does.
	startErr error
	// createErr is what Create answers, as a VM substrate that refuses a disk does.
	createErr error
}

// StartProcess is shard-init taking the process into its table, and ending it at once when the test says so.
func (f *fakeLifecycleProvider) StartProcess(_ context.Context, _ string, spec models.ProcessSpec) error {
	if err := f.r.record("provider.StartProcess"); err != nil {
		return err
	}
	if f.startProcessErr != nil {
		return f.startProcessErr
	}

	if err := appendLog(f.logPath, f.output); err != nil {
		return err
	}

	f.procMu.Lock()
	defer f.procMu.Unlock()
	f.specs = append(f.specs, spec)
	status := models.ProcessStatus{State: models.ProcessRunning, StartedAt: time.Now()}
	if f.endOnStart != nil {
		status.State, status.Exit = models.ProcessExited, f.endOnStart
	}
	f.report(spec.Name, status)

	return nil
}

// report replaces the guest's word on one process, as a later report of the same name does.
func (f *fakeLifecycleProvider) report(name string, status models.ProcessStatus) {
	f.reports = slices.DeleteFunc(f.reports, func(r models.ProcessReport) bool { return r.Name == name })
	f.reports = append(f.reports, models.ProcessReport{Name: name, ProcessStatus: status, Seq: uint64(len(f.specs) + len(f.kills))})
}

func (f *fakeLifecycleProvider) StopProcess(_ context.Context, _ string, name string, grace time.Duration) error {
	if err := f.r.record("provider.StopProcess"); err != nil {
		return err
	}

	f.procMu.Lock()
	defer f.procMu.Unlock()
	f.kills = append(f.kills, grace)
	f.report(name, models.ProcessStatus{State: models.ProcessKilled, Exit: &models.ExitStatus{Signal: 15}})

	return nil
}

func (f *fakeLifecycleProvider) Processes(context.Context, string) ([]models.ProcessReport, error) {
	f.procMu.Lock()
	defer f.procMu.Unlock()

	return slices.Clone(f.reports), nil
}

func appendLog(path, output string) error {
	if output == "" {
		return nil
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open the process log: %w", err)
	}
	if _, err := f.WriteString(output); err != nil {
		return errors.Join(fmt.Errorf("write the process log: %w", err), f.Close())
	}

	return f.Close()
}

func (f *fakeLifecycleProvider) runs() []models.ProcessSpec {
	f.procMu.Lock()
	defer f.procMu.Unlock()

	return slices.Clone(f.specs)
}

func (f *fakeLifecycleProvider) killed() []time.Duration {
	f.procMu.Lock()
	defer f.procMu.Unlock()

	return slices.Clone(f.kills)
}

func (f *fakeLifecycleProvider) Exec(_ context.Context, id string, spec models.ExecSpec) (models.ExitStatus, error) {
	if err := f.r.record("provider.Exec"); err != nil {
		return models.ExitStatus{}, err
	}
	f.execID, f.execSpec = id, spec

	if f.serve != nil {
		return f.serve(spec)
	}
	// A copied sandbox has its known_hosts read, and this one holds none.
	if slices.Equal(spec.Argv, []string{supervisor.InitPath, supervisor.FilesMode}) {
		if _, err := bufio.NewReader(spec.Stdin).ReadBytes('\n'); err != nil {
			return models.ExitStatus{}, err
		}

		return models.ExitStatus{}, supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular}})
	}

	if f.execErr != nil {
		return models.ExitStatus{}, f.execErr
	}
	spec.Report(42)

	if f.execOut != "" {
		if _, err := spec.Stdout.WriteString(f.execOut); err != nil {
			return models.ExitStatus{}, err
		}
	}

	if spec.Stdin != nil {
		read, err := io.ReadAll(spec.Stdin)
		if err != nil {
			return models.ExitStatus{}, err
		}
		f.execInput = string(read)
	}

	return f.execExit, nil
}

func (f *fakeLifecycleProvider) Name() string { return "fake" }

func (f *fakeLifecycleProvider) CheckResources(models.Resources) error { return nil }

// Capabilities claims every optional verb unless a test takes one away.
func (f *fakeLifecycleProvider) Capabilities() models.Capabilities {
	return models.Capabilities{Pause: !f.noPause, Resume: !f.noResume, Fork: !f.noFork, Port: !f.noPort}
}

func (f *fakeLifecycleProvider) ProcessLogPath(string, string) (string, error) {
	if err := f.r.record("provider.ProcessLogPath"); err != nil {
		return "", err
	}

	return f.logPath, nil
}

func (f *fakeLifecycleProvider) HeldLogs(string) ([]string, error) {
	return nil, nil
}

func (f *fakeLifecycleProvider) Status(context.Context, string) (models.Status, error) {
	if err := f.r.record("provider.Status"); err != nil {
		return models.Status{}, err
	}

	return f.status, nil
}

// Create records the spec, so a test says what a create through the daemon handed the substrate.
func (f *fakeLifecycleProvider) Create(_ context.Context, spec models.SandboxSpec) error {
	f.created = spec
	if err := f.r.record("provider.Create"); err != nil {
		return err
	}

	return f.createErr
}

func (f *fakeLifecycleProvider) Start(context.Context, string) error {
	if err := f.r.record("provider.Start"); err != nil {
		return err
	}
	if f.startErr != nil {
		return f.startErr
	}
	f.started = true
	f.status = models.Status{Exists: true, State: models.StateRunning, PID: 7}

	return nil
}

func (f *fakeLifecycleProvider) Pause(_ context.Context, _ string, dir string) error {
	if err := f.r.record("provider.Pause"); err != nil {
		return err
	}
	f.checkpoint = dir
	// runsc holds nothing of a paused sandbox, so its status reads as one that never existed.
	f.status = models.Status{}

	return nil
}

func (f *fakeLifecycleProvider) Resume(_ context.Context, _ string, dir string) error {
	if err := f.r.record("provider.Resume"); err != nil {
		return err
	}
	f.checkpoint = dir
	f.status = models.Status{Exists: true, State: models.StateRunning, PID: 7}

	return nil
}

// Fork records the spec it was handed, so a test says what identity the new sandbox got.
func (f *fakeLifecycleProvider) Fork(_ context.Context, dir string, spec models.SandboxSpec) error {
	if err := f.r.record("provider.Fork"); err != nil {
		return err
	}
	f.checkpoint = dir
	f.forked = spec
	f.status = models.Status{Exists: true, State: models.StateRunning, PID: 9}

	return nil
}

func (f *fakeLifecycleProvider) Snapshot(_ context.Context, sourceID, _ string) error {
	if err := f.r.record("provider.Snapshot"); err != nil {
		return err
	}
	f.snapshotFrom = sourceID

	return nil
}

func (f *fakeLifecycleProvider) Stop(_ context.Context, _ string, grace time.Duration) error {
	if err := f.r.record("provider.Stop"); err != nil {
		return err
	}
	f.stopped, f.grace = true, grace
	f.status = models.Status{Exists: true, State: models.StateStopped}

	return nil
}

func (f *fakeLifecycleProvider) Remove(context.Context, string) error {
	if err := f.r.record("provider.Remove"); err != nil {
		return err
	}
	f.removed = true

	return nil
}

// fakeLifecycleSubstrate stands in for the runsc root, which off Linux has no mount to give back.
type fakeLifecycleSubstrate struct {
	r       *recorder
	dropped bool
}

func (f *fakeLifecycleSubstrate) ReleaseRoot() error {
	if err := f.r.record("substrate.ReleaseRoot"); err != nil {
		return err
	}
	f.dropped = true

	return nil
}

// newLifecycleApp puts a daemon on fakes up on the app's root, so every verb is testable off Linux.
func newLifecycleApp(t *testing.T, out *bytes.Buffer, r *recorder, sb models.Sandbox) (App, *fakeDaemon) {
	t.Helper()

	r.live = map[string]bool{}
	// A short root, so the socket path fits what a unix socket takes.
	root := shortRoot(t)

	policies, err := egress.NewStore(filepath.Join(root, "policies"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	secrets, err := secret.New(filepath.Join(root, "secrets"), nil)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}

	f := &fakeDaemon{
		app:          App{Root: root},
		repoSvc:      &fakeLifecycleRepo{r: r, sb: sb},
		netSvc:       &fakeLifecycleNet{r: r},
		providerSvc:  &fakeLifecycleProvider{r: r, status: models.Status{Exists: true, State: sb.State}},
		substrateSvc: &fakeLifecycleSubstrate{r: r},
		secretSvc:    secrets,
		policySvc:    policies,
	}
	serveDaemon(t, f)

	return App{
		Version: "test",
		Root:    root,
		Out:     out,
		Err:     out,
	}, f
}

// running is the record of a sandbox that is up, which is what stop and remove are given in most tests.
func running() models.Sandbox {
	return models.Sandbox{ID: "sandbox1", State: models.StateRunning, PID: 42}
}

func stopped() models.Sandbox {
	return models.Sandbox{ID: "sandbox1", Name: "web", State: models.StateStopped}
}

// paused is the record of a sandbox that holds a checkpoint, which is what resume is given.
func paused() models.Sandbox {
	return models.Sandbox{ID: "sandbox1", Name: "web", State: models.StatePaused, Checkpoint: "/checkpoints/sandbox1"}
}

// keep filters the calls down to the named ones, in the order they happened.
func keep(calls []string, names ...string) []string {
	var got []string
	for _, call := range calls {
		if slices.Contains(names, call) {
			got = append(got, call)
		}
	}

	return got
}
