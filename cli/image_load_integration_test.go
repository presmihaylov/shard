//go:build integration

package cli

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// savedImage writes the test image for arch as docker save would, under tag.
func savedImage(t *testing.T, arch, tag string) string {
	t.Helper()

	ref, err := name.ParseReference(testImage)
	if err != nil {
		t.Fatal(err)
	}
	img, err := remote.Image(ref, remote.WithContext(t.Context()), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: arch}))
	if err != nil {
		t.Fatalf("fetch %s for %s: %v", testImage, arch, err)
	}

	parsed, err := name.NewTag(tag)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "saved.tar")
	if err := tarball.WriteToFile(path, parsed, img); err != nil {
		t.Fatalf("write the archive: %v", err)
	}

	return path
}

// TestImageLoadCreatesFromTheArchive: a loaded tag is on disk, so create builds from it with no pull.
func TestImageLoadCreatesFromTheArchive(t *testing.T) {
	app, out := newCreateApp(t)

	const tag = "itest/loaded:v1"
	archive := savedImage(t, runtime.GOARCH, tag)

	loader, stderr := ownStderr(app)
	if err := loader.Run(t.Context(), []string{"image", "load", "-i", archive}); err != nil {
		t.Fatalf("image load: %v\n%s", err, stderr)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := daemonClient(app).RemoveImage(ctx, tag, true); err != nil {
			t.Errorf("remove %s: %v", tag, err)
		}
	})
	if got := out.String(); !strings.Contains(got, "index.docker.io/"+tag+" sha256:") {
		t.Fatalf("image load printed %q, want the loaded reference and its digest", got)
	}
	out.Reset()

	id := printedID(t, app, out, createArgs(tag))
	t.Cleanup(func() { cleanUp(t, app, id) })

	if got, err := runExec(t, app, "exec", id, "/bin/echo", "loaded"); err != nil || !strings.Contains(got, "loaded") {
		t.Errorf("an exec in the sandbox of the loaded image wrote %q and failed with %v", got, err)
	}
}

// TestImageLoadRefusesAnotherPlatform: the refusal comes at load, not as an ENOEXEC at the first exec.
func TestImageLoadRefusesAnotherPlatform(t *testing.T) {
	app, out := newCreateApp(t)

	other := "amd64"
	if runtime.GOARCH == other {
		other = "arm64"
	}
	archive := savedImage(t, other, "itest/foreign:v1")

	err := app.Run(t.Context(), []string{"image", "load", "-i", archive})
	if err == nil || !strings.Contains(err.Error(), "is built for linux/"+other) {
		t.Fatalf("image load of a linux/%s archive gave %v, want a refusal that names its platform", other, err)
	}
	if got := out.String(); got != "" {
		t.Errorf("a refused load printed %q, want nothing", got)
	}
}
