package main

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/presmihaylov/shard/services/supervisor"
)

// quietAfter shortens outputIdle for one test.
func quietAfter(t *testing.T, d time.Duration) {
	t.Helper()
	was := outputIdle
	outputIdle = d
	t.Cleanup(func() { outputIdle = was })
}

func TestAwaitOutputGivesUpOnceTheOutputGoesQuiet(t *testing.T) {
	quietAfter(t, 50*time.Millisecond)
	s := &session{}

	start := time.Now()
	s.awaitOutput(make(chan struct{}))

	if !s.idle.wasCut() {
		t.Fatal("awaitOutput returned without cutting the pumps")
	}
	if took := time.Since(start); took < outputIdle || took > time.Second {
		t.Fatalf("awaitOutput took %v, want about %v", took, outputIdle)
	}
}

func TestAwaitOutputWaitsWhileOutputArrives(t *testing.T) {
	quietAfter(t, 50*time.Millisecond)
	s := &session{}
	pumped := make(chan struct{})
	busy := 300 * time.Millisecond
	go func() {
		defer close(pumped)
		for end := time.Now().Add(busy); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			s.idle.mu.Lock()
			s.idle.lastRead = time.Now()
			s.idle.mu.Unlock()
		}
	}()

	start := time.Now()
	s.awaitOutput(pumped)

	if s.idle.wasCut() {
		t.Fatal("awaitOutput cut the pumps while output still arrived")
	}
	if took := time.Since(start); took < busy {
		t.Fatalf("awaitOutput returned after %v, before the output stopped at %v", took, busy)
	}
}

// A frame waiting on a host that paused is not silence: the tail arrives once the host reads again, and nothing is cut.
func TestAwaitOutputWaitsForAFrameThePausedHostTakesLater(t *testing.T) {
	quietAfter(t, 50*time.Millisecond)
	guest, host := net.Pipe()
	s := &session{conn: guest}
	r, w := io.Pipe()
	go func() {
		_, _ = w.Write([]byte("tail"))
		_ = w.Close()
	}()
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		s.pump(supervisor.StreamStdout, r)
	}()

	got := make(chan string, 1)
	go func() {
		time.Sleep(4 * outputIdle)
		_, payload, err := supervisor.ReadFrame(host)
		if err != nil {
			got <- err.Error()
			return
		}
		got <- string(payload)
	}()

	s.awaitOutput(pumped)
	if s.idle.wasCut() {
		t.Fatal("awaitOutput cut the output while a frame waited on the host")
	}
	if tail := <-got; tail != "tail" {
		t.Fatalf("the host read %q, want the tail", tail)
	}
}
