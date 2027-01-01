package broker

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/network"
)

const (
	// lookupWait is how much of a lookup's time a VPN that just opened may take.
	lookupWait = 2 * time.Second
	// maxWaits and maxSourceWaits are of the lookups that wait for one, which hold a slot for longer than most.
	maxWaits       = 64
	maxSourceWaits = 4
)

// share counts what is at work, for everyone and for each sandbox, VPN or owner.
type share struct {
	most, each int

	mu  sync.Mutex
	all int
	of  map[string]int
}

func (s *share) take(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all >= s.most || s.of[id] >= s.each {
		return false
	}
	s.all++
	s.of[id]++

	return true
}

func (s *share) give(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all--
	s.of[id]--
	if s.of[id] == 0 {
		delete(s.of, id)
	}
}

// Tunnels is the part of the VPN service the broker reads, once per connection and lookup.
type Tunnels interface {
	Tunnel(name string) tunnel.Tunnel
	Routes(name string) []netip.Prefix
	Domains(name string) []string
	Owner(name string) string
}

// VPNs is the live VPNs, and the names each one's own nameserver gave each sandbox.
type VPNs struct {
	tunnels Tunnels
	names   *network.Names
	lookups *share
	// behind and owned are the same lookups by VPN and by owner.
	behind *share
	owned  *share
	waits  *share
}

func NewVPNs(tunnels Tunnels) *VPNs {
	return &VPNs{
		tunnels: tunnels,
		names:   &network.Names{},
		lookups: &share{most: tunnel.MaxLookups, each: tunnel.MaxSourceLookups, of: map[string]int{}},
		behind:  &share{most: tunnel.MaxLookups, each: tunnel.MaxVPNLookups, of: map[string]int{}},
		owned:   &share{most: tunnel.MaxLookups, each: tunnel.MaxOwnerLookups, of: map[string]int{}},
		waits:   &share{most: maxWaits, each: maxSourceWaits, of: map[string]int{}},
	}
}

// ready gives a VPN that just opened a moment before a lookup asks it.
func (v *VPNs) ready(ctx context.Context, id string, b *behindVPN, still func() bool) error {
	if !b.tunnel.Status().Opening {
		return nil
	}
	if !v.waits.take(id) {
		return errors.New("it is still connecting, and enough lookups wait for it already")
	}
	defer v.waits.give(id)
	tunnel.Ready(ctx, b.tunnel, lookupWait, still)
	if !still() {
		return errors.New("the sandbox may not ask it anymore")
	}

	return nil
}

// everywhere keeps private answers, since a VPN's own nameserver is the one source whose word on them counts.
var everywhere = network.Floor{Opened: network.Private}

func (v *VPNs) answered(id, vpn, name string, answers []dns.Answer) error {
	private := slices.DeleteFunc(slices.Clone(answers), func(a dns.Answer) bool { return !everywhere.Opens(a.Addr.Unmap()) })

	return v.names.Record(id+"/"+vpn, name, private, everywhere)
}

// Keep forgets what the sandboxes that are gone resolved.
func (v *VPNs) Keep(ids map[string]bool) {
	v.names.Keep(func(key string) bool {
		id, _, _ := strings.Cut(key, "/")

		return ids[id]
	})
}

// behindVPN sends one allowed lookup to the nameserver behind a VPN.
type behindVPN struct {
	tunnel    tunnel.Tunnel
	vpn, name string
	// spelled is a name a vpn rule names, which opens nothing outside the VPN.
	spelled bool
	// owner is the sandbox that asks, and still says whether it may yet.
	owner string
	still func() bool
	vpns  *VPNs
}

// Exchange fails for a VPN that is down, so its names are asked nowhere else.
func (b *behindVPN) Exchange(ctx context.Context, proto string, msg []byte) ([]byte, error) {
	if b.tunnel == nil {
		return nil, fmt.Errorf("vpn %s did not start", b.vpn)
	}
	if !b.vpns.lookups.take(b.owner) {
		return nil, fmt.Errorf("vpn %s: too many lookups at once", b.vpn)
	}
	defer b.vpns.lookups.give(b.owner)
	if !b.vpns.behind.take(b.vpn) {
		return nil, fmt.Errorf("vpn %s: too many lookups at once from all its sandboxes", b.vpn)
	}
	defer b.vpns.behind.give(b.vpn)
	// One name for both ends of the count, as the owner can change meanwhile.
	if customer := b.vpns.tunnels.Owner(b.vpn); customer != "" {
		if !b.vpns.owned.take(customer) {
			return nil, fmt.Errorf("vpn %s: too many lookups at once from all the vpns of its owner", b.vpn)
		}
		defer b.vpns.owned.give(customer)
	}
	ctx, cancel := context.WithTimeout(ctx, tunnel.LookupTimeout)
	defer cancel()
	if err := b.vpns.ready(ctx, b.owner, b, b.still); err != nil {
		return nil, fmt.Errorf("vpn %s: %w", b.vpn, err)
	}
	full := b.name
	if search := b.tunnel.Search(); search != "" && !strings.Contains(b.name, ".") {
		full = b.name + "." + search
	}
	asked, err := renamed(msg, full)
	if err != nil {
		return nil, err
	}
	answer, err := b.tunnel.Exchange(ctx, proto, full, asked)
	if err != nil {
		return nil, fmt.Errorf("vpn %s: %w", b.vpn, err)
	}
	if full == b.name {
		return answer, nil
	}

	return renamed(answer, b.name)
}

// renamed puts a one-label question under the network's domain on the way out, and an answer back under the name the guest asked.
func renamed(msg []byte, name string) ([]byte, error) {
	var m dnsmessage.Message
	if err := m.Unpack(msg); err != nil {
		return nil, fmt.Errorf("read a dns message: %w", err)
	}
	to, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return nil, fmt.Errorf("name a dns message: %w", err)
	}
	if len(m.Questions) != 1 || strings.EqualFold(m.Questions[0].Name.String(), to.String()) {
		return msg, nil
	}
	from := m.Questions[0].Name.String()
	m.Questions[0].Name = to
	for i := range m.Answers {
		if strings.EqualFold(m.Answers[i].Header.Name.String(), from) {
			m.Answers[i].Header.Name = to
		}
	}

	return m.Pack()
}

// nameBehind is the VPN of the sandbox whose nameserver takes name, and the decision on asking it; nil leaves the name to the usual nameservers.
func (b *Broker) nameBehind(sb models.Sandbox, name string) (*behindVPN, egress.Decision, error) {
	if b.vpns == nil {
		return nil, egress.Decision{}, nil
	}
	spelled, err := b.egress.SpelledVPN(sb, name)
	if err != nil {
		return nil, egress.Decision{}, err
	}
	if spelled != "" {
		behind := &behindVPN{vpn: spelled, name: name, spelled: true}
		if !slices.Contains(sb.VPNs, spelled) {
			return behind, egress.Decision{Action: models.ActionDeny, ID: network.RulePrivate, Reason: "the policy asks for " + name + " through vpn " + spelled + ", which the sandbox was not given"}, nil
		}
		behind.tunnel = b.vpns.tunnels.Tunnel(spelled)
		decision, err := b.egress.DecideVPNName(sb, spelled, name, b.vpns.tunnels.Routes(spelled), true)

		return behind, decision, err
	}
	var best *behindVPN
	domain := ""
	for _, vpn := range sb.VPNs {
		// A grant refuses two VPNs with one domain, and a tailnet that gains one later leaves the first in charge.
		if under := tunnel.Match(name, b.vpns.tunnels.Domains(vpn)); len(under) > len(domain) {
			best, domain = &behindVPN{tunnel: b.vpns.tunnels.Tunnel(vpn), vpn: vpn, name: name}, under
		}
	}
	if best == nil {
		return nil, egress.Decision{}, nil
	}
	whole := domain == tunnel.EveryName
	decision, err := b.egress.DecideVPNName(sb, best.vpn, name, b.vpns.tunnels.Routes(best.vpn), whole)
	if err != nil {
		return nil, egress.Decision{}, err
	}
	// A VPN that takes every name is asked only for one a rule spells, so any other goes where it did before the grant.
	if whole && decision.Action != models.ActionAllow {
		return nil, egress.Decision{}, nil
	}

	return best, decision, nil
}

// stillBehind judges a lookup again by what it was allowed as: the same sandbox, VPN and tunnel.
func (b *Broker) stillBehind(source netip.Addr, owner string, was *behindVPN) bool {
	sb, err := b.sandbox(source)
	if err != nil || sb.ID != owner || sb.State == models.StateStopped {
		return false
	}
	now, decision, err := b.nameBehind(sb, was.name)

	return err == nil && now != nil && now.vpn == was.vpn && now.tunnel == was.tunnel && decision.Action == models.ActionAllow
}

// VPN implements tunnel.Director: the sandbox's own VPNs come first and the destination second, so an address is never looked for in a VPN it was not given.
type VPN struct {
	broker *Broker
	vpns   *VPNs
}

// NewVPN shares the broker's records, rules and log.
func NewVPN(b *Broker, vpns *VPNs) *VPN { return &VPN{broker: b, vpns: vpns} }

// Route finds the one VPN of the sandbox that carries the destination and logs the decision; one that cannot be logged is refused.
func (v *VPN) Route(_ context.Context, source netip.Addr, destination netip.AddrPort) (tunnel.Route, error) {
	sb, err := v.broker.sandbox(source)
	if err != nil {
		return tunnel.Route{}, err
	}
	route := tunnel.Route{Source: source, Destination: destination, Owner: sb.ID}
	own, err := network.Reserved(destination.Addr())
	if err != nil {
		return tunnel.Route{}, err
	}
	if own {
		return tunnel.Route{}, v.refuse(route, egress.Decision{Action: models.ActionDeny, ID: network.RuleLocal, Reason: "the address is the host's own, or one a cloud answers its servers on"})
	}
	carriers := v.carriers(sb, destination.Addr())
	if len(carriers) != 1 {
		reason := "no VPN of this sandbox carries the address"
		if len(carriers) > 1 {
			reason = "the VPNs " + strings.Join(carriers, " and ") + " both carry the address, so neither is used"
		}

		return tunnel.Route{}, v.refuse(route, egress.Decision{Action: models.ActionDeny, ID: network.RulePrivate, Reason: reason})
	}
	route.VPN = carriers[0]
	route.Tunnel = v.vpns.tunnels.Tunnel(route.VPN)
	if route.Tunnel == nil {
		return tunnel.Route{}, v.refuse(route, egress.Decision{Action: models.ActionDeny, ID: network.RuleTunnel, Reason: "the VPN did not start"})
	}
	route.Names = v.vpns.names.Lookup(sb.ID+"/"+route.VPN, destination.Addr())
	decision, err := v.broker.egress.DecideVPN(sb, route.VPN, route.Names, destination)
	if err != nil {
		return tunnel.Route{}, err
	}
	if decision.Action != models.ActionAllow {
		return tunnel.Route{}, v.refuse(route, decision)
	}
	// A tunnel that just opened gets a moment from the forwarder, which an ungrant can end.
	if status := route.Tunnel.Status(); !status.Up() && !status.Opening {
		return tunnel.Route{}, v.refuse(route, egress.Decision{Action: models.ActionDeny, ID: network.RuleTunnel, Reason: "the VPN is not up: " + status.Reason})
	}

	return route, v.record(route, decision)
}

// carriers is every VPN of the sandbox with the address behind it. One without a tunnel, or past a limit, holds every private range, so it counts only where no other does.
func (v *VPN) carriers(sb models.Sandbox, addr netip.Addr) []string {
	var live, gone []string
	for _, name := range sb.VPNs {
		if !slices.ContainsFunc(v.vpns.tunnels.Routes(name), func(p netip.Prefix) bool { return p.Contains(addr) }) {
			continue
		}
		if t := v.vpns.tunnels.Tunnel(name); t == nil || t.Status().Limit != nil {
			gone = append(gone, name)

			continue
		}
		live = append(live, name)
	}
	if len(live) == 0 {
		return gone
	}

	return live
}

func (v *VPN) refuse(route tunnel.Route, decision egress.Decision) error {
	if err := v.record(route, decision); err != nil {
		return err
	}

	return &tunnel.Refusal{Reason: decision.Reason}
}

func (v *VPN) record(route tunnel.Route, decision egress.Decision) error {
	record := egress.Record{
		Time:    time.Now().UTC(),
		Source:  egress.SourceVPN,
		Verdict: string(decision.Action),
		Host:    strings.Join(route.Names, ","),
		Port:    int(route.Destination.Port()),
		Address: route.Destination.Addr().String(),
		Rule:    decision.ID,
		Reason:  decision.Reason,
	}
	if route.VPN != "" {
		record.Reason = "vpn " + route.VPN + ": " + decision.Reason
	}
	if decision.Rule.Destination.Kind != "" {
		record.RuleText = egress.FormatRule(decision.Rule.Rule)
	}
	if err := v.broker.log.Append(route.Owner, record); err != nil {
		return fmt.Errorf("log the egress decision of sandbox %s: %w", route.Owner, err)
	}

	return nil
}

// Failed is the second record of an allowed connection, because the far side did not answer.
func (v *VPN) Failed(_ context.Context, route tunnel.Route, cause error) error {
	return v.record(route, egress.Decision{Action: models.ActionDeny, ID: network.RuleTunnel, Reason: "could not connect: " + cause.Error()})
}

// Allowed judges an open connection again by what it was let through as: the same sandbox, VPN, tunnel and names.
func (v *VPN) Allowed(_ context.Context, route tunnel.Route) (bool, error) {
	sb, err := v.broker.sandbox(route.Source)
	if err != nil {
		return false, err
	}
	if sb.ID != route.Owner || sb.State == models.StateStopped || v.vpns.tunnels.Tunnel(route.VPN) != route.Tunnel || !slices.Equal(v.carriers(sb, route.Destination.Addr()), []string{route.VPN}) {
		return false, nil
	}
	decision, err := v.broker.egress.DecideVPN(sb, route.VPN, route.Names, route.Destination)

	return err == nil && decision.Action == models.ActionAllow, err
}
