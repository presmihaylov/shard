package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/presmihaylov/shard/models"
)

type reapplying struct {
	calls []string
	err   error
}

func (r *reapplying) Allocate(context.Context, string) (models.NetworkSpec, error) {
	return models.NetworkSpec{}, nil
}
func (r *reapplying) Release(context.Context, string) error { return nil }
func (r *reapplying) Reapply(_ context.Context, id string) error {
	r.calls = append(r.calls, "reapply "+id)

	return r.err
}
func (r *reapplying) ReapplyAll(context.Context) error {
	r.calls = append(r.calls, "reapply all")

	return r.err
}

// Every reapply, one that failed included, is followed by a recheck of what the proxy forwards, and none runs while no proxy serves.
func TestEveryReapplyRechecksWhatTheProxyForwards(t *testing.T) {
	net := &reapplying{}
	d := &deps{}
	wrapped := rechecked{Network: net, deps: d}

	if err := wrapped.Reapply(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	d.serveProxy("proxy", func(context.Context) { net.calls = append(net.calls, "recheck") })
	if err := wrapped.Reapply(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	net.err = errors.New("nft refused")
	if err := wrapped.ReapplyAll(t.Context()); !errors.Is(err, net.err) {
		t.Fatalf("ReapplyAll = %v, want the network's error", err)
	}
	d.serveProxy("proxy", nil)
	_ = wrapped.ReapplyAll(t.Context())

	want := []string{"reapply sb", "reapply sb", "recheck", "reapply all", "recheck", "reapply all"}
	if !slices.Equal(net.calls, want) {
		t.Errorf("calls = %v, want %v", net.calls, want)
	}
}
