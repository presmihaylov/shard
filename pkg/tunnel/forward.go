package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Port is where on the gateway a connection to a VPN's addresses is turned.
	Port = 30023
	// MaxSourceConns is one sandbox's share of the open connections.
	MaxSourceConns = 256
	dialTimeout    = 15 * time.Second
	// openingWait is how long a connection waits for a tunnel that just opened, and maxSourceWaits how many of one sandbox do.
	openingWait    = 5 * time.Second
	maxSourceWaits = 64
	// halfOpen bounds how long one direction stays open and silent once the other ended, as a peer that is gone never ends its own.
	halfOpen = 5 * time.Minute
)

// Route is where one connection goes, and who was let through.
type Route struct {
	Source      netip.Addr
	Destination netip.AddrPort
	// Owner is the sandbox at Source, as its address may pass to another one.
	Owner string
	VPN   string
	// Names is what the owner resolved Destination from when it connected, as an answer runs out long before a connection does.
	Names  []string
	Tunnel Tunnel
}

// Director decides what goes through which tunnel.
type Director interface {
	// Route finds the tunnel for a new connection and logs the decision; an error is a no.
	Route(ctx context.Context, source netip.Addr, destination netip.AddrPort) (Route, error)
	// Allowed says whether an open connection may stay; an error is a no.
	Allowed(ctx context.Context, route Route) (bool, error)
	// Failed records that the tunnel could not reach the destination of an allowed connection.
	Failed(ctx context.Context, route Route, cause error) error
}

// Forwarder carries the connections turned to it through the tunnels.
type Forwarder struct {
	director Director
	log      *log.Logger

	mu   sync.Mutex
	open map[*carried]struct{}
	// waits counts what waits for a tunnel, by its owner.
	waits map[string]int
	conns sync.WaitGroup
}

type carried struct {
	route  Route
	cancel context.CancelFunc
}

func NewForwarder(director Director, logger *log.Logger) *Forwarder {
	return &Forwarder{director: director, log: logger, open: map[*carried]struct{}{}, waits: map[string]int{}}
}

// Serve takes connections whose local address is what the guest dialed, until ctx ends.
func (f *Forwarder) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer f.conns.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { f.ignore(ln.Close()) })
	defer stop()
	for {
		conn, err := ln.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("accept a connection for a VPN: %w", err)
		}
		f.conns.Go(func() { f.carry(ctx, conn) })
	}
}

func (f *Forwarder) carry(ctx context.Context, guest net.Conn) {
	// A reset tells the guest it was cut; a plain close would read as the server's own goodbye.
	defer func() { f.ignore(reset(guest)) }()
	source, err := netip.ParseAddrPort(guest.RemoteAddr().String())
	if err != nil {
		f.log.Printf("vpn: read the source of a connection: %v", err)

		return
	}
	destination, err := netip.ParseAddrPort(guest.LocalAddr().String())
	if err != nil {
		f.log.Printf("vpn: read the destination of a connection: %v", err)

		return
	}
	route, err := f.director.Route(ctx, source.Addr(), destination)
	if err != nil {
		f.report(err)

		return
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := &carried{route: route, cancel: cancel}
	f.mu.Lock()
	f.open[c] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.open, c)
		f.mu.Unlock()
	}()
	// A change that landed between the decision and the line above rechecked every connection but this one.
	if !f.stays(ctx, c) {
		return
	}

	if err := f.ready(ctx, c); err != nil {
		if ctx.Err() == nil {
			f.report(f.director.Failed(ctx, route, err))
		}

		return
	}

	dialCtx, done := context.WithTimeout(ctx, dialTimeout)
	defer done()
	far, err := route.Tunnel.Dial(dialCtx, "tcp", destination.String())
	if err != nil {
		if ctx.Err() == nil {
			f.report(f.director.Failed(ctx, route, err))
		}

		return
	}
	stop := context.AfterFunc(ctx, func() { f.ignore(errors.Join(reset(guest), reset(far))) })
	defer stop()
	if f.splice(guest, far) {
		f.ignore(guest.Close())
	}
	f.ignore(far.Close())
}

// ready waits a little for a tunnel that just opened. The rules are asked again all along and once more after it, as a sandbox that stops tells no one.
func (f *Forwarder) ready(ctx context.Context, c *carried) error {
	status := c.route.Tunnel.Status()
	if status.Opening {
		if !f.queue(c.route.Owner) {
			return errors.New("too many connections of this sandbox wait for the VPN already")
		}
		defer f.unqueue(c.route.Owner)
		status = Ready(ctx, c.route.Tunnel, openingWait, func() bool { return f.stays(ctx, c) })
		if !f.stays(ctx, c) {
			return errors.New("the sandbox may not use the VPN anymore")
		}
	}
	if !status.Up() {
		return errors.New("the VPN is not up: " + status.Reason)
	}

	return nil
}

func (f *Forwarder) queue(owner string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waits[owner] >= maxSourceWaits {
		return false
	}
	f.waits[owner]++

	return true
}

func (f *Forwarder) unqueue(owner string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waits[owner]--
	if f.waits[owner] == 0 {
		delete(f.waits, owner)
	}
}

// Refusal is a no the director has logged already.
type Refusal struct{ Reason string }

func (e *Refusal) Error() string { return e.Reason }

func (f *Forwarder) report(err error) {
	if _, refused := errors.AsType[*Refusal](err); err == nil || refused {
		return
	}
	f.log.Printf("vpn: %v", err)
}

// ignore drops the error of closing a connection that is closed already, and logs any other.
func (f *Forwarder) ignore(err error) {
	if err != nil && !errors.Is(err, net.ErrClosed) {
		f.log.Printf("vpn: close a connection: %v", err)
	}
}

// Recheck ends every open connection the rules no longer allow.
func (f *Forwarder) Recheck(ctx context.Context) {
	f.mu.Lock()
	open := make([]*carried, 0, len(f.open))
	for c := range f.open {
		open = append(open, c)
	}
	f.mu.Unlock()
	for _, c := range open {
		f.stays(ctx, c)
	}
}

func (f *Forwarder) stays(ctx context.Context, c *carried) bool {
	allowed, err := f.director.Allowed(ctx, c.route)
	if err != nil {
		f.log.Printf("vpn: judge an open connection of sandbox %s again: %v", c.route.Owner, err)
	}
	if err != nil || !allowed {
		c.cancel()

		return false
	}

	return true
}

// splice copies both ways until both ends are done, and says whether they ended by themselves.
func (f *Forwarder) splice(guest, far net.Conn) bool {
	ends := make(chan error, 2)
	var ended atomic.Bool
	half := func(dst, src net.Conn) {
		_, err := io.Copy(dst, lastHalf{Conn: src, other: &ended})
		ended.Store(true)
		if err == nil {
			err = closeWrite(dst)
		}
		// The other direction may be in a read that began before this one ended.
		if err == nil {
			err = dst.SetReadDeadline(time.Now().Add(halfOpen))
		}
		if err != nil {
			err = errors.Join(err, reset(dst), reset(src))
		}
		ends <- err
	}
	go half(far, guest)
	go half(guest, far)

	return errors.Join(<-ends, <-ends) == nil
}

// lastHalf reads under a bound once the other direction ended.
type lastHalf struct {
	net.Conn
	other *atomic.Bool
}

func (c lastHalf) Read(b []byte) (int, error) {
	if c.other.Load() {
		if err := c.SetReadDeadline(time.Now().Add(halfOpen)); err != nil {
			return 0, err
		}
	}

	return c.Conn.Read(b)
}

type wrapped interface{ NetConn() net.Conn }

func inner(c net.Conn) net.Conn {
	if w, ok := c.(wrapped); ok {
		return w.NetConn()
	}

	return c
}

func closeWrite(c net.Conn) error {
	if half, ok := inner(c).(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}

	return nil
}

// reset closes a connection so that its peer sees an error, where the connection can.
func reset(c net.Conn) error {
	if tcp, ok := inner(c).(*net.TCPConn); ok {
		if err := tcp.SetLinger(0); err != nil && !errors.Is(err, net.ErrClosed) {
			return errors.Join(err, c.Close())
		}
	}

	return c.Close()
}
