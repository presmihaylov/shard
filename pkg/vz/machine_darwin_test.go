package vz

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Code-Hex/vz/v3"

	"github.com/presmihaylov/shard/pkg/logfile"
)

// recordConn is a net.Conn that only records a Close, for the connect waiter tests.
type recordConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *recordConn) Close() error {
	c.closed.Store(true)

	return nil
}

// A port nobody answers times out, awaitConnect spawns no goroutine of its own, and an answer that lands after the timeout is closed, not leaked (SHARD-619).
func TestAwaitConnectTimesOutAndClosesALateAnswer(t *testing.T) {
	var late func(net.Conn, error)
	var canceled atomic.Bool
	captured := make(chan struct{})
	start := func(fn func(net.Conn, error)) func() {
		late = fn
		close(captured)

		return func() { canceled.Store(true) }
	}

	before := runtime.NumGoroutine()
	conn, err := awaitConnect(9, 20*time.Millisecond, start)
	if conn != nil || err == nil {
		t.Fatalf("timeout: conn=%v err=%v; want a nil conn and the timeout error", conn, err)
	}
	<-captured
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutine count rose from %d to %d over a timed-out connect", before, after)
	}
	if !canceled.Load() {
		t.Error("the connect handle was not freed after the timeout")
	}

	answer := &recordConn{}
	late(answer, nil)
	if !answer.closed.Load() {
		t.Error("the late answer was not closed")
	}
}

// An answer within the timeout comes back open.
func TestAwaitConnectReturnsAnAnswerWithinTheTimeout(t *testing.T) {
	want := &recordConn{}
	start := func(fn func(net.Conn, error)) func() {
		// The framework calls back after ConnectHandler returns, so fire async to let the waiter park on the receive first.
		go func() {
			time.Sleep(10 * time.Millisecond)
			fn(want, nil)
		}()

		return func() {}
	}

	got, err := awaitConnect(9, time.Second, start)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if got != net.Conn(want) {
		t.Errorf("got %v; want the answered connection", got)
	}
	if want.closed.Load() {
		t.Error("the answered connection was closed")
	}
}

// A callback that completes before start returns still reaches the caller, not a false timeout that closes a healthy connection (SHARD-619).
func TestAwaitConnectDeliversAFastAnswer(t *testing.T) {
	want := &recordConn{}
	start := func(fn func(net.Conn, error)) func() {
		fn(want, nil) // the framework can call back before ConnectHandler returns

		return func() {}
	}

	got, err := awaitConnect(9, 20*time.Millisecond, start)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if got != net.Conn(want) {
		t.Errorf("got %v; want the answered connection", got)
	}
	if want.closed.Load() {
		t.Error("the answered connection was closed")
	}
}

// Each end of the frames pair holds a burst of full frames nobody reads, where the macOS default refuses the third (SHARD-384).
func TestTheFramesPairHoldsABurstEitherWay(t *testing.T) {
	guest, host, err := frames()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(guest.Close(), host.Close()); err != nil {
			t.Errorf("close the frames pair: %v", err)
		}
	})

	frame := make([]byte, 1514)
	for _, end := range []struct {
		name string
		from *os.File
	}{{"to the guest", host}, {"to the host", guest}} {
		for i := range 1000 {
			if _, err := end.from.Write(frame); err != nil {
				t.Fatalf("frame %d %s: %v", i, end.name, err)
			}
		}
	}
}

// Automatic caching gave a prod guest zeroed directory blocks, and Uncached corrupts the same way (SHARD-795).
func TestEveryDiskIsCachedWithFullSync(t *testing.T) {
	if diskCaching != vz.DiskImageCachingModeCached {
		t.Fatalf("disk caching mode = %d, want cached (%d)", diskCaching, vz.DiskImageCachingModeCached)
	}
	if diskSync != vz.DiskImageSynchronizationModeFull {
		t.Fatalf("disk synchronization mode = %d, want full (%d)", diskSync, vz.DiskImageSynchronizationModeFull)
	}
}

// Code 12 is every restore error, so only its permission denied is the locked session; invalid argument is a fresh machine identifier (spike item 8).
func TestOnlyARestoreDeniedWithPermissionDeniedIsTheLockedSession(t *testing.T) {
	const deniedText = "An error occurred while restoring the virtual machine. The virtual machine failed to restore with error \u201cpermission denied\u201d."
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"the restore denied", &vz.NSError{Domain: "VZErrorDomain", Code: int(vz.ErrorRestore), LocalizedDescription: deniedText}, true},
		{"the reason only in the user info", &vz.NSError{Domain: "VZErrorDomain", Code: int(vz.ErrorRestore), UserInfo: `NSLocalizedFailureReason = "failed with error permission denied"`}, true},
		{"wrapped", fmt.Errorf("restore: %w", &vz.NSError{Domain: "VZErrorDomain", Code: int(vz.ErrorRestore), LocalizedDescription: deniedText}), true},
		{"a fresh machine identifier", &vz.NSError{Domain: "VZErrorDomain", Code: int(vz.ErrorRestore), LocalizedDescription: "failed to restore with error \u201cinvalid argument\u201d."}, false},
		{"another code", &vz.NSError{Domain: "VZErrorDomain", Code: int(vz.ErrorSave), LocalizedDescription: deniedText}, false},
		{"another domain", &vz.NSError{Domain: "NSPOSIXErrorDomain", Code: int(vz.ErrorRestore), LocalizedDescription: deniedText}, false},
		{"no NSError", errors.New("permission denied"), false},
	}
	for _, c := range cases {
		if got := deniedRestore(c.err); got != c.want {
			t.Errorf("%s: deniedRestore = %t, want %t", c.name, got, c.want)
		}
	}
}

// The shim, not the daemon, bounds the console, so a guest flooding it while the daemon is down fills no more than the bound.
func TestTheConsoleDrainKeepsTheLogUnderItsBound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	const bound = 4 << 10
	out, err := logfile.OpenBounded(path, bound)
	if err != nil {
		t.Fatalf("OpenBounded: %v", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	m := &VM{panicked: make(chan struct{}), teeDone: make(chan struct{})}
	go m.tee(r, out)

	if _, err := w.Write(append(bytes.Repeat([]byte("x"), 1<<20), "the last line\n"...)); err != nil {
		t.Fatalf("flood the console: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.teeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the drain did not end after the console closed")
	}
	if m.teeErr != nil {
		t.Fatalf("the drain failed: %v", m.teeErr)
	}

	for _, p := range []string{path, logfile.Rotated(path)} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if info.Size() > bound {
			t.Fatalf("%s holds %d bytes after a 1 MiB flood, past the bound of %d", filepath.Base(p), info.Size(), bound)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(got, []byte("the last line\n")) {
		t.Fatalf("the log ends %q, want the newest line", got[max(len(got)-32, 0):])
	}
}
