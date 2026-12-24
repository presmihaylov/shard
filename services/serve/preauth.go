package serve

import (
	"fmt"
	"math"
	"net"
	"net/netip"
	"sync"
	"syscall"
)

const (
	// preAuthPerSource bounds the connections one source holds with no valid token yet, so one flood cannot spend every fd of the front.
	preAuthPerSource = 32
	// preAuthLocal is the pool of loopback peers, a full share for 127.0.0.1 and for ::1, so remote clients never fill it.
	preAuthLocal = 2 * preAuthPerSource
	// preAuthReserve keeps fds for the listener, the logs and the dials past the held connections.
	preAuthReserve = 64
)

// preAuthTotal caps every connection with no valid token yet at what the fd limit can carry, so the cap never locks out more clients than the limit would (SHARD-372).
func preAuthTotal() (int, error) {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		return 0, fmt.Errorf("read the fd limit: %w", err)
	}

	return preAuthTotalFor(limit.Cur), nil
}

// preAuthTotalFor halves the fds past the reserve, since a held connection costs two once it dials the daemon socket.
func preAuthTotalFor(soft uint64) int {
	if soft < preAuthReserve+2*preAuthPerSource {
		return preAuthPerSource
	}

	total := (soft - preAuthReserve) / 2
	if total > math.MaxInt {
		return math.MaxInt
	}

	return int(total)
}

// pool counts the held connections of one kind of peer against its own limit.
type pool struct {
	limit int
	held  int
}

// preAuth counts the connections that show no valid token yet, per source and in two pools: loopback peers and every other.
type preAuth struct {
	perSource int

	mu      sync.Mutex
	remote  pool
	local   pool
	sources map[netip.Addr]int
}

// preAuthPools splits the total cap between the remote pool and the loopback one.
func preAuthPools(total int) (int, int) {
	local := min(preAuthLocal, total/2)

	return total - local, local
}

func newPreAuth(remote, local, perSource int) *preAuth {
	return &preAuth{perSource: perSource, remote: pool{limit: remote}, local: pool{limit: local}, sources: map[netip.Addr]int{}}
}

// poolOf is the pool a client's connections count against.
func (p *preAuth) poolOf(client netip.Addr) *pool {
	if client.IsLoopback() {
		return &p.local
	}

	return &p.remote
}

// limits names the caps a refusal of client hit, for its log line.
func (p *preAuth) limits(client netip.Addr) string {
	kind := "remote"
	if client.IsLoopback() {
		kind = "loopback"
	}

	return fmt.Sprintf("%d per source and %d for every %s peer together", p.perSource, p.poolOf(client).limit, kind)
}

// enter takes a slot for a connection from source, or answers false when its pool or its source is full.
func (p *preAuth) enter(source netip.Addr) (*slot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.take(source) {
		return nil, false
	}

	return &slot{gate: p, source: source, held: true}, true
}

// enterPending takes a place in the remote pool for a trusted proxy's connection, whose client its PROXY header names later.
func (p *preAuth) enterPending() (*slot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.remote.held >= p.remote.limit {
		return nil, false
	}
	p.remote.held++

	return &slot{gate: p, pending: true, held: true}, true
}

func (p *preAuth) take(source netip.Addr) bool {
	in, key := p.poolOf(source), bucketOf(source)
	if in.held >= in.limit || p.sources[key] >= p.perSource {
		return false
	}
	in.held++
	p.sources[key]++

	return true
}

func (p *preAuth) give(source netip.Addr) {
	key := bucketOf(source)
	p.poolOf(source).held--
	p.sources[key]--
	if p.sources[key] == 0 {
		delete(p.sources, key)
	}
}

// slot is one connection's hold on the cap. Only the goroutine that serves the connection uses it.
type slot struct {
	gate   *preAuth
	source netip.Addr
	// pending holds a place in the remote pool for a trusted proxy's connection whose header has not named the client yet.
	pending bool
	held    bool
}

// settle moves a pending slot onto the client its header named, or frees it and answers false when that client is past its cap.
func (s *slot) settle(client netip.Addr) bool {
	p := s.gate
	p.mu.Lock()
	defer p.mu.Unlock()

	p.remote.held--
	s.pending, s.source = false, client
	s.held = p.take(client)

	return s.held
}

// free gives the slot back, once however often it is called.
func (s *slot) free() {
	p := s.gate
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.held {
		return
	}
	s.held = false

	if s.pending {
		p.remote.held--

		return
	}
	p.give(s.source)
}

// bucketOf is the key of source's share: an IPv6 client counts by its /64, which one host commonly holds whole.
func bucketOf(source netip.Addr) netip.Addr {
	if !source.Is6() || source.IsLoopback() {
		return source
	}

	return netip.PrefixFrom(source, 64).Masked().Addr()
}

// sourceOf is the address a connection came from; one the front cannot read shares the bucket of the invalid address.
func sourceOf(remote net.Addr) netip.Addr {
	source, err := netip.ParseAddrPort(remote.String())
	if err != nil {
		return netip.Addr{}
	}

	return source.Addr().Unmap()
}
