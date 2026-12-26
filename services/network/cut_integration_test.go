//go:build integration && linux

package network_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netns"
	"github.com/presmihaylov/shard/services/network"
)

// The outside host sits past the gateway at an address no private range holds, where the internet would be.
const (
	outsideNamespace = "shardt-outside"
	outsideLink      = "shardto0"
)

var (
	outsideHost    = netip.MustParsePrefix("203.0.113.1/24")
	outsideGateway = netip.MustParsePrefix("203.0.113.254/24")
)

// A policy edit that takes a host away cuts the connection a sandbox already had open to it, and a
// sandbox whose rules stayed keeps its own connection as it was.
func TestANarrowedPolicyCutsTheOpenFlowItNowDenies(t *testing.T) {
	egress := &fixed{}
	s, m := newServiceWith(t, network.Config{Egress: egress})
	narrowed := allocate(t, s, "amber-otter")
	kept := allocate(t, s, "quiet-wren")
	outside(t, m)
	cutServer, keptServer := serve(t), serve(t)

	egress.chains = []network.Chain{reaching("amber-otter", narrowed), reaching("quiet-wren", kept)}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	cut := dialFrom(t, "amber-otter", cutServer.port)
	stayed := dialFrom(t, "quiet-wren", keptServer.port)
	for _, conn := range []*bufio.ReadWriter{cut, stayed} {
		if err := echoes(conn, "before"); err != nil {
			t.Fatalf("the allowed connection does not echo: %v", err)
		}
	}
	cutServer.accepted(t)
	keptConn := keptServer.accepted(t)

	egress.chains = []network.Chain{{ID: "amber-otter", Address: narrowed.Address.Addr(), Policy: true}, reaching("quiet-wren", kept)}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	if err := echoes(cut, "after"); err == nil {
		t.Error("the narrowed sandbox still reaches the outside host over the connection it had open")
	}
	// The outside host speaks first, so a flow the kernel stopped tracking would land on the host and be refused there.
	if _, err := io.WriteString(keptConn, "hello\n"); err != nil {
		t.Fatalf("write from the outside host: %v", err)
	}
	if line, err := readLine(stayed); err != nil || line != "hello" {
		t.Errorf("the kept sandbox read %q, %v, want the outside host's hello over the flow it kept", line, err)
	}
	if err := echoes(stayed, "after"); err != nil {
		t.Errorf("the kept sandbox lost its connection to a change in another sandbox's rules: %v", err)
	}
}

// reaching is a policy that lets the sandbox reach the outside host on any TCP port and nothing else.
func reaching(id string, spec models.NetworkSpec) network.Chain {
	return network.Chain{ID: id, Address: spec.Address.Addr(), Policy: true, Rules: []network.Compiled{
		{ID: "1", Sum: "0", Action: models.ActionAllow, Protocol: "tcp", Prefixes: []netip.Prefix{netip.PrefixFrom(outsideHost.Addr(), 32)}},
	}}
}

// outside builds the outside host: a namespace of its own on a veth whose host end is its gateway.
func outside(t *testing.T, m *netns.Manager) {
	t.Helper()

	ctx := t.Context()
	if err := m.AddNamespace(ctx, outsideNamespace); err != nil {
		t.Fatalf("add the outside namespace: %v", err)
	}
	t.Cleanup(func() {
		// Best effort: the namespace takes its end of the veth, and the pair goes with it.
		if err := m.DeleteNamespace(context.Background(), outsideNamespace); err != nil {
			t.Logf("remove the outside namespace: %v", err)
		}
	})
	if err := m.AddVeth(ctx, outsideLink, "eth0", outsideNamespace); err != nil {
		t.Fatalf("add the outside veth: %v", err)
	}
	// Only a veth this test made is deleted, and before its namespace, which is torn down after its delete returns and would leave the pair to the next test.
	t.Cleanup(func() {
		if err := m.DeleteLink(context.Background(), outsideLink); err != nil {
			t.Logf("remove the outside veth: %v", err)
		}
	})
	run(t, "ip", "addr", "add", outsideGateway.String(), "dev", outsideLink)
	if err := m.SetUp(ctx, outsideLink); err != nil {
		t.Fatalf("bring up %s: %v", outsideLink, err)
	}
	if err := m.AddAddressIn(ctx, outsideNamespace, "eth0", outsideHost); err != nil {
		t.Fatalf("address the outside host: %v", err)
	}
	for _, link := range []string{"lo", "eth0"} {
		if err := m.SetUpIn(ctx, outsideNamespace, link); err != nil {
			t.Fatalf("bring up %s in the outside namespace: %v", link, err)
		}
	}
}

// server echoes every line on the outside host, and hands each connection it took to the test as well.
type server struct {
	port  int
	conns chan net.Conn
}

func serve(t *testing.T) *server {
	t.Helper()

	var ln net.Listener
	inNamespace(t, outsideNamespace, func() error {
		var err error
		ln, err = net.Listen("tcp4", net.JoinHostPort(outsideHost.Addr().String(), "0"))

		return err
	})
	srv := &server{port: int(netip.MustParseAddrPort(ln.Addr().String()).Port()), conns: make(chan net.Conn, 1)}
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Logf("close the outside listener: %v", err)
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.conns <- conn
			go echo(conn)
		}
	}()

	return srv
}

// echo answers each line with itself until the connection ends, which is every test's end.
func echo(conn net.Conn) {
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if _, err := io.WriteString(conn, line); err != nil {
			return
		}
	}
}

func (s *server) accepted(t *testing.T) net.Conn {
	t.Helper()

	select {
	case conn := <-s.conns:
		t.Cleanup(func() {
			if err := conn.Close(); err != nil {
				t.Logf("close the outside end: %v", err)
			}
		})

		return conn
	case <-time.After(5 * time.Second):
		t.Fatal("the outside host took no connection")

		return nil
	}
}

// dialFrom opens a connection from the sandbox's namespace to the outside host.
func dialFrom(t *testing.T, id string, port int) *bufio.ReadWriter {
	t.Helper()

	var conn net.Conn
	inNamespace(t, id, func() error {
		var err error
		d := net.Dialer{Timeout: 5 * time.Second}
		conn, err = d.Dial("tcp4", net.JoinHostPort(outsideHost.Addr().String(), strconv.Itoa(port)))

		return err
	})
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Logf("close the connection from %s: %v", id, err)
		}
	})
	return bufio.NewReadWriter(bufio.NewReader(&timed{conn}), bufio.NewWriter(conn))
}

// timed gives every read three seconds, so a dropped flow fails the read instead of the whole test.
type timed struct{ net.Conn }

func (c *timed) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return 0, err
	}

	return c.Conn.Read(p)
}

func echoes(rw *bufio.ReadWriter, line string) error {
	if _, err := rw.WriteString(line + "\n"); err != nil {
		return err
	}
	if err := rw.Flush(); err != nil {
		return err
	}
	got, err := readLine(rw)
	if err != nil {
		return err
	}
	if got != line {
		return fmt.Errorf("echoed %q, want %q", got, line)
	}

	return nil
}

func readLine(rw *bufio.ReadWriter) (string, error) {
	line, err := rw.ReadString('\n')
	if err != nil {
		return "", err
	}

	return line[:len(line)-1], nil
}

// inNamespace runs fn on a thread in the named namespace; a socket fn opens keeps that namespace for its life.
func inNamespace(t *testing.T, name string, fn func() error) {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		// The thread never goes back to the host namespace, so it stays locked and dies with this goroutine.
		runtime.LockOSThread()
		target, err := unix.Open(netns.NamespacePath(name), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			done <- err

			return
		}
		err = unix.Setns(target, unix.CLONE_NEWNET)
		if err == nil {
			err = fn()
		}
		done <- errors.Join(err, unix.Close(target))
	}()
	if err := <-done; err != nil {
		t.Fatalf("in the namespace %s: %v", name, err)
	}
}
