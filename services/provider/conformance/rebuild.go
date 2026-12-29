package conformance

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
)

// rebuildWrites is what the sandbox does on the old image: /opt/app is a folder that image has not got, so overlayfs marks it opaque.
const rebuildWrites = "mkdir -p /home/own /opt/app && echo kept > /home/own/file && echo kept > /opt/app/file && rm /home/gone && echo dropped > /root/dropped"

// rebuiltView passes only on the new image with the kept paths over it, and sourceView only on the old one as the sandbox left it.
const (
	rebuiltView = "set -e; grep kept /home/own/file; grep kept /opt/app/file; test ! -e /home/gone; test -e /home/operator/welcome; test -e /opt/app/fresh; test -e /etc/new-image; test ! -e /root/dropped"
	sourceView  = "set -e; grep kept /home/own/file; grep kept /opt/app/file; test ! -e /home/gone; test ! -e /home/operator; test ! -e /opt/app/fresh; test ! -e /etc/new-image; grep dropped /root/dropped"
)

// runRebuild proves a rebuild keeps the named paths alone, and that a rollback brings the whole old layer back.
func runRebuild(t *testing.T, s Subject, supported bool) {
	t.Helper()

	if !supported {
		id := s.running(t)
		s.check(t, models.VerbRebuild, false, s.Provider.CheckRebuild(t.Context(), models.RebuildSpec{SandboxSpec: models.SandboxSpec{ID: id}}))
	}

	t.Run("KeepsTheNamedPathsOverTheNewImage", func(t *testing.T) {
		id := s.rebuilt(t)
		s.shows(t, id, rebuiltView)
		if err := s.Provider.SettleRebuild(t.Context(), id); err != nil {
			t.Fatalf("SettleRebuild: %v", err)
		}
		s.shows(t, id, rebuiltView)
		s.restart(t, id)
		s.shows(t, id, rebuiltView)
	})

	t.Run("ARollbackBringsTheOldLayerBack", func(t *testing.T) {
		id := s.rebuilt(t)
		if err := s.Provider.RollbackRebuild(t.Context(), id); err != nil {
			t.Fatalf("RollbackRebuild: %v", err)
		}
		if err := s.Provider.Start(t.Context(), id); err != nil {
			t.Fatalf("Start on the old image: %v", err)
		}
		s.shows(t, id, sourceView)
	})

	t.Run("RefusesARunningSandbox", func(t *testing.T) {
		spec := s.rebuildSource(t)
		if err := s.Provider.Rebuild(t.Context(), spec); err == nil {
			t.Fatal("Rebuild of a running sandbox = nil, want a refusal")
		}
		s.shows(t, spec.ID, sourceView)
	})
}

// rebuildSource starts a sandbox on one image, has it write, and returns the rebuild onto another.
func (s Subject) rebuildSource(t *testing.T) models.RebuildSpec {
	t.Helper()

	spec := s.NewSpec(t)
	base := spec.RootFS
	spec.RootFS = imageWith(t, base, "home/gone")
	next := spec
	next.RootFS = imageWith(t, base, "home/gone", "home/operator/welcome", "opt/app/fresh", "etc/new-image")
	next.Env, next.WorkDir, next.User = nil, "", ""

	s.start(t, spec)
	if status, out := s.exec(t, spec.ID, models.ExecSpec{Argv: s.Shell(rebuildWrites)}); status.Code != 0 {
		t.Fatalf("the writes on the old image exited %d: %s", status.Code, out)
	}

	return models.RebuildSpec{SandboxSpec: next, Keep: []string{"/home", "/opt/app"}}
}

func (s Subject) rebuilt(t *testing.T) string {
	t.Helper()

	spec := s.rebuildSource(t)
	if err := s.Provider.CheckRebuild(t.Context(), spec); err != nil {
		t.Fatalf("CheckRebuild: %v", err)
	}
	if err := s.Provider.Stop(t.Context(), spec.ID, stopGrace); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Provider.Rebuild(t.Context(), spec); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if err := s.Provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start on the new image: %v", err)
	}

	return spec.ID
}

func (s Subject) restart(t *testing.T, id string) {
	t.Helper()

	if err := s.Provider.Stop(t.Context(), id, stopGrace); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Provider.Start(t.Context(), id); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func (s Subject) shows(t *testing.T, id, view string) {
	t.Helper()

	if status, out := s.exec(t, id, models.ExecSpec{Argv: s.Shell(view)}); status.Code != 0 {
		_, tree := s.exec(t, id, models.ExecSpec{Argv: s.Shell("ls -laR /home /opt /root; ls /etc")})
		t.Fatalf("the sandbox does not show what it should (%s): %s\n%s", view, strings.TrimSpace(out), tree)
	}
}

// imageWith copies an image's tree with more files in it, as a second image for a rebuild to move to.
func imageWith(t *testing.T, base string, files ...string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "rootfs")
	if out, err := exec.CommandContext(t.Context(), "cp", "-a", base, dir).CombinedOutput(); err != nil {
		t.Fatalf("copy the image %s: %v: %s", base, err, out)
	}
	for _, file := range files {
		name := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("image\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}
