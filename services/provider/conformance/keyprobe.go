package conformance

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// KeyProbePath is where InstallKeyProbe puts the probe in the guest.
const KeyProbePath = "/keyprobe"

// InstallKeyProbe builds a static probe that calls each keyring syscall once and prints the answer,
// as "add_key: ENOSYS", and copies it into rootfs. No test image ships a keyctl of its own.
func InstallKeyProbe(t *testing.T, rootfs string) {
	t.Helper()

	probe, err := os.ReadFile(buildProbe(t, "keyprobe"))
	if err != nil {
		t.Fatalf("read the key probe: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, KeyProbePath), probe, 0o755); err != nil { //nolint:gosec // the probe, which the guest root must execute
		t.Fatalf("install the key probe: %v", err)
	}
}

// buildProbe builds testdata/name for linux without cgo, since a guest image may have no dynamic loader for it.
func buildProbe(t *testing.T, name string) string {
	t.Helper()

	built := filepath.Join(t.TempDir(), name)
	cmd := exec.Command(goTool(), "build", "-o", built, "github.com/presmihaylov/shard/services/provider/conformance/testdata/"+name)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the %s: %v: %s", name, err, out)
	}

	return built
}

// goTool finds go for a root run, whose PATH sudo has usually reset.
func goTool() string {
	if path, err := exec.LookPath("go"); err == nil {
		return path
	}

	return "/usr/local/go/bin/go"
}
