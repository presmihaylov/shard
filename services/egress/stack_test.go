package egress

import (
	"io"
	"net/netip"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netstack"
	"github.com/presmihaylov/shard/services/network"
)

var stackGateway = netip.MustParseAddr("10.87.0.1")

// A stack drop takes the shape of a host drop, with the rule the host chains would have named.
func TestStackDropReadsLikeAHostDrop(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		destination string
		rule, want  string
	}{
		{"203.0.113.7", network.RuleStack, "the stack dropped a tcp packet: the stack forwards no such frame off the gateway"},
		{"10.87.0.1", network.RuleLocal, "the stack dropped a tcp packet to the host's own address"},
		{"192.168.1.10", network.RulePrivate, "the stack dropped a tcp packet to a private address"},
	} {
		got := StackDrop(stackGateway, network.Floor{}, netstack.Drop{Time: now, Guest: netip.MustParseAddr("10.87.0.2"), Destination: netip.MustParseAddr(tc.destination), Protocol: "tcp", Port: 25})
		want := Record{Time: now, Source: SourceHost, Verdict: string(models.ActionDeny), Port: 25, Address: tc.destination, Rule: tc.rule, Reason: tc.want}
		if got != want {
			t.Errorf("%s: got %+v, want %+v", tc.destination, got, want)
		}
	}

	// A judged flow carries the rule that refused it, and the reason reads like the decision the director gives.
	for _, tc := range []struct {
		rule, want string
	}{
		{network.RuleDefault, "the stack dropped a tcp packet: no rule of the policy matches"},
		{"no-smtp", "the stack dropped a tcp packet: the first matching rule of the policy denies it"},
		{network.RuleRedirect, "the stack dropped a tcp packet: a fronted sandbox reaches 80 and 443 through the proxy alone"},
	} {
		got := StackDrop(stackGateway, network.Floor{}, netstack.Drop{Time: now, Guest: netip.MustParseAddr("10.87.0.2"), Destination: netip.MustParseAddr("203.0.113.7"), Protocol: "tcp", Port: 25, Rule: tc.rule})
		want := Record{Time: now, Source: SourceHost, Verdict: string(models.ActionDeny), Port: 25, Address: "203.0.113.7", Rule: tc.rule, Reason: tc.want}
		if got != want {
			t.Errorf("%s: got %+v, want %+v", tc.rule, got, want)
		}
	}

	// A name rule's verdict carries the name the guest resolved, an allow included.
	named := netstack.Drop{Time: now, Guest: netip.MustParseAddr("10.87.0.2"), Destination: netip.MustParseAddr("203.0.113.7"), Protocol: "tcp", Port: 5432, Rule: "3", Name: "db.supabase.co", Allowed: true}
	if got, want := StackDrop(stackGateway, network.Floor{}, named), (Record{Time: now, Source: SourceHost, Verdict: string(models.ActionAllow), Host: "db.supabase.co", Port: 5432, Address: "203.0.113.7", Rule: "3", Reason: "the stack allowed a tcp connection to an address the sandbox resolved from a name"}); got != want {
		t.Errorf("a named allow: got %+v, want %+v", got, want)
	}

	// A frame the stack could not read names no destination, and the record carries none rather than an invalid one.
	got := StackDrop(stackGateway, network.Floor{}, netstack.Drop{Time: now, Guest: netip.MustParseAddr("10.87.0.2"), Protocol: "runt"})
	want := Record{Time: now, Source: SourceHost, Verdict: string(models.ActionDeny), Rule: network.RuleStack, Reason: "the stack dropped a runt packet: the stack forwards no such frame off the gateway"}
	if got != want {
		t.Errorf("runt: got %+v, want %+v", got, want)
	}
}

// A stack drop lands in the sandbox that holds the guest address, and one from a guest no record holds lands nowhere.
func TestTailerWritesAStackDropIntoItsSandbox(t *testing.T) {
	sb := sandbox(t)
	tailer, _, decisions := newTailer(t, io.Discard, sb)

	record := StackDrop(stackGateway, network.Floor{}, netstack.Drop{Time: time.Unix(110, 0).UTC(), Guest: sb.Address.Addr(), Destination: netip.MustParseAddr("203.0.113.7"), Protocol: "tcp", Port: 25})
	if err := tailer.Drop(sb.Address.Addr(), record); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	if err := tailer.Drop(netip.MustParseAddr("10.87.0.9"), record); err != nil {
		t.Fatalf("Drop of a stranger: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0] != record {
		t.Fatalf("the log holds %+v", records)
	}
}
