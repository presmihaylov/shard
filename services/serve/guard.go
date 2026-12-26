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

// watcher asks once a tick about every guarded connection, so a thousand streams cost one read, not a thousand.
type watcher struct {
	interval time.Duration
	// refresh rereads the ledger; a test stands in for it.
	refresh func() error
	// honoured answers which of the ids still hold.
	honoured func(ids []string) (func(id string) bool, error)

	mu      sync.Mutex
	guards  map[*guarded]struct{}
	running bool
}

func newWatcher(tokens *ledger) *watcher {
	w := &watcher{interval: tokenCheckInterval, refresh: tokens.refresh, guards: map[*guarded]struct{}{}}
	w.honoured = func([]string) (func(string) bool, error) {
		if err := w.refresh(); err != nil {
			return nil, fmt.Errorf("read the token ledger: %w", err)
		}
		entries := tokens.entries()

		return func(id string) bool {
			entry, known := entries[id]

			return known && !entry.Revoked
		}, nil
	}

	return w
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

	ids := make([]string, 0, len(judged))
	for _, g := range judged {
		ids = append(ids, g.id)
	}
	slices.Sort(ids)

	// Asked outside the lock, so a slow answer delays no connection that starts or ends.
	honoured, err := w.honoured(slices.Compact(ids))
	for _, g := range judged {
		if err != nil {
			g.cancel(err)

			continue
		}
		if !honoured(g.id) {
			g.cancel(errors.New("the token is revoked or no longer known"))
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

	ctx, stop := s.watch.guard(ctx, token.ID)

	return ctx, func() {
		if expiry != nil {
			expiry.Stop()
		}
		stop()
		cancel(nil)
	}
}

// guard answers a context that ends once the token id holds no longer.
func (w *watcher) guard(ctx context.Context, id string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	g := &guarded{id: id, cancel: cancel}
	w.add(g)

	return ctx, func() {
		w.remove(g)
		cancel(nil)
	}
}
