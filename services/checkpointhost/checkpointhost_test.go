package checkpointhost_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/checkpointhost"
)

func pausedOn() checkpointhost.Host {
	return checkpointhost.Host{
		Runtime:  "firecracker 1.17.0",
		Kernel:   "6.1.0-28-amd64",
		Arch:     "amd64",
		CPU:      "Example 7000 32-Core Processor",
		CPUFlags: []string{"avx2", "fpu", "sse2"},
	}
}

func TestTheSameHostResumes(t *testing.T) {
	now := pausedOn()
	// The order the host reports its flags in is no change.
	now.CPUFlags = []string{"sse2", "avx2", "fpu"}
	saved := pausedOn()

	if err := checkpointhost.Check("web", "firecracker", &saved, now); err != nil {
		t.Fatalf("Check on the host of the pause = %v, want nil", err)
	}
}

// A checkpoint from before the record names no host, and resumes as it did before the check existed.
func TestACheckpointWithNoRecordResumesAsBefore(t *testing.T) {
	now := pausedOn()
	now.Runtime = "firecracker 1.18.0"

	if err := checkpointhost.Check("web", "firecracker", nil, now); err != nil {
		t.Fatalf("Check of a checkpoint with no record = %v, want nil", err)
	}
}

func TestEachChangeIsRefusedByName(t *testing.T) {
	cases := []struct {
		name   string
		change func(*checkpointhost.Host)
		what   string
		detail string
	}{
		{"firecracker", func(h *checkpointhost.Host) { h.Runtime = "firecracker 1.18.0" }, "runtime", "was firecracker 1.17.0, now firecracker 1.18.0"},
		{"kernel", func(h *checkpointhost.Host) { h.Kernel = "6.1.0-31-amd64" }, "host kernel", "was 6.1.0-28-amd64, now 6.1.0-31-amd64"},
		{"arch", func(h *checkpointhost.Host) { h.Arch = "arm64" }, "host architecture", "was amd64, now arm64"},
		{"cpu", func(h *checkpointhost.Host) { h.CPU = "Example 9000 64-Core Processor" }, "host CPU", "was Example 7000 32-Core Processor, now Example 9000 64-Core Processor"},
		{"lost flag", func(h *checkpointhost.Host) { h.CPUFlags = []string{"fpu", "sse2"} }, "host CPU flags", "only the pause's host had avx2; only this host has none"},
		{"gained flag", func(h *checkpointhost.Host) { h.CPUFlags = append(h.CPUFlags, "avx512f") }, "host CPU flags", "only the pause's host had none; only this host has avx512f"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			saved, now := pausedOn(), pausedOn()
			c.change(&now)

			err := checkpointhost.Check("web", "firecracker", &saved, now)
			var refused *models.CheckpointIncompatibleError
			if !errors.As(err, &refused) {
				t.Fatalf("Check = %v, want a CheckpointIncompatibleError", err)
			}
			want := []models.CheckpointChange{{What: c.what, Detail: c.detail}}
			if !slices.Equal(refused.Changes, want) {
				t.Errorf("changes = %+v, want %+v", refused.Changes, want)
			}
		})
	}
}

// A provider that records no kernel or CPU, as vz records none of the kernel, is not refused for one that differs.
func TestAFieldThePauseLeftEmptyIsNoChange(t *testing.T) {
	saved := checkpointhost.Host{Runtime: "Virtualization.framework on macOS 27.2.1 (26B131)", Arch: "arm64", CPU: "Example Chip A"}
	now := saved
	now.Kernel = "27.2.0"
	now.CPUFlags = []string{"fp"}

	if err := checkpointhost.Check("web", "vz", &saved, now); err != nil {
		t.Fatalf("Check = %v, want nil", err)
	}
}

func TestTheRefusalNamesEveryChangeAndTheWayBack(t *testing.T) {
	saved, now := pausedOn(), pausedOn()
	now.Runtime = "firecracker 1.18.0"
	now.Kernel = "6.1.0-31-amd64"

	err := checkpointhost.Check("web", "firecracker", &saved, now)
	want := "sandbox web cannot resume on firecracker: " +
		"the runtime changed since its pause (was firecracker 1.17.0, now firecracker 1.18.0), " +
		"and the host kernel changed since its pause (was 6.1.0-28-amd64, now 6.1.0-31-amd64): " +
		"stop it with shard stop web, then start it with shard start web, which boots it from its disk without the memory the pause saved"
	if err == nil || err.Error() != want {
		t.Fatalf("Check = %v, want %q", err, want)
	}

	// A public route names what changed and never the versions, which are host configuration.
	public, ok := err.(interface{ Public() string })
	if !ok {
		t.Fatalf("%T has no public text", err)
	}
	wantPublic := "sandbox web cannot resume on firecracker: the runtime and the host kernel changed since its pause: " +
		"stop it with shard stop web, then start it with shard start web, which boots it from its disk without the memory the pause saved"
	if got := public.Public(); got != wantPublic {
		t.Errorf("Public = %q, want %q", got, wantPublic)
	}
}

// Two CPU models differ in dozens of flags, so the refusal names a few and counts the rest.
func TestAFlagChangeNamesAFewAndCountsTheRest(t *testing.T) {
	saved, now := pausedOn(), pausedOn()
	for i := range 10 {
		now.CPUFlags = append(now.CPUFlags, fmt.Sprintf("new%02d", i))
	}

	changes := checkpointhost.Changes(saved, now)
	if len(changes) != 1 || !strings.HasSuffix(changes[0].Detail, "new07 and 2 more") {
		t.Fatalf("changes = %+v, want one that lists eight new flags and counts two more", changes)
	}
	if !slices.Equal(now.CPUFlags[:3], []string{"avx2", "fpu", "sse2"}) {
		t.Errorf("Changes reordered the caller's flags: %v", now.CPUFlags)
	}
}
