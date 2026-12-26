package sshd

import (
	"bytes"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// probed is a host that asks a quiet client often, so a test sees many probes.
func probed(t *testing.T, command command) (*host, *fakeSandboxes) {
	t.Helper()
	fake := &fakeSandboxes{command: command}
	h := newHost(t, fake)
	h.srv.probeEvery, h.srv.goneAfter = 50*time.Millisecond, 500*time.Millisecond

	return h, fake
}

// A client that reads none of the output still answers the probes, so its command waits and nothing is lost.
func TestAClientThatPausesPastTheBoundGetsEveryByte(t *testing.T) {
	want := bytes.Repeat([]byte("0123456789abcde\n"), 1<<19)
	h, _ := probed(t, func(_ *fakeExec, streams sandbox.Streams) models.ExitStatus {
		if _, err := streams.Stdout.Write(want); err != nil {
			return models.ExitStatus{Code: 9}
		}

		return models.ExitStatus{}
	})
	session := session1(t, h.must(t, "", "a"))
	out, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start("cat big"); err != nil {
		t.Fatal(err)
	}

	time.Sleep(4 * h.srv.goneAfter)

	got, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Wait(); err != nil {
		t.Errorf("the command ended with %v, want a clean exit", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the client got %d bytes, want the %d the command wrote", len(got), len(want))
	}
}

// mutable is a client's connection that can fall silent without closing, as a client that lost its network does.
type mutable struct {
	net.Conn
	once sync.Once
	mute chan struct{}
}

func (m *mutable) silence() { m.once.Do(func() { close(m.mute) }) }

func (m *mutable) Write(p []byte) (int, error) {
	select {
	case <-m.mute:
		return len(p), nil
	default:
		return m.Conn.Write(p)
	}
}

// A client that vanished without a close is ended after the bound, which hangs up its command and frees its place.
func TestAClientThatVanishedIsEndedAfterTheBound(t *testing.T) {
	writing := make(chan struct{})
	h, fake := probed(t, func(_ *fakeExec, streams sandbox.Streams) models.ExitStatus {
		close(writing)
		for {
			if _, err := streams.Stdout.Write(make([]byte, 32<<10)); err != nil {
				return models.ExitStatus{Code: 9}
			}
		}
	})
	var line *mutable
	h.wrap = func(conn net.Conn) net.Conn {
		line = &mutable{Conn: conn, mute: make(chan struct{})}

		return line
	}
	session := session1(t, h.must(t, "", "a"))
	if err := session.Start("yes"); err != nil {
		t.Fatal(err)
	}
	<-writing
	line.silence()

	start := time.Now()
	h.wg.Wait()
	if took := time.Since(start); took < h.srv.goneAfter/2 || took > 10*time.Second {
		t.Errorf("the connection ended after %s, want about %s", took, h.srv.goneAfter)
	}
	if h.left.Load() != 1 {
		t.Error("the connection did not end for a client that answers nothing")
	}
	if n := fake.attached.Load(); n != 0 {
		t.Errorf("%d attaches outlived the connection", n)
	}
}
