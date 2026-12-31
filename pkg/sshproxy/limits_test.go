package sshproxy_test

import (
	"context"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/pkg/sshproxy"
)

// sink is a server that takes channels and never reads them, or never answers a request when mute.
func sink(t *testing.T, mute bool) (*fixture, *atomic.Int32) {
	t.Helper()
	key, host := signer(t), signer(t)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return &ssh.Permissions{}, nil }}
	cfg.AddHostKey(host)
	ln := listen(t)
	t.Cleanup(func() { _ = ln.Close() })
	var open atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				open.Add(1)
				go func() { _ = conn.Wait(); open.Add(-1) }()
				go ssh.DiscardRequests(reqs)
				for asked := range chans {
					_, reqs, err := asked.Accept()
					if err != nil {
						return
					}
					if mute {
						go func() {
							for range reqs { //nolint:revive // a server that never answers
							}
						}()

						continue
					}
					go ssh.DiscardRequests(reqs)
				}
			}()
		}
	}()

	address := netip.MustParseAddrPort(ln.Addr().String())

	return newFixture(t, sshproxy.Login{Key: "web", Host: "web.test", User: "deploy", Address: address, Signer: key, HostKey: host.PublicKey()}), &open
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("%s did not happen", what)
}

func heap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	return m.HeapAlloc
}

func TestSmallPacketsNobodyReadsTakeLittleMoreMemoryThanTheirBytes(t *testing.T) {
	f, _ := sink(t, false)
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	ch, reqs, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	go ssh.DiscardRequests(reqs)
	// The target's own window first, so the rest stays in the proxy.
	if _, err := ch.Write(make([]byte, 2<<20)); err != nil {
		t.Fatal(err)
	}
	before := heap()
	for range 300_000 {
		if _, err := ch.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	// The answer comes back behind the packets, so the proxy holds them all by then.
	if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Fatal(err)
	}
	if grew := int64(heap()) - int64(before); grew > 4<<20 {
		t.Errorf("300 KB in packets of one byte take %d KiB", grew>>10)
	}
}

func TestAServerIsAnsweredWhileItsExitStatusWaitsForTheOutput(t *testing.T) {
	key, host := signer(t), signer(t)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return &ssh.Permissions{}, nil }}
	cfg.AddHostKey(host)
	ln := listen(t)
	t.Cleanup(func() { _ = ln.Close() })
	answered := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, chans, reqs, err := ssh.NewServerConn(c, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		ch, asked, err := (<-chans).Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(asked)
		// More than the guest's window, which stays full as the guest reads nothing.
		_, _ = ch.Write(make([]byte, 3<<20))
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		for range 40 {
			if _, err := ch.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				answered <- err

				return
			}
		}
		answered <- nil
	}()
	f := newFixture(t, sshproxy.Login{
		Key: "web", Host: "web.test", User: "deploy", Address: netip.MustParseAddrPort(ln.Addr().String()), Signer: key, HostKey: host.PublicKey(),
	})
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	_, reqs, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	go ssh.DiscardRequests(reqs)
	select {
	case err := <-answered:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the server's keepalives were left waiting")
	}
}

func TestARevokeEndsALoginWhoseServerNeverAnswers(t *testing.T) {
	f, open := sink(t, true)
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	ch, _, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = ch.SendRequest("env", true, nil) }()
	time.Sleep(100 * time.Millisecond)
	for range 40 {
		if _, err := ch.SendRequest("env", false, nil); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	f.director.mu.Lock()
	f.director.revoked = true
	f.director.mu.Unlock()
	f.server.Recheck(context.Background())
	eventually(t, "the end of the server's login", func() bool { return open.Load() == 0 })
}
