package vz

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only the shim's exit status crosses back to Start, so a restore macOS denied must come back as the same error and every other failure must not.
func TestAShimWhoseRestoreWasDeniedStartsNothingAndSaysWhy(t *testing.T) {
	denied := fmt.Errorf("restore /s/a/vm.vzvmstate: %w: Error Domain=VZErrorDomain Code=12", ErrRestoreDenied)
	cases := []struct {
		name string
		exit int
		want bool
	}{
		{"a restore denied", ExitCode(denied), true},
		{"any other failure", ExitCode(errors.New("virtual machine: invalid configuration")), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			shim := filepath.Join(dir, "shim")
			script := fmt.Sprintf("#!/bin/sh\necho 'shard-vz-shim: the reason' >&2\nexit %d\n", c.exit)
			if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			_, _, err := Start(t.Context(), shim, Config{Socket: filepath.Join(dir, "shim.sock"), Console: filepath.Join(dir, "console.log")})
			if err == nil {
				t.Fatal("Start of a shim that exited = nil, want its failure")
			}
			if got := errors.Is(err, ErrRestoreDenied); got != c.want {
				t.Errorf("Start = %v, is ErrRestoreDenied %t, want %t", err, got, c.want)
			}
			if !strings.Contains(err.Error(), "shard-vz-shim: the reason") {
				t.Errorf("Start = %v, want the shim's log in it", err)
			}
		})
	}
}
