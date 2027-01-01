// Package netstack terminates a VM's frames in a userspace stack that answers for one address and forwards nothing, so a guest reaches its listeners, its redirected ports, and nothing else.
package netstack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/time/rate"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// MTU is what the VZ network device carries per frame, and the largest payload a link ever writes.
const MTU = 1500

// maxFrame bounds one datagram read; a frame over the MTU plus its header is a driver fault, not data.
const maxFrame = MTU + header.EthernetMinimumSize

// The frames one link hands the stack each second, and at once. 200,000 full frames a second is 2.4 Gbit/s, past what the
// userspace stack carries for one guest, so only a flood waits; variables so a test can pace a link it floods.
var (
	frameRate  = 200_000
	frameBurst = 20_000
)

// queueLen is how many outbound packets a link holds before the stack sees back-pressure.
const queueLen = 512

// A guest socket with no room is back-pressure: a frame waits busyWait, doubled per try, busyTries times, then drops for TCP to send again (SHARD-384).
const (
	busyTries = 5
	busyWait  = 100 * time.Microsecond
	// overflowEvery bounds the overflow report to one a link per interval, after the first.
	overflowEvery = 10 * time.Second
)

// Config is the one address the stack answers for, which every link's guest sees as its gateway.
type Config struct {
	Address netip.Addr
	// MAC is the link address every link answers ARP with; the zero value takes a fixed local one.
	MAC net.HardwareAddr
	// Redirects maps a TCP port a redirected guest dials, wherever it dials it, to the stack's own listener that takes the flow.
	Redirects map[uint16]uint16
	// Redirected says whether a guest's flow to a Redirects port goes to the listener, and runs per frame under the stack's lock; nil redirects every one.
	Redirected func(Flow) bool
	// Drops receives every frame the stack refuses, on the link's own goroutine; nil keeps the refusals silent.
	Drops func(Drop)
	// Overflow receives a link's running count of frames its guest had no room for: at the first, at most once an overflowEvery, and when the link closes.
	Overflow func(guest netip.Addr, dropped uint64)
	// Judge rules on a TCP or UDP flow off the address to a port no listener serves; nil keeps every such flow closed.
	// It must not call the stack, whose lock is held when it rules on a SYN to a Redirects port.
	Judge func(Flow) Verdict
	// Captured names the lane of Captured a TCP flow off the address goes to, unjudged, and 0 for none; like Judge it must not call the stack.
	Captured func(Flow) uint16
	// Dial opens the host side of a flow the judge allowed; nil dials from the host's own stack.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// Stack is one userspace stack over any number of links, each a guest of its own.
type Stack struct {
	cfg   Config
	stack *stack.Stack

	mu     sync.Mutex
	nextID tcpip.NICID
	links  map[tcpip.NICID]*Link
	// active counts the flows admitted across every link, against maxStackFlows.
	active int
	closed bool
	// tcpPorts and udpPorts are what the listeners opened, which is all a guest may reach on the address.
	tcpPorts map[uint16]bool
	udpPorts map[uint16]bool
	// captured is one channel a lane, each made by the first to ask for it.
	captured map[uint16]chan net.Conn
	// open takes every frame for the address, which only a test stack playing a guest needs.
	open bool
}

// New builds a stack that holds the address, forwards nothing, and has no link yet.
func New(cfg Config) (*Stack, error) {
	if !cfg.Address.Is4() {
		return nil, fmt.Errorf("the stack address %s is not IPv4", cfg.Address)
	}
	if cfg.MAC == nil {
		cfg.MAC = net.HardwareAddr{0x02, 0x73, 0x68, 0x61, 0x72, 0x64}
	}
	if len(cfg.MAC) != 6 {
		return nil, fmt.Errorf("the mac %s is not 6 bytes", cfg.MAC)
	}

	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	// A guest link drops frames under load, and without SACK one loss stalls the whole window.
	sack := tcpip.TCPSACKEnabled(true)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack); err != nil {
		return nil, fmt.Errorf("enable sack: %s", err)
	}

	st := &Stack{cfg: cfg, stack: s, nextID: 1, links: map[tcpip.NICID]*Link{}, tcpPorts: map[uint16]bool{}, udpPorts: map[uint16]bool{}, captured: map[uint16]chan net.Conn{}}
	s.IPTables().ReplaceTable(stack.NATID, natTable(cfg.Redirects, st.redirected), false)
	if cfg.Judge != nil {
		st.forward()
	}

	return st, nil
}

// Address is the one address the stack answers for.
func (s *Stack) Address() netip.Addr { return s.cfg.Address }

// Link is one guest's frames: the datagram socket the VM writes Ethernet frames to, as a NIC of the stack.
type Link struct {
	stack   *Stack
	id      tcpip.NICID
	guest   netip.Addr
	frames  io.ReadWriteCloser
	ep      *channel.Endpoint
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	pumpErr error
	limiter *rate.Limiter
	// inbound paces the frames the guest hands the stack, since each one takes the stack-wide lock to be judged.
	inbound *rate.Limiter
	// overflowed counts the frames the guest had no room for, and reported is the count Overflow saw last; only send touches them.
	overflowed, reported uint64
	overflowLimit        *rate.Limiter
	// flows is every forwarded connection the link carries, each with the flow Recheck rules on again, and flowErr the first fault among them.
	flows map[*pair]struct{}
	// active counts the flows admitted on this link, against maxLinkFlows.
	active  int
	flowErr error
	splices sync.WaitGroup
	closing bool
	// rechecks counts the Rechecks that named the guest, which a flow ruled on before the latest one is ruled on again against.
	rechecks uint64
}

// Attach puts a guest on the stack: one NIC over frames, one datagram per Ethernet frame, the address on it, and a route to guest alone.
func (s *Stack) Attach(frames io.ReadWriteCloser, guest netip.Addr) (*Link, error) {
	if !guest.Is4() {
		return nil, fmt.Errorf("the guest address %s is not IPv4", guest)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("the stack is closed")
	}
	for _, l := range s.links {
		if l.guest == guest {
			return nil, fmt.Errorf("a link already carries %s", guest)
		}
	}

	id := s.nextID
	s.nextID++

	ep := channel.New(queueLen, MTU, tcpip.LinkAddress(s.cfg.MAC))
	// gVisor moves a redirected flow to another source port when two would clash, and leaves the TCP checksum as it was.
	// The frames come over a local socket, which corrupts none, so the stack is told not to check them.
	ep.LinkEPCapabilities |= stack.CapabilityRXChecksumOffload
	if err := s.stack.CreateNIC(id, ethernet.New(ep)); err != nil {
		return nil, fmt.Errorf("create nic %d: %s", id, err)
	}
	// The same address on every NIC: the guest on each sees the same gateway, and a NIC answers ARP for its own.
	addr := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddrFrom4(s.cfg.Address.As4()).WithPrefix()}
	if err := s.stack.AddProtocolAddress(id, addr, stack.AddressProperties{}); err != nil {
		return nil, errors.Join(fmt.Errorf("add %s to nic %d: %s", s.cfg.Address, id, err), s.remove(id))
	}
	// A route to the guest alone: a reply finds its NIC, and any other destination has no route and drops.
	s.stack.AddRoute(tcpip.Route{Destination: hostSubnet(guest), NIC: id})
	if s.cfg.Judge != nil {
		// A forwarded flow is to an address the NIC does not hold, so the NIC must take it in and answer from it.
		if err := s.stack.SetPromiscuousMode(id, true); err != nil {
			return nil, errors.Join(fmt.Errorf("open nic %d to forwarded flows: %s", id, err), s.remove(id))
		}
		if err := s.stack.SetSpoofing(id, true); err != nil {
			return nil, errors.Join(fmt.Errorf("let nic %d answer from a forwarded address: %s", id, err), s.remove(id))
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	l := &Link{stack: s, id: id, guest: guest, frames: frames, ep: ep, ctx: ctx, cancel: cancel, done: make(chan struct{}), limiter: newLimiter(), inbound: rate.NewLimiter(rate.Limit(frameRate), frameBurst), overflowLimit: rate.NewLimiter(rate.Every(overflowEvery), 1), flows: map[*pair]struct{}{}}
	s.links[id] = l
	go l.pump(ctx)

	return l, nil
}

// Guest is the address the link's guest was given.
func (l *Link) Guest() netip.Addr { return l.guest }

// Close takes the guest off the stack and closes its frames; a pump that failed reports why.
func (l *Link) Close() error {
	l.cancel()
	closeErr := errors.Join(l.frames.Close(), l.closeFlows())
	<-l.done

	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()
	delete(l.stack.links, l.id)

	return errors.Join(l.stack.remove(l.id), closeErr, l.pumpErr, l.flowErr)
}

func (s *Stack) remove(id tcpip.NICID) error {
	s.stack.RemoveRoutes(func(r tcpip.Route) bool { return r.NIC == id })
	if err := s.stack.RemoveNIC(id); err != nil {
		return fmt.Errorf("remove nic %d: %s", id, err)
	}

	return nil
}

// pump moves frames both ways until the context ends or the frames do.
func (l *Link) pump(ctx context.Context) {
	defer close(l.done)

	inbound := make(chan error, 1)
	go func() { inbound <- l.receive() }()

	outbound := l.send(ctx)
	// The datagram read has no deadline; closing the frames is what ends it, and Close does that first.
	l.pumpErr = errors.Join(outbound, <-inbound)
}

func (l *Link) receive() error {
	buf := make([]byte, maxFrame)
	for {
		n, err := l.frames.Read(buf)
		if quiet(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read a frame from the guest: %w", err)
		}
		// A guest past its rate waits here, so its own socket fills and it backs off; no frame is dropped for it.
		if wait := l.inbound.Reserve().Delay(); wait > 0 {
			time.Sleep(wait)
		}
		if drop, taken := l.judge(buf[:n]); !taken {
			l.report(drop)

			continue
		}
		// The stack owns the packet's bytes, so each frame is copied out of the read buffer.
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), buf[:n]...))})
		l.ep.InjectInbound(0, pkt)
		pkt.DecRef()
	}
}

// fromGuest reports a frame whose network source is the link's guest; anything else is a forged sibling, or a protocol the stack has no policy for, and drops.
func (l *Link) fromGuest(frame []byte) bool {
	if len(frame) < header.EthernetMinimumSize {
		return false
	}
	eth := header.Ethernet(frame)
	body := frame[header.EthernetMinimumSize:]
	guest := tcpip.AddrFrom4(l.guest.As4())
	switch eth.Type() {
	case header.IPv4ProtocolNumber:
		return len(body) >= header.IPv4MinimumSize && header.IPv4(body).SourceAddress() == guest
	case header.ARPProtocolNumber:
		return len(body) >= header.ARPSize && tcpip.AddrFromSlice(header.ARP(body).ProtocolAddressSender()) == guest
	}

	return false
}

func (l *Link) send(ctx context.Context) error {
	defer l.reportOverflow(true)
	for {
		pkt := l.ep.ReadContext(ctx)
		if pkt == nil {
			return nil
		}
		// The view is the caller's to release; the packet's own reference does not cover it.
		view := pkt.ToView()
		err := l.write(view.AsSlice())
		view.Release()
		pkt.DecRef()
		if quiet(err) {
			return nil
		}
		if busy(err) {
			l.overflowed++
			l.reportOverflow(false)

			continue
		}
		if err != nil {
			return fmt.Errorf("write a frame to the guest: %w", err)
		}
	}
}

// write tries a frame again while the guest's socket has no room for it, waiting longer each time, and returns the last error.
func (l *Link) write(frame []byte) error {
	wait := busyWait
	for try := 1; ; try++ {
		_, err := l.frames.Write(frame)
		if !busy(err) || try == busyTries {
			return err
		}
		time.Sleep(wait)
		wait *= 2
	}
}

// busy reports a guest socket with no room for the frame: macOS refuses a full datagram peer with ENOBUFS, and a non-blocking socket may say EAGAIN.
func busy(err error) bool {
	return errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.EAGAIN)
}

func (l *Link) reportOverflow(final bool) {
	if l.stack.cfg.Overflow == nil || l.overflowed == l.reported {
		return
	}
	if !final && !l.overflowLimit.Allow() {
		return
	}
	l.reported = l.overflowed
	l.stack.cfg.Overflow(l.guest, l.overflowed)
}

// quiet reports the ends a closed link produces on either side, Linux answers a dead datagram peer with ECONNREFUSED, which are how a pump stops and not a fault.
func quiet(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENOTCONN) || errors.Is(err, syscall.EDESTADDRREQ) ||
		guestEnded(err)
}

// guestEnds are the gVisor errors of a flow the guest reset; gonet hands one on as its text alone, so the text is what matches.
var guestEnds = []string{(&tcpip.ErrConnectionReset{}).String(), (&tcpip.ErrNotConnected{}).String()}

func guestEnded(err error) bool {
	var op *net.OpError
	for errors.As(err, &op) && op.Err != nil {
		if slices.Contains(guestEnds, op.Err.Error()) {
			return true
		}
		err = op.Err
	}

	return false
}

// ListenTCP opens a listener on the stack address, which every link's guest can reach.
func (s *Stack) ListenTCP(port uint16) (net.Listener, error) {
	ln, err := gonet.ListenTCP(s.stack, s.full(port), ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("listen on %s:%d: %w", s.cfg.Address, port, err)
	}
	s.mu.Lock()
	s.tcpPorts[port] = true
	s.mu.Unlock()

	return listener{Listener: ln, stack: s}, nil
}

// listener hands on what the stack accepts, less a flow the NAT table redirected for a guest it no longer redirects, or one past the guest's share.
type listener struct {
	net.Listener
	stack *Stack
}

// Accept closes a stale redirect and waits for the next flow: conntrack keeps a tuple's NAT answer for as long as the tuple lives.
func (ln listener) Accept() (net.Conn, error) {
	for {
		conn, err := ln.Listener.Accept()
		if err != nil {
			// A server type-asserts an accept error to net.Error, so it goes on as the stack made it.
			return nil, err
		}
		local, remote := conn.LocalAddr(), conn.RemoteAddr()
		// A guest that reset the connection while it waited here left it no remote address, and nobody to serve.
		if local == nil || remote == nil {
			if err := conn.Close(); err != nil {
				return nil, fmt.Errorf("close a connection reset before its accept: %w", err)
			}

			continue
		}
		flow, stale, err := ln.stack.stale(local, remote)
		if err != nil {
			return nil, errors.Join(err, conn.Close())
		}
		l := ln.stack.linkOf(flow.Guest)
		// What the listener serves holds a goroutine and an upstream for its life, so it spends the guest's share like a forwarded flow (SHARD-350).
		if !stale && l != nil && l.admit() {
			return &admitted{Conn: conn, local: local, remote: remote, release: sync.OnceFunc(l.release)}, nil
		}
		rule := RuleLimit
		if stale {
			rule = RuleRedirect
		}
		if l != nil {
			l.report(flow.drop(rule))
		}
		if err := conn.Close(); err != nil {
			return nil, fmt.Errorf("close the %s drop of %s to %s: %w", rule, flow.Guest, flow.Destination, err)
		}
	}
}

// stale reads the flow between two addresses, and whether the NAT table redirected it for a guest it no longer redirects.
func (s *Stack) stale(localAddr, remoteAddr net.Addr) (Flow, bool, error) {
	local, err := netip.ParseAddrPort(localAddr.String())
	if err != nil {
		return Flow{}, false, fmt.Errorf("read the local address of an accepted flow: %w", err)
	}
	remote, err := netip.ParseAddrPort(remoteAddr.String())
	if err != nil {
		return Flow{}, false, fmt.Errorf("read the remote address of an accepted flow: %w", err)
	}
	flow := Flow{Guest: remote.Addr(), Protocol: "tcp", Destination: local}
	id := stack.TransportEndpointID{
		LocalPort:     local.Port(),
		LocalAddress:  tcpip.AddrFrom4(local.Addr().As4()),
		RemotePort:    remote.Port(),
		RemoteAddress: tcpip.AddrFrom4(remote.Addr().As4()),
	}
	addr, port, lookupErr := s.stack.IPTables().OriginalDst(id, ipv4.ProtocolNumber, tcp.ProtocolNumber)
	// No original destination is a flow conntrack never rewrote: the guest dialed the listener itself.
	if lookupErr != nil {
		return flow, false, nil
	}
	flow.Destination = netip.AddrPortFrom(netip.AddrFrom4(addr.As4()), port)

	return flow, flow.Destination != local && !s.redirected(flow), nil
}

// admitted gives back the share its Accept took, on the first Close, and keeps its addresses, which the stack's own connection loses at a reset.
type admitted struct {
	net.Conn
	local, remote net.Addr
	release       func()
}

func (c *admitted) LocalAddr() net.Addr { return c.local }

func (c *admitted) RemoteAddr() net.Addr { return c.remote }

func (c *admitted) Close() error {
	c.release()

	return c.Conn.Close()
}

// CloseWrite passes on the half-close net/http sends before it closes, which the embedded net.Conn hides.
func (c *admitted) CloseWrite() error {
	cw, ok := c.Conn.(interface{ CloseWrite() error })
	if !ok {
		return errors.New("the accepted flow cannot half-close")
	}

	return cw.CloseWrite()
}

// ListenPacket opens a UDP socket on the stack address; a reply goes out the link that carries its guest.
func (s *Stack) ListenPacket(port uint16) (net.PacketConn, error) {
	local := s.full(port)
	conn, err := gonet.DialUDP(s.stack, &local, nil, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("listen on udp %s:%d: %w", s.cfg.Address, port, err)
	}
	s.mu.Lock()
	s.udpPorts[port] = true
	s.mu.Unlock()

	return conn, nil
}

// Close ends every link and the stack; the listeners on it end with it.
func (s *Stack) Close() error {
	s.mu.Lock()
	links := make([]*Link, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, l)
	}
	s.closed = true
	s.mu.Unlock()

	var err error
	for _, l := range links {
		err = errors.Join(err, l.Close())
	}
	s.stack.Close()

	return err
}

// A listener binds the port alone: the address lives on the links, and there may be none yet.
func (s *Stack) full(port uint16) tcpip.FullAddress {
	return tcpip.FullAddress{Port: port}
}

func hostSubnet(addr netip.Addr) tcpip.Subnet {
	return tcpip.AddrFrom4(addr.As4()).WithPrefix().Subnet()
}

// File wraps a datagram socket the frames arrive on, non-blocking so a Close ends a read in flight.
func File(fd int, name string) (*os.File, error) {
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("set %s non-blocking: %w", name, err)
	}

	return os.NewFile(uintptr(fd), name), nil //nolint:gosec // fd is a descriptor this process owns
}
