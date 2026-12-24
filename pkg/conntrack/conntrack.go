// Package conntrack drives the kernel's connection tracking table over netlink. It deletes the flows
// a source address opened, and it knows nothing about sandboxes.
package conntrack

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/mdlayher/netlink"
)

// ErrNotLinux is what a delete returns off Linux, where there is no kernel table to reach.
var ErrNotLinux = errors.New("connection tracking needs Linux")

// The numbers are linux/netfilter/nfnetlink_conntrack.h.
const (
	attrTupleOrig = 1
	attrZone      = 18
	attrTupleIP   = 1
	attrIPv4Src   = 1

	// familyIPv4 is AF_INET, the only family the dump asks for.
	familyIPv4 = 2
)

// flow is one tracked connection: the source that opened it, and the tuple and zone a delete names it by.
type flow struct {
	source netip.Addr
	tuple  []byte
	zone   []byte
}

// family is the nfgenmsg every request and reply starts with: IPv4, version 0, resource 0.
func family() []byte { return []byte{familyIPv4, 0, 0, 0} }

// opened is every flow of the dump whose original source is one of sources.
func opened(dump []netlink.Message, sources []netip.Addr) ([]flow, error) {
	var flows []flow
	for _, m := range dump {
		f, err := parse(m.Data)
		if err != nil {
			return nil, err
		}
		if slices.Contains(sources, f.source) {
			flows = append(flows, f)
		}
	}

	return flows, nil
}

// parse reads the original tuple and the zone of one dumped flow, which together are its key in the kernel.
func parse(data []byte) (flow, error) {
	if len(data) < len(family()) {
		return flow{}, fmt.Errorf("a conntrack message of %d bytes has no header", len(data))
	}
	ad, err := netlink.NewAttributeDecoder(data[len(family()):])
	if err != nil {
		return flow{}, fmt.Errorf("read a conntrack message: %w", err)
	}

	var f flow
	for ad.Next() {
		switch ad.Type() {
		case attrTupleOrig:
			f.tuple = ad.Bytes()
		case attrZone:
			f.zone = ad.Bytes()
		}
	}
	if err := ad.Err(); err != nil {
		return flow{}, fmt.Errorf("read a conntrack message: %w", err)
	}
	if f.tuple == nil {
		return flow{}, errors.New("a conntrack message has no original tuple")
	}

	f.source, err = source(f.tuple)

	return f, err
}

// source is the IPv4 source of a tuple; one of another family has none, so it matches no address.
func source(tuple []byte) (netip.Addr, error) {
	ad, err := netlink.NewAttributeDecoder(tuple)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("read a conntrack tuple: %w", err)
	}

	var src netip.Addr
	for ad.Next() {
		if ad.Type() != attrTupleIP {
			continue
		}
		ad.Nested(func(nad *netlink.AttributeDecoder) error {
			for nad.Next() {
				if nad.Type() != attrIPv4Src {
					continue
				}
				addr, ok := netip.AddrFromSlice(nad.Bytes())
				if !ok || !addr.Is4() {
					return fmt.Errorf("a conntrack tuple has an IPv4 source of %d bytes", len(nad.Bytes()))
				}
				src = addr
			}

			return nil
		})
	}
	if err := ad.Err(); err != nil {
		return netip.Addr{}, fmt.Errorf("read a conntrack tuple: %w", err)
	}

	return src, nil
}

// deleteRequest names the flow by the tuple and zone the dump gave, as the kernel's own lookup keys it.
func deleteRequest(f flow) ([]byte, error) {
	ae := netlink.NewAttributeEncoder()
	ae.Bytes(netlink.Nested|attrTupleOrig, f.tuple)
	if f.zone != nil {
		ae.Bytes(attrZone, f.zone)
	}
	attrs, err := ae.Encode()
	if err != nil {
		return nil, fmt.Errorf("encode the delete of a flow from %s: %w", f.source, err)
	}

	return append(family(), attrs...), nil
}
