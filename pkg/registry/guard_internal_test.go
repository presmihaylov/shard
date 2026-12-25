package registry

import (
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestIsPrivateCoversEveryRangeARemotePullMustNotReach(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1":       true,
		"127.255.0.9":     true,
		"10.1.2.3":        true,
		"172.16.0.1":      true,
		"172.31.255.254":  true,
		"192.168.1.1":     true,
		"169.254.169.254": true,
		"100.64.0.1":      true,
		"100.127.255.254": true,
		"0.0.0.0":         true,
		"0.1.2.3":         true,
		"224.0.0.1":       true,
		"239.255.255.250": true,
		"::1":             true,
		"::":              true,
		"fe80::1":         true,
		"fe80::1%eth0":    true,
		"fc00::1":         true,
		"fd12:3456::1":    true,
		"ff02::1":         true,
		// IPv4 mapped or NAT64-translated into IPv6 is judged as the IPv4 address it carries.
		"::ffff:10.0.0.1":    true,
		"::ffff:127.0.0.1":   true,
		"::ffff:169.254.1.1": true,
		"64:ff9b::a00:1":     true,
		"64:ff9b::7f00:1":    true,

		"1.1.1.1":          false,
		"8.8.8.8":          false,
		"100.63.255.255":   false,
		"100.128.0.1":      false,
		"172.15.255.255":   false,
		"172.32.0.1":       false,
		"192.169.0.1":      false,
		"2606:4700::1111":  false,
		"::ffff:1.1.1.1":   false,
		"64:ff9b::101:101": false,
	} {
		if got := isPrivate(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isPrivate(%s) = %v, want %v", addr, got, want)
		}
	}
}

// The dial is what a redirect and a token realm go through too, so the opt-in is checked there, by the host the connection names.
func TestTheGuardedDialOpensOnlyTheHostsTheOperatorNamed(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		opened []string
		addr   string
		open   bool
	}{
		{nil, "127.0.0.1:" + port, false},
		{nil, "localhost:" + port, false},
		{[]string{"127.0.0.1"}, "127.0.0.1:" + port, true},
		{[]string{"127.0.0.1:" + port}, "127.0.0.1:" + port, true},
		{[]string{"127.0.0.1:1"}, "127.0.0.1:" + port, false},
		{[]string{"LocalHost"}, "localhost:" + port, true},
		{[]string{"127.0.0.1"}, "localhost:" + port, false},
		{[]string{"[::ffff:127.0.0.1]"}, "127.0.0.1:" + port, false},
	} {
		opened := map[string]bool{}
		for _, host := range tc.opened {
			opened[hostKey(host)] = true
		}

		conn, err := guardedDial(opened)(t.Context(), "tcp", tc.addr)
		if tc.open {
			if err != nil {
				t.Errorf("opened %v, dial %s = %v, want a connection", tc.opened, tc.addr, err)

				continue
			}
			if err := conn.Close(); err != nil {
				t.Error(err)
			}

			continue
		}
		var refused *PrivateAddressError
		if !errors.As(err, &refused) {
			t.Errorf("opened %v, dial %s = %v, want a private address refusal", tc.opened, tc.addr, err)
		}
	}
}

func TestHostKeyComparesHostsTheWayTheDialNamesThem(t *testing.T) {
	for host, want := range map[string]string{
		"Registry.Local":      "registry.local",
		"registry.local:5000": "registry.local:5000",
		"[::1]":               "::1",
		"::1":                 "::1",
		"[::1]:5000":          "[::1]:5000",
	} {
		if got := hostKey(host); got != want {
			t.Errorf("hostKey(%q) = %q, want %q", host, got, want)
		}
	}
}
