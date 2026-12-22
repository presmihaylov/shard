package network

import (
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
)

// An answer names its address this long at least, for a guest that caches past a tiny TTL as the JVM does, and at most, so a name that moved on stops opening its old address.
const (
	MinNameTTL = time.Minute
	MaxNameTTL = time.Hour
)

// maxNamed bounds one sandbox's table: past it a new pair is not kept, so its address stays unnamed and closed.
const maxNamed = 4096

// WebPorts are the ports a fronted sandbox reaches through the proxy, which judges a name rule there by the request.
var WebPorts = []int{80, 443}

// Names is what each sandbox's own lookups through shard's resolver answered, by sandbox id so an address leased again never inherits a name.
type Names struct {
	// now is the clock, which a test sets.
	now func() time.Time

	mu   sync.Mutex
	byID map[string]map[netip.Addr]map[string]time.Time
}

// Record keeps each answer's address under name until its clamped TTL runs out; one the floor blocks is never kept, so no name stands for private space.
func (n *Names) Record(id, name string, answers []dns.Answer, floor Floor) {
	n.mu.Lock()
	defer n.mu.Unlock()

	now := n.clock()
	if n.byID == nil {
		n.byID = map[string]map[netip.Addr]map[string]time.Time{}
	}
	table := n.byID[id]
	if table == nil {
		table = map[netip.Addr]map[string]time.Time{}
		n.byID[id] = table
	}
	size := sweep(table, now)

	for _, answer := range answers {
		addr := answer.Addr.Unmap()
		if !addr.Is4() || floor.Blocks(addr) {
			continue
		}
		expiry := now.Add(min(max(answer.TTL, MinNameTTL), MaxNameTTL))
		held, found := table[addr][name]
		if found {
			table[addr][name] = later(held, expiry)

			continue
		}
		if size >= maxNamed {
			continue
		}
		if table[addr] == nil {
			table[addr] = map[string]time.Time{}
		}
		table[addr][name] = expiry
		size++
	}
}

// Lookup is every name addr was resolved from by sandbox id that has not expired, sorted.
func (n *Names) Lookup(id string, addr netip.Addr) []string {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()

	now := n.clock()
	var names []string
	for name, expiry := range n.byID[id][addr] {
		if expiry.After(now) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	return names
}

// Retain forgets every sandbox the chains no longer name, so a gone sandbox's answers leave with it.
func (n *Names) Retain(chains []Chain) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()

	keep := map[string]bool{}
	for _, chain := range chains {
		keep[chain.ID] = true
	}
	maps.DeleteFunc(n.byID, func(id string, _ map[netip.Addr]map[string]time.Time) bool { return !keep[id] })
}

// members is the addresses a name rule matches for sandbox id, each until the last of its matching names expires.
func (n *Names) members(id string, rule Compiled) map[netip.Addr]time.Time {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()

	now := n.clock()
	out := map[netip.Addr]time.Time{}
	for addr, names := range n.byID[id] {
		var live []string
		var until time.Time
		for name, expiry := range names {
			if !expiry.After(now) {
				continue
			}
			live = append(live, name)
			if rule.namedBy([]string{name}) {
				until = later(until, expiry)
			}
		}
		if rule.namedBy(live) {
			out[addr] = until
		}
	}

	return out
}

func (n *Names) clock() time.Time {
	if n.now == nil {
		return time.Now()
	}

	return n.now()
}

// sweep drops what expired and answers how many pairs are left.
func sweep(table map[netip.Addr]map[string]time.Time, now time.Time) int {
	size := 0
	for addr, names := range table {
		maps.DeleteFunc(names, func(_ string, expiry time.Time) bool { return !expiry.After(now) })
		if len(names) == 0 {
			delete(table, addr)
		}
		size += len(names)
	}

	return size
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}

// namedBy says a name rule speaks for an address resolved from names: an allow needs every name, so a shared address stays closed, and a deny needs one.
func (rule Compiled) namedBy(names []string) bool {
	if rule.Host == "" || len(names) == 0 {
		return false
	}
	if rule.Action == models.ActionAllow {
		return !slices.ContainsFunc(names, func(name string) bool { return !rule.matchesName(name) })
	}

	return slices.ContainsFunc(names, rule.matchesName)
}

func (rule Compiled) matchesName(name string) bool {
	if rule.Suffix {
		return name == rule.Host || strings.HasSuffix(name, "."+rule.Host)
	}

	return MatchHost(rule.Host, name)
}

// rawPorts are a name rule's ports the chain judges: the web ports go to the proxy, which matches the name in the request.
func (rule Compiled) rawPorts() []int {
	return slices.DeleteFunc(slices.Clone(rule.Ports), func(port int) bool { return slices.Contains(WebPorts, port) })
}

// MatchHost says whether host is what pattern names: a leading *. is any depth under the apex and never the apex, any other * is one label, and * alone is every host.
func MatchHost(pattern, host string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return pattern == host
	}

	want := strings.Split(pattern, ".")
	got := strings.Split(host, ".")

	if want[0] == "*" {
		want = want[1:]
		if len(got) <= len(want) {
			return false
		}
		got = got[len(got)-len(want):]
	}

	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] != "*" && want[i] != got[i] {
			return false
		}
	}

	return true
}
