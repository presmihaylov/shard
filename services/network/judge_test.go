package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netstack"
)

var (
	judgedGuest = netip.MustParseAddr("10.200.0.2")
	otherGuest  = netip.MustParseAddr("10.200.0.3")
)

func flow(guest netip.Addr, protocol, destination string) netstack.Flow {
	return netstack.Flow{Guest: guest, Protocol: protocol, Destination: netip.MustParseAddrPort(destination)}
}

// The judge answers as the egress chain does: the floor first, then the rules in order, then the default drop; a guest without a policy reaches everything but the floor.
func TestTheJudgeRulesLikeTheEgressChain(t *testing.T) {
	var j Judge
	j.Apply([]Chain{{Address: judgedGuest, Policy: true, Rules: []Compiled{
		{ID: "no-smtp", Action: models.ActionDeny, Protocol: "tcp", Ports: []int{25}, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
		{ID: "mail", Action: models.ActionAllow, Protocol: "tcp", Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
		{ID: "ntp", Action: models.ActionAllow, Protocol: "udp", Ports: []int{123}, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
		{ID: "unresolved", Action: models.ActionAllow},
	}}, {Address: otherGuest}})

	for _, tc := range []struct {
		name string
		flow netstack.Flow
		want netstack.Verdict
	}{
		{"the floor before any rule", flow(judgedGuest, "tcp", "10.0.0.5:8080"), netstack.Verdict{Rule: RulePrivate}},
		{"the first matching rule denies", flow(judgedGuest, "tcp", "203.0.113.7:25"), netstack.Verdict{Rule: "no-smtp"}},
		{"a later rule allows the prefix", flow(judgedGuest, "tcp", "203.0.113.7:5432"), netstack.Verdict{Allow: true, Rule: "mail"}},
		{"the protocol is part of the match", flow(judgedGuest, "udp", "203.0.113.7:5432"), netstack.Verdict{Rule: RuleDefault}},
		{"a port set matches its port alone", flow(judgedGuest, "udp", "198.51.100.1:123"), netstack.Verdict{Allow: true, Rule: "ntp"}},
		{"nothing matches", flow(judgedGuest, "udp", "198.51.100.1:124"), netstack.Verdict{Rule: RuleDefault}},
		{"a chain without a policy allows", flow(otherGuest, "tcp", "198.51.100.1:22"), netstack.Verdict{Allow: true, Rule: RuleNone}},
		{"no chain allows", flow(netip.MustParseAddr("10.200.0.4"), "tcp", "198.51.100.1:22"), netstack.Verdict{Allow: true, Rule: RuleNone}},
		{"no chain keeps the floor", flow(netip.MustParseAddr("10.200.0.4"), "tcp", "192.168.1.1:22"), netstack.Verdict{Rule: RulePrivate}},
	} {
		if got := j.Judge(tc.flow); got != tc.want {
			t.Errorf("%s: %+v got %+v, want %+v", tc.name, tc.flow, got, tc.want)
		}
	}

	// The host's own addresses are refused as local, wherever they sit, and so is a lookup that fails.
	j.Local.Addresses = func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil }
	j.Local.read = time.Time{}
	for _, tc := range []struct {
		name string
		flow netstack.Flow
		want netstack.Verdict
	}{
		{"an address the host owns", flow(judgedGuest, "tcp", "203.0.113.9:5432"), netstack.Verdict{Rule: RuleLocal}},
		{"the unspecified address", flow(judgedGuest, "tcp", "0.0.0.0:5432"), netstack.Verdict{Rule: RuleLocal}},
		{"this network", flow(judgedGuest, "tcp", "0.1.2.3:5432"), netstack.Verdict{Rule: RuleLocal}},
		{"broadcast", flow(judgedGuest, "udp", "255.255.255.255:123"), netstack.Verdict{Rule: RuleLocal}},
		{"multicast", flow(judgedGuest, "udp", "224.0.0.251:5353"), netstack.Verdict{Rule: RuleLocal}},
		{"the same prefix, not the host's", flow(judgedGuest, "tcp", "203.0.113.7:5432"), netstack.Verdict{Allow: true, Rule: "mail"}},
	} {
		if got := j.Judge(tc.flow); got != tc.want {
			t.Errorf("%s: %+v got %+v, want %+v", tc.name, tc.flow, got, tc.want)
		}
	}
	j.Local.Addresses = func() ([]netip.Addr, error) { return nil, errors.New("no interfaces") }
	j.Local.read = time.Time{}
	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.7:5432")); got != (netstack.Verdict{Rule: RuleLocal}) {
		t.Errorf("a failed lookup allowed: %+v", got)
	}
	j.Local.Addresses = nil
	j.Local.read = time.Time{}

	// An apply replaces every chain, so a policy detached leaves the guest with the floor alone.
	j.Apply(nil)
	if got := j.Judge(flow(judgedGuest, "tcp", "203.0.113.7:25")); got != (netstack.Verdict{Allow: true, Rule: RuleNone}) {
		t.Errorf("after the policy went: %+v", got)
	}
}

// The zero judge refuses every judged flow until its first apply, so VMs adopted before it open no window.
func TestTheZeroJudgeRefusesUntilTheFirstApply(t *testing.T) {
	var j Judge
	f := flow(judgedGuest, "tcp", "203.0.113.7:25")
	if got := j.Judge(f); got != (netstack.Verdict{Rule: RuleUnapplied}) {
		t.Fatalf("before the first apply: %+v", got)
	}
	j.Apply(nil)
	if got := j.Judge(f); got != (netstack.Verdict{Allow: true, Rule: RuleNone}) {
		t.Fatalf("after an apply with no chain: %+v", got)
	}
}

// Two applies land in the order they compiled, so a stalled older compile never overwrites a newer policy.
func TestAStalledReapplyNeverLandsOverANewerOne(t *testing.T) {
	guest := netip.MustParseAddr("10.200.0.2")
	var calls atomic.Int32
	stall := make(chan struct{})
	source := chainsFn(func(context.Context) ([]Chain, error) {
		// The first compile stalls without the policy; the second has it, and without the lock would be overwritten.
		if calls.Add(1) == 1 {
			<-stall

			return []Chain{{Address: guest}}, nil
		}

		return []Chain{{Address: guest, Policy: true}}, nil
	})
	a, err := NewAddresses(Config{Root: t.TempDir(), Subnet: netip.MustParsePrefix("10.200.0.0/29"), Egress: source})
	if err != nil {
		t.Fatal(err)
	}

	first := make(chan error, 1)
	go func() { first <- a.ReapplyAll(t.Context()) }()
	second := make(chan error, 1)
	go func() { second <- a.Reapply(t.Context(), "sb-1") }()
	select {
	case err := <-second:
		t.Fatalf("the second apply landed before the first: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(stall)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if got := a.Judge(flow(guest, "tcp", "203.0.113.7:25")); got != (netstack.Verdict{Rule: RuleDefault}) {
		t.Fatalf("the newer policy is not what the judge holds: %+v", got)
	}
}

// A guest is fronted while the last apply holds a chain for it, with a policy or without one, and never before the first apply.
func TestTheJudgeFrontsAGuestWithAChainAlone(t *testing.T) {
	var j Judge
	if j.Fronted(judgedGuest) {
		t.Error("a guest is fronted before the first apply")
	}
	j.Apply([]Chain{{Address: judgedGuest, Policy: true}, {Address: otherGuest}})
	for guest, want := range map[netip.Addr]bool{judgedGuest: true, otherGuest: true, netip.MustParseAddr("10.200.0.4"): false} {
		if got := j.Fronted(guest); got != want {
			t.Errorf("%s fronted %v, want %v", guest, got, want)
		}
	}
	j.Apply(nil)
	if j.Fronted(judgedGuest) {
		t.Error("a guest stays fronted after its chain went")
	}
}

type chainsFn func(context.Context) ([]Chain, error)

func (f chainsFn) Chains(ctx context.Context) ([]Chain, error) { return f(ctx) }

// Addresses compile the chains into the judge on every apply, and a source that fails keeps the apply from claiming it did.
func TestAddressesApplyTheChainsToTheJudge(t *testing.T) {
	chains := []Chain{{Address: netip.MustParseAddr("10.200.0.2"), Policy: true}}
	var fail error
	source := chainsFn(func(context.Context) ([]Chain, error) { return chains, fail })
	a, err := NewAddresses(Config{Root: t.TempDir(), Subnet: netip.MustParsePrefix("10.200.0.0/29"), Egress: source})
	if err != nil {
		t.Fatal(err)
	}

	f := flow(netip.MustParseAddr("10.200.0.2"), "tcp", "203.0.113.7:25")
	if got := a.Judge(f); got != (netstack.Verdict{Rule: RuleUnapplied}) {
		t.Fatalf("before any apply the judge refuses, got %+v", got)
	}
	if _, err := a.Allocate(t.Context(), "sb-1"); err != nil {
		t.Fatal(err)
	}
	if got := a.Judge(f); got != (netstack.Verdict{Rule: RuleDefault}) {
		t.Fatalf("after the allocate the chain is on, got %+v", got)
	}
	if !a.Fronted(f.Guest) {
		t.Fatal("after the allocate the guest is not fronted")
	}

	chains = nil
	if err := a.Reapply(t.Context(), "sb-1"); err != nil {
		t.Fatal(err)
	}
	if got := a.Judge(f); !got.Allow {
		t.Fatalf("after the policy went, got %+v", got)
	}
	if a.Fronted(f.Guest) {
		t.Fatal("after the policy went the guest is still fronted")
	}

	fail = errors.New("the policy store is unreadable")
	if err := a.ReapplyAll(t.Context()); err == nil || !errors.Is(err, fail) {
		t.Fatalf("a failed compile was not reported: %v", err)
	}
}

// A held sandbox fails its own apply and no other, and ReapplyAll reports it and succeeds; without a report it fails.
func TestAddressesFailOnlyTheHeldSandbox(t *testing.T) {
	cause := errors.New("resolve api.example.com through the sandbox nameservers: no such host")
	held := &HeldChains{Errs: map[string]error{"sb-2": cause}}
	source := chainsFn(func(context.Context) ([]Chain, error) {
		return []Chain{{Address: judgedGuest, Policy: true}, {Address: otherGuest, Policy: true}}, held
	})
	var reported []string
	report := func(format string, v ...any) { reported = append(reported, fmt.Sprintf(format, v...)) }
	a, err := NewAddresses(Config{Root: t.TempDir(), Subnet: netip.MustParsePrefix("10.200.0.0/29"), Egress: source, Report: report})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.Allocate(t.Context(), "sb-1"); err != nil {
		t.Fatalf("the sandbox that compiled failed with the held one: %v", err)
	}
	if !a.Fronted(otherGuest) {
		t.Error("the held sandbox's chain did not land with the rest")
	}
	if err := a.Reapply(t.Context(), "sb-2"); !errors.Is(err, cause) || !strings.Contains(err.Error(), "sb-2") {
		t.Errorf("the held sandbox's own reapply = %v, want its cause", err)
	}
	if err := a.ReapplyAll(t.Context()); err != nil {
		t.Fatalf("ReapplyAll failed on a held sandbox: %v", err)
	}
	if len(reported) != 1 || !strings.Contains(reported[0], "sb-2") || !strings.Contains(reported[0], "api.example.com") {
		t.Errorf("reported %q, want one line that names sb-2 and the name", reported)
	}

	a.report = nil
	var got *HeldChains
	if err := a.ReapplyAll(t.Context()); !errors.As(err, &got) {
		t.Errorf("ReapplyAll with no report = %v, want the held error", err)
	}
}

// An apply has the stack rule again on the open flows of each guest whose chain changed, after the swap: attach, tighten and detach each reach the recheck with the chains they compiled.
// A guest whose chain stayed the same is never named, so its flows stay up through another sandbox's start (and an apply that changed nothing rechecks nobody).
func TestAnApplyRechecksTheGuestsWhoseChainsChangedUnderTheChainsItSwappedIn(t *testing.T) {
	cut, kept := flow(judgedGuest, "tcp", "203.0.113.7:443"), flow(judgedGuest, "tcp", "198.51.100.1:443")
	other := netip.MustParseAddr("10.200.0.5")
	allowKept := Compiled{ID: "kept", Action: models.ActionAllow, Protocol: "tcp", Prefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.1/32")}}
	steady := Chain{Address: other, Policy: true, Rules: []Compiled{allowKept}}
	var chains []Chain
	a, err := NewAddresses(Config{Root: t.TempDir(), Subnet: netip.MustParsePrefix("10.200.0.0/29"), Egress: chainsFn(func(context.Context) ([]Chain, error) { return chains, nil })})
	if err != nil {
		t.Fatal(err)
	}
	type recheck struct {
		guests []netip.Addr
		ruled  [2]bool
	}
	var seen []recheck
	a.Watch(func(guests ...netip.Addr) {
		seen = append(seen, recheck{guests, [2]bool{a.Judge(cut).Allow, a.Judge(kept).Allow}})
	})

	chains = []Chain{{Address: judgedGuest}, steady}
	if err := a.ReapplyAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	seen = nil

	for _, step := range []struct {
		name   string
		chain  Chain
		want   [2]bool
		guests []netip.Addr
	}{
		{"nothing changed", Chain{Address: judgedGuest}, [2]bool{}, nil},
		{"attach", Chain{Address: judgedGuest, Policy: true, Rules: []Compiled{allowKept}}, [2]bool{false, true}, []netip.Addr{judgedGuest}},
		{"detach", Chain{Address: judgedGuest}, [2]bool{true, true}, []netip.Addr{judgedGuest}},
		{"attach a wide one", Chain{Address: judgedGuest, Policy: true, Rules: []Compiled{allowKept, {ID: "wide", Action: models.ActionAllow, Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}}}}, [2]bool{true, true}, []netip.Addr{judgedGuest}},
		{"tighten", Chain{Address: judgedGuest, Policy: true, Rules: []Compiled{allowKept}}, [2]bool{false, true}, []netip.Addr{judgedGuest}},
	} {
		chains = []Chain{step.chain, steady}
		if err := a.Reapply(t.Context(), "sb-1"); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		switch {
		case step.guests == nil && len(seen) != 0:
			t.Errorf("%s: an apply that changed no chain rechecked %v", step.name, seen)
		case step.guests != nil && (len(seen) != 1 || !slices.Equal(seen[0].guests, step.guests) || seen[0].ruled != step.want):
			t.Errorf("%s: the recheck saw %v, want guests %v with the flows ruled %v under the new chains", step.name, seen, step.guests, step.want)
		}
		seen = nil
	}
}
