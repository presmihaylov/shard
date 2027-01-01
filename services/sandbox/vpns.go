package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/vpn"
)

// VPNs is the part of vpn.Service a create and a grant read.
type VPNs interface {
	Get(name string) (models.VPN, error)
	Routes(name string) []netip.Prefix
	Domains(name string) []string
	Freeze(fn func() error) error
}

// VPNStore is the part of vpn.Service the vpn verbs drive.
type VPNStore interface {
	VPNs
	List() ([]models.VPN, error)
	Status(name string) tunnel.Status
	Identity(name string) tunnel.Identity
	Set(ctx context.Context, name string, kind models.VPNType, secret vpn.Secret, check func(routes []netip.Prefix, domains []string) error) (models.VPN, error)
	SetOwner(name, owner string) (models.VPN, error)
	Remove(name string, check func() error) error
}

// VPNRequest is the body of a vpn PUT. What the VPN signs in with crosses the socket here and nowhere else.
type VPNRequest struct {
	Type     models.VPNType `json:"type" enum:"wireguard,tailscale" doc:"How the VPN connects."`
	Config   string         `json:"config,omitempty" doc:"The WireGuard config file whole, as wg-quick takes it. Only for wireguard."`
	AuthKey  string         `json:"auth_key,omitempty" doc:"A Tailscale auth key. It is used once to join and is not kept. Only for tailscale."`
	Hostname string         `json:"hostname,omitempty" doc:"The name of the device in the tailnet; shard-<name> by default. Only for tailscale."`
}

// VPNOwnerRequest is the body of a vpn owner PUT.
type VPNOwnerRequest struct {
	Owner string `json:"owner" doc:"Whose VPN it is: up to 64 letters, digits, '.', '_' and '-', starting with a letter or a digit. All VPNs of one owner share 32 lookups at once. Replacing the VPN keeps it. Empty takes the owner off, and the VPN counts alone."`
}

// VPNView is a VPN, how its tunnel does now, and the sandboxes that hold it.
type VPNView struct {
	models.VPN
	Status string `json:"status" enum:"connected,connecting,failed"`
	Reason string `json:"reason,omitempty" doc:"Why the VPN is not connected, or what it warns of."`
	// Identity is who the network takes the VPN for, which every sandbox that holds it shares.
	Identity VPNIdentity `json:"identity"`
	// Routes and Domains are what is behind it: a sandbox reaches none of it until a policy rule names it.
	Routes    []string `json:"routes"`
	Domains   []string `json:"domains"`
	Sandboxes []string `json:"sandboxes"`
}

// VPNIdentity is a device of a tailnet, or the addresses of a WireGuard config.
type VPNIdentity struct {
	DeviceName string   `json:"device_name,omitempty" doc:"The name in the tailnet. Only for tailscale."`
	Tags       []string `json:"tags,omitempty" doc:"The tags of the device. Only for tailscale."`
	Addresses  []string `json:"addresses"`
}

// VPNOverlapError is two VPNs of one sandbox that lead to one address or answer for one domain.
type VPNOverlapError struct{ Err error }

func (e *VPNOverlapError) Error() string { return e.Err.Error() }

func (e *VPNOverlapError) Unwrap() error { return e.Err }

func (e *VPNOverlapError) Public() string { return e.Error() }

// ValidVPNName lets a client refuse a spelling before it asks the daemon.
func ValidVPNName(name string) error { return vpn.ValidName(name) }

// VPNHolders names the sandboxes whose record grants the VPN.
func VPNHolders(repo Reader, name string) ([]string, error) {
	sandboxes, unreadable := repo.List()
	var holders []string
	for _, sb := range sandboxes {
		if slices.Contains(sb.VPNs, name) {
			holders = append(holders, nameOf(sb.ID, sb))
		}
	}
	if unreadable != nil {
		return holders, &CauseError{Text: "cannot tell which sandboxes hold the vpn", Err: unreadable}
	}

	return holders, nil
}

func (s *Stores) vpnView(v models.VPN, err error) (VPNView, error) {
	if err != nil {
		return VPNView{}, vpnRefused(err)
	}
	holders, err := VPNHolders(s.cfg.Repo, v.Name)
	status := s.cfg.VPNs.Status(v.Name)
	self := s.cfg.VPNs.Identity(v.Name)
	view := VPNView{VPN: v, Status: string(status.State), Reason: status.Reason, Domains: s.cfg.VPNs.Domains(v.Name), Sandboxes: holders}
	view.Identity = VPNIdentity{DeviceName: self.Name, Tags: self.Tags}
	for _, addr := range self.Addresses {
		view.Identity.Addresses = append(view.Identity.Addresses, addr.String())
	}
	for _, route := range s.cfg.VPNs.Routes(v.Name) {
		view.Routes = append(view.Routes, route.String())
	}

	return view, err
}

// vpnRefused makes a request the store refused for what it was sent the caller's fault.
func vpnRefused(err error) error {
	if _, ok := errors.AsType[*vpn.InvalidError](err); ok {
		return &RequestError{Err: err}
	}

	return err
}

// VPNs lists every VPN; the readable ones come back beside the error of the rest.
func (s *Stores) VPNs() ([]VPNView, error) {
	vpns, unreadable := s.cfg.VPNs.List()
	views := make([]VPNView, 0, len(vpns))
	for _, v := range vpns {
		view, err := s.vpnView(v, nil)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}

	return views, unreadable
}

// VPN is one VPN, its state and its holders.
func (s *Stores) VPN(name string) (VPNView, error) {
	return s.vpnView(s.cfg.VPNs.Get(name))
}

// SetVPN stores a VPN and connects it, or replaces one: every sandbox that holds it goes through the new one, and what is open through the old one ends.
func (s *Stores) SetVPN(ctx context.Context, name string, req VPNRequest) (VPNView, error) {
	_, err := s.cfg.VPNs.Get(name)
	exists := err == nil
	if err != nil && !errors.Is(err, vpn.ErrNotFound) {
		return VPNView{}, vpnRefused(err)
	}
	secret := vpn.Secret{Config: req.Config, AuthKey: req.AuthKey, Hostname: req.Hostname}
	view, err := s.vpnView(s.cfg.VPNs.Set(ctx, name, req.Type, secret, func(routes []netip.Prefix, domains []string) error {
		if !exists {
			return s.vpnNameFree(name)
		}

		return s.vpnFits(name, routes, domains)
	}))
	if err != nil {
		return VPNView{}, err
	}

	return view, s.enforceVPN(ctx, view, "is stored, but its sandboxes cannot use it yet")
}

// SetVPNOwner says whose VPN it is. It reconnects nothing, and a later SetVPN keeps it.
func (s *Stores) SetVPNOwner(name, owner string) (VPNView, error) {
	return s.vpnView(s.cfg.VPNs.SetOwner(name, owner))
}

// vpnNameFree refuses to reuse the name of a VPN removed with --force while a sandbox still holds it, which would get the new one unasked.
func (s *Stores) vpnNameFree(name string) error {
	holders, err := VPNHolders(s.cfg.Repo, name)
	if err != nil {
		return err
	}
	if len(holders) != 0 {
		return &HeldError{Subject: "vpn " + name, Verb: "still granted to", Noun: "sandbox", Users: holders, Fix: "ungrant it first: those sandboxes hold the removed vpn of this name"}
	}

	return nil
}

// vpnFits refuses a replacement that would clash with another VPN of a sandbox that holds both.
func (s *Stores) vpnFits(name string, routes []netip.Prefix, domains []string) error {
	sandboxes, unreadable := s.cfg.Repo.List()
	if unreadable != nil {
		return &CauseError{Text: "cannot tell which sandboxes hold the vpn", Err: unreadable}
	}
	for _, sb := range sandboxes {
		if !slices.Contains(sb.VPNs, name) {
			continue
		}
		for _, other := range sb.VPNs {
			// A VPN removed with --force leaves its name behind, as in GrantVPN.
			if _, err := s.cfg.VPNs.Get(other); other == name || errors.Is(err, vpn.ErrNotFound) {
				continue
			}
			if err := apart(nameOf(sb.ID, sb), behind{name, routes, domains}, behind{other, s.cfg.VPNs.Routes(other), s.cfg.VPNs.Domains(other)}); err != nil {
				return err
			}
		}
	}

	return nil
}

// behind is what one VPN leads to.
type behind struct {
	name    string
	routes  []netip.Prefix
	domains []string
}

// apart refuses two VPNs of one sandbox that lead to one address or answer for one domain, since a connection would not say which it means.
func apart(sandbox string, one, other behind) error {
	for _, a := range one.routes {
		for _, b := range other.routes {
			if a.Overlaps(b) {
				return &VPNOverlapError{Err: fmt.Errorf("sandbox %s would hold two vpns with one address behind both, %s (%s) and %s (%s), and a connection does not say which one it means: keep only one of them", sandbox, one.name, a, other.name, b)}
			}
		}
	}
	for _, domain := range one.domains {
		if slices.Contains(other.domains, domain) {
			return &VPNOverlapError{Err: fmt.Errorf("sandbox %s would hold two vpns whose nameservers answer for the same names, %s and %s: keep only one of them", sandbox, one.name, other.name)}
		}
	}

	return nil
}

// RemoveVPN refuses while a sandbox holds the VPN, unless force, which ends every connection open through it.
func (s *Stores) RemoveVPN(ctx context.Context, name string, force bool) error {
	view := VPNView{VPN: models.VPN{Name: name}}
	err := s.cfg.VPNs.Remove(name, func() error {
		holders, err := VPNHolders(s.cfg.Repo, name)
		if force {
			view.Sandboxes = append(holders, unreadableHolders(err)...)

			return nil
		}
		if ids := unreadableHolders(err); ids != nil {
			return &HeldError{Subject: "vpn " + name, Verb: "possibly granted to", Noun: "sandbox", Users: append(holders, ids...), Fix: unreadableFix(ids) + ", or pass --force"}
		}
		if err != nil {
			return err
		}
		if len(holders) != 0 {
			return &HeldError{Subject: "vpn " + name, Verb: "granted to", Noun: "sandbox", Users: holders, Fix: "ungrant it first, remove the sandbox, or pass --force"}
		}

		return nil
	})
	if err != nil {
		return vpnRefused(err)
	}

	return s.enforceVPN(ctx, view, "is removed, but the host rules are as they were")
}

// enforceVPN puts a VPN's change on the host and on the open connections; one no sandbox holds changes neither.
func (s *Stores) enforceVPN(ctx context.Context, view VPNView, failed string) error {
	if len(view.Sandboxes) == 0 {
		return nil
	}
	if err := s.reapplyAll(ctx); err != nil {
		return &CauseError{Text: "vpn " + view.Name + " " + failed, Err: err}
	}

	return nil
}

// checkVPNs refuses VPNs that do not exist, and two that lead to one address or answer for one domain.
func (s *Service) checkVPNs(sandbox string, names []string) error {
	var held []behind
	for i, name := range names {
		if slices.Contains(names[:i], name) {
			return &RequestError{Err: fmt.Errorf("vpn %s is given twice", name)}
		}
		_, err := s.cfg.VPNs.Get(name)
		if errors.Is(err, vpn.ErrNotFound) {
			return &RequestError{Err: fmt.Errorf("vpn %s does not exist: store it with shard vpn set first", name)}
		}
		if err != nil {
			return vpnRefused(err)
		}
		next := behind{name, s.cfg.VPNs.Routes(name), s.cfg.VPNs.Domains(name)}
		for _, other := range held {
			if err := apart(sandbox, other, next); err != nil {
				return err
			}
		}
		held = append(held, next)
	}

	return nil
}

// frozenVPNs runs fn while no VPN is replaced, once the names pass; a sandbox with none asks nothing of the store.
func (s *Service) frozenVPNs(sandbox string, names []string, fn func() error) error {
	if len(names) == 0 {
		return fn()
	}

	return s.cfg.VPNs.Freeze(func() error {
		if err := s.checkVPNs(sandbox, names); err != nil {
			return err
		}

		return fn()
	})
}

// GrantVPN lets a sandbox use a VPN at once, whatever state it is in; its policy still decides what it reaches there.
func (s *Service) GrantVPN(ctx context.Context, ref, name string) (models.Sandbox, error) {
	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()
	if slices.Contains(sb.VPNs, name) {
		return sb, nil
	}
	// A VPN removed with --force leaves its name behind, which is no reason to refuse another.
	held := slices.DeleteFunc(slices.Clone(sb.VPNs), func(other string) bool {
		_, err := s.cfg.VPNs.Get(other)

		return errors.Is(err, vpn.ErrNotFound)
	})
	err = s.frozenVPNs(nameOf(id, sb), append(held, name), func() error {
		return s.writeVPNs(id, func(names []string) []string { return append(names, name) })
	})
	if err != nil {
		return models.Sandbox{}, err
	}
	if err := s.cfg.Network.Reapply(ctx, id); uncutOnly(err) != nil {
		revert := s.writeVPNs(id, func(names []string) []string { return without(names, name) })
		// A connection that landed in between was allowed then, and this ends it.
		revert = errors.Join(revert, uncutOnly(s.cfg.Network.Reapply(ctx, id)))

		return models.Sandbox{}, fmt.Errorf("the host did not take the rules of vpn %s, so it is not granted: %w", name, errors.Join(err, revert))
	}

	return s.record(id)
}

// UngrantVPN takes a VPN off a sandbox and ends the connections it has open through it.
func (s *Service) UngrantVPN(ctx context.Context, ref, name string) (models.Sandbox, error) {
	if err := vpn.ValidName(name); err != nil {
		return models.Sandbox{}, &RequestError{Err: err}
	}
	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()
	if slices.Contains(sb.VPNs, name) {
		if err := s.writeVPNs(id, func(names []string) []string { return without(names, name) }); err != nil {
			return models.Sandbox{}, err
		}
	}
	// Also for a VPN it does not hold: the ungrant before may have failed here.
	if err := s.cfg.Network.Reapply(ctx, id); uncutOnly(err) != nil {
		return models.Sandbox{}, &CauseError{Text: "the vpn is off the sandbox, but the host rules are as they were", Err: err}
	}

	return s.record(id)
}

func (s *Service) writeVPNs(id string, change func([]string) []string) error {
	return s.cfg.Repo.Update(id, func(sb *models.Sandbox) error {
		sb.VPNs = change(sb.VPNs)
		if len(sb.VPNs) == 0 {
			sb.VPNs = nil
		}

		return nil
	})
}
