package netstack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// Flow is one connection a guest opens off the stack address, which the judge rules on before the stack answers the guest.
type Flow struct {
	Guest       netip.Addr
	Protocol    string
	Destination netip.AddrPort
}

// Verdict is the judge's answer for a flow, and the rule it came from, which the drop record carries when the answer is no.
type Verdict struct {
	Allow bool
	Rule  string
	// Name is what the guest resolved the destination from, when a name rule decided.
	Name string
	// Reject answers a refused flow with a reset or an unreachable instead of silence, so the guest fails at once.
	Reject bool
}

const (
	// dialTimeout bounds the host side of a flow; a guest that dials a black hole gets its reset well inside its own SYN retries.
	dialTimeout = 10 * time.Second
	// udpIdle ends a UDP flow neither side has used, the way a conntrack entry ages out.
	udpIdle = 30 * time.Second
	// A flow holds a host socket and two goroutines for its life, so one guest gets a share and the stack a ceiling under the daemon's descriptors.
	maxLinkFlows  = 1024
	maxStackFlows = 4096
	// A handshake is in flight for the whole host dial, so the forwarder holds the stack ceiling and one link's share cannot fill it.
	maxInFlight = maxStackFlows
	datagramMax = 64 * 1024
)

// RuleLimit names the drop of a flow the judge allowed but the link or the stack has no room for.
const RuleLimit = "limit"

// RuleRedirect names the drop of a redirected guest's flow to a redirected port that missed the redirect, which only the listener may take.
const RuleRedirect = "redirect"

// forward installs the transport handlers that take a flow to any address no listener serves, which the judge already allowed through.
func (s *Stack) forward() {
	s.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(s.stack, 0, maxInFlight, s.forwardTCP).HandlePacket)
	s.stack.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(s.stack, s.forwardUDP).HandlePacket)
}

// forwardable says the judge gets the frame: TCP or UDP to a port no listener serves, so the flow lands in a forwarder and not on a listener.
func (s *Stack) forwardable(proto tcpip.TransportProtocolNumber, port uint16) bool {
	return s.cfg.Judge != nil && (proto == tcp.ProtocolNumber || proto == udp.ProtocolNumber) && port != 0 && !s.serves(proto, port)
}

func (s *Stack) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if s.cfg.Dial != nil {
		return s.cfg.Dial(ctx, network, address)
	}

	return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, network, address)
}

func (s *Stack) linkOf(guest netip.Addr) *Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.links {
		if l.guest == guest {
			return l
		}
	}

	return nil
}

func flowOf(id stack.TransportEndpointID, protocol string) Flow {
	return Flow{Guest: netip.AddrFrom4(id.RemoteAddress.As4()), Protocol: protocol, Destination: netip.AddrPortFrom(netip.AddrFrom4(id.LocalAddress.As4()), id.LocalPort)}
}

func (f Flow) drop(rule string) Drop {
	return Drop{Time: time.Now().UTC(), Guest: f.Guest, Destination: f.Destination.Addr(), Protocol: f.Protocol, Port: int(f.Destination.Port()), Rule: rule}
}

func (f Flow) judged(v Verdict) Drop {
	d := f.drop(v.Rule)
	d.Name, d.Allowed, d.Rejected = v.Name, v.Allow, v.Reject

	return d
}

// laneOf is the lane that takes a TCP flow unjudged, and 0 for none.
func (s *Stack) laneOf(flow Flow) uint16 {
	if s.cfg.Captured == nil {
		return 0
	}

	return s.cfg.Captured(flow)
}

// rule answers how a new flow like this one is ruled on now: a redirected port of a redirected guest is the listener's alone, and the judge rules on the rest.
func (s *Stack) rule(flow Flow) (Drop, bool) {
	// Connection tracking keeps a tuple's first NAT answer, so a SYN resent after the guest became redirected still misses the redirect.
	if _, ok := s.cfg.Redirects[flow.Destination.Port()]; ok && flow.Protocol == "tcp" && s.redirected(flow) {
		return flow.drop(RuleRedirect), false
	}
	v := s.cfg.Judge(flow)

	return flow.judged(v), v.Allow
}

// rechecked is how many Rechecks have walked the link's guest; a flow ruled on before the latest is ruled on again when it is tracked.
func (l *Link) rechecked() uint64 {
	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()

	return l.rechecks
}

// Recheck rules again on every flow the guests' links carry, as a new flow would be ruled on now, and ends each one now refused with a drop record; it never waits on a splice.
// Only the guests whose rules changed are named, so a flow that rides on a name whose answer expired is left alone while its own rules stay the same.
func (s *Stack) Recheck(guests ...netip.Addr) {
	s.mu.Lock()
	open := map[*Link][]*pair{}
	for _, l := range s.links {
		if l.closing || !slices.Contains(guests, l.guest) {
			continue
		}
		l.rechecks++
		for p := range l.flows {
			if !p.captured {
				open[l] = append(open[l], p)
			}
		}
	}
	s.mu.Unlock()

	for l, pairs := range open {
		for _, p := range pairs {
			if drop, ok := s.rule(p.flow); !ok {
				l.cut(drop, p)
			}
		}
	}
}

// pair is one forwarded connection: its flow and its two sides. Two connections to one destination are two pairs, each cut and recorded on its own.
type pair struct {
	flow  Flow
	conns []io.Closer
	// captured is a flow its listener rules on, which a Recheck leaves alone.
	captured bool
}

// cut ends a pair that is still tracked, so two Rechecks that both refuse it record one drop.
func (l *Link) cut(drop Drop, p *pair) {
	l.stack.mu.Lock()
	_, held := l.flows[p]
	delete(l.flows, p)
	l.stack.mu.Unlock()
	if held {
		l.end(drop, p.conns)
	}
}

// end closes the sides of a flow the policy now refuses and records why; a side already closed is no fault.
func (l *Link) end(drop Drop, conns []io.Closer) {
	l.report(drop)
	for _, c := range conns {
		l.fail(closeQuietly(c))
	}
}

// forwardTCP rules on a SYN the guest sent off the address: a no is silent unless the verdict rejects, like the host chains, and a yes dials the host before the guest sees a SYN-ACK.
func (s *Stack) forwardTCP(r *tcp.ForwarderRequest) {
	flow := flowOf(r.ID(), "tcp")
	l := s.linkOf(flow.Guest)
	if l == nil {
		r.Complete(false)

		return
	}
	if lane := s.laneOf(flow); lane != 0 {
		l.capture(r, flow, s.lane(lane))

		return
	}
	epoch := l.rechecked()
	verdict, ok := s.rule(flow)
	if !ok {
		l.report(verdict)
		r.Complete(verdict.Rejected)

		return
	}
	if !l.admit() {
		l.report(flow.drop(RuleLimit))
		r.Complete(false)

		return
	}
	if verdict.Name != "" {
		l.report(verdict)
	}
	go l.spliceTCP(r, flow, epoch)
}

func (l *Link) spliceTCP(r *tcp.ForwarderRequest, flow Flow, epoch uint64) {
	defer l.release()
	host, err := l.stack.dial(l.ctx, "tcp", flow.Destination.String())
	if err != nil {
		// A destination the host cannot reach resets the guest, the same answer a refused connect gives on Linux.
		r.Complete(true)

		return
	}
	var wq waiter.Queue
	ep, tcpErr := r.CreateEndpoint(&wq)
	if tcpErr != nil {
		l.fail(errors.Join(fmt.Errorf("accept the guest side of %s: %s", flow.Destination, tcpErr), host.Close()))
		r.Complete(true)

		return
	}
	r.Complete(false)
	guest := gonet.NewTCPConn(&wq, ep)
	p := l.track(flow, epoch, guest, host)
	if p == nil {
		return
	}
	defer l.untrack(p)

	var wg sync.WaitGroup
	copyErrs := make([]error, 2)
	half := func(i int, dst, src net.Conn) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		copyErrs[i] = quietOr(err)
		// A half-close carries one side's end to the other, so a request whose writer is done still gets its answer.
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			copyErrs[i] = errors.Join(copyErrs[i], quietOr(cw.CloseWrite()))
		}
	}
	wg.Add(2)
	go half(0, host, guest)
	go half(1, guest, host)
	wg.Wait()
	l.fail(errors.Join(copyErrs[0], copyErrs[1], closeQuietly(guest), closeQuietly(host)))
}

// forwardUDP rules on the first datagram of a flow; it takes a refused packet too, so the guest gets no ICMP to learn from unless the verdict rejects.
func (s *Stack) forwardUDP(r *udp.ForwarderRequest) bool {
	flow := flowOf(r.ID(), "udp")
	l := s.linkOf(flow.Guest)
	if l == nil {
		return false
	}
	epoch := l.rechecked()
	if verdict, ok := s.rule(flow); !ok {
		l.report(verdict)

		return !verdict.Rejected
	}
	if !l.admit() {
		l.report(flow.drop(RuleLimit))

		return true
	}
	var wq waiter.Queue
	ep, tcpErr := r.CreateEndpoint(&wq)
	if tcpErr != nil {
		l.release()
		l.fail(fmt.Errorf("accept the guest side of udp %s: %s", flow.Destination, tcpErr))

		return true
	}
	go l.spliceUDP(gonet.NewUDPConn(&wq, ep), flow, epoch)

	return true
}

func (l *Link) spliceUDP(guest net.Conn, flow Flow, epoch uint64) {
	defer l.release()
	host, err := l.stack.dial(l.ctx, "udp", flow.Destination.String())
	if err != nil {
		l.fail(errors.Join(fmt.Errorf("dial udp %s: %w", flow.Destination, err), guest.Close()))

		return
	}
	p := l.track(flow, epoch, guest, host)
	if p == nil {
		return
	}
	defer l.untrack(p)

	var wg sync.WaitGroup
	copyErrs := make([]error, 2)
	half := func(i int, dst, src net.Conn) {
		defer wg.Done()
		copyErrs[i] = datagrams(dst, src)
		// The first side to end takes the other with it, which is what turns one idle deadline into the end of the flow.
		copyErrs[i] = errors.Join(copyErrs[i], closeQuietly(src), closeQuietly(dst))
	}
	wg.Add(2)
	go half(0, host, guest)
	go half(1, guest, host)
	wg.Wait()
	l.fail(errors.Join(copyErrs[0], copyErrs[1]))
}

// datagrams moves one datagram at a time until the source goes idle or either side ends.
func datagrams(dst, src net.Conn) error {
	buf := make([]byte, datagramMax)
	for {
		if err := src.SetReadDeadline(time.Now().Add(udpIdle)); err != nil {
			return quietOr(err)
		}
		n, err := src.Read(buf)
		if err != nil {
			return quietOr(err)
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return quietOr(err)
		}
	}
}

// quietOr keeps the errors a closed or idle flow does not produce.
func quietOr(err error) error {
	if quiet(err) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return nil
	}

	return err
}

// closeQuietly is the second Close of a flow's side, which the first half already ended.
func closeQuietly(c io.Closer) error {
	return quietOr(c.Close())
}

// admit takes one of the link's flows and one of the stack's for a flow's whole life; a link with none left, or a stack with none, refuses it.
func (l *Link) admit() bool {
	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()
	if l.closing || l.active >= maxLinkFlows || l.stack.active >= maxStackFlows {
		return false
	}
	l.active++
	l.stack.active++

	return true
}

// release gives back what admit took, once the splice is over.
func (l *Link) release() {
	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()
	l.active--
	l.stack.active--
}

// track keeps a connection's two sides for the link's close and Recheck, and answers nil for one it ended instead:
// a link already closing takes none, and a flow ruled on before a Recheck it missed is ruled on again first.
func (l *Link) track(flow Flow, epoch uint64, conns ...io.Closer) *pair {
	for {
		l.stack.mu.Lock()
		if l.closing {
			for _, c := range conns {
				l.flowErr = errors.Join(l.flowErr, closeQuietly(c))
			}
			l.stack.mu.Unlock()

			return nil
		}
		if epoch == l.rechecks {
			p := &pair{flow: flow, conns: conns}
			l.flows[p] = struct{}{}
			l.splices.Add(1)
			l.stack.mu.Unlock()

			return p
		}
		// The judge runs outside the lock, so the rule is taken again for any Recheck that lands meanwhile.
		epoch = l.rechecks
		l.stack.mu.Unlock()
		if drop, ok := l.stack.rule(flow); !ok {
			l.end(drop, conns)

			return nil
		}
	}
}

func (l *Link) untrack(p *pair) {
	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()
	delete(l.flows, p)
	l.splices.Done()
}

// fail keeps the first fault of a flow while the link lives; what ends when the link does is the close, not a fault.
func (l *Link) fail(err error) {
	if err == nil || l.ctx.Err() != nil {
		return
	}
	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()
	if l.flowErr == nil {
		l.flowErr = err
	}
}

// closeFlows ends every flow the link still carries and waits for their splices, so nothing of the link runs on after its close.
func (l *Link) closeFlows() error {
	l.stack.mu.Lock()
	l.closing = true
	conns := make([]io.Closer, 0, 2*len(l.flows))
	for p := range l.flows {
		conns = append(conns, p.conns...)
	}
	l.stack.mu.Unlock()

	var err error
	for _, c := range conns {
		err = errors.Join(err, closeQuietly(c))
	}
	l.splices.Wait()

	return err
}
