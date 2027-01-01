package network

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"sync"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/netstack"
)

// Addresses is the network of a substrate whose frames end in the daemon's own stack: a lease per sandbox, no host side, and the policy applied to the stack's judge instead of the host.
type Addresses struct {
	pool    *pool
	subnet  netip.Prefix
	gateway netip.Addr
	egress  EgressSource
	report  func(format string, v ...any)
	judge   Judge
	names   *Names
	// ensure serializes compile and apply, so an older snapshot never lands after a newer one; the host Service has the same lock.
	ensure sync.Mutex
	// recheck runs after each swap of the chains with the guests whose chain changed, so the flows they already have open are ruled on by the new ones.
	recheck func(guests ...netip.Addr)
	// applied is the chains the last apply swapped in, which the next one compares its own against.
	applied []Chain
}

// NewAddresses takes the same layout as New; the bridge and the nameservers in it are unused, since the host holds neither.
func NewAddresses(cfg Config) (*Addresses, error) {
	cfg, gateway, err := normalise(cfg)
	if err != nil {
		return nil, err
	}

	p, err := newPool(filepath.Join(cfg.Root, "network", leasesDir), cfg.Subnet, gateway.Next())
	if err != nil {
		return nil, err
	}

	names := &Names{}

	return &Addresses{pool: p, subnet: cfg.Subnet, gateway: gateway, egress: cfg.Egress, report: cfg.Report, judge: Judge{Floor: cfg.Floor, Names: names}, names: names}, nil
}

// Gateway is the one address the stack answers for.
func (a *Addresses) Gateway() netip.Addr { return a.gateway }

// Judge is what the stack asks about a flow off its address, and it answers with the chains the last apply compiled.
func (a *Addresses) Judge(f netstack.Flow) netstack.Verdict { return a.judge.Judge(f) }

// Resolved keeps a sandbox's answers, which the judge reads per flow, so nothing else needs to change.
func (a *Addresses) Resolved(_ context.Context, id, name string, answers []dns.Answer) error {
	return a.names.Record(id, name, answers, a.judge.Floor)
}

// Names is every unexpired name sandbox id resolved addr from.
func (a *Addresses) Names(id string, addr netip.Addr) []string {
	return a.names.Lookup(id, addr)
}

// Fronted is what the stack asks before it redirects a guest's 80 and 443 onto the proxy.
func (a *Addresses) Fronted(f netstack.Flow) bool { return a.judge.Fronted(f) }

// Captured is what the stack asks before it hands a guest's connection to the ssh proxy or the VPN forwarder.
func (a *Addresses) Captured(f netstack.Flow) uint16 { return a.judge.Captured(f) }

// Allocate leases an address, or answers the one the sandbox holds; the resolver is the gateway, since nothing else is reachable.
func (a *Addresses) Allocate(ctx context.Context, id string) (models.NetworkSpec, error) {
	if err := validName(id); err != nil {
		return models.NetworkSpec{}, err
	}

	address, _, err := a.pool.allocate(id)
	if err != nil {
		return models.NetworkSpec{}, err
	}
	if err := heldFor(a.apply(ctx), id); err != nil {
		return models.NetworkSpec{}, err
	}

	return models.NetworkSpec{
		Address:     netip.PrefixFrom(address, a.subnet.Bits()),
		Gateway:     a.gateway,
		Nameservers: []netip.Addr{a.gateway},
	}, nil
}

// Release drops the lease. It is idempotent, and delete is what calls it, so a stopped sandbox keeps its address.
func (a *Addresses) Release(_ context.Context, id string) error {
	if err := validName(id); err != nil {
		return err
	}

	return a.pool.release(id)
}

// Watch takes what runs after each apply swaps the chains: the stack's Recheck, which ends the open flows the new chains refuse.
func (a *Addresses) Watch(recheck func(guests ...netip.Addr)) {
	a.ensure.Lock()
	defer a.ensure.Unlock()
	a.recheck = recheck
}

// Reapply compiles every chain again, hands them to the judge, and has the stack rule again on the flows already open.
func (a *Addresses) Reapply(ctx context.Context, id string) error {
	if err := validName(id); err != nil {
		return err
	}

	return heldFor(a.apply(ctx), id)
}

// ReapplyAll is Reapply for a change that names no sandbox.
func (a *Addresses) ReapplyAll(ctx context.Context) error {
	return heldReported(a.apply(ctx), a.report)
}

func (a *Addresses) apply(ctx context.Context) error {
	a.ensure.Lock()
	defer a.ensure.Unlock()
	var chains []Chain
	var held *HeldChains
	if a.egress != nil {
		var err error
		chains, held, err = splitHeld(a.egress.Chains(ctx))
		if err != nil {
			return fmt.Errorf("compile the egress chains: %w", err)
		}
	}
	a.judge.Apply(chains)
	a.names.Retain(chains)
	// Only a guest whose chain changed is ruled on again, as the Linux host cuts only those; another guest's flow on a name whose answer expired stays up.
	// A changed guest's flow on such a name is ruled on by its address alone, as a new flow would be.
	guests := changed(judged(a.applied), judged(chains))
	a.applied = chains
	if a.recheck != nil && len(guests) != 0 {
		a.recheck(guests...)
	}
	if held != nil {
		return held
	}

	return nil
}
