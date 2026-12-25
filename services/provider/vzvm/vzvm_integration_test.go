//go:build integration && darwin && arm64

package vzvm_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/hostclean"
	"github.com/presmihaylov/shard/pkg/netstack"
	"github.com/presmihaylov/shard/pkg/vz"
	"github.com/presmihaylov/shard/pkg/vzshim"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/kernel"
	"github.com/presmihaylov/shard/services/provider/conformance"
	"github.com/presmihaylov/shard/services/provider/vzvm"
	"github.com/presmihaylov/shard/services/supervisor"
)

// The suite wants the shard kernel; a Mac without one skips it, and SHARD_KERNEL names one elsewhere.
const defaultKernel = "../../../bin/kernel/arm64/Image-arm64"

// The digest is alpine:3.20 as of 2026-09-20; a tag moves, and a rebuilt image changes the inode count the disk is sized to.
const testImage = "alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"

// dindImage ships dockerd and its runtime; the Docker-inside test runs it as a process.
const dindImage = "docker:28-dind"

var gateway = netip.MustParseAddr("10.200.0.1")

// reaperEnv makes the test binary the reaper, which outlives a run a timeout or a signal ended and gives the host back.
const reaperEnv = "VZVM_REAPER"

// rootName starts the name of every root this suite makes, so a sweep or a refusal touches no other run's.
const rootName = "shard-vzit-"

func rootPrefix() string { return filepath.Join(os.TempDir(), rootName) }

func init() {
	if os.Getenv(reaperEnv) == "1" {
		os.Exit(reap())
	}
	guardHost = holdHost
}

// holdHost refuses a host an earlier run left, then starts the reaper; the release ends the hold and waits for its sweep.
func holdHost() (func() error, error) {
	if err := hostclean.Refuse(rootPrefix()); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the test binary: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open the reaper pipe: %w", err)
	}

	reaper := exec.Command(self)
	reaper.Env = append(os.Environ(), reaperEnv+"=1")
	reaper.Stdin = r
	reaper.Stderr = os.Stderr
	if err := reaper.Start(); err != nil {
		return nil, errors.Join(fmt.Errorf("start the reaper: %w", err), r.Close(), w.Close())
	}
	if err := r.Close(); err != nil {
		return nil, errors.Join(fmt.Errorf("close the reaper end of the pipe: %w", err), w.Close())
	}

	return func() error {
		if err := w.Close(); err != nil {
			return fmt.Errorf("end the hold on the reaper: %w", err)
		}
		if err := reaper.Wait(); err != nil {
			return fmt.Errorf("the reaper: %w", err)
		}

		return nil
	}, nil
}

// reap sweeps once the pipe the run holds reads EOF, which is how the run ends however it ends; a signal to the group must not end it first.
func reap() int {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE)
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "vzvm reaper: wait for the run to end:", err)

		return 1
	}
	if err := hostclean.Sweep(rootPrefix()); err != nil {
		fmt.Fprintln(os.Stderr, "vzvm reaper:", err)

		return 1
	}

	return 0
}

const (
	redirectPort = 30080
	tlsPort      = 30443
)

// vmHarness is the provider over real VMs: the shim, the kernel, a linux/arm64 shard-init and the image's disk.
type vmHarness struct {
	provider *vzvm.Provider
	root     string
	kernel   string
	image    image.Image
	stack    *netstack.Stack
	drops    chan netstack.Drop
	next     atomic.Int64
	// tune changes the stack's config before each open, which is how a test gives the stack a judge.
	tune []func(*netstack.Config)
}

func newVMHarness(t *testing.T) *vmHarness {
	t.Helper()

	return newVMHarnessFor(t, testImage)
}

func newVMHarnessFor(t *testing.T, ref string, tune ...func(*netstack.Config)) *vmHarness {
	t.Helper()

	kernel := os.Getenv("SHARD_KERNEL")
	if kernel == "" {
		kernel = defaultKernel
	}
	if _, err := os.Stat(kernel); err != nil {
		t.Skipf("no guest kernel at %s: build one with make kernel, or set SHARD_KERNEL", kernel)
	}

	root, err := os.MkdirTemp("", rootName) //nolint:usetesting // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	svc, err := image.New(filepath.Join(root, "images"), image.WithDisks())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	img, err := svc.Pull(ctx, ref)
	if err != nil {
		t.Skipf("cannot pull %s: %v", ref, err)
	}

	h := &vmHarness{root: root, image: img, kernel: kernel, drops: make(chan netstack.Drop, 64), tune: tune}
	h.open(t)

	return h
}

// open is a daemon start: a fresh stack and a provider over the root, which holds nothing of an earlier one in memory.
func (h *vmHarness) open(t *testing.T) *vzvm.Provider {
	t.Helper()

	// The daemon's redirect of 80 onto the proxy, here onto a listener the tests serve.
	cfg := netstack.Config{
		Address:   gateway,
		Redirects: map[uint16]uint16{80: redirectPort, 443: tlsPort},
		Drops:     func(d netstack.Drop) { h.drops <- d },
	}
	for _, tune := range h.tune {
		tune(&cfg)
	}
	stack, err := netstack.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stack.Close() })
	h.stack = stack

	p, err := vzvm.New(vzvm.Config{
		Shim:        shimBinary(t),
		Kernel:      h.kernel,
		Init:        guestInit(t),
		Dir:         h.root,
		Stack:       stack,
		Dirs:        h.stateDir,
		SaveRestore: vz.HostSaveRestore() && !sessionLocked(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The newest provider holds the live shims, so a spec's cleanup must stop through it.
	h.provider = p

	return p
}

// reopen is a daemon restart: the first provider lets go of its shims, and a second one adopts them.
func (h *vmHarness) reopen(t *testing.T) models.Provider {
	t.Helper()

	if err := h.provider.Close(); err != nil {
		t.Fatalf("close the provider: %v", err)
	}

	return h.open(t)
}

func (h *vmHarness) stateDir(id string) (string, error) {
	return filepath.Join(h.root, "s", id), nil
}

// newSpec gives every sandbox its own id, directory and address on the stack, and ends it when the test does.
func (h *vmHarness) newSpec(t *testing.T) models.SandboxSpec {
	t.Helper()

	n := h.next.Add(1)
	id := fmt.Sprintf("vm-%d", n)
	dir, _ := h.stateDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Stop and Remove answer nil for a sandbox a subtest already removed, so an error here is a VM left running.
		ctx := context.Background()
		if err := h.provider.Stop(ctx, id, stopGrace); err != nil {
			t.Errorf("stop sandbox %s at cleanup: %v", id, err)
		}
		if err := h.provider.Remove(ctx, id); err != nil {
			t.Errorf("remove sandbox %s at cleanup: %v", id, err)
		}
	})

	return models.SandboxSpec{
		ID:        id,
		StateDir:  dir,
		RootFS:    h.image.RootFS,
		RootDisk:  h.image.Disk,
		Env:       []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		Network:   models.NetworkSpec{Address: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 200, 0, byte(n + 1)}), 24), Gateway: gateway},
		Resources: models.Resources{MemoryMiB: 256, DiskMiB: 64},
	}
}

// The image disk holds a full group of inodes, so the smallest disk takes thousands of files (SHARD-254).
func TestASmallDiskHoldsThousandsOfFiles(t *testing.T) {
	h := newVMHarness(t)

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runProcess(t, h.provider, spec.ID, "main", models.RestartSpec{}, "/bin/sh", "-c", "mkdir /many && i=0; while [ $i -lt 2000 ]; do : > /many/f$i; i=$((i+1)); done && ls /many | wc -l")
	ended := awaitProcess(t, h.provider, spec.ID, "main", time.Minute, func(r models.ProcessReport) bool { return r.State.Ended() })
	log := processLog(t, h.provider, spec.ID, "main")
	if ended.Exit == nil || ended.Exit.Code != 0 {
		t.Fatalf("the process ended %+v\nits log:\n%s", ended, log)
	}
	if !strings.Contains(log, "2000") {
		t.Fatalf("the guest did not count 2000 files:\n%s", log)
	}
}

// A files exec as a non-root user holds none of PID 1's capabilities, so the guest kernel refuses what that user may not write (SHARD-286).
func TestANonRootFilesExecMeetsItsUsersPermissions(t *testing.T) {
	h := newVMHarness(t)

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	put := func(guestPath string) error {
		conn, err := supervisor.OpenFiles(t.Context(), func(ctx context.Context, exec models.ExecSpec) (models.ExitStatus, error) {
			return h.provider.Exec(ctx, spec.ID, exec)
		}, "nobody")
		if err != nil {
			t.Fatal(err)
		}
		body := "mine\n"

		return errors.Join(supervisor.Put(conn, supervisor.FileHeader{Path: guestPath, Size: int64(len(body)), Mode: 0o644}, strings.NewReader(body)), conn.Close())
	}

	if err := put("/tmp/owned"); err != nil {
		t.Fatalf("a put into /tmp as nobody: %v", err)
	}
	if err := put("/etc/owned"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("a put into /etc as nobody gave %v, want permission denied", err)
	}
}

// A kill while the exec's execve still opens the command is no launch, so the exec says the command never started (SHARD-505).
func TestAVMExecKilledBeforeItsCommandStartsIsNoLaunch(t *testing.T) {
	h := newVMHarness(t)

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	conformance.RequireAKillBeforeTheCommandIsNoLaunch(t, h.provider, spec.ID)
}

func TestConformanceOnVMs(t *testing.T) {
	h := newVMHarness(t)

	conformance.Run(t, conformance.Subject{
		Provider: h.provider,
		NewSpec:  h.newSpec,
		EmptyDir: func(t *testing.T) string { return t.TempDir() },
		Shell:    func(script string) []string { return []string{"/bin/sh", "-c", script} },
		Reopen:   h.reopen,
		// The window Firecracker measured for the same guest kernel (SHARD-414); VZ has no measure of its own yet.
		ReseedWindow: 50 * time.Second,
	})
}

// guestPatience is what a real guest gets to start, restart or end a process, against the fake shim's stopGrace.
const guestPatience = 30 * time.Second

// Two named processes run in one guest at once: the second starts while the first runs, and the first runs on after it.
func TestTwoNamedProcessesRunSideBySideInAVM(t *testing.T) {
	h := newVMHarness(t)
	id := h.running(t)

	runProcess(t, h.provider, id, "left", models.RestartSpec{}, "/bin/sh", "-c", tick)
	seen := awaitPrinted(t, h.provider, id, "left", "tick")
	runProcess(t, h.provider, id, "right", models.RestartSpec{}, "/bin/sh", "-c", tick)
	awaitPrinted(t, h.provider, id, "right", "tick")

	awaitLogPast(t, h.provider, id, "left", len(seen))
	for _, name := range []string{"left", "right"} {
		if report := awaitProcess(t, h.provider, id, name, guestPatience, isRunning); report.Restarts != 0 {
			t.Errorf("process %s reads %+v, want running since its first start", name, report.ProcessStatus)
		}
	}
}

// An unless-stopped process that crashes is started again after its backoff, each start writing to the one log, and the sandbox stays up.
func TestACrashingUnlessStoppedProcessIsStartedAgainInAVM(t *testing.T) {
	h := newVMHarness(t)
	id := h.running(t)

	runProcess(t, h.provider, id, "crash", models.RestartSpec{Policy: models.RestartUnlessStopped, Backoff: 1}, "/bin/sh", "-c", "echo crashed; exit 3")
	again := awaitProcess(t, h.provider, id, "crash", guestPatience, func(r models.ProcessReport) bool { return r.Restarts >= 2 })
	if again.State.Ended() || again.Exit == nil || again.Exit.Code != 3 {
		t.Errorf("the crashing process reads %+v, want it started again after code 3", again.ProcessStatus)
	}
	deadline := time.Now().Add(guestPatience)
	for strings.Count(processLog(t, h.provider, id, "crash"), "crashed\n") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the log holds %q, want a line from each of the starts", processLog(t, h.provider, id, "crash"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	requireUp(t, h, id)
}

// StopProcess ends the one process it names, which the policy never starts again, and the other process writes on.
func TestStopProcessEndsOneProcessAndLeavesTheOtherInAVM(t *testing.T) {
	h := newVMHarness(t)
	id := h.running(t)

	always := models.RestartSpec{Policy: models.RestartAlways}
	runProcess(t, h.provider, id, "steady", always, "/bin/sh", "-c", tick)
	runProcess(t, h.provider, id, "victim", always, "/bin/sh", "-c", tick)
	awaitPrinted(t, h.provider, id, "victim", "tick")
	seen := awaitPrinted(t, h.provider, id, "steady", "tick")

	if err := h.provider.StopProcess(t.Context(), id, "victim", stopGrace); err != nil {
		t.Fatalf("StopProcess: %v", err)
	}
	if victim := awaitProcess(t, h.provider, id, "victim", guestPatience, func(r models.ProcessReport) bool { return r.State.Ended() }); victim.State != models.ProcessKilled {
		t.Errorf("the stopped process reads %+v, want killed", victim.ProcessStatus)
	}
	awaitLogPast(t, h.provider, id, "steady", len(seen))
	if steady := awaitProcess(t, h.provider, id, "steady", guestPatience, isRunning); steady.Restarts != 0 {
		t.Errorf("the other process reads %+v, want running since its first start", steady.ProcessStatus)
	}
	requireUp(t, h, id)
}

// Each process's stdout and stderr land in a log of its own on the host, and in no other's.
func TestEveryProcessWritesALogOfItsOwnInAVM(t *testing.T) {
	h := newVMHarness(t)
	id := h.running(t)

	for _, name := range []string{"left", "right"} {
		runProcess(t, h.provider, id, name, models.RestartSpec{}, "/bin/sh", "-c", "echo out-"+name+"; echo err-"+name+" >&2")
	}
	for name, other := range map[string]string{"left": "right", "right": "left"} {
		awaitProcess(t, h.provider, id, name, guestPatience, func(r models.ProcessReport) bool { return r.State.Ended() })
		awaitPrinted(t, h.provider, id, name, "out-"+name)
		log := awaitPrinted(t, h.provider, id, name, "err-"+name)
		if strings.Contains(log, other) {
			t.Errorf("the log of %s holds what %s wrote:\n%s", name, other, log)
		}
	}
}

// A restart-no process ends once: the table holds its code, and its log holds what it printed (an attach follows this log in the service layer).
func TestARestartNoProcessEndsWithItsCodeAndItsOutputInAVM(t *testing.T) {
	h := newVMHarness(t)
	id := h.running(t)

	runProcess(t, h.provider, id, "once", models.RestartSpec{Policy: models.RestartNo}, "/bin/sh", "-c", "echo done-once; exit 7")
	ended := awaitProcess(t, h.provider, id, "once", guestPatience, func(r models.ProcessReport) bool { return r.State.Ended() })
	if ended.State != models.ProcessExited || ended.Restarts != 0 || ended.Exit == nil || ended.Exit.Code != 7 {
		t.Errorf("the process ended as %+v, want exited once with code 7", ended.ProcessStatus)
	}
	if log := awaitPrinted(t, h.provider, id, "once", "done-once"); strings.Count(log, "done-once") != 1 {
		t.Errorf("the log holds %q, want one line from one run", log)
	}
	requireUp(t, h, id)
}

// running creates and starts a sandbox that runs no process yet.
func (h *vmHarness) running(t *testing.T) string {
	t.Helper()

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	return spec.ID
}

func isRunning(r models.ProcessReport) bool { return r.State == models.ProcessRunning }

// awaitPrinted blocks until the named process's log holds marker, and answers the log.
func awaitPrinted(t *testing.T, p *vzvm.Provider, id, name, marker string) string {
	t.Helper()

	deadline := time.Now().Add(guestPatience)
	for {
		log := processLog(t, p, id, name)
		if strings.Contains(log, marker) {
			return log
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %s of %s never printed %q; its log reads %q", name, id, marker, log)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// awaitLogPast blocks until the named process's log grows past seen bytes, which only a process still running does.
func awaitLogPast(t *testing.T, p *vzvm.Provider, id, name string, seen int) {
	t.Helper()

	deadline := time.Now().Add(guestPatience)
	for len(processLog(t, p, id, name)) <= seen {
		if time.Now().After(deadline) {
			t.Fatalf("the log of %s in %s stayed at %d bytes, so it stopped running", name, id, seen)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// requireUp fails a test whose sandbox ended with one of its processes, which only a stop may do.
func requireUp(t *testing.T, h *vmHarness, id string) {
	t.Helper()

	status, err := h.provider.Status(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != models.StateRunning {
		t.Fatalf("the sandbox is %s after its process ended, want running", status.State)
	}
}

// TestPorts proves a forward on a VM reaches a listener on the sandbox's own loopback (SHARD-789).
func TestPorts(t *testing.T) {
	h := newVMHarness(t)

	conformance.RunPorts(t, conformance.Subject{
		Provider: h.provider,
		NewSpec:  h.newSpec,
		Shell:    func(script string) []string { return []string{"/bin/sh", "-c", script} },
	})
}

// The guest boots the pinned kernel without MPTCP, and drops a SYN that carries IPv4 options before its stack parses them (CVE-2026-98432).
func TestAGuestBootsThePinnedKernelAndDropsIPOptions(t *testing.T) {
	h := newVMHarness(t)

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	if got := execIn(t, h, spec.ID, "uname -r"); got != kernel.Version {
		t.Fatalf("the guest runs %s, want the pinned %s", got, kernel.Version)
	}
	if got := execIn(t, h, spec.ID, "[ -e /proc/sys/net/mptcp ] && echo present || echo absent"); got != "absent" {
		t.Fatalf("the guest's MPTCP sysctls are %s, want absent", got)
	}

	probe := filepath.Join(t.TempDir(), "ipoptions")
	build := exec.Command("go", "build", "-o", probe, "./testdata/ipoptions")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %v: %s", err, out)
	}
	body, err := os.Open(probe)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	info, err := body.Stat()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := supervisor.OpenFiles(t.Context(), func(ctx context.Context, exec models.ExecSpec) (models.ExitStatus, error) {
		return h.provider.Exec(ctx, spec.ID, exec)
	}, "root")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(supervisor.Put(conn, supervisor.FileHeader{Path: "/ipoptions", Size: info.Size(), Mode: 0o755}, body), conn.Close()); err != nil {
		t.Fatalf("put the probe: %v", err)
	}

	got := execIn(t, h, spec.ID, "/ipoptions")
	if !regexp.MustCompile(`(?m)^plain: connected\noptions: .*i/o timeout$`).MatchString(got) {
		t.Fatalf("the probe said %q, want the plain dial connected and the one with options timed out", got)
	}
}

// A guest's request to an outside address on 80 lands on the redirected port, Host header intact, and the stack drops the rest and says so.
func TestAGuestReachesTheRedirectedPortAndNothingElse(t *testing.T) {
	h := newVMHarness(t)

	listener, err := h.stack.ListenTCP(redirectPort)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	hosts := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		request, _ := http.ReadRequest(bufio.NewReader(conn))
		hosts <- request.Host
		fmt.Fprint(conn, "HTTP/1.0 200 OK\r\nContent-Length: 8\r\n\r\nproxied\n")
	}()

	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	out, err := os.CreateTemp(t.TempDir(), "wget")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	script := "wget -qO- -T 10 http://93.184.216.34/; wget -qO- -T 3 http://93.184.216.34:8080/ 2>&1"
	if _, err := h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"/bin/sh", "-c", script}, Stdout: out, Stderr: out}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	read, _ := os.ReadFile(out.Name())
	if !strings.HasPrefix(string(read), "proxied") {
		t.Fatalf("the guest read %q through port 80, want the listener's body", read)
	}
	if host := <-hosts; host != "93.184.216.34" {
		t.Fatalf("the listener saw Host %q, want the address the guest dialed", host)
	}

	deadline := time.After(10 * time.Second)
	for {
		select {
		case drop := <-h.drops:
			if drop.Guest == spec.Network.Address.Addr() && drop.Protocol == "tcp" && drop.Port == 8080 {
				return
			}
		case <-deadline:
			t.Fatal("no drop reported for the guest's dial of 8080")
		}
	}
}

// A fronted guest trusts the proxy CA: its TLS client verifies a leaf the CA signed, read through the 443 redirect.
func TestAFrontedGuestTrustsTheProxyCA(t *testing.T) {
	h := newVMHarness(t)

	caPEM, leaf := testCA(t, net.ParseIP("93.184.216.34"))
	inner, err := h.stack.ListenTCP(tlsPort)
	if err != nil {
		t.Fatal(err)
	}
	listener := tls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12})
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		fmt.Fprint(conn, "HTTP/1.0 200 OK\r\nContent-Length: 8\r\n\r\ntrusted\n")
	}()

	spec := h.newSpec(t)
	spec.ProxyCA = caPEM
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	out, err := os.CreateTemp(t.TempDir(), "wget")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"wget", "-qO-", "-T", "15", "https://93.184.216.34/"}, Stdout: out, Stderr: out}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	read, _ := os.ReadFile(out.Name())
	if !strings.HasPrefix(string(read), "trusted") {
		t.Fatalf("the guest read %q over TLS, want the listener's body", read)
	}
}

// testCA mints a CA and a leaf for ip it signed, the shape the proxy presents to a guest.
func testCA(t *testing.T, ip net.IP) ([]byte, tls.Certificate) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "shard test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: ip.String()}, IPAddresses: []net.IP{ip},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), leaf
}

// The unbounded default is the host count held inside the framework's range, the same count HostCPUs reports.
func TestAnUnboundedCPUCountIsEveryHostCPUTheFrameworkAllows(t *testing.T) {
	h := newVMHarness(t)
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	out, err := os.CreateTemp(t.TempDir(), "nproc")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"nproc"}, Stdout: out, Stderr: out}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	read, _ := os.ReadFile(out.Name())
	if got, want := strings.TrimSpace(string(read)), strconv.FormatUint(uint64(vz.HostCPUs()), 10); got != want {
		t.Fatalf("the guest sees %s cpus, want the host's %s", got, want)
	}
}

// Docker runs inside a VM: dockerd is a process, a container runs, and a container's request crosses the stack as the guest's own does.
func TestDockerRunsInsideAVM(t *testing.T) {
	h := newVMHarnessFor(t, dindImage)

	caPEM, leaf := testCA(t, net.ParseIP("93.184.216.34"))
	inner, err := h.stack.ListenTCP(tlsPort)
	if err != nil {
		t.Fatal(err)
	}
	listener := tls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12})
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
					return
				}
				fmt.Fprint(conn, "HTTP/1.0 200 OK\r\nContent-Length: 8\r\n\r\ntrusted\n")
			}()
		}
	}()

	spec := h.newSpec(t)
	spec.ProxyCA = caPEM
	spec.Resources.MemoryMiB = 512
	spec.Resources.DiskMiB = 1024
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runProcess(t, h.provider, spec.ID, "dockerd", models.RestartSpec{}, "dockerd", "--host=unix:///var/run/docker.sock")

	// The image the container runs is the guest's own userland, since a pull would need a registry behind the redirect.
	script := `for i in $(seq 1 90); do docker info >/dev/null 2>&1 && break; sleep 1; done
docker info >/dev/null 2>&1 || { echo "dockerd never answered"; exit 1; }
tar -C / -c bin sbin lib usr/lib usr/bin etc | docker import - local/base >/dev/null || exit 1
docker run --rm local/base /bin/true && echo ran-true
docker run --rm local/base wget -qO- -T 15 https://93.184.216.34/
docker run --rm local/base wget -qO- -T 3 http://93.184.216.34:8080/ 2>&1`
	out, err := os.CreateTemp(t.TempDir(), "docker")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"/bin/sh", "-c", script}, Stdout: out, Stderr: out}); err != nil {
		read, _ := os.ReadFile(out.Name())
		t.Fatalf("Exec: %v\nexec output:\n%s\ndockerd log:\n%s", err, read, processLog(t, h.provider, spec.ID, "dockerd"))
	}
	read, _ := os.ReadFile(out.Name())
	if !strings.Contains(string(read), "ran-true\ntrusted\n") {
		t.Fatalf("the containers wrote %q, want a true exit and the listener's body over TLS\ndockerd log:\n%s", read, processLog(t, h.provider, spec.ID, "dockerd"))
	}

	deadline := time.After(10 * time.Second)
	for {
		select {
		case drop := <-h.drops:
			if drop.Guest == spec.Network.Address.Addr() && drop.Protocol == "tcp" && drop.Port == 8080 {
				return
			}
		case <-deadline:
			t.Fatal("no drop reported for the container's dial of 8080")
		}
	}
}

// A guest that outgrows its bound dies as a whole and the status blames the bound, as a Linux sandbox does.
func TestAGuestThatOutgrowsItsBoundIsOOMKilled(t *testing.T) {
	h := newVMHarness(t)

	// The tmpfs is charged to the writer, and its default size sits under the bound, so the remount lifts it first.
	script := "while [ ! -e /tmp/go ]; do sleep 0.2; done; mount -o remount,size=1G /dev/shm && dd if=/dev/zero of=/dev/shm/fill bs=1M; while true; do sleep 1; done"
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runProcess(t, h.provider, spec.ID, "fill", models.RestartSpec{}, "/bin/sh", "-c", script)

	// The kernel alone spares PID 1, so no guest process, nor what it forks, as any user, inherits an exemption.
	out, err := os.CreateTemp(t.TempDir(), "adj")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	probe := "cat /proc/1/oom_score_adj /proc/self/oom_score_adj; sh -c 'cat /proc/self/oom_score_adj'; touch /tmp/go"
	if _, err := h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"/bin/sh", "-c", probe}, User: "nobody", Stdout: out, Stderr: out}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if read, _ := os.ReadFile(out.Name()); string(read) != "0\n0\n0\n" {
		t.Fatalf("oom_score_adj of PID 1, an exec and its child = %q, want 0, 0 and 0", read)
	}

	deadline := time.Now().Add(2 * time.Minute)
	for {
		status, err := h.provider.Status(t.Context(), spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State == models.StateStopped {
			if !status.OOMKilled {
				t.Fatalf("the guest stopped without the bound blamed\nfill log:\n%s", processLog(t, h.provider, spec.ID, "fill"))
			}
			break
		}
		if time.Now().After(deadline) {
			table, tableErr := h.provider.Processes(t.Context(), spec.ID)
			console, consoleErr := os.ReadFile(filepath.Join(spec.StateDir, "console.log"))
			t.Fatalf("the guest is still %s two minutes into the fill\nprocesses: %+v %v\nconsole: %v\n%s", status.State, table, tableErr, consoleErr, console)
		}
		time.Sleep(time.Second)
	}
}

// A swap file holds what the bound cannot, rides a pause and a fork, and is made again at each boot, whether the last stop took it off the disk or a forced one left it.
func TestASwapFileHoldsWhatTheBoundCannot(t *testing.T) {
	h := newVMHarness(t)
	spec := h.newSpec(t)
	spec.Resources = models.Resources{MemoryMiB: 256, DiskMiB: 1024, SwapMiB: 256}
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runHold(t, h, spec.ID)
	swapOf(t, h, spec.ID, spec.Resources.SwapMiB)

	// The tmpfs is charged to the writer, and 320 MiB of it outgrows the VM, so the guest lives only through the swap.
	const fill = 320 << 20
	execIn(t, h, spec.ID, fmt.Sprintf("mount -o remount,size=1G /dev/shm && dd if=/dev/zero of=/dev/shm/fill bs=1M count=%d 2>/dev/null", fill>>20))
	if used := swapOf(t, h, spec.ID, spec.Resources.SwapMiB); used == 0 {
		t.Fatal("the guest holds 320 MiB in a 256 MiB VM with nothing in its swap")
	}
	swapRidesAPauseAndAFork(t, h, spec, fill)

	// A swapoff or a removal that fails is the supervisor's death, which the clean stop reports.
	if err := h.provider.Stop(t.Context(), spec.ID, stopGrace); err != nil {
		t.Fatal(err)
	}
	if status, err := h.provider.Status(t.Context(), spec.ID); err != nil || status.State != models.StateStopped || status.SupervisorFailed != "" {
		t.Fatalf("Status after the clean stop = %+v, %v; want stopped with no supervisor failure", status, err)
	}
	// A guest that panics in the swapoff reads as stopped too, so only its console tells.
	console, err := os.ReadFile(filepath.Join(spec.StateDir, "console.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(console), "Kernel panic - not syncing") {
		t.Fatalf("the guest panicked in the clean stop:\n%s", console)
	}
	if names := diskTop(t, spec.StateDir); slices.Contains(names, ".shard-swap") || !slices.Contains(names, "lost+found") {
		t.Fatalf("the top of the disk after the clean stop holds %q, want lost+found and no .shard-swap", names)
	}

	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runHold(t, h, spec.ID)
	swapOf(t, h, spec.ID, spec.Resources.SwapMiB)
	execIn(t, h, spec.ID, "touch /hold")
	if err := h.provider.Stop(t.Context(), spec.ID, time.Second); err != nil {
		t.Fatal(err)
	}
	if names := diskTop(t, spec.StateDir); !slices.Contains(names, ".shard-swap") {
		t.Fatalf("the top of the disk after the forced stop holds %q, want the .shard-swap it left", names)
	}
	// The forced stop left its swap file on the disk, so this boot makes its own only if it removes that one first.
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	swapOf(t, h, spec.ID, spec.Resources.SwapMiB)
}

// runHold runs a process that ends on TERM until /hold exists, so one sandbox makes both a clean stop and a forced one.
func runHold(t *testing.T, h *vmHarness, id string) {
	t.Helper()
	runProcess(t, h.provider, id, "hold", models.RestartSpec{Policy: models.RestartNo}, "/bin/sh", "-c", "trap '[ -e /hold ] || exit 0' TERM; while true; do sleep 0.2; done")
	awaitProcess(t, h.provider, id, "hold", guestPatience, isRunning)
}

// swapRidesAPauseAndAFork has the sandbox and a fork of it read their pages back through the swap file on each one's own disk.
func swapRidesAPauseAndAFork(t *testing.T, h *vmHarness, spec models.SandboxSpec, fill int64) {
	t.Helper()
	if !h.provider.Capabilities().Pause {
		return
	}
	snap := t.TempDir()
	if err := h.provider.Pause(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	fork := h.newSpec(t)
	fork.Resources = spec.Resources
	if err := h.provider.ForkCheckpoint(t.Context(), snap, fork); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("0\n%d", fill)
	for _, id := range []string{spec.ID, fork.ID} {
		if got := execIn(t, h, id, "tr -d '\\0' < /dev/shm/fill | wc -c; wc -c < /dev/shm/fill"); got != want {
			t.Fatalf("%s read back %q from /dev/shm/fill after the restore, want %q", id, got, want)
		}
		swapOf(t, h, id, spec.Resources.SwapMiB)
	}
}

// diskTop lists the top of a stopped sandbox's disk, on a clone whose journal is replayed first, since a forced stop leaves the new entries only there.
func diskTop(t *testing.T, stateDir string) []string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "disk.img")
	if _, err := bundle.CloneFile(filepath.Join(stateDir, "disk.img"), clone); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(e2fsprogs(t, "e2fsck"), "-E", "journal_only", "-y", clone).CombinedOutput(); err != nil {
		t.Fatalf("replay the journal: %v\n%s", err, out)
	}
	out, err := exec.Command(e2fsprogs(t, "debugfs"), "-R", "ls -p /", clone).Output()
	if err != nil {
		t.Fatalf("debugfs: %v", err)
	}
	var names []string
	for line := range strings.Lines(string(out)) {
		// Each entry reads /inode/mode/uid/gid/name/size/.
		if fields := strings.Split(line, "/"); len(fields) > 5 {
			names = append(names, fields[5])
		}
	}

	return names
}

// e2fsprogs finds a tool macOS lacks: on PATH, or where Homebrew keeps it unlinked.
func e2fsprogs(t *testing.T, tool string) string {
	t.Helper()
	if path, err := exec.LookPath(tool); err == nil {
		return path
	}
	path := filepath.Join("/opt/homebrew/opt/e2fsprogs/sbin", tool)
	if _, err := os.Stat(path); err != nil {
		t.Skipf("no %s to read the stopped disk, brew install e2fsprogs: %v", tool, err)
	}

	return path
}

// swapOf checks the sandbox swaps onto one file of mib, less its header page, and returns the KiB in use.
func swapOf(t *testing.T, h *vmHarness, id string, mib int64) int64 {
	t.Helper()

	lines := strings.Split(execIn(t, h, id, "tail -n +2 /proc/swaps"), "\n")
	fields := strings.Fields(lines[0])
	if len(lines) != 1 || len(fields) != 5 || fields[1] != "file" {
		t.Fatalf("/proc/swaps in %s lists %q, want one swap file", id, lines)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if size >= mib<<10 || size < mib<<10-64 {
		t.Fatalf("the swap in %s is %d KiB, want %d MiB less one page", id, size, mib)
	}
	used, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	return used
}

// A resumed VM carries its memory: the counter a process kept goes on from where the pause froze it.
func TestAResumeAndAForkCarryTheGuestMemory(t *testing.T) {
	h := newVMHarness(t)
	if !h.provider.Capabilities().Pause {
		t.Skip("this Mac does not save a VM")
	}
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runProcess(t, h.provider, spec.ID, "count", models.RestartSpec{}, "/bin/sh", "-c", "i=0; while true; do i=$((i+1)); echo $i > /count; sleep 0.2; done")
	time.Sleep(2 * time.Second)

	snap := t.TempDir()
	if err := h.provider.Pause(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	fork := h.newSpec(t)
	fork.Name = "twin"
	fork.Network.Nameservers = []netip.Addr{gateway}
	if err := h.provider.ForkCheckpoint(t.Context(), snap, fork); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{spec.ID, fork.ID} {
		out, err := os.CreateTemp(t.TempDir(), "count")
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		if _, err := h.provider.Exec(t.Context(), id, models.ExecSpec{Argv: []string{"/bin/sh", "-c", "cat /count; ip -4 -o addr show eth0"}, Stdout: out, Stderr: out}); err != nil {
			t.Fatalf("Exec in %s: %v", id, err)
		}
		written, _ := os.ReadFile(out.Name())
		fields := strings.Fields(string(written))
		if len(fields) < 1 || fields[0] == "" || fields[0] == "0" {
			t.Fatalf("%s counted %q after the restore, want a count the pause froze", id, written)
		}
		t.Logf("%s: %s", id, strings.TrimSpace(string(written)))
	}
	// The fork is a new sandbox: it answers to its own name and resolves through its own lease, not the source's.
	out, err := os.CreateTemp(t.TempDir(), "resolver")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := h.provider.Exec(t.Context(), fork.ID, models.ExecSpec{Argv: []string{"/bin/sh", "-c", "hostname; cat /etc/resolv.conf"}, Stdout: out, Stderr: out}); err != nil {
		t.Fatal(err)
	}
	written, _ := os.ReadFile(out.Name())
	if want := "twin\nnameserver " + gateway.String() + "\n"; string(written) != want {
		t.Fatalf("the fork's hostname and resolv.conf = %q, want %q", written, want)
	}
}

// Every restore of one save wakes with the same crng key, so the resumed source and its forks each read their own bytes only after a reseed (SHARD-293).
func TestTheRestoresOfOneSaveReadDifferentRandomBytes(t *testing.T) {
	h := newVMHarness(t)
	if !h.provider.Capabilities().Pause {
		t.Skip("this Mac does not save a VM")
	}
	spec := h.newSpec(t)
	// One vcpu means one per-cpu crng, so no copy reads other bytes only because its exec ran on another cpu.
	spec.Resources.VCPUs = 1
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	snap := t.TempDir()
	if err := h.provider.Pause(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	// A timed reseed splits some copies by chance; among five, two shared a key in every run without the host's reseed.
	ids := []string{spec.ID}
	for range 4 {
		fork := h.newSpec(t)
		if err := h.provider.ForkCheckpoint(t.Context(), snap, fork); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, fork.ID)
	}
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}

	seen := map[string]string{}
	for _, id := range ids {
		out, err := os.CreateTemp(t.TempDir(), "urandom")
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		if _, err := h.provider.Exec(t.Context(), id, models.ExecSpec{Argv: []string{"/bin/sh", "-c", "head -c 32 /dev/urandom | od -An -tx1"}, Stdout: out, Stderr: out}); err != nil {
			t.Fatalf("Exec in %s: %v", id, err)
		}
		written, err := os.ReadFile(out.Name())
		if err != nil {
			t.Fatal(err)
		}
		drawn := strings.Join(strings.Fields(string(written)), "")
		if len(drawn) != 64 {
			t.Fatalf("%s read %q from /dev/urandom, want 32 bytes in hex", id, written)
		}
		t.Logf("%s read %s", id, drawn)
		if other, ok := seen[drawn]; ok {
			t.Fatalf("%s and %s read the same /dev/urandom bytes %s after a restore of one save", other, id, drawn)
		}
		seen[drawn] = id
	}
}

// A process that runs across the save draws its next bytes after the restore, so two forks share no draw past the first line they differ on (SHARD-310).
func TestTheForksOfOneSaveShareNoDrawPastTheFirstTheyDifferOn(t *testing.T) {
	h := newVMHarness(t)
	if !h.provider.Capabilities().Pause {
		t.Skip("this Mac does not save a VM")
	}
	spec := h.newSpec(t)
	// One vcpu means one per-cpu crng, so no fork reads other bytes only because a draw ran on another cpu.
	spec.Resources.VCPUs = 1
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	runProcess(t, h.provider, spec.ID, "draw", models.RestartSpec{}, "/bin/sh", "-c", `while :; do echo "$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"; done`)
	time.Sleep(2 * time.Second)

	snap := t.TempDir()
	if err := h.provider.Pause(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	var forks []models.SandboxSpec
	for range 2 {
		fork := h.newSpec(t)
		if err := h.provider.ForkCheckpoint(t.Context(), snap, fork); err != nil {
			t.Fatal(err)
		}
		forks = append(forks, fork)
	}
	time.Sleep(time.Second)
	var draws [2][]string
	for i, fork := range forks {
		draws[i] = strings.Fields(processLog(t, h.provider, fork.ID, "draw"))
	}

	// Both forks print the lines the save held in one order, so the first line they differ on, and every line after it, came after the restore.
	past := 0
	for past < min(len(draws[0]), len(draws[1])) && draws[0][past] == draws[1][past] {
		past++
	}
	if len(draws[0])-past < 10 || len(draws[1])-past < 10 {
		t.Fatalf("the forks drew %d and %d lines past line %d, the first they differ on, want 10 or more each", len(draws[0])-past, len(draws[1])-past, past)
	}
	drawn := map[string]int{}
	for i, d := range draws[0][past:] {
		drawn[d] = past + i
	}
	shared := 0
	for i, d := range draws[1][past:] {
		if at, ok := drawn[d]; ok {
			shared++
			t.Logf("fork 0 line %d and fork 1 line %d are both %s", at, past+i, d)
		}
	}
	if shared > 0 {
		t.Fatalf("the two forks share %d draws past line %d, the first they differ on, want none", shared, past)
	}
}

// A pause freezes the root under a writer in mid-loop, so its disk boots alone with every count the writer printed, and the source and a fork write again after (SHARD-296).
func TestAPauseFreezesTheRootUnderALoopingWriter(t *testing.T) {
	h := newVMHarness(t)
	if !h.provider.Capabilities().Pause {
		t.Skip("this Mac does not save a VM")
	}
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	// Each count reaches the disk before the log.
	runProcess(t, h.provider, spec.ID, "writer", models.RestartSpec{}, "/bin/sh", "-c", `i=0; while :; do i=$((i+1)); echo $i >> /root/log || exit 1; echo $i; done`)
	time.Sleep(2 * time.Second)

	snap := t.TempDir()
	if err := h.provider.Pause(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(processLog(t, h.provider, spec.ID, "writer"), "\n")
	printed, err := strconv.Atoi(lines[max(len(lines)-2, 0)])
	if err != nil {
		t.Fatalf("the writer printed no count before the pause: %v", err)
	}

	// The checkpoint keeps its disk as disk.img, so a seed of it boots that disk without the memory.
	seeded := h.newSpec(t)
	seeded.Seed = snap
	if err := h.provider.Create(t.Context(), seeded); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), seeded.ID); err != nil {
		t.Fatal(err)
	}
	onDisk, err := strconv.Atoi(execIn(t, h, seeded.ID, `awk 'NR != $1 { print "a gap at line " NR ": " $0; exit 1 } END { print NR }' /root/log`))
	if err != nil {
		t.Fatal(err)
	}
	if onDisk < printed {
		t.Fatalf("the paused disk's log ends at %d, and the source printed %d before its pause", onDisk, printed)
	}
	t.Logf("the source printed %d before its pause, and its paused disk holds %d", printed, onDisk)

	fork := h.newSpec(t)
	if err := h.provider.ForkCheckpoint(t.Context(), snap, fork); err != nil {
		t.Fatal(err)
	}
	if got := execIn(t, h, fork.ID, "echo forked > /root/forked && cat /root/forked"); got != "forked" {
		t.Fatalf("the fork wrote %q, want forked", got)
	}
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	counted, err := strconv.Atoi(execIn(t, h, spec.ID, "sleep 1; wc -l < /root/log"))
	if err != nil {
		t.Fatal(err)
	}
	if counted <= onDisk {
		t.Fatalf("the resumed writer is still at %d, where its pause froze it", counted)
	}
}

// execIn runs one shell line under a deadline, since a write to a root left frozen never returns.
func execIn(t *testing.T, h *vmHarness, id, line string) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	exit, err := h.provider.Exec(ctx, id, models.ExecSpec{Argv: []string{"/bin/sh", "-c", line}, Stdout: out, Stderr: out})
	if err != nil {
		t.Fatalf("exec %q in %s: %v", line, id, err)
	}
	written, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if exit != (models.ExitStatus{}) {
		t.Fatalf("exec %q in %s ended %+v: %s", line, id, exit, written)
	}

	return strings.TrimSpace(string(written))
}

// processLog is everything the named process wrote so far; a log not there yet reads empty.
func processLog(t *testing.T, p *vzvm.Provider, id, name string) string {
	t.Helper()

	path, err := p.ProcessLogPath(id, name)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	return string(blob)
}

// A guest that panics before anything listens on vsock fails the create within its grace and leaves no shim behind (SHARD-255).
func TestACreateWhoseGuestNeverAnswersLeavesNoShim(t *testing.T) {
	h := newVMHarness(t)
	// An empty /init is a kernel panic before the supervisor exists.
	empty := filepath.Join(t.TempDir(), "shard-init")
	if err := os.WriteFile(empty, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := vzvm.New(vzvm.Config{Shim: shimBinary(t), Kernel: h.kernel, Init: empty, Dir: t.TempDir(), Stack: h.stack, Dirs: h.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	spec := h.newSpec(t)

	started := time.Now()
	err = p.Create(t.Context(), spec)
	if err == nil {
		t.Fatal("Create over a guest that never answers succeeded")
	}
	t.Logf("Create failed after %s: %v", time.Since(started).Round(time.Second), err)
	if shims := shimsOf(t, spec.StateDir); len(shims) != 0 {
		t.Fatalf("shims left after the failed create: %v", shims)
	}
	if _, err := os.Stat(filepath.Join(spec.StateDir, "vm.json")); !os.IsNotExist(err) {
		t.Fatalf("the record of the failed create is still there: %v", err)
	}
}

// SIGTERM is what an operator sends first, so a shim ends its VM and exits on it (SHARD-255).
func TestAShimEndsItsVMOnSIGTERM(t *testing.T) {
	h := newVMHarness(t)
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	shims := shimsOf(t, spec.StateDir)
	if len(shims) != 1 {
		t.Fatalf("shims of the running sandbox = %v, want one", shims)
	}
	if err := syscall.Kill(shims[0], syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(shimsOf(t, spec.StateDir)) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the shim %d still runs 15s after SIGTERM", shims[0])
		}
		time.Sleep(200 * time.Millisecond)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State == models.StateRunning {
		t.Fatalf("the sandbox is still running after its shim ended: %+v", status)
	}
}

// A guest kernel panic ends the sandbox as stopped: VZ reports no state change for the in-process reboot, so the shim stops the VM on the console banner (SHARD-641).
func TestAGuestKernelPanicStopsTheSandbox(t *testing.T) {
	h := newVMHarness(t)
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	// A command in flight when the guest panics must return, not hang on a dead vsock.
	pendingOut := filepath.Join(t.TempDir(), "pending.log")
	pending := make(chan error, 1)
	go func() {
		out, err := os.OpenFile(pendingOut, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			pending <- err

			return
		}
		defer out.Close()
		_, err = h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"/bin/sh", "-c", "sleep 300"}, Stdout: out, Stderr: out})
		pending <- err
	}()
	time.Sleep(time.Second)

	// sysrq c crashes the guest; the exec that triggers it dies with the kernel, so its result does not matter.
	crashOut := filepath.Join(t.TempDir(), "crash.log")
	go func() {
		out, err := os.OpenFile(crashOut, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer out.Close()
		_, _ = h.provider.Exec(t.Context(), spec.ID, models.ExecSpec{Argv: []string{"/bin/sh", "-c", "echo 1 > /proc/sys/kernel/sysrq; echo c > /proc/sysrq-trigger"}, Stdout: out, Stderr: out})
	}()

	started := time.Now()
	deadline := time.Now().Add(15 * time.Second)
	for {
		status, err := h.provider.Status(t.Context(), spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State == models.StateStopped {
			t.Logf("the sandbox stopped %s after the panic", time.Since(started).Round(100*time.Millisecond))

			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sandbox is still %s 15s after the panic", status.State)
		}
		time.Sleep(time.Second)
	}

	select {
	case err := <-pending:
		t.Logf("the pending exec returned after the panic: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the pending exec never returned after the guest panicked")
	}

	console, err := os.ReadFile(filepath.Join(spec.StateDir, "console.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(console), "Kernel panic - not syncing") {
		t.Fatalf("the console log has no panic banner:\n%s", console)
	}
	if shims := shimsOf(t, spec.StateDir); len(shims) != 0 {
		t.Fatalf("shims left after the panic: %v", shims)
	}
	if err := h.provider.Remove(t.Context(), spec.ID); err != nil {
		t.Fatalf("Remove after the panic: %v", err)
	}
}

// shimsOf is the pid of every shim whose config names the sandbox's socket.
func shimsOf(t *testing.T, stateDir string) []int {
	t.Helper()

	out, err := exec.Command("pgrep", "-f", filepath.Join(stateDir, "shim.sock")).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	if err != nil {
		t.Fatalf("pgrep: %v", err)
	}
	var pids []int
	for field := range strings.FieldsSeq(string(out)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}

	return pids
}

// The shim needs the virtualization entitlement, and the embedded one is signed on install; a build without it is signed here.
func shimBinary(t *testing.T) string {
	t.Helper()

	if shim := os.Getenv("SHARD_VZ_SHIM"); shim != "" {
		return shim
	}
	if vzshim.Embedded() {
		shim, err := vzshim.Install(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		return shim
	}
	shim := filepath.Join(t.TempDir(), "shard-vz-shim")
	run(t, "go", "build", "-o", shim, "../../../cmd/shard-vz-shim")
	run(t, "codesign", "--sign", "-", "--force", "--entitlements", "../../../pkg/vzshim/shim/entitlements.plist", shim)

	return shim
}

// guestInit is shard-init for the VM: static linux/arm64, which the provider packs as the initrd's /init.
func guestInit(t *testing.T) string {
	t.Helper()

	if init := os.Getenv("SHARD_VZ_INIT"); init != "" {
		return init
	}
	path := filepath.Join(t.TempDir(), "shard-init")
	build := exec.Command("go", "build", "-o", path, "../../../cmd/shard-init")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build shard-init: %v: %s", err, out)
	}

	return path
}

// On macOS 14 a locked screen withholds the key a restore needs (docs/provider-vz.md, item 9); 26.6 restores locked, so only 14 runs without the optional verbs.
func sessionLocked(t *testing.T) bool {
	t.Helper()

	version, err := exec.Command("sw_vers", "-productVersion").Output()
	if err != nil {
		t.Fatalf("sw_vers: %v", err)
	}
	if !strings.HasPrefix(string(version), "14.") {
		return false
	}
	out, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		t.Fatalf("ioreg: %v", err)
	}

	return regexp.MustCompile(`CGSSessionScreenIsLocked</key>\s*<true/>`).Match(out)
}

func run(t *testing.T, argv ...string) {
	t.Helper()

	if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", strings.Join(argv, " "), err, out)
	}
}
