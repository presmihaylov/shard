package registry_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/presmihaylov/shard/pkg/registry"
)

// runnableImage sets the config before the layer, so its diff_ids name the layer as a docker save needs.
func runnableImage(t *testing.T, arch string) v1.Image {
	t.Helper()

	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: arch, Config: v1.Config{Entrypoint: []string{"/bin/sh"}}})
	if err != nil {
		t.Fatalf("set the config: %v", err)
	}
	img, err = mutate.AppendLayers(img, tarLayer(t, map[string]string{"/etc/hostname": "box"}))
	if err != nil {
		t.Fatalf("append the layer: %v", err)
	}

	return img
}

// savedArchive writes images the way docker save does, each under its tag.
func savedArchive(t *testing.T, images map[string]v1.Image) string {
	t.Helper()

	refs := map[name.Tag]v1.Image{}
	for tag, img := range images {
		parsed, err := name.NewTag(tag)
		if err != nil {
			t.Fatal(err)
		}
		refs[parsed] = img
	}

	path := filepath.Join(t.TempDir(), "saved.tar")
	if err := tarball.MultiWriteToFile(path, refs); err != nil {
		t.Fatalf("write the archive: %v", err)
	}

	return path
}

func TestLoadKeepsTheTagsTheArchiveWasSavedWith(t *testing.T) {
	store := openStore(t, nil)
	archive := savedArchive(t, map[string]v1.Image{"app:v1": runnableImage(t, runtime.GOARCH)})

	loaded, err := store.Load(archive, "", nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Reference != "index.docker.io/library/app:v1" {
		t.Fatalf("Load answered %+v, want app:v1 under its canonical name", loaded)
	}

	held, err := store.Get("app:v1")
	if err != nil || held.Digest != loaded[0].Digest {
		t.Fatalf("Get after the load gave %+v, %v; want the loaded digest", held, err)
	}
	if _, err := held.Config(); err != nil {
		t.Errorf("the loaded config does not read back: %v", err)
	}
}

func TestLoadNamesTheOneImageWithTheTagGiven(t *testing.T) {
	store := openStore(t, nil)
	archive := savedArchive(t, map[string]v1.Image{"saved:old": runnableImage(t, runtime.GOARCH)})

	loaded, err := store.Load(archive, "registry.example.com/team/app:v2", nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Reference != "registry.example.com/team/app:v2" {
		t.Fatalf("Load answered %+v, want the tag given", loaded)
	}
	if _, err := store.Get("saved:old"); !errors.Is(err, registry.ErrNotCached) {
		t.Errorf("Get of the saved tag gave %v, want it never written", err)
	}
}

func TestLoadRefusesAnotherPlatformAndWritesNothing(t *testing.T) {
	other := "amd64"
	if runtime.GOARCH == other {
		other = "arm64"
	}
	store := openStore(t, nil)
	archive := savedArchive(t, map[string]v1.Image{"app:v1": runnableImage(t, other)})

	_, err := store.Load(archive, "", nil, nil)
	if !errors.Is(err, registry.ErrBadArchive) {
		t.Fatalf("Load of a %s image gave %v, want ErrBadArchive", other, err)
	}

	listed, err := store.List()
	if err != nil || len(listed) != 0 {
		t.Errorf("the store holds %+v, %v after a refused load, want nothing", listed, err)
	}
}

func TestLoadRefusesWhatIsNotADockerSave(t *testing.T) {
	store := openStore(t, nil)
	path := filepath.Join(t.TempDir(), "junk.tar")
	if err := os.WriteFile(path, []byte("not a tar"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Load(path, "", nil, nil); !errors.Is(err, registry.ErrBadArchive) {
		t.Fatalf("Load of junk gave %v, want ErrBadArchive", err)
	}
}

func TestLoadWritesNoTagWhenTheCheckRefusesAnImage(t *testing.T) {
	store := openStore(t, nil)
	kept, err := store.Load(savedArchive(t, map[string]v1.Image{"app:v1": runnableImage(t, runtime.GOARCH)}), "", nil, nil)
	if err != nil {
		t.Fatalf("Load the first app:v1: %v", err)
	}

	replacement, err := mutate.Config(runnableImage(t, runtime.GOARCH), v1.Config{Entrypoint: []string{"/bin/replaced"}})
	if err != nil {
		t.Fatalf("change the config: %v", err)
	}
	archive := savedArchive(t, map[string]v1.Image{"app:v1": replacement, "app:latest": replacement})

	refused := errors.New("refused")
	_, err = store.Load(archive, "", nil, func(string, []v1.Layer) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("got %v, want the check's refusal", err)
	}

	held, err := store.Get("app:v1")
	if err != nil || held.Digest != kept[0].Digest {
		t.Errorf("app:v1 holds %s (%v) after a refused load, want the first image %s", held.Digest, err, kept[0].Digest)
	}
	if _, err := store.Get("app:latest"); !errors.Is(err, registry.ErrNotCached) {
		t.Errorf("app:latest after a refused load: got %v, want ErrNotCached", err)
	}
}

func TestLoadChecksAnImageOnceHoweverManyTagsItHas(t *testing.T) {
	img := runnableImage(t, runtime.GOARCH)
	archive := savedArchive(t, map[string]v1.Image{"app:v1": img, "app:latest": img})

	var checks int
	loaded, err := openStore(t, nil).Load(archive, "", nil, func(string, []v1.Layer) error {
		checks++

		return nil
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if checks != 1 || len(loaded) != 2 {
		t.Errorf("the check ran %d times and %d tags loaded, want once and 2", checks, len(loaded))
	}
}
