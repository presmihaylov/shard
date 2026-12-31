package network

import (
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/netstack"
)

// Judge answers for a stack what the egress chain answers on a Linux host: the private floor, then the sandbox's rules in order, then the default drop.
type Judge struct {
	Local Local
	// Floor is the host's opened ranges, set once before the first flow.
	Floor Floor
	// Names is what each guest resolved through shard's resolver, which a name rule matches; nil names nothing.
	Names   *Names
	mu      sync.RWMutex
	applied bool
	chains  map[netip.Addr]Chain
}

// Apply replaces every chain at once, the way the host ruleset is replaced in one transaction.
func (j *Judge) Apply(chains []Chain) {
	byAddress := make(map[netip.Addr]Chain, len(chains))
	for _, chain := range chains {
		byAddress[chain.Address] = chain
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.applied = true
	j.chains = byAddress
}

// Judge rules on one flow by the guest's address; a guest without a policy reaches everything but the floor, like a sandbox on Linux.
func (j *Judge) Judge(f netstack.Flow) netstack.Verdict {
	if j.Local.Contains(f.Destination.Addr()) {
		return netstack.Verdict{Rule: RuleLocal}
	}
	if j.Floor.Blocks(f.Destination.Addr()) {
		return netstack.Verdict{Rule: RulePrivate}
	}
	opened := j.Floor.Opens(f.Destination.Addr())
	j.mu.RLock()
	applied := j.applied
	chain, ok := j.chains[f.Guest]
	j.mu.RUnlock()
	// A stack that adopted running VMs before the first apply refuses until it lands, so a daemon restart opens no window.
	if !applied {
		return netstack.Verdict{Rule: RuleUnapplied}
	}
	// Only a policy rule opens what the host opened, so a guest without one keeps the whole floor.
	if (!ok || !chain.Policy) && opened {
		return netstack.Verdict{Rule: RulePrivate}
	}
	if !ok || !chain.Policy {
		return netstack.Verdict{Allow: true, Rule: RuleNone}
	}
	if f.Destination.Addr() == dns.Refused {
		return netstack.Verdict{Rule: RuleRefused, Reject: true}
	}
	names := j.Names.Lookup(chain.ID, f.Destination.Addr())
	for _, rule := range chain.Rules {
		if opened {
			rule = rule.reachingPrivate()
		}
		if !matches(rule, f, names) {
			continue
		}
		verdict := netstack.Verdict{Allow: rule.Action == models.ActionAllow, Rule: rule.ID}
		if rule.Host != "" {
			verdict.Name = strings.Join(names, ",")
		}

		return verdict
	}
	if opened {
		return netstack.Verdict{Rule: RulePrivate}
	}

	return netstack.Verdict{Rule: RuleDefault}
}

// Fronted says the guest's 80 and 443 go through the proxy, as the last apply compiled its chain.
func (j *Judge) Fronted(guest netip.Addr) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	chain, ok := j.chains[guest]

	return ok && chain.web()
}

// SSH says a connection is to a server the guest holds a key for, which the host turns to the ssh proxy.
func (j *Judge) SSH(f netstack.Flow) bool {
	j.mu.RLock()
	chain := j.chains[f.Guest]
	j.mu.RUnlock()
	for _, target := range chain.SSH {
		if target.Port != int(f.Destination.Port()) {
			continue
		}
		if target.Addr == f.Destination.Addr() || target.Host != "" && slices.Contains(j.Names.Lookup(chain.ID, f.Destination.Addr()), target.Host) {
			return true
		}
	}

	return false
}

// matches is the nft match of render: a prefix set or a name rule's set, the protocol when one is named, and the port set when one is.
func matches(rule Compiled, f netstack.Flow, names []string) bool {
	if rule.Protocol != "" && rule.Protocol != f.Protocol {
		return false
	}
	if rule.Host != "" {
		return slices.Contains(rule.rawPorts(), int(f.Destination.Port())) && rule.namedBy(names)
	}
	if !contains(rule.Prefixes, f.Destination.Addr()) {
		return false
	}

	return len(rule.Ports) == 0 || slices.Contains(rule.Ports, int(f.Destination.Port()))
}

func contains(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}

	return false
}
