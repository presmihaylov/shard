package network

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// closed are the ranges of the floor no host setting opens: loopback and the link-local cloud metadata address.
var closed = mustPrefixes([]string{"127.0.0.0/8", "169.254.0.0/16"})

// Floor is the private ranges every sandbox is dropped from, less those the host opened; the zero value opens none.
type Floor struct {
	// Opened is what the operator opened on the daemon's command line, already checked by ParseOpened.
	Opened []netip.Prefix
}

// Blocks says the floor drops addr whatever the policy: private, and not in a range the host opened.
func (f Floor) Blocks(addr netip.Addr) bool {
	return contains(Private, addr) && !f.Opens(addr)
}

// Opens says addr is private and the host opened it, so only a policy rule that names private space reaches it.
func (f Floor) Opens(addr netip.Addr) bool {
	return contains(f.Opened, addr)
}

// NamesPrivate says a prefix lies inside the private ranges, as 10.20.0.0/16 or a resolved /32 does and 0.0.0.0/0 does not.
func NamesPrivate(prefix netip.Prefix) bool {
	return slices.ContainsFunc(Private, func(p netip.Prefix) bool {
		return p.Bits() <= prefix.Bits() && p.Contains(prefix.Addr())
	})
}

// ParseOpened checks each range the operator opens, and folds a range another covers, as nft refuses overlapping intervals in one set.
func ParseOpened(cidrs []string, subnet netip.Prefix) ([]netip.Prefix, error) {
	opened := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		prefix, err := parseOpened(cidr, subnet)
		if err != nil {
			return nil, fmt.Errorf("--egress-allow-private %s: %w", cidr, err)
		}
		opened = append(opened, prefix)
	}

	return Fold(opened), nil
}

// Fold sorts the prefixes by address and drops each one another covers.
func Fold(prefixes []netip.Prefix) []netip.Prefix {
	prefixes = slices.Clone(prefixes)
	// Two prefixes are apart or one holds the other, so the one that holds the next, if any, is the last one kept.
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int {
		return cmp.Or(a.Masked().Addr().Compare(b.Masked().Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	folded := make([]netip.Prefix, 0, len(prefixes))
	for _, prefix := range prefixes {
		if len(folded) == 0 || !folded[len(folded)-1].Overlaps(prefix) {
			folded = append(folded, prefix)
		}
	}

	return folded
}

func parseOpened(cidr string, subnet netip.Prefix) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		addr, addrErr := netip.ParseAddr(strings.TrimSpace(cidr))
		if addrErr != nil {
			return netip.Prefix{}, fmt.Errorf("not an IPv4 address or prefix: %w", err)
		}
		prefix = netip.PrefixFrom(addr, addr.BitLen())
	}
	if !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%s is not IPv4, and the host drops every IPv6 packet", prefix)
	}
	if prefix.Masked() != prefix {
		return netip.Prefix{}, fmt.Errorf("%s has host bits set; use %s", prefix, prefix.Masked())
	}
	for _, never := range closed {
		if never.Overlaps(prefix) {
			return netip.Prefix{}, fmt.Errorf("%s overlaps %s, which the floor never opens", prefix, never)
		}
	}
	if subnet.Overlaps(prefix) {
		return netip.Prefix{}, fmt.Errorf("%s overlaps the sandbox subnet %s, and one sandbox never reaches another", prefix, subnet)
	}
	if !NamesPrivate(prefix) {
		return netip.Prefix{}, fmt.Errorf("%s is not inside the private ranges %s, so a policy already reaches it", prefix, strings.Join(privateRanges, ", "))
	}

	return prefix, nil
}

// PrivateNameserver says a nameserver lies inside the private ranges, which a guest cannot reach itself, so it asks the gateway's resolver.
func PrivateNameserver(nameservers []netip.Addr) bool {
	return slices.ContainsFunc(nameservers, func(ns netip.Addr) bool { return contains(Private, ns) })
}

// ParseNameservers reads the resolvers the operator names: IPv4 addresses, as the sandboxes speak IPv4 only.
func ParseNameservers(texts []string) ([]netip.Addr, error) {
	nameservers := make([]netip.Addr, 0, len(texts))
	for _, text := range texts {
		addr, err := netip.ParseAddr(strings.TrimSpace(text))
		if err != nil {
			return nil, fmt.Errorf("--nameserver %s: not an address: %w", text, err)
		}
		if !addr.Is4() {
			return nil, fmt.Errorf("--nameserver %s: not IPv4, and the sandboxes speak IPv4 only", text)
		}
		if addr.IsUnspecified() || addr.IsMulticast() || addr == broadcast {
			return nil, fmt.Errorf("--nameserver %s: not an address a resolver answers on", text)
		}
		if !slices.Contains(nameservers, addr) {
			nameservers = append(nameservers, addr)
		}
	}

	return nameservers, nil
}

// Closed is the range prefix overlaps that no host setting and no VPN opens, or the zero prefix.
func Closed(prefix netip.Prefix) netip.Prefix {
	for _, never := range closed {
		if never.Overlaps(prefix) {
			return never
		}
	}

	return netip.Prefix{}
}
