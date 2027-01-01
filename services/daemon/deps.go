package daemon

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/presmihaylov/shard/models"
	fcapi "github.com/presmihaylov/shard/pkg/firecracker"
	"github.com/presmihaylov/shard/pkg/hostfw"
	"github.com/presmihaylov/shard/pkg/hostmem"
	"github.com/presmihaylov/shard/pkg/netns"
	"github.com/presmihaylov/shard/pkg/netstack"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/registry"
	runccli "github.com/presmihaylov/shard/pkg/runc"
	"github.com/presmihaylov/shard/pkg/runsc"
	"github.com/presmihaylov/shard/pkg/vz"
	"github.com/presmihaylov/shard/pkg/vzshim"
	"github.com/presmihaylov/shard/services/broker"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/kernel"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/portforward"
	"github.com/presmihaylov/shard/services/provider/firecracker"
	"github.com/presmihaylov/shard/services/provider/gvisor"
	"github.com/presmihaylov/shard/services/provider/runc"
	"github.com/presmihaylov/shard/services/provider/sysbox"
	"github.com/presmihaylov/shard/services/provider/vzvm"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/secret"
	"github.com/presmihaylov/shard/services/sshkey"
	"github.com/presmihaylov/shard/services/vpn"
)

// deps is every layer the daemon drives. Each one is built on the first ask and kept, so a daemon on
// a host without runsc, netns or root still answers the reads and the store verbs.
type deps struct {
	cfg Config

	// The tasks run at once and share one deps, so every getter builds under this lock. A getter that
	// needs another one calls its locked form, because a Mutex taken twice by one goroutine deadlocks.
	mu sync.Mutex

	imageSvc    *image.Service
	repoSvc     *sandboxstate.Repository
	snapshotSvc *sandboxstate.Snapshots
	netSvc      hostNetwork
	// addressesSvc is netSvc on a VM host, kept in its own type because the stack asks it to judge.
	addressesSvc *network.Addresses
	stackSvc     *netstack.Stack
	providerSvc  models.Provider
	secretSvc    *secret.Store
	ownedSvc     *secret.Owned
	policySvc    *egress.Store
	// logSvc is one for every writer and reader, so its lock orders each rotation against them all.
	logSvc    *egress.Log
	runnerSvc *runsc.Runner
	// forwardSvc holds the host port listeners, one set for the daemon's life.
	forwardSvc *portforward.Forwarder
	// proxyRechecks judge again what each running proxy forwards, after every reapply, by its task; nil while it does not serve.
	proxyRechecks map[string]func(context.Context)
	sshKeySvc     *sshkey.Store
	sshCAMu       sync.Mutex
	vpnSvc        *vpn.Service
	vpnNamesSvc   *broker.VPNs
	// vpnPort is the gateway port picked for the VPN forwarder, and zero for the usual one.
	vpnPort uint16
	// vpnClosed is why there is no such port, and then the VPNs alone do not work.
	vpnClosed error

	unreadableLogSvc *sandboxstate.UnreadableLog
	// states is the supervisor's live task registry, set once before the tasks run, so GET /v0/daemon reports it.
	states *taskStates

	// floor and nameservers are the operator's egress settings, parsed once at start; zero is the default of each.
	floor       network.Floor
	nameservers []netip.Addr

	// ports are the gateway ports held since before the reconcile.
	ports heldPorts
}

// parseEgress checks the operator's egress settings and says in the log what they open.
func (d *deps) parseEgress() error {
	opened, err := network.ParseOpened(d.cfg.AllowPrivate, netip.MustParsePrefix(network.DefaultSubnet))
	if err != nil {
		return err
	}
	nameservers, err := network.ParseNameservers(d.cfg.Nameservers)
	if err != nil {
		return err
	}
	d.floor = network.Floor{Opened: opened}
	d.nameservers = nameservers

	logger := d.logger()
	for _, prefix := range opened {
		logger.Printf("egress: %s is open to a sandbox whose policy names it", prefix)
	}
	if len(nameservers) != 0 {
		logger.Printf("egress: sandboxes resolve through %v", nameservers)
	}

	return nil
}

// resolvers is what sandboxes and the host's name rules resolve through.
func (d *deps) resolvers() []netip.Addr {
	if len(d.nameservers) == 0 {
		return network.DefaultNameservers
	}

	return d.nameservers
}

// hostNetwork leases every sandbox its address: the bridge on Linux, a pool alone on a VM host, and the proxy listens on its gateway.
type hostNetwork interface {
	sandbox.Network
	Gateway() netip.Addr
	broker.Names
	egress.Names
}

// front is where the proxy and the resolver listen: the bridge gateway on Linux, the userspace stack on a VM host.
type front interface {
	ListenTCP(port uint16) (net.Listener, error)
	ListenPacket(port uint16) (net.PacketConn, error)
}

// reserve is the space every write a start makes may take back once on a full root.
func (d *deps) reserve() reserve {
	return newReserve(d.cfg.Root, d.logger())
}

// logger writes where the daemon does; a test builds deps with no Out, and a fetch must not panic on it.
func (d *deps) logger() *log.Logger {
	out := d.cfg.Out
	if out == nil {
		out = io.Discard
	}

	return log.New(out, "", log.LstdFlags)
}

// withheld stands in for a line the secret store could not check, since that line may carry a value.
const withheld = "the line is withheld: the secret store could not be read to redact it"

// redactor puts each secret's name in place of its value in a line the daemon keeps, the host's and every sandbox's own; one a store cannot check is withheld, never kept.
func redactor(secrets *secret.Store, owned *secret.Owned, logger *log.Logger) func(string) string {
	return func(text string) string {
		hosts, err := secrets.Values()
		if err != nil {
			logger.Printf("redact a line: %v", err)

			return withheld
		}
		sandboxes, err := owned.Values()
		if err != nil {
			logger.Printf("redact a line: %v", err)

			return withheld
		}

		// One pass over both stores, so a host value inside a longer owned one never leaves the rest behind.
		return secret.RedactAll(text, append(hosts, sandboxes...))
	}
}

// redact is redactor over the daemon's own store, for a caller that holds none and runs outside d.mu.
func (d *deps) redact(text string) string {
	logger := d.logger()
	secrets, err := d.secrets()
	if err != nil {
		logger.Printf("redact a line: %v", err)

		return withheld
	}
	owned, err := d.owned()
	if err != nil {
		logger.Printf("redact a line: %v", err)

		return withheld
	}

	return redactor(secrets, owned, logger)(text)
}

// unreadableLog is the shared dedup for the "record cannot be read" line, so one bad record logs once per daemon life across every task (SHARD-403).
func (d *deps) unreadableLog() *sandboxstate.UnreadableLog {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.unreadableLogLocked()
}

// unreadableLogLocked is unreadableLog for a caller that already holds d.mu, so stackLocked shares the one dedup.
func (d *deps) unreadableLogLocked() *sandboxstate.UnreadableLog {
	if d.unreadableLogSvc == nil {
		d.unreadableLogSvc = sandboxstate.NewUnreadableLog(d.logger().Printf)
	}

	return d.unreadableLogSvc
}

// providerName is the substrate this daemon runs. Run settles it before anything here asks.
func (d *deps) providerName() string {
	return d.cfg.Provider
}

func (d *deps) imagesLocked() (*image.Service, error) {
	if d.imageSvc != nil {
		return d.imageSvc, nil
	}

	opts := []image.Option{
		image.WithRegistry(registry.WithInsecureRegistries(d.cfg.Insecure...), registry.WithPrivateRegistries(d.cfg.PrivateRegistries...)),
		image.WithAllowedRegistries(d.cfg.AllowedRegistries...),
		image.WithLimits(d.cfg.ImageLimits),
	}
	// A VM boots from a disk, so the vz daemon builds one per image at the pull, and the firecracker daemon an EROFS file.
	switch d.providerName() {
	case vzvm.Name:
		opts = append(opts, image.WithDisks())
	case firecracker.Name:
		opts = append(opts, image.WithErofs())
	}
	svc, err := image.New(filepath.Join(d.cfg.Root, "images"), opts...)
	if err != nil {
		return nil, err
	}
	d.imageSvc = svc

	return d.imageSvc, nil
}

func (d *deps) repoLocked() (*sandboxstate.Repository, error) {
	if d.repoSvc != nil {
		return d.repoSvc, nil
	}

	repo, err := sandboxstate.New(d.cfg.Root)
	if err != nil {
		return nil, err
	}
	d.repoSvc = repo

	return d.repoSvc, nil
}

func (d *deps) snapshotsLocked() (*sandboxstate.Snapshots, error) {
	if d.snapshotSvc != nil {
		return d.snapshotSvc, nil
	}

	snaps, err := sandboxstate.NewSnapshots(d.cfg.Root)
	if err != nil {
		return nil, err
	}
	d.snapshotSvc = snaps

	return d.snapshotSvc, nil
}

func (d *deps) netLocked() (hostNetwork, error) {
	if d.netSvc != nil {
		return d.netSvc, nil
	}

	// A VM host has no bridge: the addresses are leased and the stack answers for the gateway.
	if d.providerName() == vzvm.Name {
		svc, err := d.addressesLocked()
		if err != nil {
			return nil, err
		}
		d.netSvc = svc

		return d.netSvc, nil
	}

	manager, err := netns.New()
	if err != nil {
		return nil, err
	}

	source, err := d.egressLocked()
	if err != nil {
		return nil, err
	}

	// The provider says whether its sandboxes own their namespaces, and it is asked at the first
	// Allocate, not here: the proxy builds the network at boot on a host that may have no substrate.
	cfg := network.Config{Root: d.cfg.Root, Nameservers: d.resolvers(), Floor: d.floor, Egress: source, Userns: d.userns, Report: d.logger().Printf, Firewall: hostfw.Local(), VPNPort: d.vpnPort, VPNClosed: d.vpnClosed != nil}
	// A microVM gets a tap beside its veth, inside the namespace its vmm joins.
	cfg.Tap = d.providerName() == firecracker.Name
	svc, err := network.New(cfg, manager)
	if err != nil {
		return nil, err
	}
	d.netSvc = svc

	return d.netSvc, nil
}

func (d *deps) providerLocked() (models.Provider, error) {
	if d.providerSvc != nil {
		return d.providerSvc, nil
	}

	repo, err := d.repoLocked()
	if err != nil {
		return nil, err
	}

	// The vz and Firecracker builds write the initrd when shard-init changed.
	var provider models.Provider
	err = d.reserve().retry("the provider build", func() error {
		var err error
		provider, err = d.newProvider(repo.Dir, repo.CheckpointDir)

		return err
	})
	if err != nil {
		return nil, err
	}
	d.providerSvc = provider

	return d.providerSvc, nil
}

// addressesLocked is the VM host's network: leases, and the judge the stack asks with the same chains the host rules compile from.
func (d *deps) addressesLocked() (*network.Addresses, error) {
	if d.addressesSvc != nil {
		return d.addressesSvc, nil
	}

	source, err := d.egressLocked()
	if err != nil {
		return nil, err
	}
	svc, err := network.NewAddresses(network.Config{Root: d.cfg.Root, Floor: d.floor, Egress: source, Report: d.logger().Printf})
	if err != nil {
		return nil, err
	}
	d.addressesSvc = svc

	return d.addressesSvc, nil
}

// stackLocked is the one userspace stack every VM's frames end in, and the front the proxy listens on.
func (d *deps) stackLocked() (*netstack.Stack, error) {
	if d.stackSvc != nil {
		return d.stackSvc, nil
	}

	addresses, err := d.addressesLocked()
	if err != nil {
		return nil, err
	}

	gateway, err := network.Gateway(network.Config{Root: d.cfg.Root})
	if err != nil {
		return nil, err
	}
	repo, err := d.repoLocked()
	if err != nil {
		return nil, err
	}
	rules, err := d.egressLocked()
	if err != nil {
		return nil, err
	}
	logger := log.New(d.cfg.Out, "", log.LstdFlags)
	drops := &stackDrops{tailer: egress.NewTailer(d.cfg.Root, d.egressLogLocked(repo), repo, rules, d.unreadableLogLocked(), logger), gateway: gateway, floor: d.floor, out: logger}
	// The host chains dnat a fronted guest's 80 and 443 onto the proxy, and the stack does the same with its own table; every other flow is judged by the same chains.
	stack, err := netstack.New(netstack.Config{
		Address:    gateway,
		Redirects:  map[uint16]uint16{80: proxy.PlainPort, 443: proxy.TLSPort},
		Redirected: addresses.Fronted,
		Captured:   addresses.Captured,
		Drops:      drops.report,
		Overflow:   drops.overflow,
		Judge:      addresses.Judge,
	})
	if err != nil {
		return nil, err
	}
	addresses.Watch(stack.Recheck)
	d.stackSvc = stack

	return d.stackSvc, nil
}

// stackDrops lands every frame the stack refused in the sandbox's decision log, which is what the tailer does with the kernel ring on Linux.
type stackDrops struct {
	mu      sync.Mutex
	tailer  *egress.Tailer
	gateway netip.Addr
	floor   network.Floor
	out     *log.Logger
}

func (s *stackDrops) report(d netstack.Drop) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.tailer.Drop(d.Guest, egress.StackDrop(s.gateway, s.floor, d)); err != nil {
		// The frame is refused already, so a log that cannot be written closes no door; the daemon log carries it.
		s.out.Printf("egress log: sandbox at %s: %v", d.Guest, err)
	}
}

// overflow counts the frames a guest's network device had no room for; TCP sends them again, and UDP loses them.
func (s *stackDrops) overflow(guest netip.Addr, dropped uint64) {
	s.out.Printf("stack: sandbox at %s had no room for %d frames so far, and the stack dropped them", guest, dropped)
}

// frontLocked is what the proxy and the resolver listen through, so one task serves either host the same way.
func (d *deps) frontLocked() (front, error) {
	if d.providerName() == vzvm.Name {
		return d.stackLocked()
	}

	hostNet, err := d.netLocked()
	if err != nil {
		return nil, err
	}

	return gatewayFront{address: hostNet.Gateway(), held: &d.ports}, nil
}

// gatewayFront listens on the bridge gateway, which the bridge must carry first.
type gatewayFront struct {
	address netip.Addr
	held    *heldPorts
}

func (f gatewayFront) ListenTCP(port uint16) (net.Listener, error) {
	if ln, ok := f.held.takeTCP(port); ok {
		return ln, nil
	}

	return net.Listen("tcp", netip.AddrPortFrom(f.address, port).String())
}

func (f gatewayFront) ListenPacket(port uint16) (net.PacketConn, error) {
	if conn, ok := f.held.takeUDP(port); ok {
		return conn, nil
	}

	return net.ListenPacket("udp", netip.AddrPortFrom(f.address, port).String())
}

// newProvider picks the substrate --provider named. The daemon runs one; gVisor is the default on Linux and vz on a Mac.
func (d *deps) newProvider(dirs, checkpoints func(string) (string, error)) (models.Provider, error) {
	switch d.providerName() {
	case gvisor.Name:
		runner, err := d.runnerLocked()
		if err != nil {
			return nil, err
		}
		if err := checkRunsc(runner); err != nil {
			return nil, err
		}

		return d.onBundles(func(bundles *bundle.Service) (models.Provider, error) { return gvisor.New(runner, bundles, dirs) })
	case sysbox.Name:
		runner, err := runccli.New(filepath.Join(d.cfg.Root, "sysbox-runc"), runccli.WithBinary(sysbox.Binary), runccli.WithExecDir(filepath.Join(d.cfg.Root, execDir)), runccli.WithNoNewKeyring())
		if err != nil {
			return nil, err
		}

		// Sysbox drops AppArmor and re-admits the keyring calls to Docker's allow-list, so the keyring deny-list is what holds (SHARD-367).
		return d.onBundles(func(bundles *bundle.Service) (models.Provider, error) { return sysbox.New(runner, bundles, dirs) }, bundle.WithSeccomp(bundle.KeyringProfile))
	case runc.Name:
		runner, err := runccli.New(filepath.Join(d.cfg.Root, "runc"), runccli.WithBinary(runc.Binary), runccli.WithExecDir(filepath.Join(d.cfg.Root, execDir)), runccli.WithNoNewKeyring())
		if err != nil {
			return nil, err
		}
		confinement, err := bundle.DockerDefault()
		if err != nil {
			return nil, err
		}

		return d.onBundles(func(bundles *bundle.Service) (models.Provider, error) { return runc.New(runner, bundles, dirs) }, confinement...)
	case vzvm.Name:
		return d.newVZ(dirs)
	case firecracker.Name:
		return d.newFirecracker(dirs, checkpoints)
	default:
		return nil, unknownProvider(d.cfg.Provider)
	}
}

const (
	// firecrackerDir is where under the root the firecracker daemon keeps the initrd it builds from the guest init.
	firecrackerDir = "firecracker"
	// jailDir is where under the root the jailer makes each vmm's chroot (SHARD-306).
	jailDir = "jail"
)

// checkJailRoot refuses at start a firecracker root on a mount the jailer cannot use (SHARD-306).
func checkJailRoot(root, provider string) error {
	if provider != firecracker.Name {
		return nil
	}

	return fcapi.CheckChrootBase(root)
}

// newFirecracker builds the microVM provider: the vmm on PATH, the guest kernel fetched once, and the static init the initrd carries.
func (d *deps) newFirecracker(dirs, checkpoints firecracker.StateDirs) (models.Provider, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("provider %s runs on Linux only, not %s", firecracker.Name, runtime.GOOS)
	}
	binary, err := exec.LookPath(firecracker.Binary)
	if err != nil {
		return nil, fmt.Errorf("provider %s needs %s on PATH: %w", firecracker.Name, firecracker.Binary, err)
	}
	jailer, err := exec.LookPath(firecracker.Jailer)
	if err != nil {
		return nil, fmt.Errorf("provider %s needs %s on PATH: %w", firecracker.Name, firecracker.Jailer, err)
	}

	guest, err := d.guestKernel()
	if err != nil {
		return nil, err
	}

	return firecracker.New(firecracker.Config{
		Binary:      binary,
		Jailer:      jailer,
		JailBase:    filepath.Join(d.cfg.Root, jailDir),
		Kernel:      guest.Path,
		KernelTag:   guest.Tag,
		Init:        d.cfg.InitPath,
		Dir:         filepath.Join(d.cfg.Root, firecrackerDir),
		Dirs:        dirs,
		Checkpoints: checkpoints,
		Log:         d.logger(),
	})
}

// onBundles builds a Linux substrate over the OCI bundle service; a VM has an initrd and a disk instead, so vz never comes here.
func (d *deps) onBundles(build func(*bundle.Service) (models.Provider, error), opts ...bundle.Option) (models.Provider, error) {
	bundles, err := bundle.New(d.cfg.InitPath, opts...)
	if err != nil {
		return nil, err
	}

	return build(bundles)
}

// runscCheckTimeout bounds the one --version call, which runs under deps.mu as the kernel fetch does.
const runscCheckTimeout = 30 * time.Second

// checkRunsc refuses a runsc too old for the flags every call passes, whatever upgraded the daemon, since that runsc would refuse each call, stop included.
func checkRunsc(runner *runsc.Runner) error {
	ctx, cancel := context.WithTimeout(context.Background(), runscCheckTimeout)
	defer cancel()
	if err := runner.CheckFlags(ctx); err != nil {
		return fmt.Errorf("%s refuses the flags every runsc call passes: %w. Each passes --allow-suid, which needs runsc %s or newer: replace an older runsc", runner.Executable(), err, runsc.AllowSUIDRelease)
	}

	return nil
}

// kernelFetchTimeout bounds the first-use download, which runs under deps.mu and would otherwise hold every verb on a dead release endpoint.
const kernelFetchTimeout = 5 * time.Minute

// guestKernel is the kernel every microVM substrate boots: the dev override when set, else the release fetched once under the root.
func (d *deps) guestKernel() (kernel.Kernel, error) {
	opts, err := kernel.FromEnv()
	if err != nil {
		return kernel.Kernel{}, err
	}
	opts = append(opts, kernel.WithLogger(d.logger()))
	ctx, cancel := context.WithTimeout(context.Background(), kernelFetchTimeout)
	defer cancel()
	// The guest runs the host's arch: vz and KVM virtualise, they never emulate.
	return kernel.New(d.cfg.Root, opts...).Ensure(ctx, runtime.GOARCH)
}

// newVZ builds the Virtualization.framework provider: the embedded shim signed under the root, the guest kernel fetched once, and the stack.
func (d *deps) newVZ(dirs vzvm.StateDirs) (models.Provider, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("provider %s runs on macOS only, not %s", vzvm.Name, runtime.GOOS)
	}

	dir := filepath.Join(d.cfg.Root, vzshim.Dir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	shim, err := vzshim.Install(dir)
	if err != nil {
		return nil, err
	}
	// SHARD_INIT_PATH names a guest init of its own; without one the daemon installs the linux build it carries beside the shim.
	init := d.cfg.InitPath
	if init == "" {
		if init, err = vzshim.InstallInit(dir); err != nil {
			return nil, err
		}
	}

	guest, err := d.guestKernel()
	if err != nil {
		return nil, err
	}

	stack, err := d.stackLocked()
	if err != nil {
		return nil, err
	}

	return vzvm.New(vzvm.Config{
		Shim:        shim,
		Kernel:      guest.Path,
		KernelTag:   guest.Tag,
		Init:        init,
		Dir:         dir,
		Stack:       stack,
		Dirs:        dirs,
		SaveRestore: vz.HostSaveRestore(),
		Log:         d.logger(),
	})
}

// execDir is where under the root the driver keeps each exec's scratch, so a restart can sweep what the last daemon left.
const execDir = "exec"

// runner drives the runsc binary. The mode is fixed on it and must match the one the sandbox was
// created with, so every verb builds it here and nowhere else.
func (d *deps) runnerLocked() (*runsc.Runner, error) {
	if d.runnerSvc != nil {
		return d.runnerSvc, nil
	}

	runner, err := runsc.New(filepath.Join(d.cfg.Root, "runsc"), runsc.WithNetwork(runsc.NetworkSandbox), runsc.WithExecDir(filepath.Join(d.cfg.Root, execDir)))
	if err != nil {
		return nil, err
	}
	d.runnerSvc = runner

	return d.runnerSvc, nil
}

func (d *deps) secretsLocked() (*secret.Store, error) {
	if d.secretSvc != nil {
		return d.secretSvc, nil
	}

	store, err := secret.New(filepath.Join(d.cfg.Root, "secrets"), d.holders)
	if err != nil {
		return nil, err
	}
	d.secretSvc = store

	return d.secretSvc, nil
}

func (d *deps) ownedLocked() (*secret.Owned, error) {
	if d.ownedSvc != nil {
		return d.ownedSvc, nil
	}

	owned, err := secret.NewOwned(filepath.Join(d.cfg.Root, "sandbox-secrets"))
	if err != nil {
		return nil, err
	}
	d.ownedSvc = owned

	return d.ownedSvc, nil
}

// holders names the sandboxes whose record grants the secret, so the store can refuse to move a placeholder under them.
// It takes no lock of its own: it calls the locking d.repo(), and d.mu taken twice by one goroutine deadlocks.
func (d *deps) holders(name string) ([]string, error) {
	repo, err := d.repo()
	if err != nil {
		return nil, err
	}

	return sandbox.SecretHolders(repo, name)
}

// usernsOwner is a provider whose sandboxes' namespaces must belong to a user namespace of its mapping.
type usernsOwner interface {
	Userns() netns.IDMapping
}

// userns is what the network service asks before it builds a namespace. The daemon does not know
// substrates, so an unset mapping is the answer for a provider that is not an owner.
func (d *deps) userns() (netns.IDMapping, error) {
	provider, err := d.provider()
	if err != nil {
		return netns.IDMapping{}, err
	}

	owner, ok := provider.(usernsOwner)
	if !ok {
		return netns.IDMapping{}, nil
	}

	return owner.Userns(), nil
}

// substrateLocked is the provider's own hook for what its runtime keeps under its root. Every
// provider shard knows implements it, so a missing one is a bug, not a host.
func (d *deps) substrateLocked() (sandbox.Substrate, error) {
	provider, err := d.providerLocked()
	if err != nil {
		return nil, err
	}

	sub, ok := provider.(sandbox.Substrate)
	if !ok {
		return nil, fmt.Errorf("provider %s cannot release its runtime root", provider.Name())
	}

	return sub, nil
}

// environmentsLocked is the provider's own hook for where it keeps a guest environment, and every provider has one.
func (d *deps) environmentsLocked() (sandbox.Environments, error) {
	provider, err := d.providerLocked()
	if err != nil {
		return nil, err
	}

	envs, ok := provider.(sandbox.Environments)
	if !ok {
		return nil, fmt.Errorf("provider %s cannot open a guest environment", provider.Name())
	}

	return envs, nil
}

func (d *deps) policiesLocked() (*egress.Store, error) {
	if d.policySvc != nil {
		return d.policySvc, nil
	}

	svc, err := egress.NewStore(filepath.Join(d.cfg.Root, "policies"))
	if err != nil {
		return nil, err
	}
	d.policySvc = svc

	return d.policySvc, nil
}

// egress is what the network service compiles the host rules from. It reads the records and the
// policies, so it needs the stores and never the substrate.
func (d *deps) egressLocked() (*egress.Service, error) {
	policies, err := d.policiesLocked()
	if err != nil {
		return nil, err
	}

	repo, err := d.repoLocked()
	if err != nil {
		return nil, err
	}

	// The free function keeps the compiler off the network service, which is built over the compiler.
	gateway, err := network.Gateway(network.Config{Root: d.cfg.Root})
	if err != nil {
		return nil, err
	}

	keys, err := d.sshKeysLocked()
	if err != nil {
		return nil, err
	}

	vpns, err := d.vpnsLocked()
	if err != nil {
		return nil, err
	}

	return egress.New(policies, repo, gateway, d.resolvers(), nil).WithFloor(d.floor).WithSSHKeys(keys).WithVPNs(vpns), nil
}

// egressLog is the decision log every fronted sandbox gets one file of, under its own state directory.
func (d *deps) egressLog() (*egress.Log, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	repo, err := d.repoLocked()
	if err != nil {
		return nil, err
	}

	return d.egressLogLocked(repo), nil
}

func (d *deps) egressLogLocked(repo *sandboxstate.Repository) *egress.Log {
	if d.logSvc == nil {
		d.logSvc = egress.NewLog(repo)
	}

	return d.logSvc
}

// egressReader is what shard policy logs reads: the sandbox's own file, which the daemon writes
// both halves into.
func (d *deps) egressReader() (*egress.LogReader, error) {
	decisions, err := d.egressLog()
	if err != nil {
		return nil, err
	}

	return egress.NewLogReader(decisions), nil
}

// proxyCA is the certificate of the CA a sandbox record names, minted on the first ask and read back after.
func (d *deps) proxyCA(name string) ([]byte, error) {
	cas, err := proxy.LoadCAs(filepath.Join(d.cfg.Root, "proxy"))
	if err != nil {
		return nil, err
	}
	ca, err := cas.Named(name)
	if err != nil {
		return nil, err
	}

	return ca.CertPEM(), nil
}

// lifecycle wires the orchestrator over every layer the sandbox verbs drive, once per daemon.
func (d *deps) lifecycle() (*sandbox.Service, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	images, err := d.imagesLocked()
	if err != nil {
		return nil, err
	}

	repo, err := d.repoLocked()
	if err != nil {
		return nil, err
	}

	net, err := d.netLocked()
	if err != nil {
		return nil, err
	}

	provider, err := d.providerLocked()
	if err != nil {
		return nil, err
	}

	secrets, err := d.secretsLocked()
	if err != nil {
		return nil, err
	}

	owned, err := d.ownedLocked()
	if err != nil {
		return nil, err
	}

	keys, err := d.sshKeysLocked()
	if err != nil {
		return nil, err
	}
	vpns, err := d.vpnsLocked()
	if err != nil {
		return nil, err
	}

	policies, err := d.policiesLocked()
	if err != nil {
		return nil, err
	}

	sub, err := d.substrateLocked()
	if err != nil {
		return nil, err
	}

	envs, err := d.environmentsLocked()
	if err != nil {
		return nil, err
	}

	hostMemory, err := hostmem.Total()
	if err != nil {
		return nil, err
	}

	snaps, err := d.snapshotsLocked()
	if err != nil {
		return nil, err
	}

	logger := d.logger()
	if d.forwardSvc == nil {
		d.forwardSvc = portforward.New(provider.DialPort, func(line string) { logger.Print(line) }, network.DefaultBridge, d.cfg.ForwardLimits)
	}

	return sandbox.New(sandbox.Config{
		Repo:           repo,
		Images:         images,
		Snapshots:      snaps,
		Network:        rechecked{Network: net, deps: d},
		Provider:       provider,
		Secrets:        secrets,
		Owned:          owned,
		Policies:       policies,
		Substrate:      sub,
		Environments:   envs,
		ProxyCA:        d.proxyCA,
		SSHKeys:        keys,
		SSHCA:          d.sshCA,
		VPNs:           vpns,
		PullTimeout:    d.cfg.PullTimeout,
		SnapshotBudget: d.cfg.SnapshotBudget,
		HostMemoryMiB:  hostMemory >> 20,
		HostCPUs:       runtime.NumCPU(),
		Report:         func(line string) { logger.Print(line) },
		Redact:         redactor(secrets, owned, logger),
		Ports:          d.forwardSvc,

		MaxExecs:           int(d.cfg.ExecLimits.Execs),
		MaxExecsPerSandbox: int(d.cfg.ExecLimits.ExecsPerSandbox),
		ExecOutputBudget:   d.cfg.ExecLimits.ExecOutput,
		AutostartWorkers:   int(d.cfg.AutostartWorkers),
	}), nil
}

// stores wires the policy, secret and image verbs. They read and write files, so they need no substrate.
func (d *deps) stores() (*sandbox.Stores, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	repo, err := d.repoLocked()
	if err != nil {
		return nil, err
	}

	images, err := d.imagesLocked()
	if err != nil {
		return nil, err
	}

	secrets, err := d.secretsLocked()
	if err != nil {
		return nil, err
	}

	policies, err := d.policiesLocked()
	if err != nil {
		return nil, err
	}

	keys, err := d.sshKeysLocked()
	if err != nil {
		return nil, err
	}
	vpns, err := d.vpnsLocked()
	if err != nil {
		return nil, err
	}

	compiler, err := d.egressLocked()
	if err != nil {
		return nil, err
	}

	snaps, err := d.snapshotsLocked()
	if err != nil {
		return nil, err
	}

	return sandbox.NewStores(sandbox.StoresConfig{
		Repo:      repo,
		Policies:  policies,
		Compiler:  compiler,
		Secrets:   secrets,
		SSHKeys:   keys,
		VPNs:      vpns,
		Reach:     compiler,
		Images:    images,
		Snapshots: snaps,
		Network: func() (sandbox.Reapplier, error) {
			net, err := d.net()
			if err != nil {
				return nil, err
			}

			return rechecked{Network: net, deps: d}, nil
		},
		Recheck:     d.recheckProxy,
		PullTimeout: d.cfg.PullTimeout,
	}), nil
}

// A getter with no lock of its own is reachable only from one that holds it. These four are not.
func (d *deps) repo() (*sandboxstate.Repository, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.repoLocked()
}

func (d *deps) snapshots() (*sandboxstate.Snapshots, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.snapshotsLocked()
}

func (d *deps) images() (*image.Service, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.imagesLocked()
}

func (d *deps) provider() (models.Provider, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.providerLocked()
}

func (d *deps) net() (hostNetwork, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.netLocked()
}

func (d *deps) front() (front, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.frontLocked()
}

func (d *deps) secrets() (*secret.Store, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.secretsLocked()
}

func (d *deps) owned() (*secret.Owned, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.ownedLocked()
}

func (d *deps) egress() (*egress.Service, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.egressLocked()
}
