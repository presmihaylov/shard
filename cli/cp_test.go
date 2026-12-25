package cli

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/tarball"
	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/supervisor"
)

// fakeGuest answers a files exec over root, which stands in for the guest's /.
func fakeGuest(t *testing.T, root string) func(models.ExecSpec) (models.ExitStatus, error) {
	return func(spec models.ExecSpec) (models.ExitStatus, error) {
		var header supervisor.FileHeader
		if err := supervisor.ReadHeader(spec.Stdin, &header); err != nil {
			return models.ExitStatus{}, err
		}
		host := filepath.Join(root, header.Path)

		if header.Op == supervisor.OpPut {
			body := make([]byte, header.Size)
			if _, err := io.ReadFull(spec.Stdin, body); err != nil {
				return models.ExitStatus{}, err
			}
			err := os.WriteFile(host, body, fs.FileMode(header.Mode))
			if errors.Is(err, fs.ErrNotExist) {
				return models.ExitStatus{}, supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Error: "no such file or directory", Code: supervisor.FileNotFound})
			}
			if err != nil {
				return models.ExitStatus{}, err
			}
			if err := os.Chmod(host, fs.FileMode(header.Mode)); err != nil {
				return models.ExitStatus{}, err
			}
		}

		if header.Op == supervisor.OpUnpack {
			err := tarball.Unpack(spec.Stdin, host, tarball.Options{KeepSetid: true})
			if errors.Is(err, fs.ErrNotExist) {
				return models.ExitStatus{}, supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Error: "no such file or directory", Code: supervisor.FileNotFound})
			}
			if err != nil {
				return models.ExitStatus{}, supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Error: err.Error(), Code: supervisor.FileInvalid})
			}
			if _, err := io.Copy(io.Discard, spec.Stdin); err != nil {
				return models.ExitStatus{}, err
			}
		}

		info, err := os.Lstat(host)
		if errors.Is(err, fs.ErrNotExist) {
			return models.ExitStatus{}, supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Error: "no such file or directory", Code: supervisor.FileNotFound})
		}
		if err != nil {
			return models.ExitStatus{}, err
		}
		stat := models.FileStat{Type: models.FileRegular, Size: info.Size(), Mode: uint32(info.Mode().Perm())}
		if info.IsDir() {
			stat.Type = models.FileDir
		}
		if err := supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &stat}); err != nil {
			return models.ExitStatus{}, err
		}

		if header.Op == supervisor.OpPack {
			return models.ExitStatus{}, tarball.Pack(spec.Stdout, host, filepath.Base(host))
		}
		if header.Op == supervisor.OpGet {
			content, err := os.ReadFile(host)
			if err != nil {
				return models.ExitStatus{}, err
			}
			if _, err := spec.Stdout.Write(content); err != nil {
				return models.ExitStatus{}, err
			}
		}

		return models.ExitStatus{}, nil
	}
}

// newCpApp puts a daemon up over a running sandbox whose files live under the returned guest root.
func newCpApp(t *testing.T) (App, *fakeLifecycleProvider, string) {
	t.Helper()

	var out bytes.Buffer
	app, d := newLifecycleApp(t, &out, &recorder{}, running())
	guestRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(guestRoot, "srv"), 0o755); err != nil {
		t.Fatalf("make the guest /srv: %v", err)
	}
	provider := d.providerSvc.(*fakeLifecycleProvider)
	provider.serve = fakeGuest(t, guestRoot)

	return app, provider, guestRoot
}

func writeHostFile(t *testing.T, name, content string, mode fs.FileMode) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod %s: %v", p, err)
	}

	return p
}

func checkFile(t *testing.T, p, content string, mode fs.FileMode) {
	t.Helper()

	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat %s: %v", p, err)
	}
	if string(got) != content || info.Mode().Perm() != mode {
		t.Fatalf("%s holds %q with mode %v, want %q with %v", p, got, info.Mode().Perm(), content, mode)
	}
}

func TestCpPutsAHostFileWithItsMode(t *testing.T) {
	app, provider, guestRoot := newCpApp(t)
	src := writeHostFile(t, "run.sh", "#!/bin/sh\necho hi\n", 0o750)

	if err := app.Run(t.Context(), []string{"cp", "--user", "app", src, "sandbox1:/srv/start.sh"}); err != nil {
		t.Fatalf("cp: %v", err)
	}

	checkFile(t, filepath.Join(guestRoot, "srv", "start.sh"), "#!/bin/sh\necho hi\n", 0o750)
	if spec := provider.execSpec; spec.User != "app" || strings.Join(spec.Argv, " ") != supervisor.InitPath+" "+supervisor.FilesMode {
		t.Fatalf("the put ran %v as %q, want the files mode as app", spec.Argv, spec.User)
	}
}

func TestCpIntoAGuestDirectoryKeepsTheName(t *testing.T) {
	for _, dst := range []string{"sandbox1:/srv", "sandbox1:/srv/"} {
		t.Run(dst, func(t *testing.T) {
			app, _, guestRoot := newCpApp(t)
			src := writeHostFile(t, "app.conf", "port=80\n", 0o644)

			if err := app.Run(t.Context(), []string{"cp", src, dst}); err != nil {
				t.Fatalf("cp: %v", err)
			}

			checkFile(t, filepath.Join(guestRoot, "srv", "app.conf"), "port=80\n", 0o644)
		})
	}
}

func TestCpCopiesAGuestFileOut(t *testing.T) {
	app, _, guestRoot := newCpApp(t)
	if err := os.WriteFile(filepath.Join(guestRoot, "srv", "report.txt"), []byte("all green\n"), 0o600); err != nil {
		t.Fatalf("seed the guest: %v", err)
	}
	hostDir := t.TempDir()

	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/report.txt", filepath.Join(hostDir, "out.txt")}); err != nil {
		t.Fatalf("cp to a file: %v", err)
	}
	checkFile(t, filepath.Join(hostDir, "out.txt"), "all green\n", 0o600)

	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/report.txt", hostDir}); err != nil {
		t.Fatalf("cp to a directory: %v", err)
	}
	checkFile(t, filepath.Join(hostDir, "report.txt"), "all green\n", 0o600)
}

// A copy out writes a temp name and renames it, so a guest that dies midway leaves the old file and no litter.
func TestCpOutThatIsCutLeavesTheOldFileWhole(t *testing.T) {
	app, provider, _ := newCpApp(t)
	provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
		var header supervisor.FileHeader
		if err := supervisor.ReadHeader(spec.Stdin, &header); err != nil {
			return models.ExitStatus{}, err
		}
		if err := supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular, Size: 10, Mode: 0o644}}); err != nil {
			return models.ExitStatus{}, err
		}
		if _, err := spec.Stdout.WriteString("hello"); err != nil {
			return models.ExitStatus{}, err
		}

		return models.ExitStatus{Code: 1}, nil
	}
	dst := writeHostFile(t, "blob", "the old file", 0o644)

	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/blob", dst}); err == nil {
		t.Fatal("a copy cut at 5 of 10 bytes succeeded")
	}

	checkFile(t, dst, "the old file", 0o644)
	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the destination directory holds %v, %v; want the old file alone", entries, err)
	}
}

// A missing guest path names the sandbox and the path, never the daemon's op (SHARD-763).
func TestCpOfAMissingGuestPathNamesTheSandboxAndThePath(t *testing.T) {
	cases := []struct {
		name string
		args func(t *testing.T) []string
		want string
	}{
		{
			name: "out",
			args: func(t *testing.T) []string { return []string{"sandbox1:/srv/missing", t.TempDir()} },
			want: `"/srv/missing" in sandbox sandbox1: no such file or directory`,
		},
		{
			name: "a file in",
			args: func(t *testing.T) []string {
				return []string{writeHostFile(t, "f", "x", 0o644), "sandbox1:/nonexistent/f"}
			},
			want: `"/nonexistent/f" in sandbox sandbox1: no such file or directory`,
		},
		{
			name: "a directory in",
			args: func(t *testing.T) []string {
				return []string{tree(t, t.TempDir(), "app"), "sandbox1:/nonexistent/dir/"}
			},
			want: `"/nonexistent/dir/" in sandbox sandbox1: no such file or directory`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, _, _ := newCpApp(t)

			err := app.Run(t.Context(), append([]string{"cp"}, c.args(t)...))
			if err == nil || err.Error() != c.want {
				t.Fatalf("cp gave %v, want %s", err, c.want)
			}
		})
	}
}

// A copy out under sudo hands what it writes to the user who ran sudo, not to root (SHARD-771).
func TestCpOutUnderSudoHandsTheCopyToTheSudoUser(t *testing.T) {
	app, _, guestRoot := newCpApp(t)
	hostDir := t.TempDir()
	gid := otherGroup(t, hostDir)
	app.asSudo = func() bool { return true }
	t.Setenv("SUDO_UID", strconv.Itoa(os.Getuid()))
	t.Setenv("SUDO_GID", strconv.Itoa(gid))
	if err := os.WriteFile(filepath.Join(guestRoot, "srv", "report.txt"), []byte("all green\n"), 0o600); err != nil {
		t.Fatalf("seed the guest: %v", err)
	}
	tree(t, filepath.Join(guestRoot, "srv"), "data")

	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/report.txt", hostDir}); err != nil {
		t.Fatalf("cp a file out: %v", err)
	}
	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/data", hostDir}); err != nil {
		t.Fatalf("cp a directory out: %v", err)
	}

	for _, rel := range []string{"report.txt", "data", "data/app.conf", "data/sub", "data/sub/run.sh", "data/current"} {
		info, err := os.Lstat(filepath.Join(hostDir, rel))
		if err != nil {
			t.Fatalf("stat %s: %v", rel, err)
		}
		if got := info.Sys().(*syscall.Stat_t).Gid; got != uint32(gid) {
			t.Errorf("%s has gid %d, want the sudo user's %d", rel, got, gid)
		}
	}
	checkFile(t, filepath.Join(hostDir, "report.txt"), "all green\n", 0o600)
	checkTree(t, filepath.Join(hostDir, "data"))
}

// otherGroup is a group this user is in that dir does not already have, so a chown to it shows; a non-root chown may only pick one of these.
func otherGroup(t *testing.T, dir string) int {
	t.Helper()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatalf("read this user's groups: %v", err)
	}
	for _, g := range groups {
		if uint32(g) != info.Sys().(*syscall.Stat_t).Gid {
			return g
		}
	}
	t.Skip("this user is in no group but the one the temp dir already has")

	return 0
}

func TestCpRefusesASourceThatIsNeitherAFileNorADirectory(t *testing.T) {
	app, provider, _ := newCpApp(t)

	err := app.Run(t.Context(), []string{"cp", os.DevNull, "sandbox1:/srv/"})
	if err == nil || !strings.Contains(err.Error(), "is neither") {
		t.Fatalf("cp of a device gave %v, want a refusal", err)
	}
	if provider.execSpec.Argv != nil {
		t.Fatalf("the refusal still ran an exec: %v", provider.execSpec.Argv)
	}
}

// tree lays out a directory of a file, a subdirectory with its own mode and a symlink, under parent/name.
func tree(t *testing.T, parent, name string) string {
	t.Helper()

	root := filepath.Join(parent, name)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatalf("make %s: %v", root, err)
	}
	for p, mode := range map[string]fs.FileMode{root: 0o750, filepath.Join(root, "sub"): 0o700} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", p, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "app.conf"), []byte("port=80\n"), 0o640); err != nil {
		t.Fatalf("write app.conf: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write run.sh: %v", err)
	}
	if err := os.Symlink("app.conf", filepath.Join(root, "current")); err != nil {
		t.Fatalf("link current: %v", err)
	}

	return root
}

func checkTree(t *testing.T, root string) {
	t.Helper()

	checkFile(t, filepath.Join(root, "app.conf"), "port=80\n", 0o640)
	checkFile(t, filepath.Join(root, "sub", "run.sh"), "#!/bin/sh\n", 0o755)
	if link, err := os.Readlink(filepath.Join(root, "current")); err != nil || link != "app.conf" {
		t.Fatalf("current links to %q, %v, want app.conf", link, err)
	}
	for p, mode := range map[string]fs.FileMode{root: 0o750, filepath.Join(root, "sub"): 0o700} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s has mode %v, %v, want %v", p, info.Mode().Perm(), err, mode)
		}
	}
}

func TestCpPutsAHostDirectory(t *testing.T) {
	cases := []struct {
		dst  string
		want string
	}{
		{dst: "sandbox1:/srv/", want: "srv/app"},
		{dst: "sandbox1:/srv", want: "srv/app"},
		{dst: "sandbox1:/srv/renamed", want: "srv/renamed"},
	}
	for _, c := range cases {
		t.Run(c.dst, func(t *testing.T) {
			app, provider, guestRoot := newCpApp(t)
			src := tree(t, t.TempDir(), "app")

			if err := app.Run(t.Context(), []string{"cp", "--user", "app", src, c.dst}); err != nil {
				t.Fatalf("cp: %v", err)
			}

			checkTree(t, filepath.Join(guestRoot, c.want))
			if provider.execSpec.User != "app" {
				t.Fatalf("the unpack ran as %q, want app", provider.execSpec.User)
			}
		})
	}
}

func TestCpCopiesAGuestDirectoryOut(t *testing.T) {
	app, _, guestRoot := newCpApp(t)
	tree(t, filepath.Join(guestRoot, "srv"), "data")
	hostDir := t.TempDir()

	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/data", hostDir}); err != nil {
		t.Fatalf("cp into a directory: %v", err)
	}
	checkTree(t, filepath.Join(hostDir, "data"))

	if err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/data", filepath.Join(hostDir, "copy")}); err != nil {
		t.Fatalf("cp to a new name: %v", err)
	}
	checkTree(t, filepath.Join(hostDir, "copy"))
}

// The sandbox writes the tar a copy out unpacks, so a guest that lies lands nothing outside the destination.
func TestCpOutOfAHostileGuestStaysInTheDestination(t *testing.T) {
	app, provider, _ := newCpApp(t)
	provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
		var header supervisor.FileHeader
		if err := supervisor.ReadHeader(spec.Stdin, &header); err != nil {
			return models.ExitStatus{}, err
		}
		if err := supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileDir, Mode: 0o755}}); err != nil {
			return models.ExitStatus{}, err
		}
		if header.Op != supervisor.OpPack {
			return models.ExitStatus{}, nil
		}

		tw := tar.NewWriter(spec.Stdout)
		for _, hdr := range []*tar.Header{
			{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "data/escape", Typeflag: tar.TypeSymlink, Linkname: "../../outside"},
			{Name: "data/escape/planted", Typeflag: tar.TypeReg, Mode: 0o644},
		} {
			if err := tw.WriteHeader(hdr); err != nil {
				return models.ExitStatus{}, err
			}
		}

		return models.ExitStatus{}, tw.Close()
	}
	parent := t.TempDir()
	dst := filepath.Join(parent, "host", "out")
	for _, d := range []string{"host", "outside"} {
		if err := os.Mkdir(filepath.Join(parent, d), 0o755); err != nil {
			t.Fatalf("make %s: %v", d, err)
		}
	}

	err := app.Run(t.Context(), []string{"cp", "sandbox1:/srv/data", dst})
	if err == nil || !strings.Contains(err.Error(), "data/escape") {
		t.Fatalf("cp of a hostile tar gave %v, want the refusal of data/escape", err)
	}
	if left, err := os.ReadDir(filepath.Join(parent, "outside")); err != nil || len(left) != 0 {
		t.Fatalf("outside the destination holds %v, %v, want nothing", left, err)
	}
	if left, err := os.ReadDir(dst); err != nil || len(left) != 0 {
		t.Fatalf("the destination holds %v, %v, want the refused link gone", left, err)
	}
}

func TestParseCpRefusesWhatItCannotCopy(t *testing.T) {
	for _, args := range [][]string{
		{"/tmp/a"},
		{"/tmp/a", "/tmp/b"},
		{"sb1:/a", "sb2:/b"},
		{"--user", "app", "sb1:/a", "/tmp/b"},
		{"/tmp/a", "sb1:/b", "/tmp/c"},
	} {
		if _, err := parseCp(args); err == nil {
			t.Errorf("parseCp(%v) returned no error", args)
		}
	}
}

func TestCpTargetOfReadsTheSandboxSide(t *testing.T) {
	cases := map[string]cpTarget{
		"sb1:/srv/app":  {ref: "sb1", path: "/srv/app"},
		"web:relative":  {ref: "web", path: "relative"},
		"./a:b":         {path: "./a:b"},
		"/tmp/a:b":      {path: "/tmp/a:b"},
		":/srv":         {path: ":/srv"},
		"plain.txt":     {path: "plain.txt"},
		"dir/file:name": {path: "dir/file:name"},
	}
	for arg, want := range cases {
		if got := cpTargetOf(arg); got != want {
			t.Errorf("cpTargetOf(%q) = %+v, want %+v", arg, got, want)
		}
	}
}

// A guest file past the cap is refused and its temp file removed, never kept cut short at the cap.
func TestCopyOutRefusesAFileOverTheCap(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "big")

	err := writeAtomic(target, capped(strings.NewReader(strings.Repeat("x", 11)), 10), 0o600, nil)
	if err == nil {
		t.Fatal("a stream over the cap was copied")
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Errorf("a refused copy left %d files behind", len(entries))
	}

	if err := writeAtomic(target, capped(strings.NewReader(strings.Repeat("x", 10)), 10), 0o600, nil); err != nil {
		t.Fatalf("a stream at the cap was refused: %v", err)
	}
}

// A stat refused with anything but 404 stops the copy before any write, so a source never lands as dst itself when dst may be a directory.
func TestCpStopsWhenTheDestinationStatIsRefused(t *testing.T) {
	for _, src := range []string{"file", "dir"} {
		t.Run(src, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "shardcp") //nolint:usetesting // t.TempDir is too long for a socket path
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(root) })
			l, err := net.Listen("unix", filepath.Join(root, api.SocketFile))
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var asked []string
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				asked = append(asked, r.Method)
				mu.Unlock()
				w.WriteHeader(http.StatusTooManyRequests)
			})}
			go srv.Serve(l)
			t.Cleanup(func() { srv.Close() })

			from := writeHostFile(t, "f", "data", 0o644)
			if src == "dir" {
				from = tree(t, t.TempDir(), "app")
			}
			app := App{Root: root, Out: io.Discard, Err: io.Discard}
			if err := app.Run(t.Context(), []string{"cp", from, "sandbox1:/dst"}); err == nil {
				t.Fatal("cp went on past a refused stat")
			}

			mu.Lock()
			defer mu.Unlock()
			if slices.ContainsFunc(asked, func(m string) bool { return m != http.MethodHead }) {
				t.Fatalf("cp sent %v after a refused stat, want only the HEAD", asked)
			}
		})
	}
}
