package daemon

import (
	"context"
	"maps"
	"slices"

	"github.com/presmihaylov/shard/services/sandbox"
)

// rechecked judges what the proxies forward again after each reapply, so a rule change reaches a connection the host's flow cut does not (its upstream leg leaves from the host).
type rechecked struct {
	sandbox.Network
	deps *deps
}

func (r rechecked) Reapply(ctx context.Context, id string) error {
	err := r.Network.Reapply(ctx, id)
	r.deps.recheckProxy(ctx)

	return err
}

func (r rechecked) ReapplyAll(ctx context.Context) error {
	err := r.Network.ReapplyAll(ctx)
	r.deps.recheckProxy(ctx)

	return err
}

// serveProxy records the recheck of a proxy that serves, by the task's name; nil when it stops.
func (d *deps) serveProxy(task string, recheck func(context.Context)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.proxyRechecks == nil {
		d.proxyRechecks = map[string]func(context.Context){}
	}
	d.proxyRechecks[task] = recheck
}

// recheckProxy runs even after a reapply that failed: the proxies judge by the stored policy and keys, which changed either way.
func (d *deps) recheckProxy(ctx context.Context) {
	d.mu.Lock()
	rechecks := slices.Collect(maps.Values(d.proxyRechecks))
	d.mu.Unlock()
	for _, recheck := range rechecks {
		if recheck != nil {
			recheck(context.WithoutCancel(ctx))
		}
	}
}
