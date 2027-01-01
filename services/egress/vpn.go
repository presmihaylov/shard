package egress

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/secret"
)

const (
	vpnPrefix    = "vpn:"
	suffixPrefix = "suffix:"
)

// parseVPNRule reads vpn:<name> [<address|cidr|host|suffix:name>] [tcp[:<ports>]]; with no port it is every tcp port.
func parseVPNRule(action models.Action, text string, fields []string) (models.Rule, error) {
	rule := models.Rule{Action: action, Protocol: "tcp"}
	rule.Destination = models.Destination{Kind: models.DestinationVPN, Value: strings.TrimPrefix(fields[0], vpnPrefix)}
	rest := fields[1:]
	if len(rest) != 0 {
		proto, ports, _ := strings.Cut(rest[len(rest)-1], ":")
		if proto == "tcp" || proto == "udp" {
			parsed, err := parsePorts(ports)
			if err != nil {
				return models.Rule{}, err
			}
			rule.Protocol, rule.Ports = proto, parsed
			rest = rest[:len(rest)-1]
		}
	}
	if len(rest) > 1 {
		return models.Rule{}, fmt.Errorf("%q is not vpn:<name> [<destination>] [tcp[:<ports>]]", text)
	}
	if len(rest) == 1 {
		rule.Destination.Target = secret.CanonicalHost(rest[0])
	}
	if err := validRule(rule); err != nil {
		return models.Rule{}, err
	}

	return rule, nil
}

func validVPNRule(rule models.Rule) error {
	if err := tunnel.ValidName(rule.Destination.Value); err != nil {
		return err
	}
	if rule.Protocol != "tcp" {
		return fmt.Errorf("a vpn rule is tcp only, got %q", rule.Protocol)
	}
	target := rule.Destination.Target
	if target == "" {
		return nil
	}
	if _, err := targetPrefix(target); err == nil {
		return nil
	}
	if target == "*" {
		return errors.New("a vpn rule for every name is vpn:<name> alone")
	}
	host := strings.TrimPrefix(target, suffixPrefix)
	if host != target && strings.Contains(host, "*") {
		return errors.New("a suffix rule takes no wildcard: it already names every name under it")
	}
	// A private network has names of one label, which no public host does.
	if !strings.Contains(host, ".") {
		host += ".internal"
	}
	_, err := secret.ValidDestination(host)

	return err
}

func targetPrefix(target string) (netip.Prefix, error) { return parseCIDR(target) }

// targetNames says the rule's target is a name, and covers host.
func targetNames(dest models.Destination, host string) bool {
	if dest.Target == "" {
		return false
	}
	if _, err := targetPrefix(dest.Target); err == nil {
		return false
	}
	if suffix, ok := strings.CutPrefix(dest.Target, suffixPrefix); ok {
		return host == suffix || strings.HasSuffix(host, "."+suffix)
	}

	return MatchHost(dest.Target, host)
}

// DecideVPN judges one tcp connection from sb to an address behind its VPN, which the VPN's own nameserver called names.
// The grant opens nothing by itself: a rule must name the VPN, the private address, or a name the address has.
func (s *Service) DecideVPN(sb models.Sandbox, vpn string, names []string, to netip.AddrPort) (Decision, error) {
	target := to.Addr().String()
	if len(names) != 0 {
		target = strings.Join(names, ", ")
	}
	rules, decision, err := s.vpnRules(sb)
	if err != nil || rules == nil {
		return decision, err
	}
	for _, rule := range rules {
		if matchesVPN(rule.Rule, vpn, names, to) {
			return Decision{Action: rule.Action, Rule: rule, ID: rule.ID, Reason: "the first matching rule of policy " + sb.Policy}, nil
		}
	}

	return Decision{Action: models.ActionDeny, ID: network.RulePrivate, Reason: "no rule of policy " + sb.Policy + " names the private address " + target}, nil
}

// SpelledVPN is the VPN whose rule names host, and empty for none: such a name is asked there and nowhere else, held or not.
func (s *Service) SpelledVPN(sb models.Sandbox, host string) (string, error) {
	rules, _, err := s.vpnRules(sb)
	if err != nil {
		return "", err
	}
	for _, rule := range rules {
		if rule.Destination.Kind == models.DestinationVPN && targetNames(rule.Destination, host) {
			return rule.Destination.Value, nil
		}
	}

	return "", nil
}

// DecideVPNName judges a lookup of a name the VPN's nameserver answers. whole is a VPN that takes every name, where a rule
// must spell this one: any wider rule there would let the guest send any name at all into the network.
func (s *Service) DecideVPNName(sb models.Sandbox, vpn, name string, routes []netip.Prefix, whole bool) (Decision, error) {
	rules, decision, err := s.vpnRules(sb)
	if err != nil || rules == nil {
		return decision, err
	}
	for _, rule := range rules {
		if decidesVPNName(rule.Rule, vpn, name, routes, whole) {
			return Decision{Action: rule.Action, Rule: rule, ID: rule.ID, Reason: "the first matching rule of policy " + sb.Policy}, nil
		}
	}

	return Decision{Action: models.ActionDeny, ID: network.RulePrivate, Reason: "no rule of policy " + sb.Policy + " names " + name + " or an address behind its VPN"}, nil
}

func decidesVPNName(rule models.Rule, vpn, name string, routes []netip.Prefix, whole bool) bool {
	allows := rule.Action == models.ActionAllow
	address := rule.Destination.Value
	if rule.Destination.Kind == models.DestinationVPN {
		// A deny of some ports leaves the name in use on the others.
		if rule.Destination.Value != vpn || !allows && len(rule.Ports) != 0 {
			return false
		}
		if targetNames(rule.Destination, name) {
			return true
		}
		if rule.Destination.Target == "" {
			return !whole
		}
		address = rule.Destination.Target
	}
	if namesHost(rule, name) {
		return reachesPrivate(rule)
	}
	if whole || !allows || rule.Destination.Kind != models.DestinationCIDR && rule.Destination.Kind != models.DestinationVPN {
		return false
	}
	prefix, err := targetPrefix(address)

	return err == nil && network.NamesPrivate(prefix) && slices.ContainsFunc(routes, prefix.Overlaps)
}

// vpnRules is what a policy says, or no rules and the decision there is without one.
func (s *Service) vpnRules(sb models.Sandbox) ([]EffectiveRule, Decision, error) {
	if sb.Policy == "" {
		return nil, Decision{Action: models.ActionDeny, ID: network.RulePrivate, Reason: "sandbox " + sb.ID + " has no policy, and only a rule opens an address behind a VPN"}, nil
	}
	effective, err := s.Effective(sb)
	if err != nil {
		return nil, Decision{}, fmt.Errorf("sandbox %s: %w", sb.ID, err)
	}
	if effective.Missing {
		return nil, Decision{Action: models.ActionDeny, ID: network.RuleMissing, Reason: "policy " + sb.Policy + " does not exist"}, nil
	}

	return effective.Rules, Decision{Action: models.ActionDeny, ID: network.RulePrivate, Reason: "policy " + sb.Policy + " has no rule"}, nil
}

// matchesVPN takes any name of the address: a port of one address is one service, whichever of its names the guest looked up.
func matchesVPN(rule models.Rule, vpn string, names []string, to netip.AddrPort) bool {
	if !covers(rule, int(to.Port())) {
		return false
	}
	if rule.Destination.Kind == models.DestinationVPN {
		if rule.Destination.Value != vpn {
			return false
		}
		if rule.Destination.Target == "" {
			return true
		}
		if prefix, err := targetPrefix(rule.Destination.Target); err == nil {
			return prefix.Contains(to.Addr())
		}

		return slices.ContainsFunc(names, func(name string) bool { return targetNames(rule.Destination, name) })
	}
	if !reachesPrivate(rule) {
		return false
	}
	if named(rule.Destination.Kind) {
		return slices.ContainsFunc(names, func(name string) bool { return namesHost(rule, name) })
	}

	return matches(rule, "", int(to.Port()), to.Addr())
}
