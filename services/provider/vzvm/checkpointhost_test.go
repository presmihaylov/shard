package vzvm_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/hostinfo"
	"github.com/presmihaylov/shard/services/checkpointhost"
	"github.com/presmihaylov/shard/services/supervisor"
)

// fakeMac is a Mac a test can update under a paused sandbox, as a macOS update does.
func fakeMac() hostinfo.Host {
	return hostinfo.Host{Kernel: "27.2.0", OS: "macOS 27.2.1 (26B131)", Arch: "arm64", CPU: "Example Chip A"}
}

func macOf(h hostinfo.Host) func() (hostinfo.Host, error) {
	return func() (hostinfo.Host, error) { return h, nil }
}

// pauseOnFakeMac runs a sandbox and pauses it on fakeMac, and answers the sandbox and its checkpoint.
func pauseOnFakeMac(t *testing.T, h *harness) (models.SandboxSpec, string) {
	t.Helper()

	h.provider.SetHost(macOf(fakeMac()))
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(t.TempDir(), "checkpoint")
	if err := h.provider.Pause(t.Context(), spec.ID, snap); err != nil {
		t.Fatalf("Pause: %v", err)
	}

	return spec, snap
}

// A pause records the macOS build and the Mac the save was written on, and no kernel: the build already names it.
func TestPauseRecordsTheMacOSItSavedUnder(t *testing.T) {
	h := newHarness(t)
	_, snap := pauseOnFakeMac(t, h)

	blob, err := os.ReadFile(filepath.Join(snap, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Host *checkpointhost.Host `json:"host"`
	}
	if err := json.Unmarshal(blob, &meta); err != nil {
		t.Fatal(err)
	}
	want := checkpointhost.Host{Runtime: "Virtualization.framework on macOS 27.2.1 (26B131)", Arch: "arm64", CPU: "Example Chip A"}
	if meta.Host == nil || meta.Host.Runtime != want.Runtime || meta.Host.Kernel != "" || meta.Host.Arch != want.Arch || meta.Host.CPU != want.CPU || len(meta.Host.CPUFlags) != 0 {
		t.Fatalf("the checkpoint recorded %+v, want %+v", meta.Host, want)
	}
}

func TestAResumeAfterAMacOSUpdateIsRefusedAndTheColdStartKeepsTheDisk(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	disk := filepath.Join(spec.StateDir, "disk.img")
	before := markDisk(t, disk)

	updated := fakeMac()
	updated.OS = "macOS 27.3 (26D50)"
	updated.Kernel = "27.3.0"
	h.reopen(t)
	h.provider.SetHost(macOf(updated))
	err := h.provider.Resume(t.Context(), spec.ID, snap)

	var refused *models.CheckpointIncompatibleError
	if !errors.As(err, &refused) {
		t.Fatalf("Resume after the update = %v, want a CheckpointIncompatibleError", err)
	}
	want := []models.CheckpointChange{{What: "runtime", Detail: "was Virtualization.framework on macOS 27.2.1 (26B131), now Virtualization.framework on macOS 27.3 (26D50)"}}
	if refused.Provider != "vz" || !slices.Equal(refused.Changes, want) {
		t.Errorf("the refusal = %+v, want vz and %+v", refused, want)
	}
	// Nothing changed: the record still says paused, so a start is refused, and the save and the disk are the pause's.
	if err := h.provider.Start(t.Context(), spec.ID); err == nil || !strings.Contains(err.Error(), "resume it first") {
		t.Fatalf("Start after the refused resume = %v, want the paused refusal", err)
	}
	for _, name := range []string{"checkpoint.json", "vm.vzvmstate", "disk.img", "checkpoint.img"} {
		if _, err := os.Stat(filepath.Join(snap, name)); err != nil {
			t.Errorf("%s in the checkpoint after the refused resume: %v, want it kept", name, err)
		}
	}
	if after, err := os.ReadFile(disk); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the disk after the refused resume differs from the one the pause left: %v", err)
	}

	// The caller's way back: a stop clears the pause, and the start boots over the disk the pause left.
	if err := os.WriteFile(filepath.Join(spec.StateDir, "control-order"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.provider.Stop(t.Context(), spec.ID, stopGrace); err != nil {
		t.Fatalf("Stop of the paused sandbox: %v", err)
	}
	if after, err := os.ReadFile(disk); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the disk after the stop differs from the one the pause left: %v", err)
	}
	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start after the stop: %v", err)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || status.State != models.StateRunning {
		t.Fatalf("Status after the cold start = %+v, %v, want running", status, err)
	}
	order, err := os.ReadFile(filepath.Join(spec.StateDir, "control-order"))
	if err != nil {
		t.Fatal(err)
	}
	// A restore reseeds the guest it loads; a boot has a fresh kernel and nothing to reseed.
	if slices.Contains(strings.Fields(string(order)), supervisor.KindReseed) {
		t.Errorf("the start reseeded the guest (%q), want a boot", order)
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

// Another Mac is refused by its chip, as a data directory moved between two Macs on one macOS build would be.
func TestAResumeOnAnotherMacIsRefusedByItsCPU(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	other := fakeMac()
	other.CPU = "Example Chip B"
	h.provider.SetHost(macOf(other))

	// The orchestrator asks first, before it builds the network, and gets the refusal the resume gives.
	if checked, ok := errors.AsType[*models.CheckpointIncompatibleError](h.provider.CheckResume(spec.ID, snap)); !ok || checked.Changes[0].What != "host CPU" {
		t.Fatalf("CheckResume on another Mac = %+v, want the host CPU refusal", checked)
	}
	err := h.provider.Resume(t.Context(), spec.ID, snap)
	if refused, ok := errors.AsType[*models.CheckpointIncompatibleError](err); !ok || len(refused.Changes) != 1 || refused.Changes[0].What != "host CPU" {
		t.Fatalf("Resume on another Mac = %v, want a refusal that names the host CPU alone", err)
	}
}

// A cut pause can leave a newer complete save staged beside the last one, and a refused resume swaps and drops neither.
func TestARefusedResumeLeavesTheStagedSaveAndTheLastOneAsTheyWere(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatal(err)
	}
	// The second pause stands in for one a crash cut after its stage was complete and before its swap.
	second := filepath.Join(t.TempDir(), "second")
	if err := h.provider.Pause(t.Context(), spec.ID, second); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(second, snap+".tmp"); err != nil {
		t.Fatal(err)
	}
	// The installed save names no host and would pass, so only a check of the staged one refuses.
	dropHost(t, snap)
	last, staged := digests(t, snap), digests(t, snap+".tmp")
	updated := fakeMac()
	updated.OS = "macOS 27.3 (26D50)"
	h.provider.SetHost(macOf(updated))

	if _, ok := errors.AsType[*models.CheckpointIncompatibleError](h.provider.CheckResume(spec.ID, snap)); !ok {
		t.Fatal("CheckResume of the staged save from before the update did not refuse it")
	}
	if _, ok := errors.AsType[*models.CheckpointIncompatibleError](h.provider.Resume(t.Context(), spec.ID, snap)); !ok {
		t.Fatal("Resume of the staged save from before the update did not refuse it")
	}
	if got := digests(t, snap); !maps.Equal(got, last) {
		t.Errorf("the last save after the refusal is %v, want it as it was, %v", got, last)
	}
	if got := digests(t, snap+".tmp"); !maps.Equal(got, staged) {
		t.Errorf("the staged save after the refusal is %v, want it as it was, %v", got, staged)
	}
}

// dropHost makes the save in dir one from before the record, which names no host.
func dropHost(t *testing.T, dir string) {
	t.Helper()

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
}

// digests is every file under dir by its sha256, which a byte-for-byte comparison of two moments reads.
func digests(t *testing.T, dir string) map[string]string {
	t.Helper()

	sums := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		blob, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sums[strings.TrimPrefix(path, dir)] = fmt.Sprintf("%x", sha256.Sum256(blob))

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return sums
}

// A checkpoint from before the record names no host, so its resume is tried as before.
func TestACheckpointFromBeforeTheRecordResumesAsBefore(t *testing.T) {
	h := newHarness(t)
	spec, snap := pauseOnFakeMac(t, h)
	dropHost(t, snap)
	// Nothing is compared, so a Mac that cannot be read must not fail the resume either.
	h.provider.SetHost(func() (hostinfo.Host, error) {
		return hostinfo.Host{}, errors.New("sysctl kern.osproductversion: operation not permitted")
	})
	if err := h.provider.CheckResume(spec.ID, snap); err != nil {
		t.Fatalf("CheckResume of a checkpoint with no host = %v, want nil", err)
	}
	if err := h.provider.Resume(t.Context(), spec.ID, snap); err != nil {
		t.Fatalf("Resume of a checkpoint with no host = %v, want it resumed as before", err)
	}
	status, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || !status.Alive() {
		t.Fatalf("Status after the resume = %+v, %v, want alive", status, err)
	}
}
