package daemon

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/network"
)

// heldPorts are the gateway ports a starting daemon binds before it reconciles. A guest that connects meanwhile waits in
// the kernel's queue rather than being refused. Nothing is read from them until the task that owns the port serves it,
// which is after the policies are applied.
type heldPorts struct {
	mu  sync.Mutex
	tcp map[uint16]net.Listener
	udp map[uint16]net.PacketConn
}

// holdPorts runs under the host lock, so the last daemon has let go of the ports and no other one wants them.
func (d *deps) holdPorts() error {
	gateway, err := network.Gateway(network.Config{Root: d.cfg.Root})
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	repo, err := d.repoLocked()
	if err != nil {
		return err
	}
	sandboxes, err := repo.List()
	if err != nil {
		// A record that does not read is reported by the reconcile; the ports of the others still count.
		d.logger().Printf("pick the vpn port: %v", err)
	}
	tcp := slices.Clone(fixedPorts)
	d.vpnPort, d.vpnClosed = freeVPNPort(gateway, sandboxes)
	if d.vpnClosed == nil {
		tcp = append(tcp, d.vpnPort)
	}
	d.ports.hold(gateway, tcp, []uint16{dns.Port})

	return nil
}

// fixedPorts are the gateway's TCP ports every sandbox needs, which the VPN forwarder never takes.
var fixedPorts = []uint16{proxy.PlainPort, proxy.TLSPort, sshproxy.Port, dns.Port}

// vpnPortTries is how many ports after the usual one are looked at.
const vpnPortTries = 1000

// freeVPNPort is the first port from the usual one on that no sandbox published and nothing on the host holds: a forward a
// sandbox had before there were VPNs keeps its port. With none free only the VPNs stay closed.
func freeVPNPort(gateway netip.Addr, sandboxes []models.Sandbox) (uint16, error) {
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
		ln, err := net.Listen("tcp", netip.AddrPortFrom(gateway, port).String())
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err == nil {
			err = ln.Close()
		}
		// Before the bridge is up there is no address to try, and the task finds out when it listens.
		if err == nil || errors.Is(err, syscall.EADDRNOTAVAIL) {
			return port, nil
		}
	}

	return 0, fmt.Errorf("no TCP port from %d to %d is free for the vpn forwarder, so no vpn works: free one and restart the daemon", tunnel.Port, tunnel.Port+vpnPortTries-1)
}

// hold binds what it can. A bridge that is not up yet has no address to bind, and then each task listens for itself.
func (h *heldPorts) hold(address netip.Addr, tcp, udp []uint16) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.tcp, h.udp = map[uint16]net.Listener{}, map[uint16]net.PacketConn{}
	for _, port := range tcp {
		if ln, err := net.Listen("tcp", netip.AddrPortFrom(address, port).String()); err == nil {
			h.tcp[port] = ln
		}
	}
	for _, port := range udp {
		if conn, err := net.ListenPacket("udp", netip.AddrPortFrom(address, port).String()); err == nil {
			h.udp[port] = conn
		}
	}
}

// takeTCP hands a held listener over once. A task that starts again listens afresh.
func (h *heldPorts) takeTCP(port uint16) (net.Listener, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	ln, ok := h.tcp[port]
	delete(h.tcp, port)

	return ln, ok
}

func (h *heldPorts) takeUDP(port uint16) (net.PacketConn, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	conn, ok := h.udp[port]
	delete(h.udp, port)

	return conn, ok
}

// release closes what no task took, for a daemon that stops before it served.
func (h *heldPorts) release() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	var err error
	for _, ln := range h.tcp {
		err = errors.Join(err, ln.Close())
	}
	for _, conn := range h.udp {
		err = errors.Join(err, conn.Close())
	}
	h.tcp, h.udp = nil, nil

	return err
}
