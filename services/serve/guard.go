package serve

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

const tokenCheckInterval = time.Second

// guarded is one connection the watcher ends once the ledger no longer honours its token.
type guarded struct {
	id     string
	cancel context.CancelCauseFunc
}

// watcher reads the ledger once a tick for every guarded connection, so a thousand streams cost one read, not a thousand.
type watcher struct {
	tokens   *ledger
	interval time.Duration
	// refresh rereads the ledger; a test stands in for it.
	refresh func() error

	mu      sync.Mutex
	guards  map[*guarded]struct{}
	running bool
}

func newWatcher(tokens *ledger) *watcher {
	return &watcher{tokens: tokens, interval: tokenCheckInterval, refresh: tokens.refresh, guards: map[*guarded]struct{}{}}
}

// add watches g, and starts the loop that only runs while a connection is guarded.
func (w *watcher) add(g *guarded) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.guards[g] = struct{}{}
	if w.running {
		return
	}
	w.running = true
	go w.run()
}

func (w *watcher) remove(g *guarded) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.guards, g)
}

func (w *watcher) run() {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for range ticker.C {
		if !w.check() {
			return
		}
	}
}

// check ends every guarded connection whose token the ledger no longer honours, and answers false once none is left to watch.
func (w *watcher) check() bool {
	w.mu.Lock()
	if len(w.guards) == 0 {
		w.running = false
		w.mu.Unlock()

		return false
	}
	// Only the guards that existed before the read are judged by it, so a stream authorized meanwhile is not cut for an older failure.
	judged := slices.Collect(maps.Keys(w.guards))
	w.mu.Unlock()

	// Read outside the lock, so a slow ledger delays no connection that starts or ends.
	err := w.refresh()
	entries := w.tokens.entries()

	for _, g := range judged {
		if err != nil {
			g.cancel(fmt.Errorf("read the token ledger: %w", err))

			continue
		}
		entry, known := entries[g.id]
		if !known || entry.Revoked {
			g.cancel(errors.New("the token is revoked or absent from the ledger"))
		}
	}

	return true
}

func (s *Server) guard(ctx context.Context, token claims) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	var expiry *time.Timer
	if token.ExpiresAt != nil {
		// Expiry must end the stream even while a ledger read waits.
		expiry = time.AfterFunc(time.Until(token.ExpiresAt.Time), func() { cancel(errors.New("the token expired")) })
	}

	g := &guarded{id: token.ID, cancel: cancel}
	s.watch.add(g)

	return ctx, func() {
		if expiry != nil {
			expiry.Stop()
		}
		s.watch.remove(g)
		cancel(nil)
	}
}
