package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// stream is one request the proxy still forwards, an upgraded connection included, with what a Recheck needs to judge it again and end it.
type stream struct {
	req      Request
	upstream netip.AddrPort
	// cancel ends the request; on an upgraded connection it closes the upstream leg.
	cancel context.CancelFunc
	// w is the guest's side, which a cut stops mid-write or mid-read, so a guest that reads nothing cannot keep its slot.
	w http.ResponseWriter

	// mu orders the decisions on one stream, so overlapping Rechecks judge and log it once; done is set when the handler is gone, and cut when a Recheck ended it.
	mu       sync.Mutex
	hijacked net.Conn
	done     bool
	cut      bool
}

// hijack keeps the guest's connection an upgrade took over, which only a close interrupts; one taken after a cut is closed at once.
func (st *stream) hijack(conn net.Conn) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.hijacked = conn
	if st.cut {
		closeNow(conn)
	}
}

// closeNow closes a guest connection without a TLS close_notify, which can wait 5 seconds on a guest that reads nothing.
func closeNow(conn net.Conn) {
	if tc, ok := conn.(*tls.Conn); ok {
		conn = tc.NetConn()
	}
	_ = conn.Close()
}

// finish marks the handler gone, after which nothing may touch its writer.
func (st *stream) finish() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.done = true
}

// end interrupts both legs while st.mu is held: the upstream through the context, the guest through a past deadline or, once hijacked, a close.
func (st *stream) end() {
	st.cancel()
	if st.hijacked != nil {
		closeNow(st.hijacked)

		return
	}
	rc := http.NewResponseController(st.w)
	past := time.Unix(1, 0)
	_ = rc.SetWriteDeadline(past)
	_ = rc.SetReadDeadline(past)
}

// streams is every request in flight, and how many Rechecks began, so a request decided before the latest one is judged again as it is tracked.
type streams struct {
	mu    sync.Mutex
	epoch uint64
	open  map[*stream]struct{}
}

func (s *streams) now() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.epoch
}

// begin starts a Recheck: a request tracked later is judged again, and what is open now is what this one judges.
func (s *streams) begin() []*stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch++
	open := make([]*stream, 0, len(s.open))
	for st := range s.open {
		open = append(open, st)
	}

	return open
}

// add tracks st if no Recheck began since epoch, and answers the epoch it is up to.
func (s *streams) add(st *stream, epoch uint64) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != s.epoch {
		return s.epoch, false
	}
	s.open[st] = struct{}{}

	return epoch, true
}

func (s *streams) remove(st *stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open, st)
}

// Recheck judges every request the proxy still forwards, upgraded connections included, under the rules stored now, and ends each one refused.
// It logs nothing for a request still allowed, and it never waits for a request to end.
// A request it cannot judge, because a record or the log would not read or write, is left up: a fault is no refusal.
func (s *Server) Recheck(ctx context.Context) {
	for _, st := range s.open.begin() {
		st.mu.Lock()
		if !st.done && !st.cut {
			if _, refused, _ := s.rejudge(ctx, st); refused {
				st.cut = true
				st.end()
			}
		}
		st.mu.Unlock()
	}
}

// rejudge asks the director about st again, with st.mu held, and logs a refusal or a fault.
// A refusal the director reached but could not log is still a refusal: it is cut, and the lost record is said apart.
func (s *Server) rejudge(ctx context.Context, st *stream) (Decision, bool, error) {
	decision, err := s.cfg.Director.Recheck(ctx, st.req, st.upstream)
	unlogged := err != nil && errors.Is(err, ErrUnlogged) && !decision.Allowed
	if err != nil && !unlogged {
		s.log.Printf(st.req.Source, "proxy: %s %s:%d could not be judged again, so it stays up: %v", st.req.Source, st.req.Host, st.req.Port, err)

		return Decision{}, false, err
	}
	if decision.Allowed {
		return decision, false, nil
	}
	s.log.Printf(st.req.Source, "proxy: %s %s:%d cut by %s after the rules changed", st.req.Source, st.req.Host, st.req.Port, decision.Rule)
	if unlogged {
		s.log.Printf(st.req.Source, "proxy: %s %s:%d: the cut is not in the egress log: %v", st.req.Source, st.req.Host, st.req.Port, err)
	}

	return decision, true, nil
}

// track holds a request the director allowed until it ends; one decided before a Recheck it missed is judged again first.
// It answers the refusal, or the fault, of a request that must not go on.
func (s *Server) track(ctx context.Context, st *stream, epoch uint64) (Decision, bool, error) {
	for {
		current, added := s.open.add(st, epoch)
		if added {
			return Decision{}, true, nil
		}
		// The director runs outside the set's lock, so the request is judged again for any Recheck that begins meanwhile.
		epoch = current
		st.mu.Lock()
		decision, refused, err := s.rejudge(ctx, st)
		st.mu.Unlock()
		// Nothing was sent yet, so a request that cannot be judged again fails as one Decide could not judge.
		if refused || err != nil {
			return decision, false, err
		}
	}
}
