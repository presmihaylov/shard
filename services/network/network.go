// Package network leases every sandbox an address and a port on the host bridge, a veth into its own
// namespace, with a tap beside it for a VM. Host netfilter is the policy of record, never a rule inside the sandbox.
package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/conntrack"
	"github.com/presmihaylov/shard/pkg/netns"
)

// The defaults are what a host with no configuration gets.
const (
	DefaultBridge = "shard0"
	DefaultSubnet = "10.87.0.0/16"
)

// DefaultNameservers is what a sandbox resolves through. The host's own resolver is usually a
// loopback address that means nothing inside a namespace, so shard names a reachable one instead.
var DefaultNameservers = []netip.Addr{
	netip.MustParseAddr("1.1.1.1"),
	netip.MustParseAddr("8.8.8.8"),
}

// guestInterface is what the sandbox's own end of the veth pair is called inside its namespace.
const guestInterface = "eth0"

// tapBridge joins the guest end of the veth to the tap inside a microVM's namespace.
const tapBridge = "br0"

// hostInterfacePrefix names the host end. A name may hold 15 characters, so the address offset that
// follows it keeps every name unique and short enough for any IPv4 subnet.
const hostInterfacePrefix = "shardv"

// The nft table shard owns. Nothing else may write to it.
const (
	tableFamily  = "inet"
	bridgeFamily = "bridge"
	tableName    = "shard"
)

const leasesDir = "leases"

// Config is the host's network layout. The zero value is not usable; New fills in every default.
type Config struct {
	// Root is the shard state root, and the leases live under it.
	Root string
	// Bridge is the one host interface every sandbox is a port of.
	Bridge string
	// Subnet is the pool. Its first address is the gateway, which is the bridge.
	Subnet netip.Prefix
	// Nameservers is written into every sandbox's resolv.conf, or the gateway is when one of them is private.
	Nameservers []netip.Addr
	// Floor is the private ranges the host opened to a policy that names them; the zero value opens none.
	Floor Floor
	// Egress says what each sandbox with a policy may reach. Nil is no policy anywhere.
	Egress EgressSource
	// Userns answers the mapping every namespace is owned by, which a substrate that runs the guest in
	// a user namespace of its own needs for CAP_NET_ADMIN over its netns. Nil or unset is the host's,
	// which gVisor joins. Asked at Allocate and never at boot, so the host side needs no substrate.
	Userns func() (netns.IDMapping, error)
	// Tap puts a tap beside the guest end of the veth, for a vmm that joins the namespace and addresses the guest itself.
	Tap bool
	// Report takes the held sandboxes of a ReapplyAll, which then succeeds; nil fails it instead.
	Report func(format string, v ...any)
	// Firewall lets the bridge through the host's own firewall. Nil leaves that firewall alone.
	Firewall HostFirewall
}

// rulesHost is where the ruleset is loaded and read back, and the bridge it judges: the netns manager, or a test's fake.
type rulesHost interface {
	ApplyRuleset(ctx context.Context, ruleset string) error
	ListTable(ctx context.Context, family, table string) (string, bool, error)
	SetUp(ctx context.Context, link string) error
	SetDown(ctx context.Context, link string) error
}

// Service allocates and releases a sandbox's network. It holds nothing in memory between calls, so
// a later shard process can release what this one allocated.
type Service struct {
	cfg     Config
	manager *netns.Manager
	rules   rulesHost
	pool    *pool
	gateway netip.Addr
	// vpnPort is the gateway port the VPN forwarder listens on, and zero while it listens on none.
	vpnPort atomic.Uint32

	// ensure serializes the whole-host render: the daemon owns the ruleset, so one process is all of it.
	ensure sync.Mutex
	// names is what each sandbox resolved; applied and sets are the chains and name sets the kernel holds, under ensure.
	names   *Names
	applied []Chain
	sets    namedSets
	// uncut is every address whose open flows the rules in the kernel have yet to judge, under ensure.
	uncut []netip.Addr
	// forget deletes what the kernel tracks from the addresses; a test swaps it.
	forget func(ctx context.Context, sources []netip.Addr) error
	// listed is each table as nft printed it after the last load, by family, and held is a bridge KeepTables took down; both under ensure.
	listed map[string]string
	held   bool

	firewall sync.Mutex
	// zoned is the firewalld zone made by this process, which a reload keeps.
	zoned bool
}

// New validates the layout and finds the host's network binaries.
func New(cfg Config, manager *netns.Manager) (*Service, error) {
	if manager == nil {
		return nil, errors.New("the network service needs a netns manager")
	}

	cfg, gateway, err := normalise(cfg)
	if err != nil {
		return nil, err
	}

	p, err := newPool(filepath.Join(cfg.Root, "network", leasesDir), cfg.Subnet, gateway.Next())
	if err != nil {
		return nil, err
	}

	return &Service{cfg: cfg, manager: manager, rules: manager, pool: p, gateway: gateway, names: &Names{}, forget: conntrack.DeleteFrom}, nil
}

// normalise applies the defaults and refuses a subnet no sandbox could be addressed from.
func normalise(cfg Config) (Config, netip.Addr, error) {
	if !filepath.IsAbs(cfg.Root) {
		return Config{}, netip.Addr{}, fmt.Errorf("the network root must be an absolute path, got %q", cfg.Root)
	}

	if cfg.Bridge == "" {
		cfg.Bridge = DefaultBridge
	}
	if !cfg.Subnet.IsValid() {
		cfg.Subnet = netip.MustParsePrefix(DefaultSubnet)
	}
	if len(cfg.Nameservers) == 0 {
		cfg.Nameservers = DefaultNameservers
	}

	// ParseOpened checked each against the default subnet; a config with another subnet is checked again here.
	for _, prefix := range cfg.Floor.Opened {
		if _, err := parseOpened(prefix.String(), cfg.Subnet); err != nil {
			return Config{}, netip.Addr{}, fmt.Errorf("the opened range %s: %w", prefix, err)
		}
	}

	// IPv6 is not refused because it is hard; it is refused because nothing here was written for it.
	if !cfg.Subnet.Addr().Is4() {
		return Config{}, netip.Addr{}, fmt.Errorf("the sandbox subnet %s is not IPv4", cfg.Subnet)
	}

	if cfg.Subnet.Masked() != cfg.Subnet {
		return Config{}, netip.Addr{}, fmt.Errorf("the sandbox subnet %s has host bits set; use %s", cfg.Subnet, cfg.Subnet.Masked())
	}

	// A /30 holds the network address, the gateway, one sandbox and the broadcast address.
	if cfg.Subnet.Bits() > 30 {
		return Config{}, netip.Addr{}, fmt.Errorf("the sandbox subnet %s is too small to hold a gateway and a sandbox", cfg.Subnet)
	}

	return cfg, cfg.Subnet.Addr().Next(), nil
}

// Gateway is the bridge's own address, which every sandbox routes through.
func (s *Service) Gateway() netip.Addr { return s.gateway }

// Gateway is what the config would make the bridge address, for a caller with no netns to build a Service over.
func Gateway(cfg Config) (netip.Addr, error) {
	_, gateway, err := normalise(cfg)

	return gateway, err
}

// Bridge is the host interface every sandbox hangs off.
func (s *Service) Bridge() string { return s.cfg.Bridge }

// Ensure builds the host side and replaces the whole ruleset from the records, so it is idempotent.
func (s *Service) Ensure(ctx context.Context) error {
	return s.ensureCutting(ctx)
}

// ensureCutting is Ensure that also cuts the open flows of fresh, an address whose sandbox is about to run.
func (s *Service) ensureCutting(ctx context.Context, fresh ...netip.Addr) error {
	// Two verbs at once would race read against apply, and the older render could land last.
	s.ensure.Lock()
	defer s.ensure.Unlock()

	routes, err := s.manager.Routes(ctx)
	if err != nil {
		return err
	}

	if route, found := conflict(s.cfg.Subnet, routes); found {
		return fmt.Errorf("the sandbox subnet %s overlaps the host route %s; set a different subnet", s.cfg.Subnet, route)
	}

	if err := s.manager.EnsureBridge(ctx, s.cfg.Bridge, netip.PrefixFrom(s.gateway, s.cfg.Subnet.Bits())); err != nil {
		return err
	}

	if err := s.manager.EnableForwarding(); err != nil {
		return err
	}

	if err := s.OpenFirewall(ctx); err != nil {
		return err
	}

	return s.loadOrHold(ctx, fresh)
}

// loadOrHold is load, and holds the bridge down when the load fails with shard's tables gone. A failed
// load leaves the tables nft held before it, which still judge the bridge; with those gone too, a bridge
// an earlier daemon brought up would carry traffic no table judges.
func (s *Service) loadOrHold(ctx context.Context, fresh []netip.Addr) error {
	err := s.load(ctx, fresh)
	if _, held := errors.AsType[*HeldChains](err); err == nil || held {
		return err
	}

	live, listErr := s.listTables(ctx)
	if listErr != nil || len(missing(live)) == 0 {
		return err
	}

	return s.hold(ctx, err)
}

// load renders the whole ruleset from the records, loads it, reads it back, and only then lets the
// bridge carry traffic, so no packet crosses the bridge before the tables that judge it are in.
func (s *Service) load(ctx context.Context, fresh []netip.Addr) error {
	chains, held, err := s.chains(ctx)
	if err != nil {
		return err
	}

	leases, err := s.pool.held()
	if err != nil {
		return err
	}

	now := s.names.clock()
	sets := s.namedSets(chains, s.names.snapshot(), now)
	ruleset := s.ruleset(chains, leases, sets, now)
	if err := s.rules.ApplyRuleset(ctx, ruleset); err != nil {
		return refused(err, ruleset)
	}
	s.sets = sets.loaded(now)
	s.names.Retain(chains)
	// A cut that fails keeps its addresses for the next load to cut, and is reported only once the tables
	// read back and the bridge is up: an UncutError always means the tables judge the bridge.
	cut := s.settle(ctx, chains, fresh)

	listed, err := s.listTables(ctx)
	if err != nil {
		return err
	}
	if gone := missing(listed); len(gone) != 0 {
		return fmt.Errorf("nft took the ruleset but lists no %s", strings.Join(gone, " and no "))
	}
	s.listed = listed

	if err := s.rules.SetUp(ctx, s.cfg.Bridge); err != nil {
		return err
	}
	s.held = false
	if cut != nil {
		return cut
	}
	if held != nil {
		return held
	}

	return nil
}

// UncutError is an apply the kernel took whose open flows it could not cut: they ride the old rules until an apply cuts them.
type UncutError struct {
	Addrs []netip.Addr
	Err   error
}

func (e *UncutError) Error() string {
	return fmt.Sprintf("the host enforces the new rules, but the open flows of %v still ride the old ones until the next apply cuts them: %v", e.Addrs, e.Err)
}

func (e *UncutError) Unwrap() error { return e.Err }

// settle records the chains the kernel now holds, then cuts the open flows of every address they changed and of fresh.
func (s *Service) settle(ctx context.Context, chains []Chain, fresh []netip.Addr) error {
	// The first apply of a process changes every chain, since what the kernel held before it is unknown.
	s.uncut = merged(s.uncut, changed(judged(s.applied), judged(chains)), fresh)
	s.applied = chains
	if len(s.uncut) == 0 {
		return nil
	}
	if err := s.forget(ctx, s.uncut); err != nil {
		return &UncutError{Addrs: slices.Clone(s.uncut), Err: err}
	}
	s.uncut = nil

	return nil
}

// judged is the chains less what they say of ssh keys and VPNs: the ssh proxy and the VPN forwarder end what is no longer allowed, so a new key or VPN leaves every open flow up.
func judged(chains []Chain) []Chain {
	out := make([]Chain, 0, len(chains))
	for _, chain := range chains {
		if chain.SSHOnly {
			continue
		}
		chain.SSH = nil
		chain.VPN = nil
		out = append(out, chain)
	}

	return out
}

// changed is every address whose chain the new rules add, drop or rewrite, which takes in an address passed to another sandbox.
func changed(before, after []Chain) []netip.Addr {
	was := make(map[netip.Addr]Chain, len(before))
	for _, chain := range before {
		was[chain.Address] = chain
	}

	var addrs []netip.Addr
	for _, chain := range after {
		old, found := was[chain.Address]
		delete(was, chain.Address)
		if found && reflect.DeepEqual(old, chain) {
			continue
		}
		addrs = append(addrs, chain.Address)
	}
	for addr := range was {
		addrs = append(addrs, addr)
	}

	return merged(addrs)
}

// merged is every address of the lists once, sorted.
func merged(lists ...[]netip.Addr) []netip.Addr {
	all := slices.Concat(lists...)
	slices.SortFunc(all, netip.Addr.Compare)

	return slices.Compact(all)
}

func (s *Service) chains(ctx context.Context) ([]Chain, *HeldChains, error) {
	if s.cfg.Egress == nil {
		return nil, nil, nil
	}

	chains, held, err := splitHeld(s.cfg.Egress.Chains(ctx))
	if err != nil {
		return nil, nil, fmt.Errorf("compile the egress policies: %w", err)
	}

	for _, chain := range chains {
		if !s.cfg.Subnet.Contains(chain.Address) {
			return nil, nil, fmt.Errorf("the egress chain for %s names an address outside the sandbox subnet %s", chain.Address, s.cfg.Subnet)
		}
	}

	return chains, held, nil
}

// conflict reports the first host route the subnet overlaps. Claiming a range the host already routes
// would steal it, because the bridge's prefix is the longer of the two. The subnet's own route is not
// a conflict: the bridge carries it after the first Ensure, and every Allocate calls Ensure again.
func conflict(subnet netip.Prefix, routes []netip.Prefix) (netip.Prefix, bool) {
	for _, route := range routes {
		if route == subnet {
			continue
		}

		if route.Overlaps(subnet) {
			return route, true
		}
	}

	return netip.Prefix{}, false
}

// Allocate gives the sandbox a namespace, an address and a route out. It reports what the provider
// must join. A half-built network is torn down rather than left for an operator to find.
func (s *Service) Allocate(ctx context.Context, id string) (models.NetworkSpec, error) {
	if err := validName(id); err != nil {
		return models.NetworkSpec{}, err
	}

	address, held, err := s.pool.allocate(id)
	if err != nil {
		return models.NetworkSpec{}, err
	}

	// The lease goes first, so the ruleset pins the port before the guest sends a frame; the cut drops what the address still tracks from an earlier run.
	if err := heldFor(s.ensureCutting(ctx, address), id); err != nil {
		return models.NetworkSpec{}, errors.Join(err, s.undo(ctx, id, held))
	}

	built, err := netns.NamespaceExists(id)
	if err != nil {
		return models.NetworkSpec{}, err
	}

	// A namespace that is already built goes and comes back: gVisor takes the guest address at create
	// and never gives it back, so the one a stopped sandbox kept has no address. The lease keeps it.
	if built {
		if err := s.manager.DeleteNamespace(ctx, id); err != nil {
			return models.NetworkSpec{}, err
		}
	}

	owner, err := s.owner()
	if err != nil {
		return models.NetworkSpec{}, err
	}

	if err := s.attach(ctx, id, address, owner); err != nil {
		return models.NetworkSpec{}, errors.Join(err, s.undo(ctx, id, held))
	}

	return s.spec(id, address, owner), nil
}

// undo keeps a lease from an earlier call: the record of a stopped or paused sandbox still names that address.
func (s *Service) undo(ctx context.Context, id string, held bool) error {
	if held {
		return s.unlink(ctx, id)
	}

	return s.Release(ctx, id)
}

// owner is the mapping the namespaces belong to, asked once per Allocate so the spec and the netns agree.
func (s *Service) owner() (netns.IDMapping, error) {
	if s.cfg.Userns == nil {
		return netns.IDMapping{}, nil
	}

	return s.cfg.Userns()
}

// spec is what the provider joins. It is derived, so any shard process can rebuild it from the record.
func (s *Service) spec(id string, address netip.Addr, owner netns.IDMapping) models.NetworkSpec {
	return models.NetworkSpec{
		Address:       netip.PrefixFrom(address, s.cfg.Subnet.Bits()),
		Gateway:       s.gateway,
		HostInterface: s.hostInterface(address),
		Nameservers:   s.guestNameservers(),
		NetnsPath:     netns.NamespacePath(id),
		Userns:        userns(id, owner),
	}
}

// guestNameservers is what the guest's resolv.conf names. A private nameserver is behind the floor, so the guest asks the gateway's resolver, which forwards from the host.
func (s *Service) guestNameservers() []netip.Addr {
	if PrivateNameserver(s.cfg.Nameservers) {
		return []netip.Addr{s.gateway}
	}

	// Cloned: the spec crosses into the provider and the bundle, and neither may reach back here.
	return slices.Clone(s.cfg.Nameservers)
}

// userns is the user namespace the guest joins, which is none unless the config asks for one.
func userns(id string, owner netns.IDMapping) models.UserNamespace {
	if !owner.Set() {
		return models.UserNamespace{}
	}

	return models.UserNamespace{Path: netns.UsernsPath(id), HostID: owner.HostID, Size: owner.Size}
}

func (s *Service) attach(ctx context.Context, id string, address netip.Addr, owner netns.IDMapping) error {
	host := s.hostInterface(address)

	// The lease says the address is this sandbox's, so an interface a crashed run left is ours to replace.
	if err := s.manager.DeleteLink(ctx, host); err != nil {
		return err
	}

	if err := s.link(ctx, id, host, owner); err != nil {
		return err
	}

	if err := s.manager.AttachBridge(ctx, host, s.cfg.Bridge); err != nil {
		return err
	}

	// Before the port comes up, so no frame is switched to another sandbox in the window between.
	if err := s.manager.IsolatePort(ctx, host); err != nil {
		return err
	}

	if err := s.manager.SetUp(ctx, host); err != nil {
		return err
	}

	// A tap's guest side is inside the VM, which the provider addresses once the guest is up.
	if s.cfg.Tap {
		return s.bridgeTap(ctx, id, host)
	}

	return s.configureGuest(ctx, id, address)
}

// bridgeTap names the tap after the host end, as older records and checkpoints do, and bridges it to the veth with no address.
func (s *Service) bridgeTap(ctx context.Context, id, tap string) error {
	if err := s.manager.AddTapIn(ctx, id, tap); err != nil {
		return err
	}

	if err := s.manager.AddBridgeIn(ctx, id, tapBridge); err != nil {
		return err
	}

	for _, port := range []string{guestInterface, tap} {
		if err := s.manager.AttachBridgeIn(ctx, id, port, tapBridge); err != nil {
			return err
		}

		if err := s.manager.SetUpIn(ctx, id, port); err != nil {
			return err
		}
	}

	return s.manager.SetUpIn(ctx, id, tapBridge)
}

// link makes the netns and the veth whose host end is the sandbox's port.
func (s *Service) link(ctx context.Context, id, host string, owner netns.IDMapping) error {
	if err := s.addNamespace(ctx, id, owner); err != nil {
		return err
	}

	return s.manager.AddVeth(ctx, host, guestInterface, id)
}

// addNamespace makes the netns, owned by a user namespace of the sandbox's own when the config asks for one.
func (s *Service) addNamespace(ctx context.Context, id string, owner netns.IDMapping) error {
	if owner.Set() {
		return s.manager.AddOwnedNamespace(ctx, id, owner)
	}

	return s.manager.AddNamespace(ctx, id)
}

// configureGuest addresses the namespace before the sandbox joins it, because a substrate reads the
// interfaces it finds there once, at create, and builds the guest's view of the network from them.
func (s *Service) configureGuest(ctx context.Context, id string, address netip.Addr) error {
	if err := s.manager.SetUpIn(ctx, id, "lo"); err != nil {
		return err
	}

	if err := s.manager.AddAddressIn(ctx, id, guestInterface, netip.PrefixFrom(address, s.cfg.Subnet.Bits())); err != nil {
		return err
	}

	if err := s.manager.SetUpIn(ctx, id, guestInterface); err != nil {
		return err
	}

	return s.manager.AddDefaultRouteIn(ctx, id, guestInterface, s.gateway)
}

// Reapply puts the host rules on again for one sandbox, which rebuilds the whole table from the
// records. It runs once the record holds the address and the policy, and before the guest sends a packet.
func (s *Service) Reapply(ctx context.Context, id string) error {
	if err := validName(id); err != nil {
		return err
	}

	return heldFor(s.Ensure(ctx), id)
}

// ReapplyAll is Reapply for a change that names no sandbox, which is what a policy edit is.
func (s *Service) ReapplyAll(ctx context.Context) error {
	return heldReported(s.Ensure(ctx), s.cfg.Report)
}

// OpenVPNPort takes the port the VPN forwarder listens on, for the next rules written. Zero, as at first, drops what a
// sandbox sends to a VPN, so nothing else that holds a port of the gateway ever gets it.
func (s *Service) OpenVPNPort(port uint16) { s.vpnPort.Store(uint32(port)) }

// Release drops the namespace, the link and the lease. It is idempotent, and delete is what calls it:
// the lease must outlive a stop, because a stopped sandbox that starts again keeps its address.
func (s *Service) Release(ctx context.Context, id string) error {
	if err := validName(id); err != nil {
		return err
	}

	if err := s.unlink(ctx, id); err != nil {
		return err
	}

	return s.pool.release(id)
}

// unlink drops the namespace and the host link, and leaves the lease.
func (s *Service) unlink(ctx context.Context, id string) error {
	address, found, err := s.pool.find(id)
	if err != nil {
		return err
	}

	// Deleting the namespace takes the guest end with it, and a veth pair dies with either end. The
	// link is deleted first anyway, because an allocation can fail before the pair ever moved.
	if found {
		if err := s.manager.DeleteLink(ctx, s.hostInterface(address)); err != nil {
			return err
		}
	}

	return s.manager.DeleteNamespace(ctx, id)
}

// hostInterface names the host end after the address's offset into the subnet, which is unique and
// fits the 15 characters an interface name may hold, where a sandbox id does not.
func (s *Service) hostInterface(address netip.Addr) string {
	offset := toUint32(address) - toUint32(s.cfg.Subnet.Addr())

	return fmt.Sprintf("%s%d", hostInterfacePrefix, offset)
}

func toUint32(address netip.Addr) uint32 {
	v4 := address.As4()

	return binary.BigEndian.Uint32(v4[:])
}

// validName refuses anything that is not one plain path component, because the id becomes the name
// of a bind mount under /var/run/netns and an argument to ip.
func validName(id string) error {
	const maxChars = 64

	if id == "" {
		return errors.New("the sandbox id is empty")
	}

	if len(id) > maxChars {
		return fmt.Errorf("the sandbox id %q is longer than %d characters", id, maxChars)
	}

	for _, c := range id {
		alphanumeric := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alphanumeric && c != '-' && c != '_' {
			return fmt.Errorf("the sandbox id %q holds %q, which is not a letter, a digit, - or _", id, c)
		}
	}

	return nil
}
