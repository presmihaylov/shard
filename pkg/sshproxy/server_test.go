package sshproxy_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/pkg/sshproxy"
)

// target is a server that takes one key for one user, echoes an exec's input, and ends with status 7.
type target struct {
	address netip.AddrPort
	host    ssh.Signer
	logins  chan string
}

func signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, s, err := sshproxy.Generate("test")
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	return ln
}

func newTarget(t *testing.T, user string, key ssh.PublicKey) *target {
	t.Helper()
	ln := listen(t)
	srv := &target{address: netip.MustParseAddrPort(ln.Addr().String()), host: signer(t), logins: make(chan string, 32)}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != user || !sshproxy.SameKey(offered, key) {
			return nil, errors.New("no")
		}

		return nil, nil
	}}
	cfg.AddHostKey(srv.host)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serve(c, cfg)
		}
	}()

	return srv
}

func (s *target) serve(c net.Conn, cfg *ssh.ServerConfig) {
	defer func() { _ = c.Close() }()
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	s.logins <- conn.User()
	go ssh.DiscardRequests(reqs)
	for asked := range chans {
		ch, reqs, err := asked.Accept()
		if err != nil {
			return
		}
		if asked.ChannelType() == "direct-tcpip" {
			go func() { _, _ = io.Copy(ch, ch); _ = ch.Close() }()

			continue
		}
		go func() {
			for req := range reqs {
				_ = req.Reply(req.Type == "exec" || req.Type == "auth-agent-req@openssh.com", nil)
				if req.Type != "exec" {
					continue
				}
				go func() {
					_, _ = io.Copy(ch, ch)
					_, _ = io.WriteString(ch.Stderr(), "to stderr\n")
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{7}))
					_ = ch.Close()
				}()
			}
		}()
	}
}

// director grants one login, until it is revoked.
type director struct {
	mu      sync.Mutex
	login   sshproxy.Login
	revoked bool
	asked   int
}

func (d *director) Guest(netip.Addr, netip.AddrPort) (string, []string, error) {
	return "sb", []string{"web.test", "127.0.0.1", "[127.0.0.1]"}, nil
}

func (d *director) Allowed(context.Context, netip.Addr, sshproxy.Login) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return !d.revoked, nil
}

func (d *director) Authorize(_ context.Context, req sshproxy.Request) (sshproxy.Login, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked++
	if req.User != d.login.User {
		return sshproxy.Login{}, &sshproxy.Refusal{Reason: "user " + req.User + " is not allowed here"}
	}

	return d.login, nil
}

type fixture struct {
	ca       *sshproxy.SandboxCA
	other    *sshproxy.SandboxCA
	director *director
	server   *sshproxy.Server
	address  string
	log      *bytes.Buffer
}

func sandboxCA(t *testing.T, ca *sshproxy.CA, id string) *sshproxy.SandboxCA {
	t.Helper()
	one, err := ca.Sandbox(id)
	if err != nil {
		t.Fatal(err)
	}

	return one
}

func newFixture(t *testing.T, login sshproxy.Login) *fixture {
	t.Helper()
	ca, err := sshproxy.LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{ca: sandboxCA(t, ca, "sb"), other: sandboxCA(t, ca, "other"), director: &director{login: login}, log: &bytes.Buffer{}}
	f.server, err = sshproxy.New(sshproxy.Config{CA: ca, Director: f.director, Log: log.New(f.log, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ln := listen(t)
	f.address = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.server.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not end with its context")
		}
	})

	return f
}

func granted(t *testing.T) (*fixture, *target) {
	t.Helper()
	key := signer(t)
	srv := newTarget(t, "deploy", key.PublicKey())

	return newFixture(t, sshproxy.Login{Key: "web", Host: "web.test", User: "deploy", Address: srv.address, Signer: key, HostKey: srv.host.PublicKey()}), srv
}

func dial(t *testing.T, f *fixture, user string) (*ssh.Client, string, error) {
	t.Helper()
	var banner strings.Builder
	client, err := ssh.Dial("tcp", f.address, &ssh.ClientConfig{
		User: user, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second,
		BannerCallback: func(m string) error { banner.WriteString(m); return nil },
	})
	if err == nil {
		t.Cleanup(func() { _ = client.Close() })
	}

	return client, banner.String(), err
}

func TestACommandRunsWithItsInputOutputAndStatus(t *testing.T) {
	f, _ := granted(t)
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<18)
	var out, errOut bytes.Buffer
	session.Stdin, session.Stdout, session.Stderr = bytes.NewReader(payload), &out, &errOut
	var status *ssh.ExitError
	if err := session.Run("cat"); !errors.As(err, &status) || status.ExitStatus() != 7 {
		t.Fatalf("Run = %v, want exit status 7", err)
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Errorf("read back %d bytes, want the %d sent", out.Len(), len(payload))
	}
	if errOut.String() != "to stderr\n" {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestARefusalReachesTheGuestAndNoServer(t *testing.T) {
	f, srv := granted(t)
	_, banner, err := dial(t, f, "root")
	if err == nil {
		t.Fatal("logged in as a user the key is not allowed for")
	}
	if !strings.Contains(banner, "shard: user root is not allowed here") {
		t.Errorf("banner = %q", banner)
	}
	if len(srv.logins) != 0 {
		t.Error("the refused login reached the server")
	}
}

func TestAChangedHostKeyIsRefused(t *testing.T) {
	f, srv := granted(t)
	f.director.login.HostKey = signer(t).PublicKey()
	_, banner, err := dial(t, f, "deploy")
	if err == nil {
		t.Fatal("logged in to a server with another host key")
	}
	if !strings.Contains(banner, "another host key") {
		t.Errorf("banner = %q", banner)
	}
	if len(srv.logins) != 0 {
		t.Error("the key was used on a server that did not prove its host key")
	}
}

func TestForwardingOutWorksAndTheWaysBackInAreRefused(t *testing.T) {
	f, _ := granted(t)
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}

	tunnel, err := client.Dial("tcp", "10.9.9.9:5432")
	if err != nil {
		t.Fatalf("-L: %v", err)
	}
	if _, err := tunnel.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(tunnel, got); err != nil || string(got) != "ping" {
		t.Errorf("through the tunnel: %q, %v", got, err)
	}

	if ln, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		_ = ln.Close()
		t.Error("-R was allowed")
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := session.SendRequest("auth-agent-req@openssh.com", true, nil); ok || err != nil {
		t.Errorf("-A = %v, %v, want a refusal", ok, err)
	}
}

func TestARecheckClosesOnlyWhatIsNoLongerAllowed(t *testing.T) {
	f, _ := granted(t)
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = client.Wait(); close(ended) }()

	f.server.Recheck(context.Background())
	select {
	case <-ended:
		t.Fatal("a recheck ended a connection that is still allowed")
	case <-time.After(100 * time.Millisecond):
	}

	f.director.mu.Lock()
	f.director.revoked = true
	f.director.mu.Unlock()
	f.server.Recheck(context.Background())
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("a revoked connection stayed open")
	}
	if f.director.asked != 1 {
		t.Errorf("Authorize ran %d times: a recheck must not log a decision", f.director.asked)
	}
}

func TestHostKeysReadsTheKeyAndLogsInToNothing(t *testing.T) {
	srv := newTarget(t, "deploy", signer(t).PublicKey())
	keys, err := sshproxy.HostKeys(context.Background(), "web.test", srv.address, func(ssh.PublicKey) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || !sshproxy.SameKey(keys[0], srv.host.PublicKey()) {
		t.Errorf("HostKeys = %v", keys)
	}

	ln := listen(t)
	closed := netip.MustParseAddrPort(ln.Addr().String())
	_ = ln.Close()
	var unreachable *sshproxy.UnreachableError
	if _, err := sshproxy.HostKeys(context.Background(), "web.test", closed, func(ssh.PublicKey) bool { return true }); !errors.As(err, &unreachable) {
		t.Errorf("HostKeys on a closed port = %v", err)
	}
}

// OpenSSH blocks an address after a few connections with no login, so a scan that has its answer makes no other.
func TestHostKeysStopsAtTheFirstKeyThatIsEnough(t *testing.T) {
	srv := newTarget(t, "deploy", signer(t).PublicKey())
	proxied, dials := counted(t, srv.address)
	if _, err := sshproxy.HostKeys(context.Background(), "web.test", proxied, func(ssh.PublicKey) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load(); got != 1 {
		t.Errorf("the scan made %d connections, want 1", got)
	}
}

// counted forwards to a server and counts the connections made to it.
func counted(t *testing.T, to netip.AddrPort) (netip.AddrPort, *atomic.Int32) {
	t.Helper()

	var dials atomic.Int32
	ln := listen(t)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			up, err := net.Dial("tcp", to.String())
			if err != nil {
				_ = conn.Close()

				return
			}
			go func() { _, _ = io.Copy(up, conn); _ = up.Close() }()
			go func() { _, _ = io.Copy(conn, up); _ = conn.Close() }()
		}
	}()

	return netip.MustParseAddrPort(ln.Addr().String()), &dials
}

func TestDialTellsARefusedKeyFromAWrongServer(t *testing.T) {
	srv := newTarget(t, "deploy", signer(t).PublicKey())
	login := sshproxy.Login{Host: "web.test", User: "deploy", Address: srv.address, Signer: signer(t), HostKey: srv.host.PublicKey()}
	var refused *sshproxy.RefusedError
	if _, err := sshproxy.Dial(context.Background(), login); !errors.As(err, &refused) {
		t.Errorf("Dial with a key the server does not know = %v", err)
	}
	login.HostKey = signer(t).PublicKey()
	var mismatch *sshproxy.HostKeyError
	if _, err := sshproxy.Dial(context.Background(), login); !errors.As(err, &mismatch) {
		t.Errorf("Dial with another host key = %v", err)
	}
}

func TestKnownHostsReplacesOnlyItsOwnLine(t *testing.T) {
	dir := t.TempDir()
	root, err := sshproxy.LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, other := sandboxCA(t, root, "one"), sandboxCA(t, root, "two")
	mine := "github.com ssh-ed25519 AAAA"
	want := ca.KnownHosts(mine)
	if !strings.HasPrefix(want, mine+"\n@cert-authority * ssh-ed25519 ") {
		t.Errorf("KnownHosts = %q", want)
	}
	if got := ca.KnownHosts(other.KnownHosts(mine)); got != want {
		t.Errorf("over another sandbox's line: %q, want %q", got, want)
	}
	if got := ca.KnownHosts(want); got != want {
		t.Errorf("a second write changed the file: %q", got)
	}
	again, err := sshproxy.LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := sandboxCA(t, again, "one").KnownHosts(mine); got != want {
		t.Errorf("after a restart: %q, want %q", got, want)
	}
}

// The real client is what agents run, and its host certificate rules are the ones that count.
func TestTheOpenSSHClientTrustsTheProxyWithNoPrompt(t *testing.T) {
	bin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	f, _ := granted(t)
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, []byte(f.ca.KnownHosts("")), 0o600); err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(f.address)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strconv.Atoi(port); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"127.0.0.1", "web.test"} {
		cmd := exec.CommandContext(t.Context(), bin, "-F", "none", "-o", "StrictHostKeyChecking=yes", "-o", "GlobalKnownHostsFile="+known,
			"-o", "UserKnownHostsFile=/dev/null", "-o", "HostKeyAlias="+name, "-o", "IdentityAgent=none", "-p", port, "deploy@127.0.0.1", "cat")
		cmd.Stdin = strings.NewReader("hello")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(string(out), "hello") {
			t.Errorf("ssh as %s = %v\n%s", name, err, out)
		}
	}

	// Another sandbox, whose connection was carried here, must not take the proxy for the server it dialed.
	if err := os.WriteFile(known, []byte(f.other.KnownHosts("")), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-F", "none", "-o", "StrictHostKeyChecking=yes", "-o", "GlobalKnownHostsFile="+known,
		"-o", "UserKnownHostsFile=/dev/null", "-o", "HostKeyAlias=web.test", "-o", "IdentityAgent=none", "-p", port, "deploy@127.0.0.1", "cat")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Host key verification failed") {
		t.Errorf("another sandbox's client took the proxy's certificate: %v\n%s", err, out)
	}
}

func TestOneSourceHoldsABoundedNumberOfChannels(t *testing.T) {
	f, _ := granted(t)
	first, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	var held []ssh.Channel
	for i := range sshproxy.MaxSourceChannels {
		client := first
		if i%2 == 1 {
			client = second
		}
		ch, reqs, err := client.OpenChannel("session", nil)
		if err != nil {
			t.Fatalf("channel %d: %v", i, err)
		}
		go ssh.DiscardRequests(reqs)
		held = append(held, ch)
	}
	_, _, err = second.OpenChannel("session", nil)
	refused, ok := errors.AsType[*ssh.OpenChannelError](err)
	if !ok || refused.Reason != ssh.ResourceShortage {
		t.Fatalf("a channel over the limit = %v, want a resource shortage", err)
	}

	if err := held[0].Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, err = first.OpenChannel("session", nil); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a closed channel gave no room back: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
