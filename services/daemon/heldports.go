package daemon

import (
	"errors"
	"net"
	"net/netip"
	"sync"

	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/sshproxy"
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
	d.ports.hold(gateway, fixedPorts, []uint16{dns.Port})

	return nil
}

// fixedPorts are the gateway's TCP ports every sandbox needs, which the VPN forwarder never takes.
var fixedPorts = []uint16{proxy.PlainPort, proxy.TLSPort, sshproxy.Port, dns.Port}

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
