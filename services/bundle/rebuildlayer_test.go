package bundle_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
)

// plant writes files by path under dir, with the folders above them.
func plant(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for rel, content := range files {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, rel), content)
	}
}

func missing(t *testing.T, path string) {
	t.Helper()

	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s still stands: %v", path, err)
	}
}

func specOf(t *testing.T, b bundle.Bundle) specs.Spec {
	t.Helper()

	var got specs.Spec
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(b.Dir, "config.json"))), &got); err != nil {
		t.Fatal(err)
	}

	return got
}

// used is a bundle over an old image whose guest wrote to its home, installed a tool and left a file in /tmp.
func used(t *testing.T, env []string, cfg models.ImageConfig) (bundle.Bundle, models.RebuildSpec) {
	t.Helper()

	spec := newSpec(t)
	spec.Env = env
	b, _ := build(t, spec, cfg)
	plant(t, b.Upper, map[string]string{"home/app/notes": "mine", "srv/deep/data": "kept", "usr/bin/tool": "installed"})
	write(t, filepath.Join(b.Tmp, "scratch"), "tmp")

	next := newSpec(t)
	next.StateDir = spec.StateDir
	plant(t, next.RootFS, map[string]string{"home/operator/.profile": "new"})

	return b, models.RebuildSpec{SandboxSpec: next, From: cfg, Keep: []string{"/home", "/srv/deep"}}
}

func TestRebuildKeepsOnlyTheNamedPathsAndSettleDropsTheRest(t *testing.T) {
	b, spec := used(t, nil, models.ImageConfig{})
	if err := os.Chmod(filepath.Join(b.Upper, "srv"), 0o711); err != nil {
		t.Fatal(err)
	}

	if err := b.CheckRebuild(spec); err != nil {
		t.Fatalf("CheckRebuild: %v", err)
	}
	if err := newService(t).Rebuild(b, spec); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	if got := readFile(t, filepath.Join(b.Upper, "home/app/notes")); got != "mine" {
		t.Errorf("the kept file holds %q", got)
	}
	if got := readFile(t, filepath.Join(b.Upper, "srv/deep/data")); got != "kept" {
		t.Errorf("the kept nested file holds %q", got)
	}
	info, err := os.Stat(filepath.Join(b.Upper, "srv"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o711 {
		t.Errorf("the folder above a kept path has mode %o, want the sandbox's own 711", got)
	}
	missing(t, filepath.Join(b.Upper, "usr/bin/tool"))
	missing(t, filepath.Join(b.Tmp, "scratch"))
	if got := specOf(t, b).Annotations["dev.shard.rootfs"]; got != spec.RootFS {
		t.Errorf("the bundle stacks over %s, want the new image %s", got, spec.RootFS)
	}

	if err := b.SettleRebuild(); err != nil {
		t.Fatalf("SettleRebuild: %v", err)
	}
	missing(t, filepath.Join(b.Disk, "old"))
	missing(t, filepath.Join(b.Disk, "old.done"))
	// A settled rebuild has nothing to go back to, so a late rollback must not touch the new layer.
	if err := b.RollbackRebuild(); err != nil {
		t.Fatalf("RollbackRebuild after a settle: %v", err)
	}
	if got := readFile(t, filepath.Join(b.Upper, "home/app/notes")); got != "mine" {
		t.Errorf("the kept file holds %q after a late rollback", got)
	}
}

func TestRollbackRebuildRestoresEveryLayerFromAnyCut(t *testing.T) {
	rename := func(t *testing.T, from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	cuts := map[string]func(t *testing.T, b bundle.Bundle){
		"after the whole rebuild": func(*testing.T, bundle.Bundle) {},
		"with one kept path back": func(t *testing.T, b bundle.Bundle) {
			rename(t, filepath.Join(b.Upper, "home"), filepath.Join(b.Disk, "old/upper/home"))
		},
		"with the fresh layer gone": func(t *testing.T, b bundle.Bundle) {
			rename(t, filepath.Join(b.Upper, "home"), filepath.Join(b.Disk, "old/upper/home"))
			rename(t, filepath.Join(b.Upper, "srv/deep"), filepath.Join(b.Disk, "old/upper/srv/deep"))
			if err := os.RemoveAll(b.Upper); err != nil {
				t.Fatal(err)
			}
		},
		"with the old upper back and /tmp not": func(t *testing.T, b bundle.Bundle) {
			rename(t, filepath.Join(b.Upper, "home"), filepath.Join(b.Disk, "old/upper/home"))
			rename(t, filepath.Join(b.Upper, "srv/deep"), filepath.Join(b.Disk, "old/upper/srv/deep"))
			if err := os.RemoveAll(b.Upper); err != nil {
				t.Fatal(err)
			}
			rename(t, filepath.Join(b.Disk, "old/upper"), b.Upper)
		},
	}

	for name, cut := range cuts {
		t.Run(name, func(t *testing.T) {
			b, spec := used(t, []string{"MODE=mine"}, models.ImageConfig{})
			before := specOf(t, b)
			if err := newService(t).Rebuild(b, spec); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			cut(t, b)

			// Twice, because a daemon that dies after the first runs it again.
			for range 2 {
				if err := b.RollbackRebuild(); err != nil {
					t.Fatalf("RollbackRebuild: %v", err)
				}
			}

			for rel, want := range map[string]string{"home/app/notes": "mine", "srv/deep/data": "kept", "usr/bin/tool": "installed"} {
				if got := readFile(t, filepath.Join(b.Upper, rel)); got != want {
					t.Errorf("%s holds %q, want %q", rel, got, want)
				}
			}
			if got := readFile(t, filepath.Join(b.Tmp, "scratch")); got != "tmp" {
				t.Errorf("/tmp/scratch holds %q", got)
			}
			after := specOf(t, b)
			if after.Annotations["dev.shard.rootfs"] != before.Annotations["dev.shard.rootfs"] || !slices.Equal(after.Process.Env, before.Process.Env) {
				t.Errorf("config.json is not the old one: %+v", after)
			}
			missing(t, filepath.Join(b.Disk, "old"))
		})
	}
}

func TestRollbackRebuildNeverFollowsAFolderTheNewGuestMadeALink(t *testing.T) {
	b, spec := used(t, nil, models.ImageConfig{})
	if err := newService(t).Rebuild(b, spec); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	outside := t.TempDir()
	plant(t, outside, map[string]string{"deep/host": "the host's"})
	if err := os.RemoveAll(filepath.Join(b.Upper, "srv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(b.Upper, "srv")); err != nil {
		t.Fatal(err)
	}

	if err := b.RollbackRebuild(); err != nil {
		t.Fatalf("RollbackRebuild: %v", err)
	}
	if got := readFile(t, filepath.Join(outside, "deep/host")); got != "the host's" {
		t.Errorf("the host file holds %q", got)
	}
	missing(t, filepath.Join(b.Upper, "srv/deep"))
}

func TestRebuildTakesTheNewImageDefaultsAndKeepsWhatCreateSet(t *testing.T) {
	old := models.ImageConfig{Env: []string{"PATH=/old/bin", "VERSION=1"}, WorkDir: "/old", User: "app"}
	b, spec := used(t, []string{"MODE=mine"}, old)
	spec.To = models.ImageConfig{Env: []string{"PATH=/new/bin", "VERSION=2"}, WorkDir: "/new", User: "app"}

	if err := newService(t).Rebuild(b, spec); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	run, err := b.Runtime()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"PATH=/new/bin", "VERSION=2", "MODE=mine"}; !slices.Equal(run.Env, want) {
		t.Errorf("the env is %v, want %v", run.Env, want)
	}
	if run.WorkDir != "/new" || run.User != "1000:2000" {
		t.Errorf("the sandbox runs in %s as %s", run.WorkDir, run.User)
	}
}

func TestRebuildPlantsTheProxyCAOverTheNewImageRoots(t *testing.T) {
	b, spec := used(t, nil, models.ImageConfig{})
	spec.ProxyCA = []byte(proxyCA)

	if err := b.CheckRebuild(spec); !errors.Is(err, bundle.ErrNoCABundle) {
		t.Fatalf("CheckRebuild over an image with no roots: %v, want ErrNoCABundle", err)
	}
	plant(t, spec.RootFS, map[string]string{"etc/ssl/certs/ca-certificates.crt": imageRoots})
	if err := b.CheckRebuild(spec); err != nil {
		t.Fatalf("CheckRebuild: %v", err)
	}
	if err := newService(t).Rebuild(b, spec); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	trustsTheProxy(t, b.Upper, specOf(t, b).Process.Env)
}

func TestCheckRebuildRefusesWhatCannotBeCarried(t *testing.T) {
	otherIDs := "root:x:0:0:root:/root:/bin/sh\napp:x:1001:2000::/home/app:/bin/sh\n"
	cases := map[string]struct {
		change func(t *testing.T, b bundle.Bundle, spec *models.RebuildSpec)
		want   string
	}{
		"a relative path":    {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"home"} }, "not absolute"},
		"a traversal":        {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/home/../etc"} }, "not clean"},
		"the top":            {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/"} }, "own files"},
		"a mount":            {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/tmp/x"} }, "makes /tmp anew"},
		"the user database":  {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/etc/passwd"} }, "anew"},
		"two that overlap":   {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/home", "/home/app"} }, "overlap"},
		"one twice":          {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/home", "/home"} }, "overlap"},
		"one that is absent": {func(_ *testing.T, _ bundle.Bundle, s *models.RebuildSpec) { s.Keep = []string{"/hom"} }, "is not in the sandbox"},
		"one behind a link": {func(t *testing.T, b bundle.Bundle, s *models.RebuildSpec) {
			if err := os.Symlink("/home", filepath.Join(b.Upper, "users")); err != nil {
				t.Fatal(err)
			}
			s.Keep = []string{"/users/app"}
		}, "symlink /users"},
		"a file above it in the new image": {func(t *testing.T, _ bundle.Bundle, s *models.RebuildSpec) {
			write(t, filepath.Join(s.RootFS, "srv"), "a file")
		}, "/srv is no folder"},
		"a user with other ids": {func(t *testing.T, _ bundle.Bundle, s *models.RebuildSpec) {
			write(t, filepath.Join(s.RootFS, "etc/passwd"), otherIDs)
		}, "runs as 1000:2000 and would run as 1001:2000"},
		"a process user the new image lacks": {func(t *testing.T, b bundle.Bundle, s *models.RebuildSpec) {
			s.Users = []string{"worker"}
		}, "worker, which the new image does not have"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := models.ImageConfig{User: "app"}
			b, spec := used(t, nil, cfg)
			spec.To = cfg
			tc.change(t, b, &spec)

			err := b.CheckRebuild(spec)
			var refused *models.RebuildRefusedError
			if !errors.As(err, &refused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckRebuild answered %v, want a refusal with %q", err, tc.want)
			}
			missing(t, filepath.Join(b.Disk, "old"))
		})
	}
}
