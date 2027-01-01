package network

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
)

// metadata is where a cloud answers its servers outside the link-local range: one inside the range every tailnet uses, and the IPv6 one.
var metadata = []netip.Addr{netip.MustParseAddr("100.100.100.200"), netip.MustParseAddr("fd00:ec2::254")}

// Reserved says addr stays closed to every VPN: the host's own, loopback, link-local or a cloud's metadata. So a network that offers the host's own address gets nothing meant for the host.
func Reserved(addr netip.Addr) (bool, error) {
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || slices.Contains(metadata, addr) {
		return true, nil
	}
	held, err := net.InterfaceAddrs()
	if err != nil {
		return false, fmt.Errorf("read the addresses of the host: %w", err)
	}

	return slices.ContainsFunc(held, func(a net.Addr) bool {
		prefix, err := netip.ParsePrefix(a.String())

		return err == nil && prefix.Addr().Unmap() == addr
	}), nil
}
