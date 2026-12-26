package daemon

import (
	"context"

	"github.com/presmihaylov/shard/services/sandbox"
)

// rechecked judges what the proxy forwards again after each reapply, so a rule change reaches an upgraded connection the host's flow cut does not (its upstream leg leaves from the host).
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

// serveProxy records the recheck of the proxy that serves, which a reapply runs; nil when it stops.
func (d *deps) serveProxy(recheck func(context.Context)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.proxyRecheck = recheck
}

// recheckProxy runs even after a reapply that failed: the proxy judges by the stored policy, which changed either way.
func (d *deps) recheckProxy(ctx context.Context) {
	d.mu.Lock()
	recheck := d.proxyRecheck
	d.mu.Unlock()
	if recheck != nil {
		recheck(context.WithoutCancel(ctx))
	}
}
