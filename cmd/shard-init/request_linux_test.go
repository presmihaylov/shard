package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The name is abstract, so it needs no file and a second PID 1 in the same network namespace cannot take it.
func TestListenRequestsHoldsTheAbstractName(t *testing.T) {
	setRequestAddr(t, fmt.Sprintf("@shard-init-test/listen/%d", os.Getpid()))
	l, err := listenRequests()
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closeLater(t, l)

	if again, err := listenRequests(); err == nil {
		closeLater(t, again)
		t.Fatal("a second listener took the name the first one holds")
	}
	if _, ok := l.(*retrying); !ok {
		t.Fatalf("the process socket is a %T, which one failed Accept ends for good", l)
	}
}

// The kernel records the caller at connect, and that record is what the parent check reads.
func TestPeerCredNamesTheCaller(t *testing.T) {
	setRequestAddr(t, fmt.Sprintf("@shard-init-test/peer/%d", os.Getpid()))
	l, err := listenRequests()
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closeLater(t, l)
	type accepted struct {
		cred *unix.Ucred
		err  error
	}
	got := make(chan accepted, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			got <- accepted{err: err}

			return
		}
		closeLater(t, conn)
		cred, err := peerCred(conn)
		got <- accepted{cred: cred, err: err}
	}()

	caller, err := net.Dial("unix", requestAddr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	closeLater(t, caller)
	a := <-got
	if a.err != nil {
		t.Fatalf("read the caller: %v", a.err)
	}
	if int(a.cred.Pid) != os.Getpid() || int(a.cred.Uid) != os.Getuid() {
		t.Fatalf("the caller reads pid %d uid %d, want %d and %d", a.cred.Pid, a.cred.Uid, os.Getpid(), os.Getuid())
	}
}

// A test process has a parent, as every process born in a sandbox does, so root or not it is refused.
func TestAdmitReadsTheParentOffProc(t *testing.T) {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", os.Getpid()))
	if err != nil {
		t.Fatalf("read the status: %v", err)
	}

	err = admit(0, int32(os.Getpid()), status)
	if want := fmt.Sprintf("has parent %d", os.Getppid()); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("admit gave %v, want %q", err, want)
	}
}

func TestPeerIsHostRefusesWhatIsNotAUnixSocket(t *testing.T) {
	a, b := net.Pipe()
	closeLater(t, a)
	closeLater(t, b)

	if err := peerIsHost(a); err == nil || !strings.Contains(err.Error(), "is not a unix socket") {
		t.Fatalf("a pipe gave %v, want the refusal", err)
	}
}

// accepted is the PID 1 end of one connection from caller, which dials addr.
func accepted(t *testing.T, caller func(addr string)) net.Conn {
	t.Helper()

	addr := filepath.Join(shortDir(t), "process.sock")
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closeLater(t, l)
	caller(addr)
	conn, err := l.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	closeLater(t, conn)

	return conn
}

// A caller that is still connected is pinned as it runs, so the check after the status read passes.
func TestPinCallerHoldsALiveCaller(t *testing.T) {
	conn := accepted(t, func(addr string) {
		caller, err := net.Dial("unix", addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		closeLater(t, caller)
	})

	pin, err := pinCaller(conn, int32(os.Getpid()))
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	if pin == noPidfd {
		t.Skip("this kernel has no pidfd")
	}
	if err := pin.running(int32(os.Getpid())); err != nil {
		t.Errorf("a live caller reads as ended: %v", err)
	}
	if err := pin.close(); err != nil {
		t.Error(err)
	}
}

// A caller that exits once it connected is refused, whatever process its pid names by the time PID 1 reads it.
func TestACallerThatEndedBeforeTheCheckIsRefused(t *testing.T) {
	conn := accepted(t, func(addr string) {
		//nolint:gosec // G204: the test binary, re-executed as a caller.
		if out, err := exec.Command(selfBinary, childPrefix+"dial:"+addr).CombinedOutput(); err != nil {
			t.Fatalf("the caller: %v: %s", err, out)
		}
	})

	err := peerIsHost(conn)
	// With no pidfd API the caller is unpinned, and the reaped caller's /proc entry is simply gone.
	if !hasPidfd() && errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil || !strings.Contains(err.Error(), "ended before its parent was read") {
		t.Fatalf("a caller that ended gave %v, want the refusal", err)
	}
}

// hasPidfd says whether this kernel lets PID 1 pin a caller by pidfd_open.
func hasPidfd() bool {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return false
	}

	return unix.Close(fd) == nil
}

// A pinned caller that exits after the pin reads as ended, so a status read meanwhile could name another process.
func TestRunningRefusesACallerThatExitedSinceThePin(t *testing.T) {
	//nolint:gosec // G204: the test binary, re-executed as a child.
	child := exec.Command(selfBinary, childPrefix+"exit:0")
	if err := child.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	fd, err := unix.PidfdOpen(child.Process.Pid, 0)
	if err != nil {
		t.Skipf("this kernel has no pidfd_open: %v", err)
	}
	pin := pidfd(fd)
	t.Cleanup(func() {
		if err := pin.close(); err != nil {
			t.Error(err)
		}
	})
	if err := child.Wait(); err != nil {
		t.Fatalf("the child: %v", err)
	}

	err = pin.running(int32(child.Process.Pid))
	if err == nil || !strings.Contains(err.Error(), "ended before its parent was read") {
		t.Fatalf("an exited caller gave %v, want the refusal", err)
	}
}
