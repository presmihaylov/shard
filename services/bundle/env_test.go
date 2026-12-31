package bundle_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
)

// built is one bundle on disk, as a create left it, which the grant verbs then edit.
func built(t *testing.T, env ...string) bundle.Bundle {
	t.Helper()

	spec := newSpec(t)
	if err := os.MkdirAll(filepath.Join(spec.RootFS, "etc/ssl/certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(spec.RootFS, "etc/ssl/certs/ca-certificates.crt"), imageRoots)
	spec.Env = env

	b, _ := build(t, spec, models.ImageConfig{})

	return b
}

func runtimeEnv(t *testing.T, b bundle.Bundle) []string {
	t.Helper()

	rt, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}

	return rt.Env
}

func TestSetEnvAddsTheVariableTheNextStartReads(t *testing.T) {
	b := built(t)

	if err := b.CanSetEnv("TOKEN"); err != nil {
		t.Fatalf("CanSetEnv: %v", err)
	}
	if err := b.SetEnv("TOKEN", "mock-TOKEN"); err != nil {
		t.Fatalf("SetEnv: %v", err)
	}

	if got := envOf(t, runtimeEnv(t, b), "TOKEN"); got != "mock-TOKEN" {
		t.Errorf("TOKEN = %q, want the placeholder", got)
	}
}

func TestSetEnvRefusesAVariableTheGuestHolds(t *testing.T) {
	b := built(t, "TOKEN=already")

	if err := b.CanSetEnv("TOKEN"); err == nil {
		t.Fatal("CanSetEnv took a variable the guest already holds")
	}

	before := readFile(t, filepath.Join(b.Dir, "config.json"))

	if err := b.SetEnv("TOKEN", "mock-TOKEN"); err == nil {
		t.Fatal("SetEnv took a variable the guest already holds")
	}

	// A refused grant must leave the bundle as it found it, byte for byte.
	if after := readFile(t, filepath.Join(b.Dir, "config.json")); after != before {
		t.Error("the refused SetEnv rewrote config.json")
	}
}

func TestRemoveEnvDropsTheVariableAndTakesASecondCall(t *testing.T) {
	b := built(t, "TOKEN=mock-TOKEN")

	if err := b.RemoveEnv("TOKEN"); err != nil {
		t.Fatalf("RemoveEnv: %v", err)
	}
	if slices.ContainsFunc(runtimeEnv(t, b), func(entry string) bool { return strings.HasPrefix(entry, "TOKEN=") }) {
		t.Errorf("TOKEN survived the remove: %v", runtimeEnv(t, b))
	}

	before := readFile(t, filepath.Join(b.Dir, "config.json"))
	if err := b.RemoveEnv("TOKEN"); err != nil {
		t.Fatalf("the second RemoveEnv: %v", err)
	}
	if after := readFile(t, filepath.Join(b.Dir, "config.json")); after != before {
		t.Error("a remove of a variable the bundle does not hold rewrote config.json")
	}
}

// A created container read config.json at its create, so a start must see every later write to it (SHARD-526).
func TestEveryWriteToTheSpecMarksItChanged(t *testing.T) {
	cases := []struct {
		name  string
		write func(bundle.Bundle) error
		want  bool
	}{
		{"SetEnv", func(b bundle.Bundle) error { return b.SetEnv("TOKEN", "mock-TOKEN") }, true},
		{"RemoveEnv", func(b bundle.Bundle) error { return b.RemoveEnv("HELD") }, true},
		{"TrustProxy", func(b bundle.Bundle) error { return b.TrustProxy([]byte(proxyCA)) }, true},
		{"a remove of a variable the bundle does not hold", func(b bundle.Bundle) error { return b.RemoveEnv("ABSENT") }, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := built(t, "HELD=mock-HELD")
			if !changed(t, b) {
				t.Fatal("Build wrote config.json and left no mark")
			}

			// A create clears the mark as the substrate reads config.json.
			if err := os.Remove(b.ChangedFile); err != nil {
				t.Fatal(err)
			}

			if err := tc.write(b); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := changed(t, b); got != tc.want {
				t.Errorf("Changed = %v after %s, want %v", got, tc.name, tc.want)
			}
		})
	}
}

func changed(t *testing.T, b bundle.Bundle) bool {
	t.Helper()

	changed, err := b.Changed()
	if err != nil {
		t.Fatalf("Changed: %v", err)
	}

	return changed
}

func TestTrustProxyPlantsTheCALateAndNeverTwice(t *testing.T) {
	b := built(t)

	if err := b.TrustProxy([]byte(proxyCA)); err != nil {
		t.Fatalf("TrustProxy: %v", err)
	}

	for _, key := range bundle.TrustEnv {
		if envOf(t, runtimeEnv(t, b), key) != bundle.TrustPath {
			t.Errorf("%s does not point at %s", key, bundle.TrustPath)
		}
	}
	stores := []string{"etc/ssl/certs/ca-certificates.crt", bundle.TrustPath}
	for _, store := range stores {
		if got := readFile(t, filepath.Join(b.Upper, store)); got != imageRoots+proxyCA {
			t.Errorf("the merged bundle at %s is:\n%s", store, got)
		}
	}

	// Every later grant plants again, and it must re-merge from the image roots rather than append to its own output.
	for plant := 2; plant <= 4; plant++ {
		if err := b.TrustProxy([]byte(proxyCA)); err != nil {
			t.Fatalf("TrustProxy %d: %v", plant, err)
		}
		for _, store := range stores {
			if got := readFile(t, filepath.Join(b.Upper, store)); got != imageRoots+proxyCA {
				t.Errorf("plant %d changed the merged bundle at %s:\n%s", plant, store, got)
			}
		}
	}
}

// The daemon asks this after a rollback, so it answers from the plant alone, whichever way the CA came in.
func TestTrustsProxyNamesTheCAPlantedLast(t *testing.T) {
	b := built(t)
	const other = "-----BEGIN CERTIFICATE-----\nanother-proxy\n-----END CERTIFICATE-----\n"
	trusts := func(ca string) bool {
		t.Helper()
		got, err := b.TrustsProxy([]byte(ca))
		if err != nil {
			t.Fatalf("TrustsProxy: %v", err)
		}

		return got
	}

	if trusts(proxyCA) {
		t.Error("a bundle with no plant trusts the proxy CA")
	}
	for _, ca := range []string{proxyCA, other} {
		if err := b.TrustProxy([]byte(ca)); err != nil {
			t.Fatalf("TrustProxy: %v", err)
		}
		if !trusts(ca) {
			t.Errorf("the bundle does not name the CA it was planted with:\n%s", ca)
		}
	}
	if trusts(proxyCA) {
		t.Error("the bundle still names the CA of an earlier plant")
	}
}

func TestTrustProxyRefusesAnImageWithNoRoots(t *testing.T) {
	spec := newSpec(t)
	b, _ := build(t, spec, models.ImageConfig{})

	err := b.TrustProxy([]byte(proxyCA))
	if err == nil {
		t.Fatal("TrustProxy planted the proxy CA alone")
	}
	if !strings.Contains(err.Error(), "no CA bundle") {
		t.Errorf("the error does not name what is missing: %v", err)
	}
}
