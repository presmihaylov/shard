package bundle_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// A bundle an earlier release built holds noNewPrivileges, and the mark makes even a created container be made again without it.
func TestClearNoNewPrivilegesFreesABundleAnEarlierReleaseBuilt(t *testing.T) {
	b := built(t)
	config := filepath.Join(b.Dir, "config.json")
	old := readSpec(t, config)
	old.Process.NoNewPrivileges = true
	writeSpec(t, config, old)
	// A create clears the mark as the substrate reads config.json.
	if err := os.Remove(b.ChangedFile); err != nil {
		t.Fatal(err)
	}

	if err := b.ClearNoNewPrivileges(); err != nil {
		t.Fatalf("ClearNoNewPrivileges: %v", err)
	}

	got := readSpec(t, config)
	if got.Process.NoNewPrivileges {
		t.Error("the bundle still sets noNewPrivileges, so sudo fails after the start")
	}
	if !changed(t, b) {
		t.Error("the rewrite left no mark, so a created container would keep the flag")
	}
	if got.Process.Env == nil || len(got.Process.Args) == 0 {
		t.Errorf("the rewrite lost the rest of the process: %+v", got.Process)
	}

	if err := os.Remove(b.ChangedFile); err != nil {
		t.Fatal(err)
	}
	if err := b.ClearNoNewPrivileges(); err != nil {
		t.Fatalf("ClearNoNewPrivileges on a current bundle: %v", err)
	}
	if changed(t, b) {
		t.Error("a bundle without the flag was written again, which costs its created container a create")
	}
}

func readSpec(t *testing.T, path string) specs.Spec {
	t.Helper()

	var spec specs.Spec
	if err := json.Unmarshal([]byte(readFile(t, path)), &spec); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}

	return spec
}

func writeSpec(t *testing.T, path string, spec specs.Spec) {
	t.Helper()

	blob, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
