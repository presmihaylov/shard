package daemon

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"
)

// hostFirewall puts back the accepts for the bridge that a reload of ufw or of iptables flushes, and shard's own nft tables when a reload of nftables takes them.
type hostFirewall struct {
	deps     *deps
	interval time.Duration
	up       *gate
}

const firewallInterval = 5 * time.Second

type firewallKeeper interface {
	OpenFirewall(ctx context.Context) error
	KeepTables(ctx context.Context) ([]string, error)
}

func (hostFirewall) Name() string { return "firewall" }

func (t hostFirewall) Run(ctx context.Context) error {
	hostNet, err := t.deps.net()
	if err != nil {
		return err
	}
	// A VM host has no bridge, so the host firewall never sees a sandbox.
	keeper, ok := hostNet.(firewallKeeper)
	if !ok {
		t.up.open()

		return nil
	}

	logger := log.New(t.deps.cfg.Out, "", log.LstdFlags)
	failures := sandboxErrors{logger: logger, task: t.Name()}

	ticker := time.NewTicker(t.interval)
	defer ticker.Stop()

	// The first pass runs at once, since the autostart waits on it before any sandbox starts.
	for {
		opened := keeper.OpenFirewall(ctx)
		if opened == nil {
			t.up.open()
		}
		lost, kept := keeper.KeepTables(ctx)
		// Every loss is logged, not once per run of them: each one let sandbox traffic past the policy until this pass.
		if kept == nil && len(lost) != 0 {
			logger.Printf("task %s: %s; shard loaded its nft tables again", t.Name(), strings.Join(lost, ", "))
		}
		failures.tick(ctx, errors.Join(opened, kept))

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
