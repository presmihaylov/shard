package linkfwd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"github.com/presmihaylov/shard/pkg/splice"
	"github.com/presmihaylov/shard/services/sandbox"
)

// acceptBackoff spaces the accepts after one the host refused, as for a full fd table, so the loop does not spin.
const acceptBackoff = 100 * time.Millisecond

// Serve carries every connection l accepts, which the host rules dnat'd from a link address, until ctx ends; it then ends every flow and waits out its carriers and ssh sessions.
func (f *Forwarder) Serve(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	var carriers sync.WaitGroup
	var shut failures
	err := f.accept(ctx, l, &carriers, &shut)
	cancel()
	carriers.Wait()
	f.sessions.Wait()

	return errors.Join(err, shut.joined())
}

func (f *Forwarder) accept(ctx context.Context, l net.Listener, carriers *sync.WaitGroup, shut *failures) (err error) {
	closed := closeAtEnd(ctx, "the link listener", l)
	defer func() { err = errors.Join(err, closed()) }()

	for {
		conn, err := l.Accept()
		if err != nil && ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("the link listener closed: %w", err)
		}
		if err != nil {
			f.report(fmt.Sprintf("link: accept: %v", err))
			time.Sleep(acceptBackoff)

			continue
		}
		carriers.Go(func() { shut.add(f.carry(ctx, conn)) })
	}
}

// carry reaches the target for one guest connection, where a refusal is a reset since the handshake is done; it answers only its failed closes at shutdown.
func (f *Forwarder) carry(ctx context.Context, guest net.Conn) (err error) {
	guestClosed := closeAtEnd(ctx, "the guest end of a link flow", guest)
	defer func() { err = errors.Join(err, guestClosed()) }()

	source, dst, err := f.addresses(guest)
	if err != nil {
		f.report(fmt.Sprintf("link: %v", err))
		f.reset(guest)

		return nil
	}

	host, err := f.Intercept(ctx, source, dst)
	if err != nil {
		f.reset(guest)

		return nil
	}
	// After the guest's half close the splice reads only the target, which closing the guest cannot wake.
	hostClosed := closeAtEnd(ctx, fmt.Sprintf("the target end of a link flow to %s", dst), host)
	defer func() { err = errors.Join(err, hostClosed()) }()

	if err := splice.Conns(guest, host); err != nil {
		f.report(fmt.Sprintf("link: from %s to %s broke: %v", source, dst, err))
	}

	return nil
}

// closeAtEnd closes c once ctx ends; the func it answers stops that close, or waits it out and answers how it failed.
func closeAtEnd(ctx context.Context, what string, c io.Closer) func() error {
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		if err := quiet(c.Close()); err != nil {
			closed <- fmt.Errorf("close %s at shutdown: %w", what, err)

			return
		}
		closed <- nil
	})

	return func() error {
		if stop() {
			return nil
		}

		return <-closed
	}
}

// failures gathers what the carriers' closes at shutdown failed with, for Serve to answer.
type failures struct {
	mu   sync.Mutex
	errs []error
}

// add keeps only a failure, since a carrier ends for every flow the daemon ever carried.
func (s *failures) add(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs = append(s.errs, err)
}

func (s *failures) joined() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return errors.Join(s.errs...)
}

// Intercept is Dial for a caller that answers the guest's refusal itself, so the report gets what else broke.
func (f *Forwarder) Intercept(ctx context.Context, source netip.Addr, dst netip.AddrPort) (net.Conn, error) {
	host, err := f.Dial(ctx, source, dst)
	// A guest that retries until its target is up would fill the log with the ordinary refusals.
	if err != nil && !refused(err) {
		f.report(fmt.Sprintf("link: from %s: %v", source, err))
	}

	return host, err
}

// addresses are the guest that dialed and the link address it dialed, before the dnat.
func (f *Forwarder) addresses(guest net.Conn) (netip.Addr, netip.AddrPort, error) {
	remote, err := netip.ParseAddrPort(guest.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}, netip.AddrPort{}, fmt.Errorf("read the guest address: %w", err)
	}
	dst, err := f.original(guest)
	if err != nil {
		return netip.Addr{}, netip.AddrPort{}, fmt.Errorf("from %s: %w", remote.Addr(), err)
	}

	return remote.Addr().Unmap(), dst, nil
}

// reset closes with an RST, the nearest a completed handshake comes to a refused connect.
func (f *Forwarder) reset(guest net.Conn) {
	if tcp, ok := guest.(*net.TCPConn); ok {
		if err := tcp.SetLinger(0); err != nil {
			f.report(fmt.Sprintf("link: reset a refused connection: %v", err))
		}
	}
	if err := quiet(guest.Close()); err != nil {
		f.report(fmt.Sprintf("link: close a refused connection: %v", err))
	}
}

// refused is what a guest meets when nothing is wrong with the host: no link, a stopped target, or nothing listening.
func refused(err error) bool {
	_, stopped := errors.AsType[*sandbox.StateError](err)

	return stopped || errors.Is(err, ErrNoLink) || errors.Is(err, syscall.ECONNREFUSED)
}
