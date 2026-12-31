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

// sharedName is the set of what an allow's set holds that a name it does not match holds too, which keeps the allow closed there until that name expires.
func sharedName(host string, rule Compiled) string {
	return "shared_" + host + "_" + rule.ID
}

// sshSetName is the set of what one named server of a sandbox's keys resolved to.
func sshSetName(host string, i int) string {
	return "ssh_" + host + "_" + strconv.Itoa(i)
}

// namedSets computes every name rule's sets from one snapshot of what each sandbox resolved, for the chains about to be or already loaded.
func (s *Service) namedSets(chains []Chain, tables map[string]table, now time.Time) namedSets {
	sets := namedSets{}
	for _, chain := range chains {
		host := s.hostInterface(chain.Address)
		for i, target := range chain.SSH {
			if target.Host != "" {
				sets[sshSetName(host, i)] = tables[chain.ID].matched(Compiled{Host: target.Host}, now)
			}
		}
		for _, rule := range chain.Rules {
			if rule.Host == "" || len(rule.rawPorts()) == 0 {
				continue
			}
			sets[setName(host, rule)] = tables[chain.ID].matched(rule, now)
			if rule.Action == models.ActionAllow {
				sets[sharedName(host, rule)] = tables[chain.ID].shared(rule, now)
			}
		}
	}

	return sets
}

// writeSets declares each set with its elements, each timing out in the kernel when its last name does.
func writeSets(b *strings.Builder, sets namedSets, now time.Time) {
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		fmt.Fprintf(b, "\tset %s {\n\t\ttype ipv4_addr\n\t\tflags timeout\n", name)
		if elements := elementList(sets[name], now); elements != "" {
			fmt.Fprintf(b, "\t\telements = { %s }\n", elements)
		}
		b.WriteString("\t}\n\n")
	}
}

// Resolved loads what a sandbox's name rules match with its answers in, and keeps the answers only once the kernel holds them, so its connect finds the address in the set.
func (s *Service) Resolved(ctx context.Context, id, name string, answers []dns.Answer) error {
	s.ensure.Lock()
	defer s.ensure.Unlock()

	next, err := s.names.Stage(id, name, answers, s.cfg.Floor)
	if err != nil {
		return err
	}
	tables := s.names.snapshot()
	tables[id] = next
	now := s.names.clock()
	update, loaded := setUpdate(s.sets, s.namedSets(s.applied, tables, now), now)
	if update != "" {
		if err := s.rules.ApplyRuleset(ctx, update); err != nil {
			return fmt.Errorf("load the addresses sandbox %s resolved: %w", id, err)
		}
	}
	s.names.Commit(id, next)
	s.sets = loaded

	return nil
}

// Names is every unexpired name sandbox id resolved addr from, for the log line of a flow a name rule decided.
func (s *Service) Names(id string, addr netip.Addr) []string {
	return s.names.Lookup(id, addr)
}

// setUpdate rewrites, in one transaction, each set that gained or lost an address or must outlive what the kernel holds, and answers what the kernel then holds; a set it leaves alone keeps the timeouts the kernel has.
func setUpdate(loaded, sets namedSets, now time.Time) (string, namedSets) {
	var b strings.Builder
	next := make(namedSets, len(loaded))
	maps.Copy(next, loaded)
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		if !grew(loaded[name], sets[name], now) {
			continue
		}
		fmt.Fprintf(&b, "flush set %s %s %s\n", tableFamily, tableName, name)
		if elements := elementList(sets[name], now); elements != "" {
			fmt.Fprintf(&b, "add element %s %s %s { %s }\n", tableFamily, tableName, name, elements)
		}
		next[name] = deadlines(sets[name], now)
	}

	return b.String(), next
}

// grew says the set differs from what the kernel still holds: a new address, one gone, or a timeout past the deadline the kernel holds.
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
		if next.After(until) {
			return true
		}
	}

	return held != len(want)
}

func elementList(members map[netip.Addr]time.Time, now time.Time) string {
	held := deadlines(members, now)
	addrs := slices.SortedFunc(maps.Keys(held), func(a, b netip.Addr) int { return a.Compare(b) })
	elements := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		elements = append(elements, fmt.Sprintf("%s timeout %ds", addr, held[addr].Sub(now)/time.Second))
	}

	return strings.Join(elements, ", ")
}

// deadlines is when the kernel times out each member loaded now: a timeout is whole seconds, rounded up, and one under a second is not loaded.
func deadlines(members map[netip.Addr]time.Time, now time.Time) map[netip.Addr]time.Time {
	held := make(map[netip.Addr]time.Time, len(members))
	for addr, until := range members {
		seconds := math.Ceil(until.Sub(now).Seconds())
		if seconds < 1 {
			continue
		}
		held[addr] = now.Add(time.Duration(seconds) * time.Second)
	}

	return held
}

// loaded is what the kernel holds of sets loaded now, which a later lookup measures against.
func (sets namedSets) loaded(now time.Time) namedSets {
	held := make(namedSets, len(sets))
	for name, members := range sets {
		held[name] = deadlines(members, now)
	}

	return held
}

// renderNamed matches a name rule's raw ports against its set, and logs an allow too, so the egress log can name what opened the flow.
func renderNamed(rule Compiled, set, shared string) []string {
	ports := rule.rawPorts()
	if len(ports) == 0 {
		return []string{"# a name on the web ports, which the proxy judges"}
	}

	match := fmt.Sprintf("ip daddr @%s meta l4proto %s %s dport { %s }", set, rule.Protocol, rule.Protocol, portList(ports))
	fields := "rule=" + rule.ID + " sum=" + rule.Sum
	if rule.Action == models.ActionAllow {
		match = fmt.Sprintf("ip daddr @%s ip daddr != @%s meta l4proto %s %s dport { %s }", set, shared, rule.Protocol, rule.Protocol, portList(ports))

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
