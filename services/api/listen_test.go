package api

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// shortRoot skips t.TempDir, whose path carries the test name past the 104 bytes a macOS socket path allows.
func shortRoot(t *testing.T) string {
	t.Helper()

	root, err := os.MkdirTemp("", "shard") //nolint:usetesting // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove %s: %v", root, err)
		}
	})

	return root
}

func socketMode(t *testing.T, path string) fs.FileMode {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat the socket: %v", err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		t.Fatalf("%s is a %s, want a socket", path, info.Mode().Type())
	}

	return info.Mode().Perm()
}

func TestListenIsRootOnlyWithoutTheGroup(t *testing.T) {
	root := shortRoot(t)

	listener, mode, group, err := listen(root, "no-such-group-on-any-host")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	if mode != 0o600 || group != "" {
		t.Errorf("listen reported mode %04o and group %q, want 0600 and no group", mode, group)
	}
	if got := socketMode(t, filepath.Join(root, SocketFile)); got != 0o600 {
		t.Errorf("the socket sits at %04o, want 0600", got)
	}
}

func TestListenGivesTheSocketToTheGroupAt0660(t *testing.T) {
	root := shortRoot(t)

	// The caller's own group stands in for shard: chown to it needs no root on any host.
	own, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Skipf("no name for the gid %d: %v", os.Getgid(), err)
	}

	listener, mode, group, err := listen(root, own.Name)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	if mode != 0o660 || group != own.Name {
		t.Errorf("listen reported mode %04o and group %q, want 0660 and %s", mode, group, own.Name)
	}

	path := filepath.Join(root, SocketFile)
	if got := socketMode(t, path); got != 0o660 {
		t.Errorf("the socket sits at %04o, want 0660", got)
	}
}

// otherGroup is a group of the caller that dir does not have yet, so a chown to it shows; the primary group when there is none.
func otherGroup(t *testing.T, dir string) int {
	t.Helper()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no stat_t for %s", dir)
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatalf("getgroups: %v", err)
	}
	for _, gid := range groups {
		if uint32(gid) != stat.Gid {
			return gid
		}
	}

	return os.Getgid()
}

func TestListenLetsTheGroupTraverseTheRootAndNothingMore(t *testing.T) {
	root := shortRoot(t)
	// Others and the group start with more than they need, so the test proves both lose it.
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatalf("chmod the root: %v", err)
	}

	own, err := user.LookupGroupId(strconv.Itoa(otherGroup(t, root)))
	if err != nil {
		t.Skipf("no name for the group: %v", err)
	}

	listener, _, _, err := listen(root, own.Name)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat the root: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o710 {
		t.Errorf("the root sits at %04o, want 0710: the group traverses it to the socket and lists nothing", got)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no stat_t for %s", root)
	}
	if strconv.Itoa(int(stat.Gid)) != own.Gid {
		t.Errorf("the root has the gid %d, want %s of the group %s", stat.Gid, own.Gid, own.Name)
	}
}

func TestListenLeavesTheRootAloneWithoutTheGroup(t *testing.T) {
	root := shortRoot(t)
	if err := os.Chmod(root, 0o750); err != nil {
		t.Fatalf("chmod the root: %v", err)
	}

	listener, _, _, err := listen(root, "no-such-group-on-any-host")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat the root: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o750 {
		t.Errorf("the root sits at %04o, want the 0750 it had", got)
	}
}

// Nothing answers at the socket's name until its mode is set, whatever the umask (deepsec L9).
func TestListenNamesTheSocketOnlyOnceItsModeIsSet(t *testing.T) {
	root := shortRoot(t)
	path := filepath.Join(root, SocketFile)
	old := restrictSocket
	t.Cleanup(func() { restrictSocket = old })
	restrictSocket = func(staged, root, group string) (fs.FileMode, string, error) {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists before its mode is set: %v", path, err)
		}
		if info, err := os.Stat(filepath.Dir(staged)); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("the socket is bound in %s at %v, %v; want a directory only its owner enters", filepath.Dir(staged), info.Mode(), err)
		}
		return old(staged, root, group)
	}

	listener, _, _, err := listen(root, "no-such-group-on-any-host")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if got := socketMode(t, path); got != rootMode {
		t.Errorf("the socket sits at %04o, want %04o", got, rootMode)
	}
	if listener.Addr().String() != path {
		t.Errorf("the listener reports %s, want %s", listener.Addr(), path)
	}
	if _, err := os.Lstat(filepath.Join(root, bindDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the bind directory is left behind: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket outlives Close: %v", err)
	}
}

// A crashed daemon leaves its socket in the bind directory; the next one removes that and nothing it did not make.
func TestListenClearsOnlyACrashedDaemonsBindDirectory(t *testing.T) {
	t.Run("a stale socket", func(t *testing.T) {
		root := shortRoot(t)
		private := filepath.Join(root, bindDir)
		if err := os.Mkdir(private, 0o700); err != nil {
			t.Fatal(err)
		}
		stale, err := net.Listen("unix", filepath.Join(private, "s"))
		if err != nil {
			t.Fatalf("plant the stale socket: %v", err)
		}
		stale.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := stale.Close(); err != nil {
			t.Fatal(err)
		}

		listener, _, _, err := listen(root, "no-such-group-on-any-host")
		if err != nil {
			t.Fatalf("listen over a crashed daemon's bind directory: %v", err)
		}
		listener.Close()
	})
	t.Run("a file it did not make", func(t *testing.T) {
		root := shortRoot(t)
		private := filepath.Join(root, bindDir)
		if err := os.Mkdir(private, 0o700); err != nil {
			t.Fatal(err)
		}
		kept := filepath.Join(private, "notes")
		if err := os.WriteFile(kept, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, _, err := listen(root, "no-such-group-on-any-host"); err == nil || !strings.Contains(err.Error(), "must be empty") {
			t.Fatalf("listen = %v, want a refusal naming the bind directory", err)
		}
		if got, err := os.ReadFile(kept); err != nil || string(got) != "keep" {
			t.Errorf("the file in the bind directory is gone or changed: %q, %v", got, err)
		}
	})
}

// A failure before the move closes the socket at its staged name, so neither it nor the bind directory is left behind.
func TestListenLeavesNothingWhenSettingTheModeFails(t *testing.T) {
	root := shortRoot(t)
	refused := errors.New("chown refused")
	old := restrictSocket
	t.Cleanup(func() { restrictSocket = old })
	restrictSocket = func(string, string, string) (fs.FileMode, string, error) { return 0, "", refused }

	if _, _, _, err := listen(root, "no-such-group-on-any-host"); !errors.Is(err, refused) {
		t.Fatalf("listen = %v, want %v", err, refused)
	}
	for _, name := range []string{bindDir, SocketFile} {
		if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is left behind after the failure: %v", name, err)
		}
	}
}

func TestListenRemovesAStaleSocket(t *testing.T) {
	root := shortRoot(t)
	path := filepath.Join(root, SocketFile)

	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("plant the stale socket: %v", err)
	}
	// A daemon that was killed leaves the file behind, which Close would otherwise unlink.
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatalf("close the stale listener: %v", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the stale socket is not on disk: %v", err)
	}

	listener, _, _, err := listen(root, "no-such-group-on-any-host")
	if err != nil {
		t.Fatalf("listen over a stale socket: %v", err)
	}
	defer listener.Close()

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("the new socket does not answer: %v", err)
	}
	conn.Close()
}

func TestListenRefusesToRemoveWhatIsNotASocket(t *testing.T) {
	root := shortRoot(t)
	path := filepath.Join(root, SocketFile)

	if err := os.WriteFile(path, []byte("not a socket"), 0o600); err != nil {
		t.Fatalf("plant the file: %v", err)
	}

	_, _, _, err := listen(root, "no-such-group-on-any-host")
	if err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("listen over a regular file got %v, want a refusal", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file is gone: %v", err)
	}
}

func TestServeEndsWithTheContextAndTakesTheSocketWithIt(t *testing.T) {
	root := shortRoot(t)
	path := filepath.Join(root, SocketFile)

	listener, _, _, err := listen(root, "no-such-group-on-any-host")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	}()

	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	resp, err := client.Get("http://shard/anything")
	if err != nil {
		t.Fatalf("GET over the socket: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("the handler answered %d, want 204", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve ended with %v, want nil once the context ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the context ended")
	}

	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket file is still there after the daemon ended: %v", err)
	}
}

func TestServeReturnsAnErrorWhenTheListenerDies(t *testing.T) {
	root := shortRoot(t)

	listener, _, _, err := listen(root, "no-such-group-on-any-host")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- Serve(t.Context(), listener, http.NotFoundHandler()) }()

	if err := listener.Close(); err != nil {
		t.Fatalf("close the listener: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Serve returned nil after the listener died, want an error so the daemon restarts it")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the listener died")
	}
}
