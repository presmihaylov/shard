//go:build integration

package image_test

import (
	"cmp"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/presmihaylov/shard/services/image"
)

func TestPullUnpacksAPublicImageUnderTheDefaultCaps(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, which an unpack needs to keep the image's owners and device nodes")
	}
	// SHARD_ITEST_IMAGE swaps in a larger image, such as the one production runs.
	ref := cmp.Or(os.Getenv("SHARD_ITEST_IMAGE"), "alpine:3.20")

	// A config.json of {}, so the pull never reads the host's registry credentials.
	dockerConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(dockerConfig, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dockerConfig)

	svc, err := image.New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	img, err := svc.Pull(t.Context(), ref)
	if err != nil {
		t.Fatalf("Pull %s under the default caps: %v", ref, err)
	}

	var entries, unpacked int64
	err = filepath.WalkDir(img.RootFS, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		entries++
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		unpacked += info.Size()

		return nil
	})
	if err != nil {
		t.Fatalf("walk the rootfs of %s: %v", ref, err)
	}
	if entries < 2 {
		t.Fatalf("the rootfs of %s holds %d entries", ref, entries)
	}

	t.Logf("%s: %d bytes downloaded, %d entries and %d bytes unpacked; defaults %+v", ref, img.Size, entries, unpacked, image.DefaultLimits())
}
