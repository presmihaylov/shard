package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"path/filepath"
	"syscall"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/broker"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/provider/vzvm"
	"github.com/presmihaylov/shard/services/vpn"
)

// vpnTask keeps every stored VPN connected, and carries each connection a sandbox makes to an address behind one.
type vpnTask struct {
	deps *deps
	up   *gate
}

func (vpnTask) Name() string { return "vpn" }

func (t vpnTask) Run(ctx context.Context) (err error) {
	repo, err := t.deps.repo()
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
	vpns, err := t.deps.vpns()
	if err != nil {
		return err
	}
	// Nothing can listen on the gateway before the bridge carries it, so the host side is built first.
	hostNet, err := t.deps.net()
	if err != nil {
		return err
	}
	defer vpns.Watch(nil)
	changes, err := watched(vpns.Watch, func() error { return hostNet.ReapplyAll(ctx) })
	if err != nil {
		return err
	}

	logger := log.New(t.deps.cfg.Out, "", log.LstdFlags)
	names := t.deps.vpnNames(vpns)
	// It never judges a web request, so it is given no secret to redeem.
	server := tunnel.NewForwarder(broker.NewVPN(broker.New(repo, source, nil, nil, decisions), names), logger)
	ln, port, err := t.deps.vpnFront()
	if err != nil {
		// What the sandboxes send to a VPN is dropped meanwhile, so none has to wait to start.
		t.up.open()

		return fmt.Errorf("listen for vpn connections: %w", err)
	}
	if rules, ok := hostNet.(vpnRules); ok {
		defer func() { err = errors.Join(err, turn(context.WithoutCancel(ctx), rules, 0)) }()
		if err := turn(ctx, rules, port); err != nil {
			return errors.Join(err, ln.Close())
		}
	}

	logger.Printf("vpn forwarder listening on %s, port %d", hostNet.Gateway(), port)
	t.up.open()
	t.deps.serveProxy(t.Name(), func(ctx context.Context) {
		server.Recheck(ctx)
		t.forget(names)
	})
	defer t.deps.serveProxy(t.Name(), nil)

	ctx, cancel := context.WithCancel(ctx)
	followed := make(chan struct{})
	defer func() {
		cancel()
		<-followed
	}()
	go func() {
		defer close(followed)
		follow(ctx, changes, retryFirst, func(ctx context.Context) error {
			err := (rechecked{Network: hostNet, deps: t.deps}).ReapplyAll(ctx)
			if err != nil && ctx.Err() == nil {
				logger.Printf("vpn: write the host rules for what is behind the VPNs now: %v", err)
			}

			return err
		})
	}()

	return server.Serve(ctx, ln)
}

// vpnRules is a host whose own rules turn a sandbox's connections to the forwarder; a VM host has none.
type vpnRules interface {
	OpenVPNPort(port uint16)
	ReapplyAll(ctx context.Context) error
}

const turnWait = 10 * time.Second

// turn sends what goes to a VPN to the port, which already listens, or drops it for port zero.
func turn(ctx context.Context, rules vpnRules, port uint16) error {
	ctx, cancel := context.WithTimeout(ctx, turnWait)
	defer cancel()
	rules.OpenVPNPort(port)
	if err := rules.ReapplyAll(ctx); err != nil {
		return fmt.Errorf("write the host rules for the vpn port: %w", err)
	}

	return nil
}

// watched is the changes from before the first round on: a route learned while that round runs asks for one more.
func watched(watch func(changed func()), apply func() error) (<-chan struct{}, error) {
	// One slot: a change that lands while the rules are written asks for one more round, however many there were.
	changes := make(chan struct{}, 1)
	watch(func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	})

	return changes, apply()
}

const (
	retryFirst = time.Second
	retryMost  = time.Minute
)

// follow applies after every change, and again after a failed apply: the change is told once, so nothing else would.
func follow(ctx context.Context, changes <-chan struct{}, first time.Duration, apply func(context.Context) error) {
	wait := first
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
			wait = first
		case <-retry:
		}
		retry = nil
		if apply(ctx) != nil {
			retry = time.After(wait)
			wait = min(2*wait, retryMost)
		}
	}
}

// forget drops the names of sandboxes that are gone.
func (t vpnTask) forget(names *broker.VPNs) {
	repo, err := t.deps.repo()
	if err != nil {
		return
	}
	sandboxes, err := repo.List()
	// A record that cannot be read may be of a sandbox that still runs, so nothing is dropped then.
	if err != nil {
		return
	}
	ids := make(map[string]bool, len(sandboxes))
	for _, sb := range sandboxes {
		ids[sb.ID] = true
	}
	names.Keep(ids)
}

// vpnFront is where the turned connections land, each saying where the guest dialed.
func (d *deps) vpnFront() (net.Listener, uint16, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.providerName() == vzvm.Name {
		stack, err := d.stackLocked()
		if err != nil {
			return nil, 0, err
		}

		return stack.Captured(tunnel.Port), tunnel.Port, nil
	}
	front, err := d.frontLocked()
	if err != nil {
		return nil, 0, err
	}
	repo, err := d.repoLocked()
	if err != nil {
		return nil, 0, err
	}
	sandboxes, err := repo.List()
	if err != nil {
		// A record that does not read is reported by the reconcile; the ports of the others still count.
		d.logger().Printf("pick the vpn port: %v", err)
	}
	ln, port, err := listenVPN(front.ListenTCP, sandboxes)
	if err != nil {
		return nil, 0, err
	}

	return sshproxy.Redirected(ln), port, nil
}

// vpnPortTries is how many ports after the usual one are looked at.
const vpnPortTries = 1000

// listenVPN takes the first port from the usual one on that the daemon does not need, no sandbox published and nothing on
// the host holds: a forward a sandbox had before there were VPNs keeps its port.
func listenVPN(listen func(port uint16) (net.Listener, error), sandboxes []models.Sandbox) (net.Listener, uint16, error) {
	taken := map[uint16]bool{}
	for _, port := range fixedPorts {
		taken[port] = true
	}
	for _, sb := range sandboxes {
		for _, port := range sb.Ports {
			taken[port.HostPort] = true
		}
	}
	for port := uint16(tunnel.Port); port < tunnel.Port+vpnPortTries; port++ {
		if taken[port] {
			continue
		}
		ln, err := listen(port)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}

		return ln, port, err
	}

	return nil, 0, fmt.Errorf("no TCP port from %d to %d is free, so no vpn works until one is", tunnel.Port, tunnel.Port+vpnPortTries-1)
}

// vpnNames is the one table the resolver writes and the forwarder reads.
func (d *deps) vpnNames(vpns *vpn.Service) *broker.VPNs {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.vpnNamesSvc == nil {
		d.vpnNamesSvc = broker.NewVPNs(vpns)
	}

	return d.vpnNamesSvc
}

func (d *deps) vpns() (*vpn.Service, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.vpnsLocked()
}

func (d *deps) vpnsLocked() (*vpn.Service, error) {
	if d.vpnSvc != nil {
		return d.vpnSvc, nil
	}
	vpns, err := vpn.New(filepath.Join(d.cfg.Root, "vpns"), netip.MustParsePrefix(network.DefaultSubnet), network.Reserved, d.logger())
	if err != nil {
		return nil, err
	}
	// Before anything can ask, as rules written without the ranges behind a VPN would send them out by the host.
	if err := vpns.Start(); err != nil {
		return nil, errors.Join(err, vpns.Close())
	}
	d.vpnSvc = vpns

	return d.vpnSvc, nil
}

// closeVPNs ends the tunnels with the daemon, if anything here built them.
func (d *deps) closeVPNs() error {
	d.mu.Lock()
	vpns := d.vpnSvc
	d.mu.Unlock()
	if vpns == nil {
		return nil
	}

	return vpns.Close()
}
