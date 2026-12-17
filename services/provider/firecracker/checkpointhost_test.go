package firecracker_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/hostinfo"
	"github.com/presmihaylov/shard/services/checkpointhost"
	"github.com/presmihaylov/shard/services/provider/firecracker"
	"github.com/presmihaylov/shard/services/supervisor"
)

// fakeHost is a host a test can change under a paused sandbox, as an upgrade of its kernel or a move to another CPU does.
func fakeHost() hostinfo.Host {
	return hostinfo.Host{Kernel: "6.1.0-28-amd64", Arch: "amd64", CPU: "Example 7000 32-Core Processor", Flags: []string{"avx2", "fpu", "sse2"}}
}

func hostOf(h hostinfo.Host) func() (hostinfo.Host, error) {
	return func() (hostinfo.Host, error) { return h, nil }
}

// checkpointHost is the host a pause recorded in the checkpoint's metadata.
func checkpointHost(t *testing.T, dir string) *checkpointhost.Host {
	t.Helper()

	blob, err := os.ReadFile(filepath.Join(dir, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Host *checkpointhost.Host `json:"host"`
	}
	if err := json.Unmarshal(blob, &meta); err != nil {
		t.Fatal(err)
	}

	return meta.Host
}

// pauseOnFakeHost runs a sandbox and pauses it on fakeHost, and answers the sandbox and its checkpoint.
func pauseOnFakeHost(t *testing.T, h *harness) (models.SandboxSpec, string) {
	t.Helper()

	h.provider.SetHost(hostOf(fakeHost()))
	spec, _ := h.runLong(t)
	dir := filepath.Join(t.TempDir(), "checkpoint")
	if err := h.provider.Pause(t.Context(), spec.ID, dir); err != nil {
		t.Fatalf("Pause: %v", err)
	}

	return spec, dir
}

// A pause records the version of the vmm that wrote the snapshot, and the kernel and the CPU it ran on.
func TestPauseRecordsTheVMMAndTheHostItSavedUnder(t *testing.T) {
	h := newHarness(t)
	_, dir := pauseOnFakeHost(t, h)

	got := checkpointHost(t, dir)
	host := fakeHost()
	want := checkpointhost.Host{Runtime: "firecracker 1.17.0", Kernel: host.Kernel, Arch: host.Arch, CPU: host.CPU, CPUFlags: host.Flags}
	if got == nil || got.Runtime != want.Runtime || got.Kernel != want.Kernel || got.Arch != want.Arch || got.CPU != want.CPU || !slices.Equal(got.CPUFlags, want.CPUFlags) {
		t.Fatalf("the checkpoint recorded %+v, want %+v", got, want)
	}
}

// A vmm the daemon booted before firecracker was upgraded writes its snapshot as the old version, and the record says so.
func TestPauseRecordsTheVersionOfTheVMMNotOfTheBinary(t *testing.T) {
	h := newHarness(t)
	h.provider.SetHost(hostOf(fakeHost()))
	spec, _ := h.runLong(t)
	// The binary on the host moves on, and the daemon that adopts the running vmm loads under the new one; the vmm keeps the version it was spawned with.
	t.Setenv(fakeVersionEnv, "1.18.0")
	h.reopen(t)
	h.provider.SetHost(hostOf(fakeHost()))
	dir := filepath.Join(t.TempDir(), "checkpoint")

	if err := h.provider.Pause(t.Context(), spec.ID, dir); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if got := checkpointHost(t, dir); got == nil || got.Runtime != "firecracker 1.17.0" {
		t.Fatalf("the checkpoint recorded %+v, want the runtime of the vmm that wrote it, firecracker 1.17.0", got)
	}
	err := h.provider.Resume(t.Context(), spec.ID, dir)
	if refused, ok := errors.AsType[*models.CheckpointIncompatibleError](err); !ok || refused.Changes[0].Detail != "was firecracker 1.17.0, now firecracker 1.18.0" {
		t.Fatalf("Resume under the upgraded binary = %v, want a refusal naming both versions", err)
	}
}

func TestAResumeUnderAnotherFirecrackerIsRefusedAndTheColdStartKeepsTheDisk(t *testing.T) {
	h := newHarness(t)
	spec, dir := pauseOnFakeHost(t, h)
	overlay := filepath.Join(spec.StateDir, "overlay.raw")
	before := markDisk(t, overlay)

	// An upgrade of firecracker lands with a daemon restart, which is when the provider reads the binary's version.
	t.Setenv(fakeVersionEnv, "1.18.0")
	h.reopen(t)
	h.provider.SetHost(hostOf(fakeHost()))
	err := h.provider.Resume(t.Context(), spec.ID, dir)

	var refused *models.CheckpointIncompatibleError
	if !errors.As(err, &refused) {
		t.Fatalf("Resume under firecracker 1.18.0 = %v, want a CheckpointIncompatibleError", err)
	}
	want := []models.CheckpointChange{{What: "runtime", Detail: "was firecracker 1.17.0, now firecracker 1.18.0"}}
	if refused.Provider != "firecracker" || !slices.Equal(refused.Changes, want) {
		t.Errorf("the refusal = %+v, want firecracker and %+v", refused, want)
	}
	requireUntouched(t, h, spec, dir, before)

	// The caller's way back: a stop drops nothing the start needs, and the start boots over the disk the pause left.
	watchControls(t, spec)
	if err := h.provider.Stop(t.Context(), spec.ID, stopGrace); err != nil {
		t.Fatalf("Stop of the paused sandbox: %v", err)
	}
	after, err := os.ReadFile(overlay)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the overlay after the stop differs from the one the pause left: %v", err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start after the refused resume: %v", err)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.State != models.StateRunning {
		t.Fatalf("Status after the cold start = %+v, %v, want running", status, err)
	}
	if !sameFile(t, filepath.Join(h.jail(spec.ID), "overlay.raw"), overlay) {
		t.Error("the cold start did not boot over the sandbox's own overlay")
	}
	// A restore reseeds the guest it loads; a boot has a fresh kernel and nothing to reseed.
	if got := controls(t, spec.StateDir, supervisor.KindReseed); len(got) != 0 {
		t.Errorf("the start reseeded the guest %d times, want a boot with none", len(got))
	}
}

func TestAResumeOnAnotherKernelOrCPUIsRefusedByName(t *testing.T) {
	cases := []struct {
		name   string
		change func(*hostinfo.Host)
		what   string
	}{
		{"kernel", func(host *hostinfo.Host) { host.Kernel = "6.1.0-31-amd64" }, "host kernel"},
		{"cpu", func(host *hostinfo.Host) { host.CPU = "Example 9000 64-Core Processor" }, "host CPU"},
		{"cpu flags", func(host *hostinfo.Host) { host.Flags = []string{"fpu", "sse2"} }, "host CPU flags"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			spec, dir := pauseOnFakeHost(t, h)
			before := markDisk(t, filepath.Join(spec.StateDir, "overlay.raw"))
			changed := fakeHost()
			c.change(&changed)
			h.provider.SetHost(hostOf(changed))

			// The orchestrator asks first, before it rebuilds the network, and gets the refusal the resume gives.
			checked, ok := errors.AsType[*models.CheckpointIncompatibleError](h.provider.CheckResume(spec.ID, dir))
			if !ok || len(checked.Changes) != 1 || checked.Changes[0].What != c.what {
				t.Fatalf("CheckResume = %+v, want a refusal that names the %s alone", checked, c.what)
			}
			requireUntouched(t, h, spec, dir, before)
			err := h.provider.Resume(t.Context(), spec.ID, dir)
			refused, ok := errors.AsType[*models.CheckpointIncompatibleError](err)
			if !ok || len(refused.Changes) != 1 || refused.Changes[0].What != c.what {
				t.Fatalf("Resume = %v, want a refusal that names the %s alone", err, c.what)
			}
			if !strings.Contains(err.Error(), "shard stop "+spec.ID) {
				t.Errorf("the refusal %q does not name the way back", err)
			}
			requireUntouched(t, h, spec, dir, before)
		})
	}
}

// A checkpoint from before the record names no host, so its resume is tried as before, even under another firecracker.
func TestACheckpointFromBeforeTheRecordResumesAsBefore(t *testing.T) {
	h := newHarness(t)
	spec, dir := pauseOnFakeHost(t, h)
	meta := filepath.Join(dir, "checkpoint.json")
	blob, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(blob, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "host")
	legacy, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta, legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(fakeVersionEnv, "1.18.0")
	h.reopen(t)
	// Nothing is compared, so a host that cannot be read must not fail the resume either.
	h.provider.SetHost(func() (hostinfo.Host, error) {
		return hostinfo.Host{}, errors.New("open /proc/cpuinfo: no such file or directory")
	})
	if err := h.provider.CheckResume(spec.ID, dir); err != nil {
		t.Fatalf("CheckResume of a checkpoint with no host = %v, want nil", err)
	}
	if err := h.provider.Resume(t.Context(), spec.ID, dir); err != nil {
		t.Fatalf("Resume of a checkpoint with no host = %v, want it resumed as before", err)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || !status.Alive() {
		t.Fatalf("Status after the resume = %+v, %v, want alive", status, err)
	}
}

// An upgrade that replaces the binary while the daemon copies it in runs as the copy, so the version a resume compares against is the copy's.
func TestTheVersionAResumeComparesIsTheCopyTheJailsRun(t *testing.T) {
	h := newHarness(t)
	spec, dir := pauseOnFakeHost(t, h)
	// The copy lands as firecracker under the provider's directory; by that name the binary answers as the upgrade.
	binary := filepath.Join(t.TempDir(), "firecracker-on-disk")
	script := "#!/bin/sh\ncase \"$0\" in */firecracker) echo 'Firecracker v1.18.0' ;; *) echo 'Firecracker v1.17.0' ;; esac\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Close(); err != nil {
		t.Fatal(err)
	}
	config := h.config()
	config.Binary = binary
	p, err := firecracker.New(config)
	if err != nil {
		t.Fatalf("New over the replaced binary: %v", err)
	}
	p.SetOwners(h.own, func(string, string, int, int) error { return nil })
	p.SetCgroupRoot("")
	p.SetHost(hostOf(fakeHost()))
	h.provider = p

	err = p.Resume(t.Context(), spec.ID, dir)
	if refused, ok := errors.AsType[*models.CheckpointIncompatibleError](err); !ok || refused.Changes[0].Detail != "was firecracker 1.17.0, now firecracker 1.18.0" {
		t.Fatalf("Resume of a 1.17.0 checkpoint under a 1.18.0 copy = %v, want the refusal", err)
	}
}

// A fork's capture loads at once under the daemon that took it, so it records no host and is never refused.
func TestAForkLoadsItsCaptureWithNoHostCheck(t *testing.T) {
	h := newHarness(t)
	h.provider.SetHost(hostOf(fakeHost()))
	source, _ := h.runLong(t)
	fork := h.forkSpec(t)

	if err := h.provider.Fork(t.Context(), source.ID, fork); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	status, err := h.provider.Status(t.Context(), fork.ID)
	if err != nil || !status.Alive() {
		t.Fatalf("Status of the fork = %+v, %v, want alive", status, err)
	}
}

// markDisk writes into the first block of a disk, which ext4 leaves unused, so a resume that put the checkpoint's copy back would drop the mark.
func markDisk(t *testing.T, path string) []byte {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("written after the pause"), 0); err != nil {
		t.Fatal(errors.Join(err, f.Close()))
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return blob
}

// requireUntouched proves a refused resume changed nothing: no vmm, the checkpoint whole, and the overlay the pause left.
func requireUntouched(t *testing.T, h *harness, spec models.SandboxSpec, dir string, overlay []byte) {
	t.Helper()

	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.Alive() {
		t.Errorf("Status after the refused resume = %+v, %v, want nothing running", status, err)
	}
	if h.provider.Holds(spec.ID) {
		t.Error("the refused resume left a machine behind")
	}
	for _, name := range []string{"vmstate", "memory", "overlay.raw", "checkpoint.json", "checkpoint.img"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s in the checkpoint after the refused resume: %v, want it kept", name, err)
		}
	}
	got, err := os.ReadFile(filepath.Join(spec.StateDir, "overlay.raw"))
	if err != nil || !bytes.Equal(got, overlay) {
		t.Errorf("the overlay after the refused resume differs from the one the pause left: %v", err)
	}
}
