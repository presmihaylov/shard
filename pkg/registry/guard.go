package registry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The guarded dialer keeps the timeouts remote.DefaultTransport's dialer sets.
const (
	dialTimeout = 30 * time.Second
	keepAlive   = 30 * time.Second
)

type guardKey struct{}

// WithGuard marks the pulls under ctx as a remote caller's, so no connection they make reaches a private address the operator did not open.
func WithGuard(ctx context.Context) context.Context {
	return context.WithValue(ctx, guardKey{}, true)
}

// Guarded reports whether WithGuard marked ctx.
func Guarded(ctx context.Context) bool {
	guarded, _ := ctx.Value(guardKey{}).(bool)

	return guarded
}

// WithPrivateRegistries lets a guarded pull reach these hosts on a private address: host:port opens that port, a bare host every port.
func WithPrivateRegistries(hosts ...string) Option {
	return func(s *Store) {
		for _, host := range hosts {
			s.private[hostKey(host)] = true
		}
	}
}

// hostKey is a host as the dial compares it: lower case, and an IPv6 literal bracketed only when a port follows.
func hostKey(host string) string {
	if name, port, err := net.SplitHostPort(host); err == nil {
		return net.JoinHostPort(strings.ToLower(name), port)
	}

	return strings.ToLower(strings.Trim(host, "[]"))
}

// guard is next with a dialer that refuses a private address, on every connection: the registry, its token realm, a redirect, a blob host.
func guard(next http.RoundTripper, private map[string]bool) http.RoundTripper {
	base, ok := next.(*http.Transport)
	if !ok {
		return unguardable{}
	}

	// A transport of its own, so no connection a local pull left idle serves a guarded one.
	rt := base.Clone()
	rt.DialContext = guardedDial(private)

	return rt
}

func guardedDial(private map[string]bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("split the address %s: %w", addr, err)
		}

		dialer := net.Dialer{Timeout: dialTimeout, KeepAlive: keepAlive}
		if !private[hostKey(addr)] && !private[hostKey(host)] {
			// Control sees the address the socket connects to after DNS, so a name that resolves, or rebinds, to a private one is caught.
			dialer.Control = func(_, address string, _ syscall.RawConn) error { return refusePrivate(host, address) }
		}

		return dialer.DialContext(ctx, network, addr) //nolint:wrapcheck // the transport wraps a dial error itself, and errors.As must still reach the refusal
	}
}

func refusePrivate(host, address string) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("parse the address %s dialled for %s: %w", address, host, err)
	}
	if isPrivate(addrPort.Addr()) {
		return &PrivateAddressError{Host: host, Addr: addrPort.Addr()}
	}

	return nil
}

var (
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	sharedSpace = netip.MustParsePrefix("100.64.0.0/10")
	nat64       = netip.MustParsePrefix("64:ff9b::/96")
)

// isPrivate reports an address no public registry has; an IPv4 address mapped or translated into IPv6 is judged as itself.
func isPrivate(addr netip.Addr) bool {
	addr = addr.WithZone("").Unmap()
	if nat64.Contains(addr) {
		addr = netip.AddrFrom4([4]byte(addr.AsSlice()[12:]))
	}

	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() ||
		thisNetwork.Contains(addr) || sharedSpace.Contains(addr)
}

// PrivateAddressError is a guarded pull that met a private address. Error names the address for the daemon log; Public leaves it out.
type PrivateAddressError struct {
	Host string
	Addr netip.Addr
}

func (e *PrivateAddressError) Error() string {
	return fmt.Sprintf("refusing %s at the private address %s: start shard daemon with --private-registry %s to allow it", e.Host, e.Addr, e.Host)
}

// Public keeps the address out, so a remote caller cannot map the host's network with names.
func (e *PrivateAddressError) Public() string {
	return fmt.Sprintf("refusing %s, which is on a private address: start shard daemon with --private-registry %s to allow it", e.Host, e.Host)
}

// unguardable stands in for a transport the guard cannot wrap, and refuses a guarded pull rather than run it unguarded.
type unguardable struct{}

func (unguardable) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errUnguardable
}

var errUnguardable = errors.New("the registry transport cannot refuse private addresses, so it serves no remote pull")

// dockerHub is every name Docker Hub answers to; RegistryHost folds them into docker.io, so an allow list names it once.
var dockerHub = []string{"docker.io", "index.docker.io", "registry-1.docker.io"}

// RegistryHost names the registry ref pulls from, the way NormalRegistry writes it.
func RegistryHost(ref string) (string, error) {
	parsed, err := parseRef(ref)
	if err != nil {
		return "", err
	}

	return NormalRegistry(parsed.Context().RegistryStr()), nil
}

// NormalRegistry is a registry host in lower case, with Docker Hub's aliases folded into docker.io.
func NormalRegistry(host string) string {
	host = strings.ToLower(host)
	if slices.Contains(dockerHub, host) {
		return "docker.io"
	}

	return host
}
