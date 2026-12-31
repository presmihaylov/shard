package sshproxy_test

import (
	"context"
	"io"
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

func TestSmallPacketsNobodyReadsAreHeldToALimit(t *testing.T) {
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
	before := heap()
	var sent atomic.Int64
	go func() {
		// The target's own window first, so the rest stays in the proxy.
		if _, err := ch.Write(make([]byte, 2<<20)); err != nil {
			return
		}
		for {
			n, err := ch.Write([]byte("x"))
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	// The writer stops for good once the proxy no longer reads its connection.
	last, still := int64(-1), 0
	eventually(t, "the end of the flood", func() bool {
		time.Sleep(100 * time.Millisecond)
		now := sent.Load()
		if now == last && now != 0 {
			still++
		} else {
			still = 0
		}
		last = now

		return still == 5
	})
	if sent.Load() > 1<<19 {
		t.Errorf("the proxy took %d packets of one byte that nobody reads", sent.Load())
	}
	if grew := int64(heap()) - int64(before); grew > 40<<20 {
		t.Errorf("one channel holds %d MiB", grew>>20)
	}
}

func TestManySmallPacketsPassWhenTheyAreRead(t *testing.T) {
	f, _ := granted(t)
	client, _, err := dial(t, f, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	in, err := session.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start("cat"); err != nil {
		t.Fatal(err)
	}
	// Far more packets than the limit holds, so only reading them lets the last one through.
	const packets = 300_000
	go func() {
		for range packets {
			if _, err := in.Write([]byte("x")); err != nil {
				t.Errorf("write: %v", err)

				return
			}
		}
		_ = in.Close()
	}()
	n, err := io.Copy(io.Discard, out)
	if err != nil || n != packets {
		t.Errorf("read %d of %d bytes: %v", n, packets, err)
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
