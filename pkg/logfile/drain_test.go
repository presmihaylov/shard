package logfile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary plays the process that starts a drain and dies, and the writer that outlives it, when it runs with these set.
const (
	starterEnv = "LOGFILE_TEST_STARTER"
	floodEnv   = "LOGFILE_TEST_FLOOD"
)

// floodBytes is far past floodBound, so the drain rotates many times over.
const (
	floodBytes = 1 << 20
	floodBound = 4 << 10
	floodEnd   = "the end of the flood\n"
)

func TestMain(m *testing.M) {
	if ran, code := DrainRole(); ran {
		os.Exit(code)
	}
	if path := os.Getenv(starterEnv); path != "" {
		if err := startAndLeave(path); err != nil {
			fmt.Fprintln(os.Stderr, "starter:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if gate := os.Getenv(floodEnv); gate != "" {
		if err := flood(gate); err != nil {
			fmt.Fprintln(os.Stderr, "flood:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startAndLeave starts the drain of path, hands its pipe to a writer that waits on a gate, and exits without waiting on either.
func startAndLeave(path string) error {
	d, err := StartDrain(path, floodBound)
	if err != nil {
		return err
	}
	writer := exec.Command(os.Args[0])
	writer.Env = append(os.Environ(), starterEnv+"=", floodEnv+"="+path+".gate")
	writer.Stdout = d.Pipe
	if err := writer.Start(); err != nil {
		return errors.Join(err, d.Pipe.Close())
	}

	return errors.Join(d.Pipe.Close(), writer.Process.Release())
}

// flood waits for the gate file, then writes floodBytes and floodEnd to stdout; it gives up after a while, so a failed test leaves no writer.
func flood(gate string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the gate never opened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	chunk := bytes.Repeat([]byte("x"), 4096)
	for range floodBytes / len(chunk) {
		if _, err := os.Stdout.Write(chunk); err != nil {
			return err
		}
	}
	_, err := os.Stdout.WriteString(floodEnd)

	return err
}

// The writer floods only once the process that started the drain is gone, as a guest can while the daemon is down.
func TestADrainBoundsItsLogAfterTheProcessThatStartedItIsGone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "console.log")
	starter := exec.Command(os.Args[0])
	starter.Env = append(os.Environ(), starterEnv+"="+path)
	starter.Stderr = os.Stderr
	if err := starter.Run(); err != nil {
		t.Fatalf("the starter: %v", err)
	}
	if err := os.WriteFile(path+".gate", nil, 0o600); err != nil {
		t.Fatalf("open the gate: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		// A rotation renames the log before it opens the next one, so a read can fall between the two.
		got, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read the log: %v", err)
		}
		if strings.HasSuffix(string(got), floodEnd) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log never took the end of the flood; it holds %d bytes", len(got))
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, p := range []string{path, Rotated(path)} {
		if got := size(t, p); got > floodBound {
			t.Fatalf("%s holds %d bytes after a flood of %d, past the bound of %d", filepath.Base(p), got, floodBytes, floodBound)
		}
	}
}

func TestADrainEndsOnceItsWritersAreGoneAndKeepsWhatTheyWrote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	d, err := StartDrain(path, 64)
	if err != nil {
		t.Fatalf("StartDrain: %v", err)
	}
	writer := exec.Command("/bin/sh", "-c", "echo the jailer refused; exit 1")
	writer.Stdout = d.Pipe
	if err := writer.Start(); err != nil {
		t.Fatalf("start the writer: %v", err)
	}
	if err := d.Pipe.Close(); err != nil {
		t.Fatalf("close this end: %v", err)
	}
	var exit *exec.ExitError
	if err := writer.Wait(); !errors.As(err, &exit) {
		t.Fatalf("the writer = %v, want its exit 1", err)
	}

	if err := d.Settle(5 * time.Second); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	select {
	case <-d.done:
	default:
		t.Fatal("the drain still runs with every writer gone")
	}
	got, err := Tail(path, 1024)
	if err != nil || string(got) != "the jailer refused\n" {
		t.Fatalf("the log = %q, %v; want the writer's words", got, err)
	}
}

func TestStartDrainRefusesALogItCannotOpen(t *testing.T) {
	_, err := StartDrain(filepath.Join(t.TempDir(), "missing", "console.log"), 64)
	if err == nil {
		t.Fatal("StartDrain in a directory that is not there = nil error")
	}
}
