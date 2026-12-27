package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

const (
	// lookupTimeout is each nameserver's budget alone, as the sandboxes' resolver gives each upstream, so a silent one never spends the next one's.
	lookupTimeout = 2 * time.Second
	// lookupRounds asks a lone nameserver again after a lost packet, and bounds a lookup nobody answers.
	lookupRounds = 2
)

// nameserverResolver asks the nameservers in order until one answers. That a name does not exist is an answer too.
type nameserverResolver struct {
	nameservers []netip.AddrPort
	timeout     time.Duration
}

// ResolveThrough resolves through the nameservers alone, and not through whatever the host resolves through.
func ResolveThrough(nameservers []netip.AddrPort) Resolver {
	return nameserverResolver{nameservers: nameservers, timeout: lookupTimeout}
}

func (r nameserverResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	var errs []error
	for range lookupRounds {
		for _, nameserver := range r.nameservers {
			addrs, err := r.ask(ctx, nameserver, network, host)
			if err == nil {
				return addrs, nil
			}
			if missing, ok := errors.AsType[*net.DNSError](err); ok && missing.IsNotFound {
				return nil, err
			}
			errs = append(errs, fmt.Errorf("%s: %w", nameserver.Addr(), err))
			if ctx.Err() != nil {
				return nil, errors.Join(errs...)
			}
		}
	}

	return nil, fmt.Errorf("no nameserver answered: %w", errors.Join(errs...))
}

func (r nameserverResolver) ask(ctx context.Context, nameserver netip.AddrPort, network, host string) ([]netip.Addr, error) {
	budget, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	// Go's resolver names a server of the host's own resolv.conf here, so every dial goes to this nameserver instead.
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer

		conn, err := dialer.DialContext(ctx, network, nameserver.String())
		if err != nil {
			return nil, err
		}
		// The resolver returns when the budget ends, but its lookup goes on in the background and would hold the socket for seconds more.
		context.AfterFunc(budget, func() { _ = conn.Close() })

		return conn, nil
	}}

	return resolver.LookupNetIP(budget, network, host)
}
