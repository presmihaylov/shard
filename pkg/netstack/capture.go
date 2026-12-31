package netstack

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// Captured hands on the flows Config.Captured picked, each with the address the guest dialed as its local one.
func (s *Stack) Captured() net.Listener {
	return &captures{stack: s, done: make(chan struct{})}
}

type captures struct {
	stack *Stack
	once  sync.Once
	done  chan struct{}
}

func (c *captures) Accept() (net.Conn, error) {
	select {
	case conn := <-c.stack.captured:
		return conn, nil
	case <-c.done:
		return nil, net.ErrClosed
	}
}

func (c *captures) Close() error {
	c.once.Do(func() { close(c.done) })

	return nil
}

func (c *captures) Addr() net.Addr { return &net.TCPAddr{IP: c.stack.cfg.Address.AsSlice()} }

// capture takes the guest's side of a flow and waits for the listener with it; the flow spends the guest's share like a forwarded one.
func (l *Link) capture(r *tcp.ForwarderRequest, flow Flow) {
	if !l.admit() {
		l.report(flow.drop(RuleLimit))
		r.Complete(false)

		return
	}
	// The request answers nothing once it is complete.
	source := net.TCPAddrFromAddrPort(netip.AddrPortFrom(flow.Guest, r.ID().RemotePort))
	var wq waiter.Queue
	ep, tcpErr := r.CreateEndpoint(&wq)
	if tcpErr != nil {
		l.release()
		// A guest that gave up on its own SYN is no fault of the link.
		if _, gone := tcpErr.(*tcpip.ErrConnectionReset); !gone {
			l.fail(fmt.Errorf("accept the guest side of %s: %s", flow.Destination, tcpErr))
		}
		r.Complete(true)

		return
	}
	r.Complete(false)

	conn := &admitted{Conn: gonet.NewTCPConn(&wq, ep), local: net.TCPAddrFromAddrPort(flow.Destination), remote: source}
	p := &pair{flow: flow, conns: []io.Closer{conn}, captured: true}
	conn.release = sync.OnceFunc(func() {
		l.untrack(p)
		l.release()
	})
	if !l.hold(p) {
		l.release()
		l.fail(closeQuietly(conn.Conn))

		return
	}
	go func() {
		select {
		case l.stack.captured <- conn:
		case <-l.ctx.Done():
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				l.fail(err)
			}
		}
	}()
}

// hold keeps a captured flow for the link's close, and refuses it once that began.
func (l *Link) hold(p *pair) bool {
	l.stack.mu.Lock()
	defer l.stack.mu.Unlock()
	if l.closing {
		return false
	}
	l.flows[p] = struct{}{}
	l.splices.Add(1)

	return true
}
