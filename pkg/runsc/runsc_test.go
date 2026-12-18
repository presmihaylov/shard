package runsc_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/runtime-spec/specs-go"

	"github.com/presmihaylov/shard/pkg/pty"
	"github.com/presmihaylov/shard/pkg/runsc"
	"github.com/presmihaylov/shard/pkg/termrelay"
)

// fake stands in for the binary: it records the argv it was called with, then prints what a test asked for.
func fake(t *testing.T, stdout, stderr string, exitCode int) (*runsc.Runner, string) {
	t.Helper()

	return fakeBinary(t, "printf '%s' '"+stdout+"'\n"+
		"printf '%s' '"+stderr+"' >&2\n"+
		"exit "+strconv.Itoa(exitCode)+"\n")
}

// fakeBinary writes a fake runsc that records its argv and then runs body. Body is what a test varies.
func fakeBinary(t *testing.T, body string, opts ...runsc.Option) (*runsc.Runner, string) {
	t.Helper()

	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv")
	binary := filepath.Join(dir, "runsc")

	// A body that has to signal the test writes beside the argv file, so $argv is the path it needs.
	script := "#!/bin/sh\nargv=" + argvFile + "\nprintf '%s\\n' \"$@\" > \"$argv\"\n" + body

	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatalf("write the fake runsc: %v", err)
	}

	r, err := runsc.New(filepath.Join(dir, "root"), append([]runsc.Option{runsc.WithBinary(binary)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return r, argvFile
}

// waitFor blocks until the fake runsc creates path, or gives up: a fixed sleep races a loaded machine.
func waitFor(path string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func argv(t *testing.T, path string) []string {
	t.Helper()

	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the fake runsc recorded no argv: %v", err)
	}

	return strings.Split(strings.TrimSuffix(string(blob), "\n"), "\n")
}

func TestNewRefusesARelativeRoot(t *testing.T) {
	if _, err := runsc.New("var/lib/shard/runsc"); err == nil {
		t.Fatal("New accepted a relative runsc root")
	}
}

func TestNewRefusesABinaryThatIsNotThere(t *testing.T) {
	if _, err := runsc.New(t.TempDir(), runsc.WithBinary("runsc-that-does-not-exist")); err == nil {
		t.Fatal("New accepted a binary it cannot find")
	}
}

func TestStateParsesWhatRunscPrints(t *testing.T) {
	r, _ := fake(t, `{"id":"amber-otter-1a2b","status":"running","pid":4242,"bundle":"/var/lib/shard/sandboxes/x/bundle"}`, "", 0)

	state, err := r.State(t.Context(), "amber-otter-1a2b")
	if err != nil {
		t.Fatalf("State: %v", err)
	}

	if state.Status != runsc.StatusRunning {
		t.Errorf("got status %q, want running", state.Status)
	}
	if state.PID != 4242 {
		t.Errorf("got pid %d, want 4242", state.PID)
	}
}

// runsc's own filestore would throw the guest's writes away, and without --allow-suid the sentry ignores every setuid bit.
func TestEveryCommandCarriesTheGlobalFlags(t *testing.T) {
	r, recorded := fake(t, "", "", 0)

	if err := r.Start(t.Context(), "amber-otter-1a2b"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	got := argv(t, recorded)
	for _, want := range []string{"--root", r.Root(), "--network=none", "--overlay2=none", "--allow-suid", "start", "amber-otter-1a2b"} {
		if !slices.Contains(got, want) {
			t.Errorf("got argv %v, which is missing %q", got, want)
		}
	}
}

// A runsc from before --allow-suid refuses the flag on every call, so the check runs the same flags and says why.
func TestCheckFlagsRefusesARunscWithoutAllowSUID(t *testing.T) {
	r, recorded := fake(t, "", "flag provided but not defined: -allow-suid", 2)

	err := r.CheckFlags(t.Context())
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -allow-suid") {
		t.Fatalf("CheckFlags = %v, want the refusal runsc gave", err)
	}
	if got := argv(t, recorded); !slices.Contains(got, "--allow-suid") || got[len(got)-1] != "--version" {
		t.Errorf("got argv %v, want the global flags and then --version", got)
	}

	current, _ := fake(t, "runsc version release-20251006.0\n", "", 0)
	if err := current.CheckFlags(t.Context()); err != nil {
		t.Errorf("CheckFlags on a current runsc = %v, want nil", err)
	}
}

func TestTheCheckpointVerbsSpellTheirFlags(t *testing.T) {
	cases := []struct {
		verb string
		call func(r *runsc.Runner) error
		want []string
	}{
		{"pause", func(r *runsc.Runner) error { return r.Pause(t.Context(), "amber-otter-1a2b") }, []string{"pause", "amber-otter-1a2b"}},
		{"resume", func(r *runsc.Runner) error { return r.Resume(t.Context(), "amber-otter-1a2b") }, []string{"resume", "amber-otter-1a2b"}},
		{"checkpoint", func(r *runsc.Runner) error { return r.Checkpoint(t.Context(), "amber-otter-1a2b", "/snap") },
			[]string{"checkpoint", "--image-path", "/snap", "amber-otter-1a2b"}},
		// Without --detach runsc restore blocks for the sandbox's whole life, the way runsc run does.
		{"restore", func(r *runsc.Runner) error {
			return r.Restore(t.Context(), "amber-otter-1a2b", runsc.RestoreOptions{Bundle: "/b", Image: "/snap"})
		}, []string{"restore", "--detach", "--bundle", "/b", "--image-path", "/snap", "amber-otter-1a2b"}},
	}

	for _, tc := range cases {
		r, recorded := fake(t, "", "", 0)

		if err := tc.call(r); err != nil {
			t.Fatalf("%s: %v", tc.verb, err)
		}

		if got := argv(t, recorded); !strings.HasSuffix(strings.Join(got, " "), strings.Join(tc.want, " ")) {
			t.Errorf("%s got argv %v, want it to end with %v", tc.verb, got, tc.want)
		}
	}
}

// RestoreArgs is the command line Restore really runs, so a later daemon can find that restore by it.
func TestRestoreArgsIsTheCommandLineRestoreRuns(t *testing.T) {
	r, recorded := fake(t, "", "", 0)
	opts := runsc.RestoreOptions{Bundle: "/b", Image: "/snap"}
	if err := r.Restore(t.Context(), "amber-otter-1a2b", opts); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	ran := append([]string{filepath.Join(filepath.Dir(recorded), "runsc")}, argv(t, recorded)...)
	if got := r.RestoreArgs("amber-otter-1a2b", opts); !slices.Equal(got, ran) {
		t.Errorf("RestoreArgs is %v, want the command line the restore ran: %v", got, ran)
	}
}

// The kernel names a running binary by the file it opened, so a runner given a symlink names the target.
func TestExecutableFollowsASymlink(t *testing.T) {
	r, recorded := fake(t, "", "", 0)
	link := filepath.Join(t.TempDir(), "runsc")
	if err := os.Symlink(filepath.Join(filepath.Dir(recorded), "runsc"), link); err != nil {
		t.Fatalf("link the fake runsc: %v", err)
	}

	linked, err := runsc.New(r.Root(), runsc.WithBinary(link))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if linked.Executable() != r.Executable() {
		t.Errorf("Executable over a symlink is %q, want the file it names, %q", linked.Executable(), r.Executable())
	}
}

func TestTheCheckpointVerbsRefuseWithNoPath(t *testing.T) {
	r, recorded := fake(t, "", "", 0)

	if err := r.Checkpoint(t.Context(), "amber-otter-1a2b", ""); err == nil {
		t.Error("Checkpoint accepted no image path")
	}
	if err := r.Restore(t.Context(), "amber-otter-1a2b", runsc.RestoreOptions{Bundle: "/b"}); err == nil {
		t.Error("Restore accepted no image path")
	}
	if err := r.Restore(t.Context(), "amber-otter-1a2b", runsc.RestoreOptions{Image: "/snap"}); err == nil {
		t.Error("Restore accepted no bundle")
	}

	if _, err := os.Stat(recorded); err == nil {
		t.Error("a refusal still ran runsc")
	}
}

func TestKillAllReachesEveryProcess(t *testing.T) {
	r, recorded := fake(t, "", "", 0)

	if err := r.Kill(t.Context(), "amber-otter-1a2b", "KILL", true); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	want := []string{"kill", "--all", "amber-otter-1a2b", "KILL"}
	if got := argv(t, recorded); !strings.Contains(strings.Join(got, " "), strings.Join(want, " ")) {
		t.Errorf("got argv %v, want it to end with %v", got, want)
	}
}

func TestASandboxRunscDoesNotHoldIsNotFound(t *testing.T) {
	cases := map[string]string{
		"release-20260928.0": "FetchSpec failed: loading container: file does not exist",
		"release-20261214.0": `FetchSpec failed: loading container "amber-otter-1a2b": file does not exist`,
	}

	for release, stderr := range cases {
		t.Run(release, func(t *testing.T) { assertRunscNotFound(t, stderr) })
	}
}

func assertRunscNotFound(t *testing.T, stderr string) {
	t.Helper()

	r, _ := fake(t, "", stderr, 1)
	if _, err := r.State(t.Context(), "amber-otter-1a2b"); !errors.Is(err, runsc.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

// A stop kills a sandbox that may already be dead, and that must not read as a failure.
func TestKillingADeadSandboxIsNotRunning(t *testing.T) {
	r, _ := fake(t, "", "sandbox is not running", 1)

	if err := r.Kill(t.Context(), "amber-otter-1a2b", "TERM", false); !errors.Is(err, runsc.ErrNotRunning) {
		t.Fatalf("got %v, want ErrNotRunning", err)
	}
}

// A cut pause leaves the sentry alive but wedged, so a kill reaches a control server that refuses it.
func TestAKillWhoseControlServerRefusesIsUnreachable(t *testing.T) {
	r, _ := fake(t, "", "connecting to control server at PID 4242: connection refused", 128)

	if err := r.Kill(t.Context(), "amber-otter-1a2b", "TERM", false); !errors.Is(err, runsc.ErrUnreachable) {
		t.Fatalf("got %v, want ErrUnreachable", err)
	}
}

func TestAFailureKeepsWhatRunscSaid(t *testing.T) {
	r, _ := fake(t, "", "some new gvisor failure", 1)

	err := r.Kill(t.Context(), "amber-otter-1a2b", "TERM", false)
	if err == nil {
		t.Fatal("Kill reported success on a failing runsc")
	}
	if !strings.Contains(err.Error(), "some new gvisor failure") {
		t.Errorf("got %q, want it to carry what runsc printed", err)
	}
}

func TestCreateRefusesWithNoBundle(t *testing.T) {
	r, _ := fake(t, "", "", 0)

	if err := r.Create(t.Context(), "amber-otter-1a2b", runsc.CreateOptions{}); err == nil {
		t.Fatal("Create accepted a container with no bundle")
	}
}

// TestCreateQuotesItsDiagnostics: the caller deletes the state directory when a create fails, so a
// message that only named the log would send the operator to a file that is already gone.
func TestCreateQuotesItsDiagnostics(t *testing.T) {
	r, _ := fake(t, "", "creating container: mount source /tmp/absent does not exist", 1)

	log := filepath.Join(t.TempDir(), "output.log")
	if err := os.WriteFile(log, []byte("output from an earlier run\n"), 0o600); err != nil {
		t.Fatalf("write the log: %v", err)
	}

	f, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open the log: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close the log: %v", err)
		}
	}()

	err = r.Create(t.Context(), "amber-otter-1a2b", runsc.CreateOptions{Bundle: t.TempDir(), Stdout: f, Stderr: f})
	if err == nil {
		t.Fatal("Create reported success on a failing runsc")
	}

	if !strings.Contains(err.Error(), "mount source /tmp/absent does not exist") {
		t.Errorf("got %q, want it to carry what runsc printed", err)
	}
	if strings.Contains(err.Error(), "output from an earlier run") {
		t.Errorf("got %q, want only this create's own output", err)
	}
}

// TestCreateReportsThatRunscPrintedNothing: a failure that left no output still has to read as one.
func TestCreateReportsThatRunscPrintedNothing(t *testing.T) {
	r, _ := fake(t, "", "", 1)

	log := filepath.Join(t.TempDir(), "output.log")
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open the log: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close the log: %v", err)
		}
	}()

	err = r.Create(t.Context(), "amber-otter-1a2b", runsc.CreateOptions{Bundle: t.TempDir(), Stdout: f, Stderr: f})
	if err == nil {
		t.Fatal("Create reported success on a failing runsc")
	}

	if !strings.Contains(err.Error(), "printed nothing") {
		t.Errorf("got %q, want it to say runsc left nothing behind", err)
	}
}

// TestCreateNamesOurOwnCancellation: a create cancelled before it starts never ran runsc, and reporting that
// silence as a diagnostic reads as a runsc that crashed for no reason.
func TestCreateNamesOurOwnCancellation(t *testing.T) {
	r, _ := fake(t, "", "", 1)

	log := filepath.Join(t.TempDir(), "output.log")
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open the log: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close the log: %v", err)
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = r.Create(ctx, "amber-otter-1a2b", runsc.CreateOptions{Bundle: t.TempDir(), Stdout: f, Stderr: f})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Create returned %v, want it to name the cancellation", err)
	}

	if strings.Contains(err.Error(), "printed nothing") {
		t.Errorf("got %q, want no diagnostic about output we cut short ourselves", err)
	}
}

// bringUps are the two verbs that fork a sandbox, which a kill before runsc saves its state would orphan.
var bringUps = map[string]func(ctx context.Context, r *runsc.Runner, id string) error{
	"create": func(ctx context.Context, r *runsc.Runner, id string) error {
		return r.Create(ctx, id, runsc.CreateOptions{Bundle: "/var/lib/shard/sandboxes/amber-otter-1a2b/bundle"})
	},
	"restore": func(ctx context.Context, r *runsc.Runner, id string) error {
		return r.Restore(ctx, id, runsc.RestoreOptions{Bundle: "/var/lib/shard/sandboxes/amber-otter-1a2b/bundle", Image: "/var/lib/shard/checkpoints/amber-otter-1a2b"})
	},
}

// settling is a fake runsc whose bring-up says it began and then waits for the test's word, logging every call it takes.
func settling(t *testing.T, verb string, tail string) (*runsc.Runner, string) {
	t.Helper()

	r, argvFile := fakeBinary(t, `dir=$(dirname "$argv")
echo "$*" >> "$dir/calls"
case "$*" in *" `+verb+` "*)
	touch "$dir/started"
	`+tail+`
esac
`)

	return r, filepath.Dir(argvFile)
}

// A Ctrl-C mid-create must not kill runsc before it saves its state, so the create finishes; discard keeps that state and never deletes, and the provider's safeDelete sweeps then forgets it (SHARD-440).
func TestACancelledBringUpFinishesAndKeepsItsState(t *testing.T) {
	for verb, bringUp := range bringUps {
		t.Run(verb, func(t *testing.T) {
			r, dir := settling(t, verb, `while [ ! -e "$dir/release" ]; do sleep 0.01; done
	touch "$dir/finished"`)
			state := savedState(t, r)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- bringUp(ctx, r, "amber-otter-1a2b") }()

			waitFor(filepath.Join(dir, "started"))
			cancel()

			select {
			case err := <-done:
				t.Fatalf("%s returned %v while runsc was still at work, so the cancel cut it short", verb, err)
			case <-time.After(200 * time.Millisecond):
			}

			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
				t.Fatalf("release the fake runsc: %v", err)
			}

			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("%s returned %v, want it to name the cancellation", verb, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "finished")); err != nil {
				t.Errorf("runsc %s never finished: %v", verb, err)
			}

			assertKept(t, verb, state, argv(t, filepath.Join(dir, "calls")))
		})
	}
}

// A runsc that outlives the grace is abandoned, not force-deleted: the grace cancels it, discard keeps the state and signals nothing, so a wedged bring-up still returns and the provider's safeDelete frees it later (SHARD-440).
func TestABringUpThatOutlivesTheGraceKeepsItsState(t *testing.T) {
	for verb, bringUp := range bringUps {
		t.Run(verb, func(t *testing.T) {
			r, dir := settling(t, verb, "exec sleep 60")
			r.SetSettle(100 * time.Millisecond)
			state := savedState(t, r)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- bringUp(ctx, r, "amber-otter-1a2b") }()

			waitFor(filepath.Join(dir, "started"))
			cancel()

			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s returned %v, want it to name the cancellation", verb, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s never returned after the grace ran out", verb)
			}

			assertKept(t, verb, state, argv(t, filepath.Join(dir, "calls")))
		})
	}
}

// savedState lays down the runsc state file a bring-up had already written when its caller gave up, so the test can prove discard keeps it.
func savedState(t *testing.T, r *runsc.Runner) string {
	t.Helper()

	if err := os.MkdirAll(r.Root(), 0o755); err != nil {
		t.Fatalf("make the runsc root: %v", err)
	}

	return stateFile(t, r.Root(), "amber-otter-1a2b", `{"goferPid":4343}`)
}

// assertKept proves discard left the saved state in place and ran no delete, so the provider's safeDelete, not discard, decides when a cancelled bring-up's state goes.
func assertKept(t *testing.T, verb, state string, calls []string) {
	t.Helper()

	if _, err := os.Stat(state); err != nil {
		t.Errorf("discard dropped the %s state, want it kept for the provider to sweep then forget: %v", verb, err)
	}
	for _, call := range calls {
		if strings.Contains(call, "delete") {
			t.Errorf("discard ran %q after the %s, want no runsc delete: %v", call, verb, calls)
		}
	}
}

// runsc merges nothing into a process file, so the file is the whole exec and no flag after --process repeats it.
func TestExecHandsRunscTheBundleProcessWithTheExecOverrides(t *testing.T) {
	r, argvFile := fakeBinary(t, savingProcess())

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{
		Bundle:  bundle(t),
		Argv:    []string{"/bin/sh", "-c", "echo hi"},
		Env:     []string{"PATH=/bin", "A=1"},
		WorkDir: "/srv",
		User:    "65534:65533",
		Groups:  []uint32{65534, 10},
	}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	got := argv(t, argvFile)
	at := slices.Index(got, "exec")
	if at < 0 || len(got) != at+6 || got[at+1] != "--internal-pid-file" || got[at+3] != "--process" || got[at+5] != "amber-otter-1a2b" {
		t.Fatalf("the argv is %q, want exec --internal-pid-file P --process F and the id last", got)
	}

	process := savedProcess(t, argvFile)
	if !slices.Equal(process.Args, []string{"/bin/sh", "-c", "echo hi"}) {
		t.Errorf("the args are %q, want the argv Exec was given", process.Args)
	}
	if !slices.Equal(process.Env, []string{"PATH=/bin", "A=1"}) {
		t.Errorf("the env is %q, want the exec's alone", process.Env)
	}
	if process.Cwd != "/srv" {
		t.Errorf("the cwd is %q, want /srv", process.Cwd)
	}
	if process.User.UID != 65534 || process.User.GID != 65533 || !slices.Equal(process.User.AdditionalGids, []uint32{4, 65534, 10}) {
		t.Errorf("the user is %+v, want 65534:65533 with the groups after the bundle's", process.User)
	}
	if process.Terminal || !process.NoNewPrivileges {
		t.Errorf("terminal %t, no new privileges %t, want a pipe exec the bundle confines", process.Terminal, process.NoNewPrivileges)
	}
}

// SHARD-498: runsc's flags gave a nobody exec config.json's capabilities, so it ran a root 0700 file.
func TestExecHandsANonRootUserTheBoundingSetAlone(t *testing.T) {
	cases := map[string]struct {
		user string
		want specs.LinuxCapabilities
	}{
		"nobody":                {user: "65534:65534", want: specs.LinuxCapabilities{Bounding: []string{"CAP_KILL", "CAP_CHOWN"}}},
		"a uid alone":           {user: "1000", want: specs.LinuxCapabilities{Bounding: []string{"CAP_KILL", "CAP_CHOWN"}}},
		"root":                  {user: "0:0", want: specs.LinuxCapabilities{Bounding: []string{"CAP_KILL", "CAP_CHOWN"}, Effective: []string{"CAP_KILL"}, Permitted: []string{"CAP_KILL"}}},
		"the bundle's own user": {want: specs.LinuxCapabilities{Bounding: []string{"CAP_KILL", "CAP_CHOWN"}, Effective: []string{"CAP_KILL"}, Permitted: []string{"CAP_KILL"}}},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r, argvFile := fakeBinary(t, savingProcess())

			if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/true"}, User: c.user}); err != nil {
				t.Fatalf("Exec: %v", err)
			}

			got := savedProcess(t, argvFile).Capabilities
			if got == nil {
				t.Fatal("the process file names no capabilities, so runsc hands the exec config.json's")
			}
			if !reflect.DeepEqual(*got, c.want) {
				t.Errorf("the capabilities are %+v, want %+v and nothing inherited", *got, c.want)
			}
		})
	}
}

func TestExecRefusesWithNoBundle(t *testing.T) {
	r, argvFile := fake(t, "", "", 0)

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Argv: []string{"/bin/true"}}); err == nil {
		t.Fatal("Exec ran with no bundle to take the process from")
	}

	if _, err := os.Stat(argvFile); err == nil {
		t.Error("a refusal still ran runsc")
	}
}

func TestExecRefusesAUserItCannotRead(t *testing.T) {
	for _, user := range []string{"nobody", "65534:nogroup"} {
		r, argvFile := fake(t, "", "", 0)

		if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/true"}, User: user}); err == nil {
			t.Errorf("Exec took the user %q, which only the guest's passwd can resolve", user)
		}
		if _, err := os.Stat(argvFile); err == nil {
			t.Errorf("a refusal of %q still ran runsc", user)
		}
	}
}

// bundle is a directory whose config.json holds what create started PID 1 with, an inheritable set included.
func bundle(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	blob, err := json.Marshal(specs.Spec{Process: &specs.Process{
		Args: []string{"/sbin/shard-init"},
		Env:  []string{"PATH=/sbin", "SHARD=1"},
		Cwd:  "/",
		User: specs.User{AdditionalGids: []uint32{4}},
		Capabilities: &specs.LinuxCapabilities{
			Bounding:    []string{"CAP_KILL", "CAP_CHOWN"},
			Effective:   []string{"CAP_KILL"},
			Permitted:   []string{"CAP_KILL"},
			Inheritable: []string{"CAP_KILL"},
			Ambient:     []string{"CAP_KILL"},
		},
		NoNewPrivileges: true,
	}})
	if err != nil {
		t.Fatalf("encode the bundle config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), blob, 0o600); err != nil {
		t.Fatalf("write the bundle config: %v", err)
	}

	return dir
}

// savingProcess keeps a copy of the process file, because Exec removes the original when runsc returns.
func savingProcess() string {
	return `prev=
for arg in "$@"; do
	if [ "$prev" = "--process" ]; then cp "$arg" "$argv.process"; fi
	prev=$arg
done
`
}

func savedProcess(t *testing.T, argvFile string) specs.Process {
	t.Helper()

	blob, err := os.ReadFile(argvFile + ".process")
	if err != nil {
		t.Fatalf("the fake runsc saved no process file: %v", err)
	}

	var process specs.Process
	if err := json.Unmarshal(blob, &process); err != nil {
		t.Fatalf("decode the process file: %v", err)
	}

	return process
}

// pairs reads a flag list as the flag-value pairs it is, so a repeated flag is matched by its value.
func pairs(args []string) []string {
	var out []string
	for i := 0; i+1 < len(args); i++ {
		out = append(out, args[i]+" "+args[i+1])
	}

	return out
}

// The point of exec: a command that exits 7 is an answer, not a failure of the driver.
func TestExecReturnsTheCommandExitCode(t *testing.T) {
	r, _ := fake(t, "", "", 7)

	code, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/false"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if code != 7 {
		t.Errorf("Exec returned %d, want 7", code)
	}
}

// SHARD-158: a restarted daemon sweeps the scratch the last one left, and it looks under its own root alone.
func TestExecKeepsItsScratchUnderTheExecDirAndRemovesIt(t *testing.T) {
	execDir := filepath.Join(t.TempDir(), "exec")
	r, argvFile := fakeBinary(t, "", runsc.WithExecDir(execDir))

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/true"}}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	got := argv(t, argvFile)
	at := slices.Index(got, "--internal-pid-file")
	if at < 0 || at+1 >= len(got) {
		t.Fatalf("the argv %q names no pid file", got)
	}
	if pidFile := got[at+1]; filepath.Dir(filepath.Dir(pidFile)) != execDir {
		t.Errorf("the pid file is %s, want it in a directory under %s", pidFile, execDir)
	}

	entries, err := os.ReadDir(execDir)
	if err != nil {
		t.Fatalf("read the exec directory: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("Exec left %d entries under %s, want none", len(entries), execDir)
	}
}

func TestExecRefusesACommandThatIsEmpty(t *testing.T) {
	r, _ := fake(t, "", "", 0)

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t)}); err == nil {
		t.Fatal("Exec accepted a spec with no command")
	}
}

// A driver the host killed reports no exit code at all, and -1 is not one a command chose.
func TestExecRefusesADriverThatWasSignalled(t *testing.T) {
	r, _ := fakeBinary(t, "kill -9 $$\n")

	code, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/true"}})
	if err == nil {
		t.Fatalf("Exec reported code %d and no error for a driver a signal ended", code)
	}
	if code != 0 {
		t.Errorf("Exec returned code %d beside its error, want 0", code)
	}
	if !strings.Contains(err.Error(), "amber-otter-1a2b") || !strings.Contains(err.Error(), "signal") {
		t.Errorf("the error is %q, and it must name the sandbox and the signal", err)
	}
}

// A cancelled exec must end the one guest process, because only Stop ends a sandbox.
func TestACancelledExecKillsTheGuestProcessAlone(t *testing.T) {
	// The fake writes the pid runsc would have written, marks it written, then hangs the way an exec does.
	r, argvFile := fakeBinary(t, writingPID(4242)+`case " $* " in *" exec "*) : > "$argv.ready"; sleep 30 ;; esac
`)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		// A cancel before the pid file lands tests the fallback, not the kill this test is about.
		defer cancel()

		waitFor(argvFile + ".ready")
	}()

	if _, err := r.Exec(ctx, "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/sleep", "30"}}); err == nil {
		t.Fatal("a cancelled Exec reported success")
	}

	// The kill ran last, so the recorded argv is its own.
	got := argv(t, argvFile)
	want := []string{"kill", "--pid", "4242", "amber-otter-1a2b", "KILL"}
	if at := slices.Index(got, "kill"); at < 0 || !slices.Equal(got[at:], want) {
		t.Errorf("the cancellation ran %q, want %q at its end", got, want)
	}
}

// SHARD-497: a command that ends inside one poll still launched, and the create waits on that report.
func TestExecReportsThePIDOfACommandThatEndsAtOnce(t *testing.T) {
	r, _ := fakeBinary(t, writingPID(4242))

	var got []int
	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{
		Bundle: bundle(t), Argv: []string{"/bin/true"}, Report: func(pid int) { got = append(got, pid) },
	}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if !slices.Equal(got, []int{4242}) {
		t.Errorf("Exec reported %v by its return, want the one pid 4242", got)
	}
}

// runsc answers a command that never ran with its own 128, and says why only in its log and on the
// guest's stderr. The log is the copy shard can read, and the missing pid file is what proves it.
func TestExecReportsWhyACommandNeverStarted(t *testing.T) {
	cases := []struct {
		logged        string
		reason        string
		notExecutable bool
		workDir       bool
	}{
		{
			logged: `executing processes for container: executing command in sandbox: failed to load /bin/nope: no such file or directory`,
			reason: "failed to load /bin/nope: no such file or directory",
		},
		{
			logged:        `executing processes for container: failed to load /tmp/data: permission denied`,
			reason:        "failed to load /tmp/data: permission denied",
			notExecutable: true,
		},
		{
			// The log is JSON, and the fake's printf turns each \\" into the escaped quote runsc writes, in dash as in bash.
			logged:  `executing processes for container: failed to find initial working directory \\"/missing\\": no such file or directory`,
			reason:  `failed to find initial working directory "/missing": no such file or directory`,
			workDir: true,
		},
	}

	for _, c := range cases {
		r, _ := fakeBinary(t, logging(c.logged)+"exit 128\n")

		_, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/nope"}})

		var start *runsc.ExecStartError
		if !errors.As(err, &start) {
			t.Fatalf("Exec returned %v, want an ExecStartError", err)
		}
		if start.Reason != c.reason {
			t.Errorf("the reason is %q, want %q", start.Reason, c.reason)
		}
		if start.NotExecutable != c.notExecutable {
			t.Errorf("%q reported NotExecutable=%v, want %v", c.logged, start.NotExecutable, c.notExecutable)
		}
		if start.WorkDir != c.workDir {
			t.Errorf("%q reported WorkDir=%v, want %v", c.logged, start.WorkDir, c.workDir)
		}
	}
}

// A command that ran owns its exit code when runsc logged nothing: 128 is a code like any other.
func TestExecReturnsTheExitCodeOfACommandThatRan(t *testing.T) {
	r, _ := fakeBinary(t, writingPID(4242)+"exit 128\n")

	code, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if code != 128 {
		t.Errorf("Exec returned %d, want the command's own 128", code)
	}
}

// A refusal logged after the pid file is runsc losing its wait on a command that ran, and 128 is then its code, not the command's (SHARD-486).
func TestExecReportsAWaitRunscLost(t *testing.T) {
	r, _ := fakeBinary(t, writingPID(4242)+logging("waiting on pid 4242: EOF")+"exit 128\n")

	_, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/sh"}})

	lost, ok := errors.AsType[*runsc.ExecLostError](err)
	if !ok {
		t.Fatalf("Exec returned %v, want an ExecLostError", err)
	}
	if lost.Reason != "waiting on pid 4242: EOF" {
		t.Errorf("the reason is %q, want runsc's own words", lost.Reason)
	}
	if _, ok := errors.AsType[*runsc.ExecStartError](err); ok {
		t.Errorf("Exec returned %v, want no ExecStartError for a command that ran", err)
	}
}

// runsc writes its refusals to its own stderr, so the guest's stderr reaches the command as fd 3 and holds the command's words alone (SHARD-486).
func TestExecKeepsRunscsOwnWordsOutOfTheGuestStderr(t *testing.T) {
	r, argvFile := fakeBinary(t, "printf guest >&3\nprintf 'waiting on pid 7: EOF' >&2\n")
	guest := tempFile(t)

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/sh"}, Stderr: guest}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if got := readAll(t, guest); got != "guest" {
		t.Errorf("the guest stderr holds %q, want the command's own words alone", got)
	}
	got := argv(t, argvFile)
	if id := slices.Index(got, "amber-otter-1a2b"); id < 0 || !slices.Contains(pairs(got[:id]), "--pass-fd 3:2") {
		t.Errorf("the argv is %q, want --pass-fd 3:2 before the id", got)
	}
}

// runsc needs its own stdio to be the terminal to give the guest one, so a tty exec keeps the replica as runsc's stderr.
func TestExecPassesNoFdToATerminal(t *testing.T) {
	r, argvFile := fake(t, "", "", 0)
	terminal, err := pty.Open()
	if err != nil {
		t.Fatalf("open a pty: %v", err)
	}
	t.Cleanup(func() {
		if err := terminal.Close(); err != nil {
			t.Errorf("close the pty: %v", err)
		}
	})

	replica := terminal.Replica
	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/sh"}, TTY: true, Stdin: replica, Stdout: replica, Stderr: replica}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if got := argv(t, argvFile); slices.Contains(got, "--pass-fd") {
		t.Errorf("the argv is %q, want no --pass-fd for a terminal", got)
	}
}

// SHARD-778: runsc hands the guest the host's tty, which no guest process can make its controlling terminal, so the relay runs the command on a guest pty.
func TestExecRunsATerminalUnderTheRelay(t *testing.T) {
	r, argvFile := fakeBinary(t, savingProcess()+"printf S >&3\n")

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", terminalExec(t, []string{"sh", "-l"})); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	got := argv(t, argvFile)
	if id := slices.Index(got, "amber-otter-1a2b"); id < 0 || !slices.Contains(pairs(got[:id]), "--pass-fd 3:3") {
		t.Errorf("the argv is %q, want --pass-fd 3:3 before the id", got)
	}
	process := savedProcess(t, argvFile)
	if want := []string{"/.shard/init", "terminal", "/srv", "sh", "-l"}; !slices.Equal(process.Args, want) {
		t.Errorf("the args are %q, want %q", process.Args, want)
	}
	if process.Cwd != "/" || !process.Terminal {
		t.Errorf("cwd %q terminal %t, want the relay at / on a terminal", process.Cwd, process.Terminal)
	}
}

// A pipe exec needs no pty, so the relay path is left out of it.
func TestExecRunsAPipeExecWithoutTheRelay(t *testing.T) {
	r, argvFile := fakeBinary(t, savingProcess())

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"sh"}, WorkDir: "/srv", Relay: "/.shard/init"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if got := argv(t, argvFile); slices.Contains(pairs(got), "--pass-fd 3:3") {
		t.Errorf("the argv is %q, want no record fd for a pipe exec", got)
	}
	if process := savedProcess(t, argvFile); !slices.Equal(process.Args, []string{"sh"}) || process.Cwd != "/srv" {
		t.Errorf("args %q cwd %q, want the command itself at /srv", process.Args, process.Cwd)
	}
}

// The relay sends the errno of a command it could not start, and Exec splits it as it splits runsc's own refusals.
func TestExecReportsWhyTheRelayNeverStartedItsCommand(t *testing.T) {
	cases := []struct {
		record        string
		reason        string
		notExecutable bool
		workDir       bool
	}{
		{record: "E2", reason: "no such file or directory"},
		{record: "E13", reason: "permission denied", notExecutable: true},
		{record: "D20", reason: `the work directory "/srv" is not a directory`, workDir: true},
	}

	for _, c := range cases {
		var reported []int
		opts := terminalExec(t, []string{"nope"})
		opts.Report = func(pid int) { reported = append(reported, pid) }
		r, _ := fakeBinary(t, writingPID(4242)+"printf "+c.record+" >&3\nexit 127\n")

		_, err := r.Exec(t.Context(), "amber-otter-1a2b", opts)

		start, ok := errors.AsType[*runsc.ExecStartError](err)
		if !ok {
			t.Fatalf("record %s: Exec returned %v, want an ExecStartError", c.record, err)
		}
		if start.Reason != c.reason || start.NotExecutable != c.notExecutable || start.WorkDir != c.workDir {
			t.Errorf("record %s: got %+v, want reason %q, NotExecutable=%v, WorkDir=%v", c.record, start, c.reason, c.notExecutable, c.workDir)
		}
		// The pid file names the relay as it forks, so it is no pid of a command that ran.
		if len(reported) != 0 {
			t.Errorf("record %s: Exec reported %v, want no pid", c.record, reported)
		}
	}
}

// The relay's pid is the one Signal reaches the command through, once the relay said the command runs.
func TestExecReportsThePIDOfARelayWhoseCommandStarted(t *testing.T) {
	r, _ := fakeBinary(t, writingPID(4242)+"printf S >&3\n")

	var got []int
	opts := terminalExec(t, []string{"sh"})
	opts.Report = func(pid int) { got = append(got, pid) }
	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", opts); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	if !slices.Equal(got, []int{4242}) {
		t.Errorf("Exec reported %v, want the one pid 4242", got)
	}
}

// A relay that ended with no record never said its command ran, so its exit code answers nothing.
func TestExecRefusesARelayThatSentNoRecord(t *testing.T) {
	r, _ := fakeBinary(t, writingPID(4242)+"exit 0\n")

	if _, err := r.Exec(t.Context(), "amber-otter-1a2b", terminalExec(t, []string{"sh"})); !errors.Is(err, termrelay.ErrNoRecord) {
		t.Errorf("Exec returned %v, want termrelay.ErrNoRecord", err)
	}
}

// terminalExec is a tty exec under the relay at /srv, on a pty of the test's own.
func terminalExec(t *testing.T, command []string) runsc.ExecOptions {
	t.Helper()

	terminal, err := pty.Open()
	if err != nil {
		t.Fatalf("open a pty: %v", err)
	}
	t.Cleanup(func() {
		if err := terminal.Close(); err != nil {
			t.Errorf("close the pty: %v", err)
		}
	})

	replica := terminal.Replica

	return runsc.ExecOptions{
		Bundle: bundle(t), Argv: command, WorkDir: "/srv", Relay: "/.shard/init",
		TTY: true, Stdin: replica, Stdout: replica, Stderr: replica,
	}
}

// A runsc that dies before it logs anything leaves its words on its own stderr only, so the error carries them.
func TestExecQuotesWhatRunscSaidWhenItLoggedNothing(t *testing.T) {
	r, _ := fakeBinary(t, "printf 'panic: runtime error' >&2\nexit 2\n")
	guest := tempFile(t)

	_, err := r.Exec(t.Context(), "amber-otter-1a2b", runsc.ExecOptions{Bundle: bundle(t), Argv: []string{"/bin/sh"}, Stderr: guest})
	if err == nil || !strings.Contains(err.Error(), "panic: runtime error") {
		t.Fatalf("Exec returned %v, want runsc's own words in the error", err)
	}
	if got := readAll(t, guest); got != "" {
		t.Errorf("the guest stderr holds %q, want nothing of runsc's", got)
	}
}

// tempFile is a file the fake runsc can write as a guest stream, which a test reads back once Exec returns.
func tempFile(t *testing.T) *os.File {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "stream")
	if err != nil {
		t.Fatalf("create a stream file: %v", err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Errorf("close %s: %v", f.Name(), err)
		}
	})

	return f
}

func readAll(t *testing.T, f *os.File) string {
	t.Helper()

	blob, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatalf("read %s: %v", f.Name(), err)
	}

	return string(blob)
}

// logging is a fake runsc that writes one error line where the real one logs its refusals.
func logging(reason string) string {
	return `prev=
for arg in "$@"; do
	if [ "$prev" = "--log" ]; then printf '{"msg":"` + reason + `","level":"error"}\n' > "$arg"; fi
	prev=$arg
done
`
}

// writingPID is a fake runsc whose guest process forked, which is the pid file the real one writes.
func writingPID(pid int) string {
	return `prev=
for arg in "$@"; do
	if [ "$prev" = "--internal-pid-file" ]; then echo ` + strconv.Itoa(pid) + ` > "$arg"; fi
	prev=$arg
done
`
}
