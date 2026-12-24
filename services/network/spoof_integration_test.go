//go:build integration && linux

package network_test

import (
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/pkg/dns"
)

// A question that claims a sandbox's address from off the bridge never reaches the resolver, which would
// judge it, and record its answer, as that sandbox's; the same question from the sandbox itself does.
func TestASandboxAddressForgedOffTheBridgeNeverReachesTheResolver(t *testing.T) {
	s, m := newService(t)
	victim := allocate(t, s, "amber-otter")
	outside(t, m)
	address, gateway := victim.Address.Addr(), victim.Gateway

	// The outside host claims the sandbox's address and reaches the gateway through the host, as a neighbour on the LAN could.
	run(t, "ip", "-netns", outsideNamespace, "addr", "add", netip.PrefixFrom(address, 32).String(), "dev", "eth0")
	run(t, "ip", "-netns", outsideNamespace, "route", "add", netip.PrefixFrom(gateway, 32).String(), "via", outsideGateway.Addr().String(), "src", address.String())
	// No reverse path filter on the link, so shard's own rule is all that stands between the forgery and the resolver.
	if err := os.WriteFile("/proc/sys/net/ipv4/conf/"+outsideLink+"/rp_filter", []byte("0"), 0o644); err != nil {
		t.Fatalf("turn the reverse path filter off on %s: %v", outsideLink, err)
	}
	if all := strings.TrimSpace(readFile(t, "/proc/sys/net/ipv4/conf/all/rp_filter")); all != "0" {
		t.Logf("rp_filter is %s for every interface, so the kernel drops the forgery too and this run cannot tell shard's rule apart", all)
	}

	resolver, err := net.ListenPacket("udp4", netip.AddrPortFrom(gateway, dns.Port).String())
	if err != nil {
		t.Fatalf("listen where the resolver does: %v", err)
	}
	t.Cleanup(func() {
		if err := resolver.Close(); err != nil {
			t.Logf("close the resolver socket: %v", err)
		}
	})

	ask(t, outsideNamespace, address, gateway, "forged")
	ask(t, "amber-otter", address, gateway, "real")

	got := heard(t, resolver)
	if got["forged"].IsValid() {
		t.Errorf("a question forged as %s from off the bridge reached the resolver", address)
	}
	if got["real"] != address {
		t.Errorf("the sandbox's own question arrived from %v, want %s; the control cannot prove the resolver was reachable", got["real"], address)
	}
}

// ask sends one udp datagram from address in the named namespace to the resolver port on the gateway.
func ask(t *testing.T, namespace string, address, gateway netip.Addr, text string) {
	t.Helper()

	inNamespace(t, namespace, func() error {
		conn, err := net.DialUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(address, 0)), net.UDPAddrFromAddrPort(netip.AddrPortFrom(gateway, dns.Port)))
		if err != nil {
			return err
		}
		_, err = conn.Write([]byte(text))
		if closeErr := conn.Close(); err == nil {
			err = closeErr
		}

		return err
	})
}

// heard reads datagrams until a second passes with none, and answers where each text came from.
func heard(t *testing.T, conn net.PacketConn) map[string]netip.Addr {
	t.Helper()

	got := map[string]netip.Addr{}
	buf := make([]byte, 512)
	for {
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return got
		}
		got[string(buf[:n])] = netip.MustParseAddrPort(from.String()).Addr().Unmap()
	}
}
