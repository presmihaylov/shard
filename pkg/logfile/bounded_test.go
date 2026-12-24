package logfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// size is the length of the file at path, 0 when it is not there.
func size(t *testing.T, path string) int64 {
	t.Helper()

	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}

	return info.Size()
}

func TestBoundedKeepsTheLogUnderItsBoundAndTheNewestBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	log, err := OpenBounded(path, 100)
	if err != nil {
		t.Fatalf("OpenBounded: %v", err)
	}
	defer log.Close()

	var written []byte
	for i := range 40 {
		line := fmt.Appendf(nil, "line %03d\n", i)
		if _, err := log.Write(line); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		written = append(written, line...)
		if got := size(t, path); got > 100 {
			t.Fatalf("after write %d the log holds %d bytes, past its bound of 100", i, got)
		}
		if got := size(t, Rotated(path)); got > 100 {
			t.Fatalf("after write %d the rotated file holds %d bytes, past the bound of 100", i, got)
		}
	}

	rotated, err := os.ReadFile(Rotated(path))
	if err != nil {
		t.Fatalf("read the rotated file: %v", err)
	}
	live, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the log: %v", err)
	}
	// The two files are the newest end of what was written, unbroken.
	kept := append(rotated, live...)
	if !bytes.HasSuffix(written, kept) {
		t.Fatalf("the log keeps %q, which is not the end of what was written", kept)
	}
	if !bytes.HasSuffix(live, []byte("line 039\n")) {
		t.Fatalf("the log ends %q, want the last line written", live)
	}
}

func TestBoundedKeepsTheNewestBytesOfAWriteLongerThanItsBound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	log, err := OpenBounded(path, 10)
	if err != nil {
		t.Fatalf("OpenBounded: %v", err)
	}
	defer log.Close()

	n, err := log.Write([]byte("0123456789abcdefghij"))
	if err != nil || n != 20 {
		t.Fatalf("Write = %d, %v; want all 20 bytes taken", n, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the log: %v", err)
	}
	if string(got) != "abcdefghij" {
		t.Fatalf("the log holds %q, want the newest 10 bytes", got)
	}
}

// An unbounded writer before this one may have left the log far past the bound.
func TestOpenBoundedCutsALogAlreadyPastItsBoundToItsTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 500)+"tail"), 0o600); err != nil {
		t.Fatalf("write the old log: %v", err)
	}

	log, err := OpenBounded(path, 10)
	if err != nil {
		t.Fatalf("OpenBounded: %v", err)
	}
	defer log.Close()

	if got := size(t, path); got != 0 {
		t.Fatalf("the log holds %d bytes after the open, want it emptied", got)
	}
	rotated, err := os.ReadFile(Rotated(path))
	if err != nil {
		t.Fatalf("read the rotated file: %v", err)
	}
	if string(rotated) != "aaaaaatail" {
		t.Fatalf("the rotated file holds %q, want the old log's last 10 bytes", rotated)
	}
}

func TestOpenBoundedRefusesABoundThatHoldsNothing(t *testing.T) {
	if _, err := OpenBounded(filepath.Join(t.TempDir(), "console.log"), 0); err == nil {
		t.Fatal("OpenBounded with a bound of 0 = nil error")
	}
}

// failOnce refuses its first write and takes every later one.
type failOnce struct {
	failed bool
	got    bytes.Buffer
}

func (f *failOnce) Write(p []byte) (int, error) {
	if !f.failed {
		f.failed = true

		return 0, errors.New("disk full")
	}

	return f.got.Write(p)
}

// The writer of the pipe blocks once the pipe fills, so a failed write must not stop the reads.
func TestCopyReadsOnPastAFailedWriteAndAnswersIt(t *testing.T) {
	r, w := io.Pipe()
	go func() {
		for _, chunk := range []string{"lost", "kept"} {
			if _, err := w.Write([]byte(chunk)); err != nil {
				w.CloseWithError(err)

				return
			}
		}
		w.Close()
	}()

	out := &failOnce{}
	err := Copy(out, r)
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Copy = %v, want the failed write", err)
	}
	if out.got.String() != "kept" {
		t.Fatalf("Copy wrote %q after the failure, want %q", out.got.String(), "kept")
	}
}

// A sparse file stands in for a log that grew huge: a whole read of it would take a gigabyte.
func TestTailReadsOnlyTheEndOfALog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatalf("grow the log: %v", err)
	}
	if _, err := f.WriteAt([]byte("the last words\n"), 1<<30); err != nil {
		t.Fatalf("write the end: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	got, err := Tail(path, 15)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if string(got) != "the last words\n" {
		t.Fatalf("Tail = %q, want the last 15 bytes", got)
	}

	short := filepath.Join(t.TempDir(), "short.log")
	if err := os.WriteFile(short, []byte("abc"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, err := Tail(short, 15); err != nil || string(got) != "abc" {
		t.Fatalf("Tail of a short log = %q, %v; want the whole of it", got, err)
	}
}
