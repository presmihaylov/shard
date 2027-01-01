// Package tailscale is a tunnel that joins a tailnet as a device of its own, through tsnet and its userspace stack.
package tailscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/envknob"
	"tailscale.com/feature/buildfeatures"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"

	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/store"
	"github.com/presmihaylov/shard/pkg/tunnel"
)

const (
	// checkEvery is how often the tailnet's routes and names are read again.
	checkEvery = 3 * time.Second
	// openingEvery is the same until the device is up for the first time, as a connection may wait for it.
	openingEvery  = 200 * time.Millisecond
	checkTimeout  = 10 * time.Second
	logoutTimeout = 5 * time.Second
	dnsPort       = 53
	// netFile keeps what the tailnet carried last, so a daemon that starts while the tailnet is away still knows what is behind the tunnel.
	netFile = "shard-network.json"
)

// devices is where every tailnet numbers its devices, so a device that joins later needs no new host rule.
var devices = netip.MustParsePrefix("100.64.0.0/10")

// Config is one device of a tailnet.
type Config struct {
	// Dir keeps the device's identity, so it outlives the daemon; the caller makes it private.
	Dir string
	// Hostname is what the tailnet lists the device as.
	Hostname string
	// AuthKey joins the tailnet the first time, and is not needed once Dir holds an identity.
	AuthKey string
	// Changed runs when the routes or the names of the tailnet change, and when the device joins it.
	Changed func()
	Log     *log.Logger
}

// network is what the tailnet says it carries, and every route it ever did.
type network struct {
	Routes []netip.Prefix `json:"routes"`
	// Domains maps each name the tailnet resolves to its nameservers; none is the tailnet's own names, answered in this process.
	Domains map[string][]netip.AddrPort `json:"domains"`
	// Suffix is what the tailnet's own names are under.
	Suffix string `json:"suffix,omitempty"`
	// Self is who the tailnet takes this device for.
	Self tunnel.Identity `json:"self"`
	// Over says what the tailnet had more of than a VPN may. It lasts until the VPN is set again, as what it had is not kept.
	Over string `json:"over,omitempty"`
}

// Tunnel is one device.
type Tunnel struct {
	cfg    Config
	server *tsnet.Server
	client *local.Client
	opened time.Time
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	net    network
	status tunnel.Status
}

var quiet sync.Once

// Open starts the device and returns at once; a tailnet that does not take it shows in Status.
func Open(cfg Config) (*Tunnel, error) {
	// The device would serve this process's environment, arguments and stacks, and the nameserver of the host, to whoever its tailnet lets ask.
	if buildfeatures.HasDebug || buildfeatures.HasPeerAPIServer {
		return nil, errors.New("this shard is built without -tags ts_omit_debug,ts_omit_peerapiserver, and opens no Tailscale VPN: build it with make")
	}
	// Without it every device sends its log to Tailscale.
	quiet.Do(envknob.SetNoLogsNoSupport)
	held, err := load(cfg.Dir)
	if err != nil {
		return nil, err
	}
	discard := func(string, ...any) {}
	server := &tsnet.Server{Dir: cfg.Dir, Hostname: cfg.Hostname, AuthKey: cfg.AuthKey, Logf: discard, UserLogf: discard}
	client, err := server.LocalClient()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("start the Tailscale device: %w", err), server.Close())
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tunnel{cfg: cfg, server: server, client: client, cancel: cancel, done: make(chan struct{}), net: held, opened: time.Now(), status: tunnel.Status{State: tunnel.Connecting, Reason: "waiting for Tailscale", Opening: true}}
	// A device takes no subnet route of the tailnet until it is told to.
	if _, err := client.EditPrefs(ctx, &ipn.MaskedPrefs{RouteAllSet: true, Prefs: ipn.Prefs{RouteAll: true}}); err != nil {
		cancel()

		return nil, errors.Join(fmt.Errorf("accept the routes of the tailnet: %w", err), server.Close())
	}
	go t.watch(ctx)

	return t, nil
}

func (t *Tunnel) watch(ctx context.Context) {
	defer close(t.done)
	for {
		if t.check(ctx) && t.cfg.Changed != nil {
			t.cfg.Changed()
		}
		pace := checkEvery
		if t.Status().Opening {
			pace = openingEvery
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pace):
		}
	}
}

// check reads the device's state once, and says whether what it carries changed or it just came up.
func (t *Tunnel) check(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	state, err := t.client.Status(ctx)
	if err != nil {
		t.set(tunnel.Status{State: tunnel.Failed, Reason: "read the state of the Tailscale device: " + err.Error()})

		return false
	}
	status := statusOf(state)
	if !status.Up() {
		t.set(status)

		return false
	}
	config, err := t.client.DNSConfig(ctx)
	if err != nil {
		t.cfg.Log.Printf("vpn: read the nameservers of the tailnet, and keep the ones before: %v", err)
		config = nil
	}

	t.mu.Lock()
	next := t.net.after(state, config)
	changed := !next.same(t.net)
	came := status.Up() && !t.status.Up()
	t.net = next
	t.status = status
	t.mu.Unlock()
	if changed {
		if err := save(t.cfg.Dir, next); err != nil {
			t.cfg.Log.Printf("vpn: keep the routes of the tailnet: %v", err)
		}
	}

	return changed || came
}

// after is what the tailnet carries now. A route it withdrew stays, so nothing meant for it leaves another way, and
// names that could not be read are the ones before.
func (n network) after(state *ipnstate.Status, config *tailcfg.DNSConfig) network {
	next := network{Domains: domainsOf(state, config), Self: selfOf(state)}
	routes, over := routesOf(state, n.Routes)
	next.Routes = routes
	if over {
		next.Over = tunnel.TooMany("routes", tunnel.MaxRoutes).Reason
	}
	if state.CurrentTailnet != nil && state.CurrentTailnet.MagicDNSEnabled {
		next.Suffix = clean(state.CurrentTailnet.MagicDNSSuffix)
	}
	if config == nil || state.CurrentTailnet == nil {
		for name, servers := range n.Domains {
			if _, found := next.Domains[name]; !found {
				next.Domains[name] = servers
			}
		}
		next.Suffix = withDefault(next.Suffix, n.Suffix)
	}
	if len(next.Domains) > tunnel.MaxDomains {
		next.Over = tunnel.TooMany("names its nameservers answer for", tunnel.MaxDomains).Reason
	}
	next.Over = withDefault(n.Over, next.Over)
	if next.Over != "" {
		// What it had before stays closed, as it may be what its sandboxes ask for.
		next.Routes, next.Domains = n.Routes, n.Domains
	}

	return next
}

func (t *Tunnel) set(status tunnel.Status) {
	t.mu.Lock()
	defer t.mu.Unlock()
	status.Opening = status.State == tunnel.Connecting && t.status.Opening && time.Since(t.opened) < tunnel.FirstWait
	t.status = status
}

func statusOf(state *ipnstate.Status) tunnel.Status {
	problems := strings.Join(state.Health, "; ")
	switch state.BackendState {
	case ipn.Running.String():
		// A device that lost the control server still reaches the peers it knows, so this alone is no outage.
		if state.Self != nil {
			return tunnel.Status{State: tunnel.Connected, Reason: problems}
		}
	case ipn.NeedsLogin.String():
		return tunnel.Status{State: tunnel.Failed, Reason: "the tailnet has not accepted this device: " + withDefault(problems, "set the VPN again with a new auth key if this stays")}
	case ipn.NeedsMachineAuth.String():
		return tunnel.Status{State: tunnel.Failed, Reason: "the device waits for an admin of the tailnet to approve it"}
	}

	return tunnel.Status{State: tunnel.Connecting, Reason: withDefault(problems, "waiting for Tailscale")}
}

// selfOf takes the name from the tailnet's own DNS, which numbers a device whose hostname another has.
func selfOf(state *ipnstate.Status) tunnel.Identity {
	name, _, _ := strings.Cut(state.Self.DNSName, ".")
	self := tunnel.Identity{Name: withDefault(name, state.Self.HostName)}
	if state.Self.Tags != nil {
		self.Tags = state.Self.Tags.AsSlice()
	}
	for _, addr := range state.Self.TailscaleIPs {
		if addr.Is4() {
			self.Addresses = append(self.Addresses, addr)
		}
	}

	return self
}

func withDefault(text, fallback string) string {
	if text == "" {
		return fallback
	}

	return text
}

// routesOf is every device, each subnet held before, and each a router of the tailnet offers; an exit node's 0.0.0.0/0 is left out. Over is that they are too many.
func routesOf(state *ipnstate.Status, held []netip.Prefix) (routes []netip.Prefix, over bool) {
	known := map[netip.Prefix]bool{devices: true}
	for _, route := range held {
		known[route] = true
	}
	for _, peer := range state.Peer {
		if peer.PrimaryRoutes == nil {
			continue
		}
		for _, route := range peer.PrimaryRoutes.All() {
			if route.Addr().Is4() && route.Bits() != 0 {
				known[route] = true
			}
			if len(known) > tunnel.MaxRoutes {
				return nil, true
			}
		}
	}

	return slices.SortedFunc(maps.Keys(known), netip.Prefix.Compare), false
}

// domainsOf is the tailnet's own names, and the ones it sends to a nameserver inside it.
func domainsOf(state *ipnstate.Status, config *tailcfg.DNSConfig) map[string][]netip.AddrPort {
	domains := map[string][]netip.AddrPort{}
	if state.CurrentTailnet != nil && state.CurrentTailnet.MagicDNSSuffix != "" && state.CurrentTailnet.MagicDNSEnabled {
		domains[clean(state.CurrentTailnet.MagicDNSSuffix)] = nil
	}
	if config == nil {
		return domains
	}
	for name, resolvers := range config.Routes {
		// The reverse zones of the tailnet come as names too, and no policy rule names one.
		if strings.HasSuffix(clean(name), ".arpa") {
			continue
		}
		if len(resolvers) == 0 {
			domains[clean(name)] = nil

			continue
		}
		var servers []netip.AddrPort
		for _, resolver := range resolvers {
			// The first ones are the ones a resolver reads.
			if len(servers) == tunnel.MaxServers {
				break
			}
			addr, ok := resolver.IPPort()
			if ok && addr.Addr().Is4() && addr.Addr().IsPrivate() || devices.Contains(addr.Addr()) {
				servers = append(servers, addr)
			}
		}
		if len(servers) != 0 {
			domains[clean(name)] = servers
		}
	}

	return domains
}

func clean(name string) string { return strings.ToLower(strings.Trim(name, ".")) }

func (n network) same(other network) bool {
	if n.Over != other.Over || !slices.Equal(n.Routes, other.Routes) || n.Suffix != other.Suffix || len(n.Domains) != len(other.Domains) {
		return false
	}
	if n.Self.Name != other.Self.Name || !slices.Equal(n.Self.Tags, other.Self.Tags) || !slices.Equal(n.Self.Addresses, other.Self.Addresses) {
		return false
	}
	for name, servers := range n.Domains {
		held, found := other.Domains[name]
		if !found || !slices.Equal(servers, held) {
			return false
		}
	}

	return true
}

// Dial goes through the device's own stack alone. The server's Dial falls back to the host's network for an address no peer carries.
func (t *Tunnel) Dial(ctx context.Context, proto, address string) (net.Conn, error) {
	to, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, fmt.Errorf("%s is not an address and a port: %w", address, err)
	}
	dialer := t.server.Sys().Dialer.Get()
	if strings.HasPrefix(proto, "udp") {
		return dialer.NetstackDialUDP(ctx, to)
	}

	return dialer.NetstackDialTCP(ctx, to)
}

func (t *Tunnel) Routes() []netip.Prefix {
	t.mu.Lock()
	defer t.mu.Unlock()

	// It may lead anywhere then, so it takes all of it, and being down carries none.
	if t.net.Over != "" {
		return []netip.Prefix{netip.PrefixFrom(netip.IPv4Unspecified(), 0)}
	}

	return slices.Clone(t.net.Routes)
}

func (t *Tunnel) Domains() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	names := make([]string, 0, len(t.net.Domains))
	for name := range t.net.Domains {
		names = append(names, name)
	}
	slices.Sort(names)

	return names
}

func (t *Tunnel) Search() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.net.Suffix
}

// Exchange answers the tailnet's own names here, and asks its nameserver for any other.
func (t *Tunnel) Exchange(ctx context.Context, proto string, name string, msg []byte) ([]byte, error) {
	t.mu.Lock()
	up := t.statusLocked().Up()
	domain := tunnel.Match(name, t.domainsLocked())
	servers := t.net.Domains[domain]
	t.mu.Unlock()
	if !up {
		return nil, errors.New("the VPN is not up")
	}
	if domain == "" {
		return nil, fmt.Errorf("the tailnet has no nameserver for %s", name)
	}
	if len(servers) == 0 {
		return t.server.Sys().DNSManager.Get().Query(ctx, msg, proto, netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0))
	}

	return dns.Exchange(ctx, t.Dial, servers, proto, msg)
}

func (t *Tunnel) domainsLocked() []string {
	names := make([]string, 0, len(t.net.Domains))
	for name := range t.net.Domains {
		names = append(names, name)
	}

	return names
}

func (t *Tunnel) Status() tunnel.Status {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.statusLocked()
}

// statusLocked has a tailnet past a limit down from the start, before the device says anything.
func (t *Tunnel) statusLocked() tunnel.Status {
	if over := t.net.Over; over != "" {
		return tunnel.Status{State: tunnel.Failed, Reason: over + ": give it less, then set the VPN again", Limit: &tunnel.LimitError{Reason: over}}
	}

	return t.status
}

func (t *Tunnel) Identity() tunnel.Identity {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.net.Self
}

func (t *Tunnel) Close() error {
	t.cancel()
	<-t.done

	return t.server.Close()
}

// Leave signs the device out of the tailnet, so a removed one is not left there signed in.
func (t *Tunnel) Leave(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, logoutTimeout)
	defer cancel()

	return t.client.Logout(ctx)
}

func load(dir string) (network, error) {
	blob, err := os.ReadFile(filepath.Join(dir, netFile))
	if errors.Is(err, fs.ErrNotExist) {
		return network{Routes: []netip.Prefix{devices}}, nil
	}
	if err != nil {
		return network{}, fmt.Errorf("read the last routes of the tailnet: %w", err)
	}
	var held network
	if err := json.Unmarshal(blob, &held); err != nil {
		return network{}, fmt.Errorf("decode the last routes of the tailnet: %w", err)
	}

	return held, nil
}

func save(dir string, next network) error {
	blob, err := json.Marshal(next)
	if err != nil {
		return err
	}

	return store.WriteFile(filepath.Join(dir, netFile), blob, 0o600)
}
