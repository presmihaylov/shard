package network

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/presmihaylov/shard/models"
)

var (
	first  = netip.MustParseAddr("10.87.0.2")
	second = netip.MustParseAddr("10.87.0.3")
	third  = netip.MustParseAddr("10.87.0.4")
)

func allowing(id string, address netip.Addr, cidr string) Chain {
	return Chain{ID: id, Address: address, Policy: true, Rules: []Compiled{
		{ID: "1", Sum: cidr, Action: models.ActionAllow, Protocol: "tcp", Ports: []int{7000}, Prefixes: []netip.Prefix{netip.MustParsePrefix(cidr)}},
	}}
}

func TestChangedIsNothingWhenTheRulesStayTheSame(t *testing.T) {
	chains := []Chain{allowing("amber-otter", first, "203.0.113.0/24"), {ID: "quiet-wren", Address: second}}

	if got := changed(chains, slices.Clone(chains)); len(got) != 0 {
		t.Errorf("changed = %v, want nothing for the same rules", got)
	}
	// The compile lists the sandboxes in whatever order the records come, which is no change.
	if got := changed(chains, []Chain{chains[1], chains[0]}); len(got) != 0 {
		t.Errorf("changed = %v, want nothing for the same rules in another order", got)
	}
}

// A policy edit that narrows one sandbox cuts that sandbox and leaves the one whose chain stayed.
func TestChangedIsOnlyTheSandboxWhoseRulesMoved(t *testing.T) {
	before := []Chain{allowing("amber-otter", first, "203.0.113.0/24"), allowing("quiet-wren", second, "203.0.113.0/24")}
	after := []Chain{{ID: "amber-otter", Address: first, Policy: true}, allowing("quiet-wren", second, "203.0.113.0/24")}

	if got := changed(before, after); !slices.Equal(got, []netip.Addr{first}) {
		t.Errorf("changed = %v, want only %s", got, first)
	}
}

func TestChangedTakesAnAttachAndADetach(t *testing.T) {
	before := []Chain{allowing("amber-otter", first, "203.0.113.0/24")}
	after := []Chain{allowing("quiet-wren", second, "203.0.113.0/24")}

	if got := changed(before, after); !slices.Equal(got, []netip.Addr{first, second}) {
		t.Errorf("changed = %v, want the detached %s and the attached %s", got, first, second)
	}
}

// A secret alone fronts a sandbox with no policy, and a policy that follows it is still a change.
func TestChangedTakesAPolicyOnAFrontedSandbox(t *testing.T) {
	before := []Chain{{ID: "amber-otter", Address: first}}
	after := []Chain{{ID: "amber-otter", Address: first, Policy: true}}

	if got := changed(before, after); !slices.Equal(got, []netip.Addr{first}) {
		t.Errorf("changed = %v, want %s", got, first)
	}
}

// An address that passed to another sandbox with the same rules still carries the first sandbox's flows.
func TestChangedTakesAnAddressThatPassedToAnotherSandbox(t *testing.T) {
	before := []Chain{allowing("amber-otter", first, "203.0.113.0/24")}
	after := []Chain{allowing("brisk-heron", first, "203.0.113.0/24")}

	if got := changed(before, after); !slices.Equal(got, []netip.Addr{first}) {
		t.Errorf("changed = %v, want %s", got, first)
	}
}

func TestChangedOfTheFirstApplyIsEveryChain(t *testing.T) {
	after := []Chain{allowing("quiet-wren", third, "203.0.113.0/24"), {ID: "amber-otter", Address: first}}

	if got := changed(nil, after); !slices.Equal(got, []netip.Addr{first, third}) {
		t.Errorf("changed = %v, want every chain the first apply loads", got)
	}
}

func TestMergedIsEachAddressOnceSorted(t *testing.T) {
	got := merged([]netip.Addr{third, first}, nil, []netip.Addr{first, second})

	if !slices.Equal(got, []netip.Addr{first, second, third}) {
		t.Errorf("merged = %v, want %v", got, []netip.Addr{first, second, third})
	}
}
