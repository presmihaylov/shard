package network

import (
	"fmt"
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

	mu sync.Mutex
	// byID holds each sandbox's table; a committed table is never changed in place, so a snapshot may share it.
	byID map[string]table
}

// table is, by address, each name a sandbox resolved it from and when that answer runs out.
type table map[netip.Addr]map[string]time.Time

// Record keeps each answer's address under name until its clamped TTL runs out, or keeps none of them.
func (n *Names) Record(id, name string, answers []dns.Answer, floor Floor) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	next, err := n.stageLocked(id, name, answers, floor)
	if err != nil {
		return err
	}
	n.commitLocked(id, next)

	return nil
}

// Stage is sandbox id's table with the answers in it, and changes nothing until Commit; the caller serializes the two.
func (n *Names) Stage(id, name string, answers []dns.Answer, floor Floor) (table, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.stageLocked(id, name, answers, floor)
}

// Commit makes a staged table sandbox id's.
func (n *Names) Commit(id string, next table) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.commitLocked(id, next)
}

// stageLocked refuses an answer past the bound whole, since a pair dropped silently would hide a second name from the shared-address check.
func (n *Names) stageLocked(id, name string, answers []dns.Answer, floor Floor) (table, error) {
	now := n.clock()
	next := table{}
	size := 0
	for addr, names := range n.byID[id] {
		live := maps.Clone(names)
		maps.DeleteFunc(live, func(_ string, expiry time.Time) bool { return !expiry.After(now) })
		if len(live) == 0 {
			continue
		}
		next[addr] = live
		size += len(live)
	}

	for _, answer := range answers {
		addr := answer.Addr.Unmap()
		// The floor blocks it whatever its name, so no name stands for private space.
		if !addr.Is4() || floor.Blocks(addr) {
			continue
		}
		expiry := now.Add(min(max(answer.TTL, MinNameTTL), MaxNameTTL))
		if held, found := next[addr][name]; found {
			next[addr][name] = later(held, expiry)

			continue
		}
		if size >= maxNamed {
			return nil, fmt.Errorf("sandbox %s holds %d resolved names, and the answer would pass that bound", id, maxNamed)
		}
		if next[addr] == nil {
			next[addr] = map[string]time.Time{}
		}
		next[addr][name] = expiry
		size++
	}

	return next, nil
}

func (n *Names) commitLocked(id string, next table) {
	if n.byID == nil {
		n.byID = map[string]table{}
	}
	n.byID[id] = next
}

// snapshot is every sandbox's table as it stands, which the caller may read without the lock.
func (n *Names) snapshot() map[string]table {
	if n == nil {
		return map[string]table{}
	}
	n.mu.Lock()
	defer n.mu.Unlock()

	tables := make(map[string]table, len(n.byID))
	maps.Copy(tables, n.byID)

	return tables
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
	maps.DeleteFunc(n.byID, func(id string, _ table) bool { return !keep[id] })
}

// Keep forgets every table whose key keep refuses.
func (n *Names) Keep(keep func(key string) bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	maps.DeleteFunc(n.byID, func(key string, _ table) bool { return !keep(key) })
}

// matched is the addresses a name rule names, each until the last of its matching names expires.
func (t table) matched(rule Compiled, now time.Time) map[netip.Addr]time.Time {
	out := map[netip.Addr]time.Time{}
	for addr, names := range t {
		for name, expiry := range names {
			if expiry.After(now) && rule.matchesName(name) {
				out[addr] = later(out[addr], expiry)
			}
		}
	}

	return out
}

// shared is the addresses an allow names that another name holds too, each until the last such name expires and the allow takes it back by itself.
func (t table) shared(rule Compiled, now time.Time) map[netip.Addr]time.Time {
	matched := t.matched(rule, now)
	out := map[netip.Addr]time.Time{}
	for addr := range matched {
		for name, expiry := range t[addr] {
			if expiry.After(now) && !rule.matchesName(name) {
				out[addr] = later(out[addr], expiry)
			}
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
