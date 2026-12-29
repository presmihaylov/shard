package sysbox

import (
	"context"
	"fmt"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
)

// openShifted is open with the namespace sysbox-runc chowned the upper layer into, so a layer left shifted is chowned back first.
func (p *Provider) openShifted(id string) (bundle.Bundle, error) {
	b, err := p.open(id)
	if err != nil {
		return bundle.Bundle{}, err
	}
	b.Userns = Userns

	return b, nil
}

// CheckRebuild reads the layers only, which a live sandbox shares.
func (p *Provider) CheckRebuild(_ context.Context, spec models.RebuildSpec) error {
	b, err := p.openShifted(spec.ID)
	if err != nil {
		return err
	}

	return b.CheckRebuild(spec)
}

// Rebuild releases the host first, as the container it deletes still names the old image and holds the layers.
func (p *Provider) Rebuild(ctx context.Context, spec models.RebuildSpec) error {
	status, err := p.Status(ctx, spec.ID)
	if err != nil {
		return err
	}
	if status.Alive() {
		return fmt.Errorf("sandbox %s is %s on %s: a rebuild takes a stopped one", spec.ID, status.State, Name)
	}
	if err := p.ReleaseHost(ctx, spec.ID); err != nil {
		return err
	}
	b, err := p.openShifted(spec.ID)
	if err != nil {
		return err
	}
	if err := p.bundles.Rebuild(b, spec); err != nil {
		return fmt.Errorf("sandbox %s: %w", spec.ID, err)
	}

	return nil
}

// RollbackRebuild ends the rebuilt sandbox whatever it does, because its layer goes away under it.
func (p *Provider) RollbackRebuild(ctx context.Context, id string) error {
	if err := p.ReleaseHost(ctx, id); err != nil {
		return err
	}
	b, err := p.openShifted(id)
	if err != nil {
		return err
	}
	if err := b.RollbackRebuild(); err != nil {
		return fmt.Errorf("sandbox %s: %w", id, err)
	}

	return nil
}

// SettleRebuild leaves the container alone, as the layer it deletes is no longer mounted.
func (p *Provider) SettleRebuild(_ context.Context, id string) error {
	b, err := p.openShifted(id)
	if err != nil {
		return err
	}
	if err := b.SettleRebuild(); err != nil {
		return fmt.Errorf("sandbox %s: %w", id, err)
	}

	return nil
}
