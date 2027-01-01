package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/kmsg"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/pkg/size"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/broker"
	"github.com/presmihaylov/shard/services/datadir"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/portforward"
	"github.com/presmihaylov/shard/services/provider/vzvm"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxtoken"
	"github.com/presmihaylov/shard/services/sshd"
	"github.com/presmihaylov/shard/services/supervisor"
)

// Config is the wiring one resident daemon needs.
type Config struct {
	// Version is what the version route answers with.
	Version string
	Root    string
	Out     io.Writer
	// Insecure lists the registry hosts the daemon may reach over plaintext http. Every other host is https.
	Insecure []string
	// PrivateRegistries are the hosts a remote create may still pull from on a private address.
	PrivateRegistries []string
	// AllowedRegistries limits the registries a remote create may name; empty allows every one.
	AllowedRegistries []string
	// PullTimeout bounds one pull; zero is no bound.
	PullTimeout time.Duration
	// InitPath is the host path of the guest supervisor; empty on a Mac boots the linux one the daemon embeds.
	InitPath string
	// Provider names the substrate: gvisor.Name, sysbox.Name, runc.Name, vzvm.Name, firecracker.Name, or empty for the platform's default.
	Provider string
	// LogPath is the file a Mac daemon writes its output to and reopens once newsyslog rotates it.
	LogPath string
	// StorageMiB sizes a new Firecracker data image; nil sizes it by the free space.
	StorageMiB *int64
	// AllowPrivate opens these private ranges to a policy rule that names them; empty keeps the whole floor.
	AllowPrivate []string
	// Nameservers replaces the resolvers sandboxes and the host's name rules ask; empty is network.DefaultNameservers.
	Nameservers []string
	// ImageLimits caps one pull; a zero field keeps its DefaultImageLimits value.
	ImageLimits ImageLimits
	// ForwardLimits caps the connections the port forwards hold; zero fields are the defaults.
	ForwardLimits ForwardLimits
	// SnapshotBudget bounds the host bytes all snapshots take together; zero is DefaultSnapshotBudget.
	SnapshotBudget int64
	// ExecLimits caps the execs, the output exited ones keep and the log follows; a zero field keeps its DefaultExecLimits value.
	ExecLimits ExecLimits
	// AutostartWorkers is how many sandboxes a daemon start brings back at once; zero is one per CPU, at most DefaultAutostartWorkers.
	AutostartWorkers int64
}

// DefaultAutostartWorkers caps the one-per-CPU default of AutostartWorkers.
const DefaultAutostartWorkers = sandbox.DefaultAutostartWorkers

// ExecLimits are the caps on what callers hold of the daemon through execs and log follows, named here so the CLI sets them without reaching into those layers.
type ExecLimits struct {
	Execs, ExecsPerSandbox int64
	// ExecOutput is the output, in bytes, that exited execs keep across every sandbox.
	ExecOutput                     int64
	Followers, FollowersPerSandbox int64
}

// DefaultExecLimits is what the daemon holds when no flag sets a cap.
func DefaultExecLimits() ExecLimits {
	return ExecLimits{
		Execs: sandbox.DefaultMaxExecs, ExecsPerSandbox: sandbox.DefaultMaxExecsPerSandbox, ExecOutput: sandbox.DefaultExecOutputBudget,
		Followers: api.DefaultMaxFollowers, FollowersPerSandbox: api.DefaultMaxFollowersPerSandbox,
	}
}

// DefaultSnapshotBudget is the most host disk all snapshots take together when no flag sets it.
const DefaultSnapshotBudget = sandbox.DefaultSnapshotBudget

// ImageLimits are the caps of one pull, named here so the CLI sets them without reaching into the image layer.
type ImageLimits = image.Limits

// DefaultImageLimits is what a pull is capped at when no flag raises a cap.
func DefaultImageLimits() ImageLimits { return image.DefaultLimits() }

// ForwardLimits bounds the connections the port forwards hold.
type ForwardLimits = portforward.Limits

// DefaultForwardLimits is what the forwards hold when no flag raises a cap; no idle close.
func DefaultForwardLimits() ForwardLimits {
	return ForwardLimits{MaxConns: portforward.DefaultMaxConns, MaxConnsPerPort: portforward.DefaultMaxConnsPerPort}
}

// checkStorage is the data image size a daemon was given, zero when none, held to the minimum before anything is written.
func checkStorage(given *int64) (int64, error) {
	if given == nil {
		return 0, nil
	}
	if *given < datadir.MinImageMiB {
		return 0, fmt.Errorf("a storage size of %s is below the minimum of %s", size.Show(*given), size.Show(datadir.MinImageMiB))
	}

	return *given, nil
}

// Run supervises the daemon's tasks over one root until ctx ends.
func Run(ctx context.Context, cfg Config) error {
	// The loggers below write through cfg.Out, so one wrap covers what a guest or a caller puts in their messages.
	cfg.Out = oneLine{out: cfg.Out}
	var extra []Task
	if cfg.LogPath != "" {
		// Before the log opens, so a rotation that lands in between still reaches the reopen.
		hangups := make(chan os.Signal, 1)
		signal.Notify(hangups, syscall.SIGHUP)
		defer signal.Stop(hangups)

		if err := openLog(cfg.LogPath); err != nil {
			return err
		}
		extra = append(extra, logReopen{path: cfg.LogPath, limit: logCap, interval: logCapInterval, hangups: hangups, out: cfg.Out, reopen: openLog, writing: os.Stdout.Stat})
	}

	storageMiB, err := checkStorage(cfg.StorageMiB)
	if err != nil {
		return err
	}

	// The substrate is settled once, here, so no later caller probes the host again and gets another answer.
	selected, err := SelectProvider(cfg.Provider, cfg.Root)
	if err != nil {
		return err
	}
	cfg.Provider = selected.Provider
	// Before the datadir, so a root that is too long gets no image and no mount.
	if err := checkSocketPaths(cfg.Root, cfg.Provider); err != nil {
		return err
	}

	d := &deps{cfg: cfg}
	// Before anything is written, so a bad range refuses the daemon rather than a later create.
	if err := d.parseEgress(); err != nil {
		return err
	}
	// Before the lock: the lock file would be the first entry the xfs mount hides. The reflink probe writes a file under the root.
	err = d.reserve().retry("the data dir check", func() error {
		return datadir.Ensure(ctx, datadir.Config{Dir: cfg.Root, Provider: d.providerName(), ImageMiB: storageMiB, Out: cfg.Out})
	})
	if err != nil {
		return err
	}
	// After the datadir, whose mount is the one every jail sits on.
	if err := checkJailRoot(cfg.Root, cfg.Provider); err != nil {
		return err
	}
	life := &lifecycle{deps: d, base: ctx}
	self := process{deps: d, startedAt: time.Now().UTC().Truncate(time.Second)}

	proxyUp, dnsUp, sshUp, vpnUp, firewallUp := newGate(), newGate(), newGate(), newGate(), newGate()
	tasks := []Task{apiTask{deps: d, lifecycle: life, process: self}, proxyTask{deps: d, up: proxyUp}, dnsTask{deps: d, up: dnsUp}, sshTask{deps: d, up: sshUp}, vpnTask{deps: d, up: vpnUp}, egressLogTailer{deps: d}, heldLogRotation{deps: d}, diskTrim{deps: d, interval: diskTrimInterval}, liveness{deps: d, lifecycle: life, interval: livenessInterval}, hostFirewall{deps: d, interval: firewallInterval, up: firewallUp}, processTick{deps: d, lifecycle: life, interval: processInterval}, hostPorts{deps: d, lifecycle: life, interval: portsInterval}, autostart{deps: d, lifecycle: life, after: []*gate{proxyUp, dnsUp, sshUp, vpnUp, firewallUp}, wait: autostartWait}}
	dmn := New(cfg.Root, cfg.Out, append(tasks, extra...)...)
	// vz has no bridge, and a daemon that is not root cannot write the host's netfilter, so neither has the table to share.
	ownsHost := cfg.Provider != vzvm.Name && os.Geteuid() == 0
	if ownsHost {
		dmn = dmn.WithHostLock(HostLock)
	}
	// One registry, shared before any task runs, so process.Daemon reports the state supervise keeps.
	d.states = dmn.states
	// The background creates end under the locks, so no daemon on another root renders the host while one rolls back.
	// The ports go back under the locks too, so the next daemon finds them free.
	drain := func() {
		life.wait()
		if err := d.closeVPNs(); err != nil {
			d.logger().Printf("close the vpns: %v", err)
		}
		if err := d.ports.release(); err != nil {
			d.logger().Printf("give back the held ports: %v", err)
		}
	}

	return dmn.WithReconciler(reconciler{deps: d, lifecycle: life, holdPorts: ownsHost}).WithDrain(drain).Run(ctx)
}

// reconciler checks the records against the substrate at start. An empty root needs no provider, so a
// host without runsc still gets a daemon that answers the reads and the store verbs.
type reconciler struct {
	deps      *deps
	lifecycle *lifecycle
	// holdPorts is set only under the host lock, which makes this the one daemon to serve the bridge.
	holdPorts bool
}

func (r reconciler) Reconcile(ctx context.Context, report func(string)) error {
	if r.holdPorts {
		if err := r.deps.holdPorts(); err != nil {
			return err
		}
	}
	// Under the lock every exec scratch under the root is the last daemon's, and its drivers died with it.
	if err := sweepExecs(filepath.Join(r.deps.cfg.Root, execDir), report); err != nil {
		return err
	}
	// Under the lock, so a daemon refused on it never writes the reserve, and after the sweep gave back what it could.
	if err := r.deps.reserve().ensure(); err != nil {
		return err
	}

	repo, err := r.deps.repo()
	if err != nil {
		return err
	}

	// A pause the last daemon did not finish left a checkpoint .tmp that no record reaches anymore.
	if err := repo.SweepCheckpointTmp(report); err != nil {
		return err
	}

	snaps, err := r.deps.snapshots()
	if err != nil {
		return err
	}
	if err := snaps.Sweep(report); err != nil {
		return err
	}

	sandboxes, unreadable := repo.List()
	if unreadable != nil {
		// A record shard cannot read is one it cannot correct either, and refusing to start would fix none.
		report(fmt.Sprintf("some records cannot be read, so they are not checked: %v", unreadable))
	}
	if len(sandboxes) == 0 {
		return nil
	}

	provider, err := r.deps.provider()
	if err != nil {
		return err
	}
	// No probe has attached a VM yet, so no FileLog writes the output logs this bounds.
	if err := boundOutputLogs(provider, sandboxes, supervisor.MaxLog); err != nil {
		// A log it cannot bound is no reason to refuse the daemon, which would then serve no sandbox (SHARD-341).
		report(fmt.Sprintf("some output logs stay past their bound: %v", err))
	}

	svc, err := r.lifecycle.service()
	if err != nil {
		return err
	}

	return svc.ReconcileAll(ctx, sandboxes, report, r.deps.reserve().retry)
}

// sweepExecs removes the exec scratch a daemon that is gone left under dir, and reports how much there was.
func sweepExecs(dir string, report func(string)) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the exec directory %s: %w", dir, err)
	}

	var errs []error
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("sweep the exec directory %s: %w", dir, err)
	}
	if len(entries) > 0 {
		report(fmt.Sprintf("swept %d exec scratch directories the last daemon left under %s", len(entries), dir))
	}

	return nil
}

// apiTask serves the REST API on the socket under the root. The daemon restarts it when the listener dies.
type apiTask struct {
	deps      *deps
	lifecycle *lifecycle
	process   process
}

func (apiTask) Name() string { return "api" }

func (t apiTask) Run(ctx context.Context) error {
	cfg := t.deps.cfg

	repo, err := t.deps.repo()
	if err != nil {
		return err
	}

	enforcer, err := t.deps.egress()
	if err != nil {
		return err
	}

	stores, err := t.deps.stores()
	if err != nil {
		return err
	}

	decisions, err := t.deps.egressReader()
	if err != nil {
		return err
	}

	// The bind makes a new entry under the root, which a full one refuses.
	var listener net.Listener
	var mode fs.FileMode
	var group string
	err = t.deps.reserve().retry("the socket bind", func() error {
		var err error
		listener, mode, group, err = api.Listen(cfg.Root)

		return err
	})
	if err != nil {
		return err
	}

	owner := "for its owner only, as this host has no " + api.Group + " group"
	if group != "" {
		owner = "group " + group
	}
	logger := log.New(cfg.Out, "", log.LstdFlags)
	logger.Printf("api listening on %s, mode %04o, %s", filepath.Join(cfg.Root, api.SocketFile), mode, owner)

	keys, err := sshd.LoadHostKeys(cfg.Root)
	// An open socket that nothing serves leaves every call to time out, where a closed one refuses it at once.
	if err != nil {
		return errors.Join(err, listener.Close())
	}
	tokens, err := sandboxtoken.Open(cfg.Root, func(msg string) { logger.Print(msg) })
	if err != nil {
		return errors.Join(err, listener.Close())
	}
	ssh := sshd.New(keys, t.lifecycle, func(msg string) { logger.Print(msg) })

	handler := api.NewHandler(cfg.Version, t.process, repo, enforcer, t.lifecycle, stores, decisions, ssh, t.deps.redact, cfg.Out, api.WithFollowLimits(int(cfg.ExecLimits.FollowersPerSandbox), int(cfg.ExecLimits.Followers)), api.WithTokens(tokens))

	return api.Serve(ctx, listener, handler)
}

// process answers GET /v0/daemon. The provider is built on the first ask, as every verb that needs it does.
type process struct {
	deps      *deps
	startedAt time.Time
}

func (p process) Daemon() (api.Daemon, error) {
	provider, err := p.deps.provider()
	if err != nil {
		return api.Daemon{}, err
	}

	return api.Daemon{
		PID:          os.Getpid(),
		StartedAt:    p.startedAt,
		Socket:       filepath.Join(p.deps.cfg.Root, api.SocketFile),
		Provider:     provider.Name(),
		Capabilities: provider.Capabilities(),
		Proxy:        api.Proxy{PlainPort: proxy.PlainPort, TLSPort: proxy.TLSPort},
		Tasks:        p.deps.states.snapshot(),
	}, nil
}

// lifecycle builds the orchestrator on the first verb, so a daemon on a host without runsc still answers reads.
type lifecycle struct {
	deps *deps
	// base outlives one request: every create runs under it, and it ends when the daemon stops.
	base context.Context

	mu  sync.Mutex
	svc *sandbox.Service
	// pending names each create the daemon still runs, so a wait knows when the sandbox leaves pending.
	pending map[string]*creation
	// wg holds the background creates, so a shutdown does not leave one half-built.
	wg sync.WaitGroup
}

// creation is one create the daemon runs in the background; err is set before done closes.
type creation struct {
	done chan struct{}
	err  error
}

func (l *lifecycle) service() (*sandbox.Service, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.svc != nil {
		return l.svc, nil
	}

	svc, err := l.deps.lifecycle()
	if err != nil {
		return nil, err
	}
	l.svc = svc

	return l.svc, nil
}

// An uncached create runs under the daemon context so a disconnected client does not cancel it.
func (l *lifecycle) Create(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, error) {
	sb, _, err := l.create(ctx, req)

	return sb, err
}

// CreateAndWait holds the create it starts, so a background one the request was at fault for answers that refusal as a cached one does.
func (l *lifecycle) CreateAndWait(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, error) {
	sb, c, err := l.create(ctx, req)
	if err != nil || c == nil {
		return sb, err
	}

	select {
	case <-c.done:
	case <-ctx.Done():
		return models.Sandbox{}, ctx.Err()
	}

	// A refusal answers the caller; any other failure leaves the failed record to read.
	if _, invalid := errors.AsType[*sandbox.RequestError](c.err); invalid {
		return models.Sandbox{}, c.err
	}

	repo, err := l.deps.repo()
	if err != nil {
		return models.Sandbox{}, err
	}

	return sandbox.Get(repo, sb.ID)
}

// create answers no creation when the create finished here, and the one it left running in the background otherwise.
func (l *lifecycle) create(ctx context.Context, req sandbox.CreateRequest) (models.Sandbox, *creation, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, nil, err
	}

	// A create outlives the request, so it runs under base and ends with the daemon, but reports to the caller's progress.
	detached := image.WithProgress(l.base, image.ProgressFrom(ctx))
	// The guard moves with it, so a remote caller's pull in the background still refuses a private address.
	if registry.Guarded(ctx) {
		detached = registry.WithGuard(detached)
	}
	// A create from a snapshot never pulls, so it has nothing to wait on in the background.
	if req.Snapshot != "" {
		sb, err := svc.Create(detached, req)

		return sb, nil, err
	}

	images, err := l.deps.images()
	if err != nil {
		return models.Sandbox{}, nil, err
	}

	// Before the record exists, so a registry the daemon refuses answers the request and leaves nothing behind.
	if err := images.Admit(ctx, req.Image); err != nil {
		return models.Sandbox{}, nil, err
	}

	// A cached image needs no pull, so the create finishes here and lands running; only an uncached one goes async.
	cached, err := images.Cached(req.Image)
	if err != nil {
		return models.Sandbox{}, nil, err
	}

	if cached {
		sb, err := svc.Create(detached, req)

		return sb, nil, err
	}

	sb, err := svc.Prepare(ctx, req)
	if err != nil {
		return models.Sandbox{}, nil, err
	}

	c := &creation{done: make(chan struct{})}
	l.mu.Lock()
	if l.pending == nil {
		l.pending = map[string]*creation{}
	}
	l.pending[sb.ID] = c
	l.mu.Unlock()

	l.wg.Go(func() {
		c.err = svc.Complete(detached, sb.ID, req)

		l.mu.Lock()
		delete(l.pending, sb.ID)
		l.mu.Unlock()
		close(c.done)

		if c.err != nil {
			l.deps.logger().Printf("create %s failed: %s", sb.ID, l.deps.redact(c.err.Error()))
		}
	})

	return sb, c, nil
}

// WaitState blocks until the sandbox leaves pending, or answers at once when no create runs behind it.
func (l *lifecycle) WaitState(ctx context.Context, ref string) error {
	repo, err := l.deps.repo()
	if err != nil {
		return err
	}

	id, err := repo.Resolve(ref)
	if err != nil {
		return err
	}

	l.mu.Lock()
	c, ok := l.pending[id]
	l.mu.Unlock()
	if !ok {
		return nil
	}

	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// wait blocks until every background create has ended, so a stopped daemon leaves none half-built.
func (l *lifecycle) wait() { l.wg.Wait() }

func (l *lifecycle) GrantSecret(ctx context.Context, ref, name string, req sandbox.GrantRequest) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.GrantSecret(ctx, ref, name, req)
}

func (l *lifecycle) GrantVPN(ctx context.Context, ref, name string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.GrantVPN(ctx, ref, name)
}

func (l *lifecycle) UngrantVPN(ctx context.Context, ref, name string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.UngrantVPN(ctx, ref, name)
}

func (l *lifecycle) GrantSSHKey(ctx context.Context, ref, name string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.GrantSSHKey(ctx, ref, name)
}

func (l *lifecycle) UngrantSSHKey(ctx context.Context, ref, name string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.UngrantSSHKey(ctx, ref, name)
}

func (l *lifecycle) UngrantSecret(ctx context.Context, ref, name string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.UngrantSecret(ctx, ref, name)
}

func (l *lifecycle) SetSandboxSecret(ctx context.Context, ref, name string, req sandbox.SandboxSecretRequest) (sandbox.SecretInfo, error) {
	svc, err := l.service()
	if err != nil {
		return sandbox.SecretInfo{}, err
	}

	return svc.SetSandboxSecret(ctx, ref, name, req)
}

func (l *lifecycle) SandboxSecrets(ctx context.Context, ref string) ([]sandbox.SecretInfo, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.SandboxSecrets(ctx, ref)
}

func (l *lifecycle) AttachPolicy(ctx context.Context, ref, name string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.AttachPolicy(ctx, ref, name)
}

func (l *lifecycle) DetachPolicy(ctx context.Context, ref string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.DetachPolicy(ctx, ref)
}

func (l *lifecycle) AddPort(ctx context.Context, ref string, hostPort uint16, req sandbox.PortRequest) (models.Port, error) {
	svc, err := l.service()
	if err != nil {
		return models.Port{}, err
	}

	return svc.AddPort(ctx, ref, hostPort, req)
}

func (l *lifecycle) RemovePort(ctx context.Context, ref string, hostPort uint16) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.RemovePort(ctx, ref, hostPort)
}

func (l *lifecycle) ListPorts(ctx context.Context, ref string) ([]models.Port, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.ListPorts(ctx, ref)
}

// Park stops every running sandbox for a host shutdown, and from then on refuses every start until the daemon restarts.
func (l *lifecycle) Park(ctx context.Context, report func(string)) (sandbox.ParkResult, error) {
	svc, err := l.service()
	if err != nil {
		return sandbox.ParkResult{}, err
	}

	return svc.Park(ctx, report)
}

func (l *lifecycle) Start(ctx context.Context, ref string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.Start(ctx, ref)
}

func (l *lifecycle) Stop(ctx context.Context, ref string, req sandbox.StopRequest) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.Stop(ctx, ref, req)
}

func (l *lifecycle) Remove(ctx context.Context, ref string, force bool) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.Remove(ctx, ref, force)
}

func (l *lifecycle) Pause(ctx context.Context, ref string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.Pause(ctx, ref)
}

func (l *lifecycle) Resume(ctx context.Context, ref string) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.Resume(ctx, ref)
}

func (l *lifecycle) Fork(ctx context.Context, ref string, req sandbox.CopyRequest) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.Fork(ctx, ref, req)
}

func (l *lifecycle) Resize(ctx context.Context, ref string, req sandbox.ResizeRequest) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}

	return svc.Resize(ctx, ref, req)
}

func (l *lifecycle) Rebuild(ctx context.Context, ref string, req sandbox.RebuildRequest) (models.Sandbox, error) {
	svc, err := l.service()
	if err != nil {
		return models.Sandbox{}, err
	}
	images, err := l.deps.images()
	if err != nil {
		return models.Sandbox{}, err
	}
	if req.Image != "" {
		if err := images.Admit(ctx, req.Image); err != nil {
			return models.Sandbox{}, err
		}
	}

	return svc.Rebuild(ctx, ref, req)
}

func (l *lifecycle) CreateSnapshot(ctx context.Context, req sandbox.SnapshotRequest) (models.Snapshot, error) {
	svc, err := l.service()
	if err != nil {
		return models.Snapshot{}, err
	}

	return svc.CreateSnapshot(ctx, req)
}

func (l *lifecycle) ListSnapshots(ctx context.Context) ([]models.Snapshot, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.ListSnapshots(ctx)
}

func (l *lifecycle) InspectSnapshot(ctx context.Context, ref string) (models.Snapshot, error) {
	svc, err := l.service()
	if err != nil {
		return models.Snapshot{}, err
	}

	return svc.InspectSnapshot(ctx, ref)
}

func (l *lifecycle) RemoveSnapshot(ctx context.Context, ref string) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.RemoveSnapshot(ctx, ref)
}

func (l *lifecycle) CreateExec(ctx context.Context, ref string, req sandbox.ExecRequest) (models.Exec, error) {
	svc, err := l.service()
	if err != nil {
		return models.Exec{}, err
	}

	return svc.CreateExec(ctx, ref, req)
}

func (l *lifecycle) Attach(ctx context.Context, ref, execID string, streams sandbox.Streams) (sandbox.Attached, error) {
	svc, err := l.service()
	if err != nil {
		return sandbox.Attached{}, err
	}

	return svc.Attach(ctx, ref, execID, streams)
}

func (l *lifecycle) ListExecs(ctx context.Context, ref string) ([]models.Exec, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.ListExecs(ctx, ref)
}

func (l *lifecycle) GetExec(ctx context.Context, ref, execID string) (models.Exec, error) {
	svc, err := l.service()
	if err != nil {
		return models.Exec{}, err
	}

	return svc.GetExec(ctx, ref, execID)
}

func (l *lifecycle) WaitExec(ctx context.Context, ref, execID string) (models.Exec, error) {
	svc, err := l.service()
	if err != nil {
		return models.Exec{}, err
	}

	return svc.WaitExec(ctx, ref, execID)
}

func (l *lifecycle) KillExec(ctx context.Context, ref, execID, signal string) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.KillExec(ctx, ref, execID, signal)
}

func (l *lifecycle) HangUpExec(ctx context.Context, ref, execID string) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.HangUpExec(ctx, ref, execID)
}

func (l *lifecycle) BreakExecOutput(ctx context.Context, ref, execID string) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.BreakExecOutput(ctx, ref, execID)
}

func (l *lifecycle) DeleteExec(ctx context.Context, ref, execID string) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.DeleteExec(ctx, ref, execID)
}

func (l *lifecycle) ResizeExec(ctx context.Context, ref, execID string, size sandbox.TerminalSize) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.ResizeExec(ctx, ref, execID, size)
}

func (l *lifecycle) ReadyForSSH(ctx context.Context, ref string) (id string, removed <-chan struct{}, err error) {
	svc, err := l.service()
	if err != nil {
		return "", nil, err
	}

	return svc.ReadyForSSH(ctx, ref)
}

func (l *lifecycle) DialPort(ctx context.Context, ref string, port uint16) (net.Conn, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.DialPort(ctx, ref, port)
}

func (l *lifecycle) StatFile(ctx context.Context, ref, path string) (models.FileStat, error) {
	svc, err := l.service()
	if err != nil {
		return models.FileStat{}, err
	}

	return svc.StatFile(ctx, ref, path)
}

func (l *lifecycle) ReadFile(ctx context.Context, ref, path string) (models.FileStat, io.ReadCloser, error) {
	svc, err := l.service()
	if err != nil {
		return models.FileStat{}, nil, err
	}

	return svc.ReadFile(ctx, ref, path)
}

func (l *lifecycle) WriteFile(ctx context.Context, ref string, req sandbox.FileWrite, src io.Reader) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.WriteFile(ctx, ref, req, src)
}

func (l *lifecycle) ListDir(ctx context.Context, ref, path string) (sandbox.Listing, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.ListDir(ctx, ref, path)
}

func (l *lifecycle) MakeDir(ctx context.Context, ref string, req sandbox.MkdirRequest) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.MakeDir(ctx, ref, req)
}

func (l *lifecycle) DeleteFile(ctx context.Context, ref, path string, recursive bool) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.DeleteFile(ctx, ref, path, recursive)
}

func (l *lifecycle) ReadArchive(ctx context.Context, ref, path string) (models.FileStat, io.ReadCloser, error) {
	svc, err := l.service()
	if err != nil {
		return models.FileStat{}, nil, err
	}

	return svc.ReadArchive(ctx, ref, path)
}

func (l *lifecycle) WriteArchive(ctx context.Context, ref string, req sandbox.ArchiveWrite, src io.Reader) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.WriteArchive(ctx, ref, req, src)
}

func (l *lifecycle) Run(ctx context.Context, ref string, req sandbox.RunRequest) (models.Process, error) {
	svc, err := l.service()
	if err != nil {
		return models.Process{}, err
	}

	return svc.Run(ctx, ref, req)
}

func (l *lifecycle) Processes(ctx context.Context, ref string) ([]models.Process, error) {
	svc, err := l.service()
	if err != nil {
		return nil, err
	}

	return svc.Processes(ctx, ref)
}

func (l *lifecycle) Process(ctx context.Context, ref, name string) (models.Process, error) {
	svc, err := l.service()
	if err != nil {
		return models.Process{}, err
	}

	return svc.Process(ctx, ref, name)
}

func (l *lifecycle) Kill(ctx context.Context, ref, name string, force bool) (models.Process, error) {
	svc, err := l.service()
	if err != nil {
		return models.Process{}, err
	}

	return svc.Kill(ctx, ref, name, force)
}

func (l *lifecycle) Logs(ctx context.Context, ref, name string, w io.Writer) error {
	svc, err := l.service()
	if err != nil {
		return err
	}

	return svc.Logs(ctx, ref, name, w)
}

func (l *lifecycle) FollowLogs(ctx context.Context, ref, name string, w io.Writer) (string, error) {
	svc, err := l.service()
	if err != nil {
		return "", err
	}

	return svc.FollowLogs(ctx, ref, name, w)
}

func (l *lifecycle) AttachProcess(ctx context.Context, ref, name string, open func() (io.Writer, error)) (models.Process, error) {
	svc, err := l.service()
	if err != nil {
		return models.Process{}, err
	}

	return svc.AttachProcess(ctx, ref, name, open)
}

// proxyTask runs the egress proxy every fronted sandbox's web traffic is turned to, on the bridge gateway.
type proxyTask struct {
	deps *deps
	up   *gate
}

func (proxyTask) Name() string { return "proxy" }

func (t proxyTask) Run(ctx context.Context) error {
	cfg := t.deps.cfg

	repo, err := t.deps.repo()
	if err != nil {
		return err
	}

	secrets, err := t.deps.secrets()
	if err != nil {
		return err
	}

	owned, err := t.deps.owned()
	if err != nil {
		return err
	}

	source, err := t.deps.egress()
	if err != nil {
		return err
	}

	decisions, err := t.deps.egressLog()
	if err != nil {
		return err
	}

	// Nothing can listen on the gateway before the bridge carries it, so the host side is built first.
	hostNet, err := t.deps.net()
	if err != nil {
		return err
	}
	if err := hostNet.ReapplyAll(ctx); err != nil {
		return err
	}

	cas, err := proxy.LoadCAs(filepath.Join(cfg.Root, "proxy"))
	if err != nil {
		return err
	}

	logger := log.New(cfg.Out, "", log.LstdFlags)
	director := broker.New(repo, source, secrets, owned, decisions)
	server, err := proxy.New(proxy.Config{
		Address: hostNet.Gateway(),
		CA: func(source netip.Addr) (*proxy.CA, error) {
			name, err := director.ProxyCA(source)
			if err != nil {
				return nil, err
			}

			return cas.Named(name)
		},
		Director: director,
		Log:      logger,
	})
	if err != nil {
		return err
	}

	front, err := t.deps.front()
	if err != nil {
		return err
	}
	plain, err := front.ListenTCP(proxy.PlainPort)
	if err != nil {
		return fmt.Errorf("listen for plain http: %w", err)
	}
	secure, err := front.ListenTCP(proxy.TLSPort)
	if err != nil {
		return errors.Join(fmt.Errorf("listen for tls: %w", err), plain.Close())
	}

	logger.Printf("proxy listening on %s, plain %d and tls %d", hostNet.Gateway(), proxy.PlainPort, proxy.TLSPort)
	t.up.open()
	t.deps.serveProxy(t.Name(), server.Recheck)
	defer t.deps.serveProxy(t.Name(), nil)

	return server.Serve(ctx, plain, secure)
}

// dnsTask runs the resolver every policy sandbox's lookups are turned to, on the bridge gateway beside the proxy.
type dnsTask struct {
	deps *deps
	up   *gate
}

func (dnsTask) Name() string { return "dns" }

func (t dnsTask) Run(ctx context.Context) error {
	cfg := t.deps.cfg

	repo, err := t.deps.repo()
	if err != nil {
		return err
	}

	secrets, err := t.deps.secrets()
	if err != nil {
		return err
	}

	owned, err := t.deps.owned()
	if err != nil {
		return err
	}

	source, err := t.deps.egress()
	if err != nil {
		return err
	}

	decisions, err := t.deps.egressLog()
	if err != nil {
		return err
	}

	hostNet, err := t.deps.net()
	if err != nil {
		return err
	}
	if err := hostNet.ReapplyAll(ctx); err != nil {
		return err
	}

	// The resolver forwards to the nameservers the host compiles a name rule through, so guest and host agree.
	upstreams := make([]netip.AddrPort, 0, len(t.deps.resolvers()))
	for _, nameserver := range t.deps.resolvers() {
		upstreams = append(upstreams, netip.AddrPortFrom(nameserver, dns.Port))
	}

	logger := log.New(cfg.Out, "", log.LstdFlags)
	vpns, err := t.deps.vpns()
	if err != nil {
		return err
	}
	director := broker.New(repo, source, secrets, owned, decisions).WithNames(hostNet).WithVPNs(t.deps.vpnNames(vpns))
	server, err := dns.New(dns.Config{
		Address:   hostNet.Gateway(),
		Upstreams: upstreams,
		Director:  director,
		Observer:  director,
		Log:       logger,
	})
	if err != nil {
		return err
	}

	front, err := t.deps.front()
	if err != nil {
		return err
	}
	udp, err := front.ListenPacket(dns.Port)
	if err != nil {
		return fmt.Errorf("listen for udp questions: %w", err)
	}
	tcp, err := front.ListenTCP(dns.Port)
	if err != nil {
		return errors.Join(fmt.Errorf("listen for tcp questions: %w", err), udp.Close())
	}

	logger.Printf("dns resolver listening on %s, udp and tcp %d", hostNet.Gateway(), dns.Port)
	t.up.open()

	return server.Serve(ctx, udp, tcp)
}

// egressLogTailer moves the host's drops out of the kernel ring and into the sandbox's own log, where
// they are as durable as the proxy's decisions and a follow is a tail of one file.
type egressLogTailer struct {
	deps *deps
}

func (egressLogTailer) Name() string { return "egress-log-tailer" }

func (t egressLogTailer) Run(ctx context.Context) error {
	// A VM host drops in the userspace stack, which writes each drop into the log as it refuses the frame, so there is no ring to tail.
	if t.deps.providerName() == vzvm.Name {
		return nil
	}

	repo, err := t.deps.repo()
	if err != nil {
		return err
	}

	decisions, err := t.deps.egressLog()
	if err != nil {
		return err
	}
	rules, err := t.deps.egress()
	if err != nil {
		return err
	}
	hostNet, err := t.deps.net()
	if err != nil {
		return err
	}

	ring, err := kmsg.Open()
	if err != nil {
		return err
	}
	defer ring.Close()

	logger := log.New(t.deps.cfg.Out, "", log.LstdFlags)

	if err := egress.NewTailer(t.deps.cfg.Root, decisions, repo, rules, t.deps.unreadableLog(), logger).WithNames(hostNet).Run(ctx, ring); err != nil {
		return err
	}

	if lost := ring.Overwritten(); lost > 0 {
		logger.Printf("egress log: the ring overwrote %d records under the tailer", lost)
	}

	return nil
}
