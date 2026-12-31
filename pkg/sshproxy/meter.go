package sshproxy

import (
	"io"
	"net"
	"sync"
	"time"
)

const (
	// channelWindow is the payload the ssh library takes for one channel before the peer has to wait.
	channelWindow = 2 << 20
	// maxPacket is the most payload the library takes in one packet.
	maxPacket = 32 << 10
	// packetCost is the least a packet of payload adds to the wire, whatever the cipher.
	packetCost = 30
	// sourceSlack is what all connections of one source may hold beyond their channels' windows.
	sourceSlack = 64 << 20
	// copyBuffer is one byte over the largest packet, so a read that waited for a packet never fills it.
	copyBuffer = maxPacket + 1
	// idleAfter is how long a read of a connection that takes nothing in may last before its stream is empty.
	idleAfter = 100 * time.Millisecond
)

// ledger is the slack of one source, which its connections share.
type ledger struct {
	mu    sync.Mutex
	moved *sync.Cond
	left  int64
}

func newLedger(slack int64) *ledger {
	l := &ledger{left: slack}
	l.moved = sync.NewCond(&l.mu)

	return l
}

// meter bounds what a peer makes the daemon hold: the library's window counts payload only, and a packet of one byte costs
// fifty in memory. It stops reading the connection, as a full window would, until the channels have caught up. The keepalive
// ends one that never does.
type meter struct {
	net.Conn

	// ledger guards every field below.
	ledger  *ledger
	closed  bool
	wire    int64
	taken   int64
	claim   int64
	writes  int
	streams map[*stream]struct{}
}

// stream is one direction of a channel, as the relay reads it.
type stream struct {
	meter  *meter
	from   io.Reader
	window int64
	// at is what the connection held when this stream was last seen empty.
	at int64
	// reading says a read is under way, reads which one, and since what the connection held when it first wrote during it.
	reading bool
	reads   int64
	since   *int64
	ended   bool
	// partial says the last read may have left the rest of a packet, whose cost is counted already.
	partial bool
}

func newMeter(c net.Conn, l *ledger) *meter {
	return &meter{Conn: c, ledger: l, streams: map[*stream]struct{}{}}
}

func (m *meter) Read(p []byte) (int, error) {
	if err := m.wait(); err != nil {
		return 0, err
	}
	n, err := m.Conn.Read(p)
	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()
	m.wire += int64(n)

	return n, err
}

// Write is counted, as a stream's read also writes, once it has emptied the stream, and a peer can hold it up there.
func (m *meter) Write(p []byte) (int, error) {
	m.ledger.mu.Lock()
	m.writes++
	for s := range m.streams {
		if s.reading && s.since == nil {
			now := m.wire - m.taken
			s.since = &now
		}
	}
	m.ledger.mu.Unlock()
	n, err := m.Conn.Write(p)
	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()
	m.writes--
	m.settle()

	return n, err
}

func (m *meter) Close() error {
	m.ledger.mu.Lock()
	m.closed = true
	m.settle()
	m.ledger.mu.Unlock()

	return m.Conn.Close()
}

// wait returns once the connection holds no more than it may.
func (m *meter) wait() error {
	m.ledger.mu.Lock()
	fits := m.settle()
	m.ledger.mu.Unlock()
	if fits {
		return nil
	}
	m.emptyEnded()

	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()
	for !m.settle() && !m.closed {
		seen := m.reading()
		tick := time.AfterFunc(idleAfter, m.ledger.moved.Broadcast)
		began := time.Now()
		for !m.settle() && !m.closed && time.Since(began) < idleAfter {
			m.ledger.moved.Wait()
		}
		tick.Stop()
		m.idle(seen)
	}
	if m.closed {
		return net.ErrClosed
	}

	return nil
}

// reading is the reads under way.
func (m *meter) reading() map[*stream]int64 {
	seen := map[*stream]int64{}
	for s := range m.streams {
		if s.reading && m.writes == 0 {
			seen[s] = s.reads
		}
	}

	return seen
}

// idle marks as empty the streams whose read is still the one seen: with nothing coming in, one that had data would be over.
func (m *meter) idle(seen map[*stream]int64) {
	for s, read := range seen {
		if s.reading && s.reads == read && m.writes == 0 {
			s.at, s.since = m.wire-m.taken, nil
		}
	}
}

// settle claims from the ledger what the connection holds beyond its channels' windows, and says whether there was enough.
func (m *meter) settle() bool {
	need := int64(0)
	if !m.closed {
		need = max(0, m.held())
	}
	grant := min(need, m.claim+m.ledger.left)
	freed := grant < m.claim
	m.ledger.left += m.claim - grant
	m.claim = grant
	if freed || grant == need {
		m.ledger.moved.Broadcast()
	}

	return grant == need
}

// held is the most that can wait unread beyond the windows: what came since the longest unread stream was empty, less what was read since.
func (m *meter) held() int64 {
	now := m.wire - m.taken
	low, windows := now, int64(0)
	for s := range m.streams {
		windows += s.window
		low = min(low, s.at)
	}

	return now - low - windows
}

// emptyEnded reads what a peer sent past the end of a stream, which nobody else reads. An ended stream never blocks.
func (m *meter) emptyEnded() {
	m.ledger.mu.Lock()
	var ended []*stream
	for s := range m.streams {
		if s.ended {
			ended = append(ended, s)
		}
	}
	m.ledger.mu.Unlock()
	for _, s := range ended {
		_, _ = io.Copy(io.Discard, s) //nolint:errcheck // an ended channel
	}
}

// mark is what a stream about to open starts from.
func (m *meter) mark() int64 {
	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()

	return m.wire - m.taken
}

func (m *meter) stream(from io.Reader, window, at int64) *stream {
	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()
	s := &stream{meter: m, from: from, window: window, at: at}
	m.streams[s] = struct{}{}

	return s
}

func (m *meter) remove(streams ...*stream) {
	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()
	for _, s := range streams {
		delete(m.streams, s)
	}
	m.settle()
}

func (s *stream) Read(p []byte) (int, error) {
	m := s.meter
	m.ledger.mu.Lock()
	s.reading, s.since = true, nil
	s.reads++
	m.ledger.mu.Unlock()

	n, err := s.from.Read(p)

	m.ledger.mu.Lock()
	defer m.ledger.mu.Unlock()
	s.reading = false
	read := int64(n) + s.packets(n)*packetCost
	m.taken += read
	// The library fills p from every packet it holds, so a short read says it holds no more.
	s.partial = n == len(p)
	if !s.partial {
		s.at = m.wire - m.taken
		if s.since != nil {
			s.at = min(s.at, *s.since-read)
		}
	}
	s.ended = s.ended || err != nil
	m.settle()

	return n, err
}

// packets is the fewest that n bytes came in. Without them, a channel that is read adds up against one that is paused.
func (s *stream) packets(n int) int64 {
	if s.partial {
		n -= maxPacket - 1
	}
	if n <= 0 {
		return 0
	}

	return int64((n + maxPacket - 1) / maxPacket)
}

// copyTo passes the stream on, and reads on when the other side is gone, so nothing piles up until the channel closes.
func (s *stream) copyTo(to io.Writer) {
	_, _ = io.CopyBuffer(to, s, make([]byte, copyBuffer)) //nolint:errcheck // an ended channel
	_, _ = io.Copy(io.Discard, s)                         //nolint:errcheck // an ended channel
}
