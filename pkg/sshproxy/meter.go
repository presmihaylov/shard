package sshproxy

import (
	"io"
	"net"
	"sync"
)

const (
	// channelWindow is the payload the ssh library takes for one channel before the peer has to wait.
	channelWindow = 2 << 20
	// meterSlack is what a connection may hold beyond its channels' windows: the packets' own bytes add up while a channel waits.
	meterSlack = 4 << 20
	// copyBuffer is one byte over the largest packet, so a read that waited for a packet never fills it.
	copyBuffer = 32<<10 + 1
)

// meter bounds what a peer makes the daemon hold: the library's window counts payload only, and a packet of one byte costs
// fifty in memory. It stops reading the connection, as a full window would, until the channels have caught up. The keepalive
// ends one that never does.
type meter struct {
	net.Conn

	mu      sync.Mutex
	moved   *sync.Cond
	closed  bool
	wire    int64
	taken   int64
	writes  int
	streams map[*stream]struct{}
}

// stream is one direction of a channel, as the relay reads it.
type stream struct {
	meter  *meter
	from   io.Reader
	window int64
	// at is what the connection held when this stream was last seen empty.
	at      int64
	waiting bool
	ended   bool
}

func newMeter(c net.Conn) *meter {
	m := &meter{Conn: c, streams: map[*stream]struct{}{}}
	m.moved = sync.NewCond(&m.mu)

	return m
}

func (m *meter) Read(p []byte) (int, error) {
	if err := m.wait(); err != nil {
		return 0, err
	}
	n, err := m.Conn.Read(p)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wire += int64(n)

	return n, err
}

// Write is counted, as a stream's read also writes, and one that a peer holds up there is not waiting for data.
func (m *meter) Write(p []byte) (int, error) {
	m.mu.Lock()
	m.writes++
	m.mu.Unlock()
	n, err := m.Conn.Write(p)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes--
	m.moved.Broadcast()

	return n, err
}

func (m *meter) Close() error {
	m.mu.Lock()
	m.closed = true
	m.moved.Broadcast()
	m.mu.Unlock()

	return m.Conn.Close()
}

// wait returns once the connection holds less than its limit.
func (m *meter) wait() error {
	m.mu.Lock()
	over := m.over()
	m.mu.Unlock()
	if !over {
		return nil
	}
	m.emptyEnded()

	m.mu.Lock()
	defer m.mu.Unlock()
	for m.over() && !m.closed {
		m.moved.Wait()
	}
	if m.closed {
		return net.ErrClosed
	}

	return nil
}

// over says the bytes that came since the longest unread stream was empty, less the payload read since, pass the limit.
func (m *meter) over() bool {
	held := m.wire - m.taken
	low, limit := held, int64(meterSlack)
	for s := range m.streams {
		limit += s.window
		if !s.waiting || m.writes != 0 {
			low = min(low, s.at)
		}
	}

	return held-low > limit
}

// emptyEnded reads what a peer sent past the end of a stream, which nobody else reads. An ended stream never blocks.
func (m *meter) emptyEnded() {
	m.mu.Lock()
	var ended []*stream
	for s := range m.streams {
		if s.ended {
			ended = append(ended, s)
		}
	}
	m.mu.Unlock()
	for _, s := range ended {
		_, _ = io.Copy(io.Discard, s) //nolint:errcheck // an ended channel
	}
}

// mark is what a stream about to open starts from.
func (m *meter) mark() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.wire - m.taken
}

func (m *meter) stream(from io.Reader, window, at int64) *stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := &stream{meter: m, from: from, window: window, at: at}
	m.streams[s] = struct{}{}

	return s
}

func (m *meter) remove(streams ...*stream) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range streams {
		delete(m.streams, s)
	}
	m.moved.Broadcast()
}

func (s *stream) Read(p []byte) (int, error) {
	m := s.meter
	m.mu.Lock()
	s.waiting = true
	m.moved.Broadcast()
	m.mu.Unlock()

	n, err := s.from.Read(p)

	m.mu.Lock()
	defer m.mu.Unlock()
	s.waiting = false
	m.taken += int64(n)
	// The library fills p from every packet it holds, so a short read says it holds no more.
	if n < len(p) {
		s.at = m.wire - m.taken
	}
	s.ended = s.ended || err != nil
	m.moved.Broadcast()

	return n, err
}

// copyTo passes the stream on, and reads on when the other side is gone, so nothing piles up until the channel closes.
func (s *stream) copyTo(to io.Writer) {
	_, _ = io.CopyBuffer(to, s, make([]byte, copyBuffer)) //nolint:errcheck // an ended channel
	_, _ = io.Copy(io.Discard, s)                         //nolint:errcheck // an ended channel
}
