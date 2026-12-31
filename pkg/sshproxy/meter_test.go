package sshproxy_test

import (
	"context"
	"io"
	"net"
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
	f.server.SetSlack(4 << 20)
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

// endless is a peer that sends as much as is read.
type endless struct{ net.Conn }

func (endless) Close() error { return nil }

func (endless) Read(p []byte) (int, error) { return len(p), nil }

// packet is a channel that holds one packet at each read.
type packet struct{ size int }

func (p packet) Read(b []byte) (int, error) { return min(len(b), p.size), nil }

// silent is a channel nothing comes in on.
type silent struct{ until chan struct{} }

func (s silent) Read([]byte) (int, error) {
	<-s.until

	return 0, io.EOF
}

func TestAPausedChannelDoesNotHoldUpAnother(t *testing.T) {
	quiet := silent{until: make(chan struct{})}
	defer close(quiet.until)
	// The first channel is never read, and the last waits for data that does not come.
	conn, channels := sshproxy.Metered(endless{}, 4<<20, packet{size: 1}, packet{size: 32 << 10}, quiet)
	go func() { _, _ = channels[2].Read(make([]byte, 1)) }()

	done := make(chan error, 1)
	go func() {
		wire, payload := make([]byte, 32<<10+36), make([]byte, 32<<10+1)
		// 32 GiB, whose packets add 36 MiB of their own.
		for range 1 << 20 {
			if _, err := conn.Read(wire); err != nil {
				done <- err

				return
			}
			if _, err := channels[1].Read(payload); err != nil {
				done <- err

				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the transfer stopped behind the paused channel")
	}
}

func TestAChannelThatIsSlowlyReadStillFillsUp(t *testing.T) {
	// Every read takes the whole buffer, so more is left each time.
	conn, channels := sshproxy.Metered(endless{}, 1<<20, packet{size: 32<<10 + 1})
	var taken atomic.Int64
	go func() {
		for {
			if _, err := conn.Read(make([]byte, 64<<10)); err != nil {
				return
			}
			taken.Add(64 << 10)
		}
	}()
	defer func() { _ = conn.Close() }()
	for range 50 {
		time.Sleep(time.Millisecond)
		if _, err := channels[0].Read(make([]byte, 32<<10+1)); err != nil {
			t.Fatal(err)
		}
	}
	if most := int64(3<<20 + 50*(33<<10) + 64<<10); taken.Load() > most {
		t.Errorf("took %d bytes in, want at most %d", taken.Load(), most)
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
