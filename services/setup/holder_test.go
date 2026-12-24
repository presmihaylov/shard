package setup

import (
	"context"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

const procHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func TestProcRow(t *testing.T) {
	server, client := netip.MustParseAddrPort("127.0.0.1:7850"), netip.MustParseAddrPort("127.0.0.1:54321")
	for _, c := range []struct {
		name, table string
		server      netip.AddrPort
		uid         int
		found       bool
	}{
		// The client's own row comes first and carries the client's uid; only the server end counts.
		{"the server end of an IPv4 connection", procHeader +
			"   0: 0100007F:1EAA 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 4001 1 0 100 0 0 10 0\n" +
			"   1: 0100007F:D431 0100007F:1EAA 01 00000000:00000000 00:00000000 00000000  1000        0 4002 1 0 20 4 30 10 -1\n" +
			"   2: 0100007F:1EAA 0100007F:D431 01 00000000:00000000 00:00000000 00000000   999        0 4005 1 0 20 4 30 10 -1\n",
			server, 999, true},
		{"a connection no process has accepted", procHeader +
			"   0: 0100007F:1EAA 0100007F:D431 01 00000000:00000000 00:00000000 00000000     0        0 0 1 0 20 4 30 10 -1\n",
			server, 0, false},
		{"an IPv4-mapped row in tcp6", procHeader +
			"   0: 0000000000000000FFFF00000100007F:1EAA 0000000000000000FFFF00000100007F:D431 01 00000000:00000000 00:00000000 00000000  1001        0 4003 1 0 20 4 30 10 -1\n",
			server, 1001, true},
		{"an IPv6 connection", procHeader +
			"   0: 00000000000000000000000001000000:1EAA 00000000000000000000000001000000:D431 01 00000000:00000000 00:00000000 00000000   999        0 4004 1 0 20 4 30 10 -1\n",
			netip.MustParseAddrPort("[::1]:7850"), 999, true},
		{"no row for the connection", procHeader +
			"   0: 0100007F:1EAA 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 4001 1 0 100 0 0 10 0\n",
			server, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			from := client
			if c.server.Addr().Is6() {
				from = netip.MustParseAddrPort("[::1]:54321")
			}
			uid, found, err := procRow([]byte(c.table), c.server, from)
			if err != nil || uid != c.uid || found != c.found {
				t.Fatalf("procRow = %d, %t, %v; want %d, %t", uid, found, err, c.uid, c.found)
			}
		})
	}

	if _, _, err := procRow([]byte(procHeader+"   0: 0100007F 00000000:0000 0A\n"), server, client); err == nil {
		t.Fatal("a row that does not parse passed")
	}
}

func TestLsofRow(t *testing.T) {
	out := "lsof: WARNING: can't stat() nfs file system /Volumes/x\n" +
		"p501\nu501\nf7\nn127.0.0.1:54321->127.0.0.1:7850\n" +
		"p777\nu999\nf3\nn127.0.0.1:7850\nf9\nn127.0.0.1:7850->127.0.0.1:54321\n"

	uid, found, err := lsofRow([]byte(out), "127.0.0.1:7850->127.0.0.1:54321")
	if err != nil || !found || uid != 999 {
		t.Fatalf("lsofRow = %d, %t, %v; want the server end's 999", uid, found, err)
	}
	if _, found, err := lsofRow([]byte(out), "127.0.0.1:7850->127.0.0.1:60000"); err != nil || found {
		t.Fatalf("lsofRow found a connection lsof does not list: %t, %v", found, err)
	}
}

// TestHolderOnThisMachine asks the real socket table or lsof for a connection this test accepted, which this test's uid holds.
func TestHolderOnThisMachine(t *testing.T) {
	h := Host{Root: "/", OS: runtime.GOOS, Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}}
	switch runtime.GOOS {
	case "linux":
		if _, err := os.Stat(filepath.Join("/proc/net", "tcp")); err != nil {
			t.Skipf("no socket table: %v", err)
		}
	case "darwin":
		if _, err := exec.LookPath("lsof"); err != nil {
			t.Skip("no lsof")
		}
		// lsof as this user lists this test's own sockets, which is all it needs here.
		h.Euid = 0
	default:
		t.Skipf("no holder lookup on %s", runtime.GOOS)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Error(err)
		}
	})
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	accepted, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := accepted.Close(); err != nil {
			t.Error(err)
		}
	})

	server := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
	client := conn.LocalAddr().(*net.TCPAddr).AddrPort()
	uid, found, err := connHolder(t.Context(), h, server, client)
	if err != nil || !found || uid != os.Getuid() {
		t.Fatalf("connHolder = %d, %t, %v; want this test's uid %d", uid, found, err, os.Getuid())
	}
}
