package sshd

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"time"
)

const (
	// maxSandboxInbound and maxInbound cap the wire bytes clients sent that nothing in the daemon has read yet.
	maxSandboxInbound = 64 << 20
	maxInbound        = 128 << 20

	// inboundStep is how far a connection's count moves before the caps are checked again.
	inboundStep = 64 << 10
	// packetCost is the least an ssh packet costs on the wire beyond its payload.
	packetCost = 32
	// settled is how long a byte takes at most from the wire to the consumer waiting for it.
	settled = 100 * time.Millisecond
)

// inbound counts what every connection holds unread, since the library's windows bound the payload and not the packets around it.
type inbound struct {
	perSandbox, most int64

	mu    sync.Mutex
	conns map[*intake]int64
}

func newInbound(perSandbox, most int64) *inbound {
	return &inbound{perSandbox: perSandbox, most: most, conns: map[*intake]int64{}}
}

// track counts what conn reads for sandbox until forget; end closes the connection when a cap makes it the one to go.
func (b *inbound) track(conn net.Conn, sandbox string, end func(error)) *intake {
	in := &intake{Conn: conn, sandbox: sandbox, budget: b, end: end, consumers: map[*consumer]struct{}{}}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.conns[in] = 0

	return in
}

func (b *inbound) forget(in *intake) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.conns, in)
}

// update records what in holds, and ends connections until no cap is passed.
func (b *inbound) update(in *intake, held int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, tracked := b.conns[in]; !tracked {
		return
	}
	b.conns[in] = held
	if sandbox, _ := b.over(); sandbox == "" {
		return
	}

	// A quiet connection reports nothing, so its count may be older than what it read since.
	now := time.Now()
	for other := range b.conns {
		b.conns[other] = other.held(now)
	}
	for {
		sandbox, limit := b.over()
		if sandbox == "" {
			return
		}
		largest := b.largest(sandbox)
		held := b.conns[largest]
		delete(b.conns, largest)
		largest.end(&heldError{sandbox: sandbox, held: held, limit: limit})
	}
}

// over names the sandbox that must give memory back and the cap it or the daemon passed, or no sandbox.
func (b *inbound) over() (sandbox string, limit int64) {
	sandboxes := map[string]int64{}
	var all, most int64
	for in, held := range b.conns {
		all += held
		sandboxes[in.sandbox] += held
	}
	for name, held := range sandboxes {
		if held > most {
			sandbox, most = name, held
		}
	}
	if most > b.perSandbox {
		return sandbox, b.perSandbox
	}
	if all > b.most {
		return sandbox, b.most
	}

	return "", 0
}

func (b *inbound) largest(sandbox string) *intake {
	of := slices.DeleteFunc(slices.Collect(maps.Keys(b.conns)), func(in *intake) bool { return in.sandbox != sandbox })

	return slices.MaxFunc(of, func(x, y *intake) int { return cmp.Compare(b.conns[x], b.conns[y]) })
}

// heldError is why the daemon closed a connection: its client sent more than anything in the sandbox read.
type heldError struct {
	sandbox     string
	held, limit int64
}

func (e *heldError) Error() string {
	return fmt.Sprintf("closed the ssh connection into sandbox %s that held %d MiB of input nothing read, since at most %d MiB may wait at once", e.sandbox, e.held>>20, e.limit>>20)
}

// intake is one connection's reads. What it holds is every wire byte past base, less what its consumers took since.
type intake struct {
	net.Conn
	sandbox string
	budget  *inbound
	end     func(error)

	mu sync.Mutex
	// wire is how many bytes came so far, and base a position before which every byte was consumed.
	wire, base, taken int64
	reported          int64
	consumers         map[*consumer]struct{}
	// marks are the last two times the wire position was noted, at least settled apart.
	marks    [2]mark
	lastRead time.Time
}

type mark struct {
	at   time.Time
	wire int64
}

// consumer is one loop that takes what the client sent: a channel's data, its requests or the connection's own.
type consumer struct {
	in *intake
	// clean is a wire position before which this consumer has nothing left to take.
	clean   int64
	waiting bool
	since   time.Time
}

func (in *intake) Read(p []byte) (int, error) {
	n, err := in.Conn.Read(p)
	now := time.Now()

	in.mu.Lock()
	if now.Sub(in.marks[1].at) >= settled {
		in.marks[0], in.marks[1] = in.marks[1], mark{at: now, wire: in.wire}
	}
	in.wire += int64(n)
	in.lastRead = now
	held := in.settle(now)
	moved := held-in.reported >= inboundStep || in.reported-held >= inboundStep
	if moved {
		in.reported = held
	}
	in.mu.Unlock()
	if moved {
		in.budget.update(in, held)
	}

	return n, err
}

func (in *intake) held(now time.Time) int64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.reported = in.settle(now)

	return in.reported
}

// settle moves base up to where every consumer is clean, and answers what the connection still holds.
func (in *intake) settle(now time.Time) int64 {
	base := in.wire
	for c := range in.consumers {
		// A consumer still waiting since before a mark was sent nothing before it.
		if c.waiting && c.since.Before(in.marks[0].at) {
			c.clean = max(c.clean, in.marks[0].wire)
		}
		if c.waiting && now.Sub(c.since) >= settled && now.Sub(in.lastRead) >= settled {
			c.clean = in.wire
		}
		base = min(base, c.clean)
	}
	// With no consumer yet the handshake holds everything.
	if len(in.consumers) > 0 && base > in.base+in.taken {
		in.base, in.taken = base, 0
	}

	return max(0, in.wire-in.base-in.taken)
}

// consume registers a consumer, which must happen before the client can send it anything.
func (in *intake) consume() *consumer {
	in.mu.Lock()
	defer in.mu.Unlock()
	c := &consumer{in: in, clean: in.wire}
	in.consumers[c] = struct{}{}

	return c
}

func (c *consumer) stop() {
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	delete(c.in.consumers, c)
}

// wait notes that the consumer is about to block for more, and answers the wire position at that time.
func (c *consumer) wait() int64 {
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	c.waiting, c.since = true, time.Now()

	return c.in.wire
}

// took credits n bytes of payload; emptied says nothing sent before the wire position from is left for this consumer.
func (c *consumer) took(n int, emptied bool, from int64) {
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	c.waiting = false
	c.in.taken += int64(n)
	if !emptied {
		return
	}
	c.clean = max(c.clean, from)
	// An emptying read took the end of a packet no other read ends.
	if n > 0 {
		c.in.taken += packetCost
	}
}

// each runs handle on everything that arrives on items, whose size answers the payload each one carried.
func each[T any](c *consumer, items <-chan T, size func(T) int, handle func(T)) {
	defer c.stop()
	for {
		c.wait()
		item, open := <-items
		if !open {
			return
		}
		// Its payload counts until it is handled.
		c.took(0, false, 0)
		handle(item)
		c.took(size(item)+packetCost, false, 0)
	}
}

// streams are the three things a client sends on a channel, each with its consumer.
type streams struct {
	requests, data, stderr *consumer
	// closed says the client closed the channel, so nothing more comes on it.
	closed chan struct{}
}

func (c *connection) streamsOf() *streams {
	return &streams{requests: c.in.consume(), data: c.in.consume(), stderr: c.in.consume(), closed: make(chan struct{})}
}

func (s *streams) stop() {
	s.requests.stop()
	s.data.stop()
	s.stderr.stop()
}

// drainPause is how often an ended stream is read again, since a client may send past its own EOF.
const drainPause = time.Second

// drain throws away what the client still sends on r until it closes the channel.
func (c *connection) drain(r counted, closed <-chan struct{}) {
	for {
		if _, err := io.Copy(io.Discard, r); err != nil && !gone(err) {
			c.srv.report(fmt.Sprintf("ssh: sandbox %s: drain a channel: %v", c.opts.Sandbox, err))
		}
		select {
		case <-closed:
			return
		case <-time.After(drainPause):
		}
	}
}

// counted is one data stream of a channel whose reads the connection's intake counts.
type counted struct {
	io.Reader
	consumer *consumer
}

func (r counted) Read(p []byte) (int, error) {
	from := r.consumer.wait()
	n, err := r.Reader.Read(p)
	r.consumer.took(n, n < len(p), from)

	return n, err
}
