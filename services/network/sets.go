package network

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
)

// namedSets is, by nft set name, the addresses each name rule matches and when the kernel drops each.
type namedSets map[string]map[netip.Addr]time.Time

// setName is the nft set a policy chain's name rule matches through; a rule id is its place in the order, a plain number.
func setName(host string, rule Compiled) string {
	return "names_" + host + "_" + rule.ID
}

// namedSets computes every name rule's set from what each sandbox resolved, for the chains about to be or already loaded.
func (s *Service) namedSets(chains []Chain) namedSets {
	sets := namedSets{}
	for _, chain := range chains {
		if !chain.Policy {
			continue
		}
		for _, rule := range chain.Rules {
			if rule.Host == "" || len(rule.rawPorts()) == 0 {
				continue
			}
			sets[setName(s.hostInterface(chain.Address), rule)] = s.names.members(chain.ID, rule)
		}
	}

	return sets
}

// writeSets declares each set with its elements, each timing out in the kernel when its last name does.
func (s *Service) writeSets(b *strings.Builder, sets namedSets) {
	now := s.names.clock()
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		fmt.Fprintf(b, "\tset %s {\n\t\ttype ipv4_addr\n\t\tflags timeout\n", name)
		if elements := elementList(sets[name], now); elements != "" {
			fmt.Fprintf(b, "\t\telements = { %s }\n", elements)
		}
		b.WriteString("\t}\n\n")
	}
}

// Resolved keeps a sandbox's answers and loads what its name rules now match before the guest hears the answer, so its connect finds the address in the set.
func (s *Service) Resolved(ctx context.Context, id, name string, answers []dns.Answer) error {
	s.names.Record(id, name, answers, s.cfg.Floor)

	s.ensure.Lock()
	defer s.ensure.Unlock()

	sets := s.namedSets(s.applied)
	update := setUpdate(s.sets, sets, s.names.clock())
	if update == "" {
		return nil
	}
	if err := s.manager.ApplyRuleset(ctx, update); err != nil {
		return fmt.Errorf("load the addresses sandbox %s resolved: %w", id, err)
	}
	s.sets = sets

	return nil
}

// Names is every unexpired name sandbox id resolved addr from, for the log line of a flow a name rule decided.
func (s *Service) Names(id string, addr netip.Addr) []string {
	return s.names.Lookup(id, addr)
}

// setUpdate rewrites, in one transaction, each set that gained or lost an address or must outlive what the kernel holds; a set only the kernel's timeouts shrank is left alone.
func setUpdate(loaded, sets namedSets, now time.Time) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		if !grew(loaded[name], sets[name], now) {
			continue
		}
		fmt.Fprintf(&b, "flush set %s %s %s\n", tableFamily, tableName, name)
		if elements := elementList(sets[name], now); elements != "" {
			fmt.Fprintf(&b, "add element %s %s %s { %s }\n", tableFamily, tableName, name, elements)
		}
	}

	return b.String()
}

// grew says the set differs from what the kernel still holds by more than its own expiry: a new address, one gone, or a later timeout.
func grew(loaded, want map[netip.Addr]time.Time, now time.Time) bool {
	held := 0
	for addr, until := range loaded {
		if !until.After(now) {
			continue
		}
		held++
		next, found := want[addr]
		if !found {
			return true
		}
		// A timeout is whole seconds, so a later one within that is no change.
		if next.Sub(until) > time.Second {
			return true
		}
	}

	return held != len(want)
}

func elementList(members map[netip.Addr]time.Time, now time.Time) string {
	addrs := slices.SortedFunc(maps.Keys(members), func(a, b netip.Addr) int { return a.Compare(b) })
	elements := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		seconds := math.Ceil(members[addr].Sub(now).Seconds())
		if seconds < 1 {
			continue
		}
		elements = append(elements, fmt.Sprintf("%s timeout %ds", addr, int(seconds)))
	}

	return strings.Join(elements, ", ")
}

// renderNamed matches a name rule's raw ports against its set, and logs an allow too, so the egress log can name what opened the flow.
func renderNamed(rule Compiled, set string) []string {
	ports := rule.rawPorts()
	if len(ports) == 0 {
		return []string{"# a name on the web ports, which the proxy judges"}
	}

	match := fmt.Sprintf("ip daddr @%s meta l4proto %s %s dport { %s }", set, rule.Protocol, rule.Protocol, portList(ports))
	fields := "rule=" + rule.ID + " sum=" + rule.Sum
	if rule.Action == models.ActionAllow {
		return []string{match + " " + logLine(fields+" verdict=allow"), match + " accept"}
	}

	return []string{match + " " + logLine(fields), match + " drop"}
}

func portList(ports []int) string {
	texts := make([]string, 0, len(ports))
	for _, port := range ports {
		texts = append(texts, strconv.Itoa(port))
	}

	return strings.Join(texts, ", ")
}
