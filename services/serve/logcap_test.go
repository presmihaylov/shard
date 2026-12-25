package serve

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// logAt opens a log file the way launchd opens StandardOutPath, or without append when appending is false.
func logAt(t *testing.T, appending bool) *os.File {
	t.Helper()
	flags := os.O_WRONLY | os.O_CREATE
	if appending {
		flags |= os.O_APPEND
	}
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "serve.log"), flags, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })

	return f
}

// runCap caps f at limit until the test ends when f is the file at managed, with serve's logger writing into f as it does under launchd.
func runCap(t *testing.T, f *os.File, managed string, limit int64) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		capLog(ctx, f, managed, limit, 10*time.Millisecond, log.New(f, "", 0))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func size(t *testing.T, f *os.File) int64 {
	t.Helper()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}

	return st.Size()
}

func read(t *testing.T, f *os.File) []byte {
	t.Helper()
	got, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func TestALogPastTheCapIsEmptiedAndKeepsTakingWrites(t *testing.T) {
	f := logAt(t, true)
	if _, err := f.WriteString(strings.Repeat("x", 200)); err != nil {
		t.Fatal(err)
	}
	runCap(t, f, f.Name(), 100)

	// The note is written after the truncate, so seeing it means the cap has acted.
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Contains(read(t, f), []byte("emptied the log")) {
		if time.Now().After(deadline) {
			t.Fatalf("the log is still %d bytes, past the cap of 100", size(t, f))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := f.WriteString("after\n"); err != nil {
		t.Fatal(err)
	}

	if got := read(t, f); bytes.Contains(got, []byte("x")) || bytes.Contains(got, []byte{0}) || !bytes.HasSuffix(got, []byte("after\n")) {
		t.Fatalf("the emptied log reads %q, want the note and the later write with no hole", got)
	}
}

func TestALogNotOpenedForAppendIsLeftAlone(t *testing.T) {
	f := logAt(t, false)
	if _, err := f.WriteString(strings.Repeat("x", 200)); err != nil {
		t.Fatal(err)
	}
	runCap(t, f, f.Name(), 100)

	time.Sleep(100 * time.Millisecond)
	if got := size(t, f); got != 200 {
		t.Fatalf("a log without append went from 200 to %d bytes; truncating it would leave a hole", got)
	}
}

func TestAnAppendFileThatIsNotTheManagedLogKeepsItsHistory(t *testing.T) {
	f := logAt(t, true)
	if _, err := f.WriteString(strings.Repeat("x", 200)); err != nil {
		t.Fatal(err)
	}
	runCap(t, f, filepath.Join(t.TempDir(), "serve.log"), 100)

	time.Sleep(100 * time.Millisecond)
	if got := size(t, f); got != 200 {
		t.Fatalf("a shared append log went from 200 to %d bytes; serve must only empty its own", got)
	}
}
