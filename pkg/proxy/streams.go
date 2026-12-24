package proxy

import (
	"context"
	"net/netip"
	"sync"
)

// stream is one request the proxy still forwards, an upgraded connection included, with what a Recheck needs to judge it again and end it.
type stream struct {
	req      Request
	upstream netip.AddrPort
	// cancel ends the request; on an upgraded connection it closes the upstream, which ends both copies.
	cancel context.CancelFunc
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

// Recheck judges every request the proxy still forwards, upgraded connections included, under the rules applied now, and ends each one refused; it never waits for one to end.
func (s *Server) Recheck(ctx context.Context) {
	for _, st := range s.open.begin() {
		_, _ = s.recheck(ctx, st)
	}
}

// recheck judges one request again, ends it unless allowed, and answers the decision or why there is none.
func (s *Server) recheck(ctx context.Context, st *stream) (Decision, error) {
	decision, err := s.cfg.Director.Recheck(ctx, st.req, st.upstream)
	if err == nil && decision.Allowed {
		return decision, nil
	}
	st.cancel()
	if err != nil {
		s.log.Printf(st.req.Source, "proxy: %s %s:%d cut, since it could not be judged again: %v", st.req.Source, st.req.Host, st.req.Port, err)

		return Decision{}, err
	}
	s.log.Printf(st.req.Source, "proxy: %s %s:%d cut by %s after the rules changed", st.req.Source, st.req.Host, st.req.Port, decision.Rule)

	return decision, nil
}

// track holds a request the director allowed until it ends; one decided before a Recheck it missed is judged again first, and answers false when that refuses it.
func (s *Server) track(ctx context.Context, st *stream, epoch uint64) (Decision, bool, error) {
	for {
		current, added := s.open.add(st, epoch)
		if added {
			return Decision{}, true, nil
		}
		// The director runs outside the lock, so the request is judged again for any Recheck that begins meanwhile.
		epoch = current
		decision, err := s.recheck(ctx, st)
		if err != nil || !decision.Allowed {
			return decision, false, err
		}
	}
}
