package conntrack

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/mdlayher/netlink"
)

const (
	attrTupleReply = 2
	attrTupleProto = 2
	attrIPv4Dst    = 2
	attrProtoNum   = 1
	protoTCP       = 6
)

var (
	sandbox = netip.MustParseAddr("10.87.0.2")
	other   = netip.MustParseAddr("10.87.0.3")
	gateway = netip.MustParseAddr("10.87.0.1")
	remote  = netip.MustParseAddr("203.0.113.7")
	host    = netip.MustParseAddr("198.51.100.4")
)

// tuple is one direction of a flow, nested as the kernel dumps it.
func tuple(ae *netlink.AttributeEncoder, typ uint16, src, dst netip.Addr) {
	ae.Nested(typ, func(nae *netlink.AttributeEncoder) error {
		nae.Nested(attrTupleIP, func(ip *netlink.AttributeEncoder) error {
			ip.Bytes(attrIPv4Src, src.AsSlice())
			ip.Bytes(attrIPv4Dst, dst.AsSlice())

			return nil
		})
		nae.Nested(attrTupleProto, func(proto *netlink.AttributeEncoder) error {
			proto.Uint8(attrProtoNum, protoTCP)

			return nil
		})

		return nil
	})
}

// dumped is one message of a dump: a flow from src to dst whose reply comes back from answer, in zone when it is not zero.
func dumped(t *testing.T, src, dst, answer netip.Addr, zone uint16) netlink.Message {
	t.Helper()

	ae := netlink.NewAttributeEncoder()
	tuple(ae, attrTupleOrig, src, dst)
	tuple(ae, attrTupleReply, dst, answer)
	if zone != 0 {
		ae.Uint16(attrZone, zone)
	}
	attrs, err := ae.Encode()
	if err != nil {
		t.Fatalf("encode a dumped flow: %v", err)
	}

	return netlink.Message{Data: append(family(), attrs...)}
}

// Only a flow the address opened goes: a flow toward it, or one whose reply was rewritten to it, stays.
func TestOpenedPicksOnlyTheFlowsASourceOpened(t *testing.T) {
	dump := []netlink.Message{
		dumped(t, sandbox, remote, host, 0),
		dumped(t, other, remote, host, 0),
		dumped(t, gateway, sandbox, gateway, 0),
		dumped(t, remote, host, sandbox, 0),
		dumped(t, sandbox, gateway, sandbox, 0),
	}

	flows, err := opened(dump, []netip.Addr{sandbox})
	if err != nil {
		t.Fatalf("opened: %v", err)
	}
	if len(flows) != 2 {
		t.Fatalf("got %d flows, want the 2 the sandbox opened: %+v", len(flows), flows)
	}
	for _, f := range flows {
		if f.source != sandbox {
			t.Errorf("picked a flow from %s, want only %s", f.source, sandbox)
		}
	}
}

func TestOpenedTakesEverySourceAsked(t *testing.T) {
	dump := []netlink.Message{
		dumped(t, sandbox, remote, host, 0),
		dumped(t, other, remote, host, 0),
		dumped(t, host, remote, host, 0),
	}

	flows, err := opened(dump, []netip.Addr{sandbox, other})
	if err != nil {
		t.Fatalf("opened: %v", err)
	}
	if len(flows) != 2 || flows[0].source != sandbox || flows[1].source != other {
		t.Errorf("got %+v, want the flows of %s and %s", flows, sandbox, other)
	}
}

func TestOpenedOfNoSourceIsNone(t *testing.T) {
	flows, err := opened([]netlink.Message{dumped(t, sandbox, remote, host, 0)}, nil)
	if err != nil {
		t.Fatalf("opened: %v", err)
	}
	if len(flows) != 0 {
		t.Errorf("got %+v, want no flow for no source", flows)
	}
}

// The delete names the flow by the bytes the dump gave, so the kernel finds the same entry.
func TestDeleteRequestCarriesTheOriginalTupleAndTheZone(t *testing.T) {
	for _, zone := range []uint16{0, 7} {
		f, err := parse(dumped(t, sandbox, remote, host, zone).Data)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}

		req, err := deleteRequest(f)
		if err != nil {
			t.Fatalf("deleteRequest: %v", err)
		}
		if !bytes.Equal(req[:len(family())], family()) {
			t.Errorf("the request starts %x, want the IPv4 header %x", req[:len(family())], family())
		}

		back, err := parse(req)
		if err != nil {
			t.Fatalf("parse the request: %v", err)
		}
		if back.source != sandbox || !bytes.Equal(back.tuple, f.tuple) || !bytes.Equal(back.zone, f.zone) {
			t.Errorf("zone %d: the request names %+v, want %+v", zone, back, f)
		}
		if (zone == 0) != (back.zone == nil) {
			t.Errorf("zone %d: the request carries the zone %x", zone, back.zone)
		}
	}
}

func TestParseRefusesAMessageWithNoTuple(t *testing.T) {
	ae := netlink.NewAttributeEncoder()
	ae.Uint16(attrZone, 1)
	attrs, err := ae.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if _, err := parse(append(family(), attrs...)); err == nil {
		t.Error("parse took a flow with no original tuple")
	}
	if _, err := parse([]byte{familyIPv4}); err == nil {
		t.Error("parse took a message shorter than its header")
	}
}

// An IPv6 flow has no IPv4 source, so it matches no address the caller names.
func TestAFlowOfAnotherFamilyMatchesNothing(t *testing.T) {
	ae := netlink.NewAttributeEncoder()
	ae.Nested(attrTupleOrig, func(nae *netlink.AttributeEncoder) error {
		nae.Nested(attrTupleIP, func(ip *netlink.AttributeEncoder) error {
			ip.Bytes(3, netip.MustParseAddr("fd00::2").AsSlice())

			return nil
		})

		return nil
	})
	attrs, err := ae.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	flows, err := opened([]netlink.Message{{Data: append(family(), attrs...)}}, []netip.Addr{sandbox})
	if err != nil {
		t.Fatalf("opened: %v", err)
	}
	if len(flows) != 0 {
		t.Errorf("got %+v, want an IPv6 flow to match no IPv4 source", flows)
	}
}
