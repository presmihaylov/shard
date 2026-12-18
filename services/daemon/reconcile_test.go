package daemon

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/supervisor"
)

// SHARD-158: the exec scratch of the last daemon is nobody's once the lock changes hands, so the start sweeps it.
func TestReconcileSweepsTheExecScratchTheLastDaemonLeft(t *testing.T) {
	root := t.TempDir()
	left := filepath.Join(root, execDir, "shard-exec-1a2b")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatalf("plant the scratch: %v", err)
	}
	if err := os.WriteFile(filepath.Join(left, "pid"), []byte("4242\n"), 0o600); err != nil {
		t.Fatalf("plant the pid file: %v", err)
	}

	d := &deps{cfg: Config{Root: root}}
	r := reconciler{deps: d, lifecycle: &lifecycle{deps: d, base: t.Context()}}

	var lines []string
	if err := r.Reconcile(t.Context(), func(line string) { lines = append(lines, line) }); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s after the sweep: %v, want it gone", left, err)
	}
	if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "swept 1 exec") }) {
		t.Errorf("the reconcile reported %q, want the sweep in it", lines)
	}

	// A root with nothing to sweep says nothing, so a quiet start stays quiet.
	lines = nil
	if err := r.Reconcile(t.Context(), func(line string) { lines = append(lines, line) }); err != nil {
		t.Fatalf("Reconcile over a swept root: %v", err)
	}
	if len(lines) != 0 {
		t.Errorf("the second reconcile reported %q, want nothing", lines)
	}
}

// SHARD-368: a pause the last daemon did not finish leaves a checkpoint .tmp with no record, so the start sweeps it.
func TestReconcileSweepsTheUnfinishedCheckpointTheLastDaemonLeft(t *testing.T) {
	root := t.TempDir()
	left := filepath.Join(root, "checkpoints", "quiet-otter-0000.tmp")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatalf("plant the unfinished checkpoint: %v", err)
	}
	if err := os.WriteFile(filepath.Join(left, "checkpoint.img"), []byte("x"), 0o600); err != nil {
		t.Fatalf("plant the checkpoint: %v", err)
	}

	d := &deps{cfg: Config{Root: root}}
	r := reconciler{deps: d, lifecycle: &lifecycle{deps: d, base: t.Context()}}

	var lines []string
	if err := r.Reconcile(t.Context(), func(line string) { lines = append(lines, line) }); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s after the sweep: %v, want it gone", left, err)
	}
	if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "swept 1 orphan checkpoint") }) {
		t.Errorf("the reconcile reported %q, want the checkpoint sweep in it", lines)
	}
}

// stagingProvider is a substrate a start reconciles: its sandbox is gone, and it drops or keeps the staging a cut pause left.
type stagingProvider struct {
	models.Provider

	keeps bool
}

func (p stagingProvider) Name() string { return "fake" }

func (p stagingProvider) Status(context.Context, string) (models.Status, error) {
	return models.Status{}, nil
}

func (p stagingProvider) AdoptStaging(dir string) error {
	if p.keeps {
		return nil
	}

	return os.RemoveAll(dir + ".tmp")
}

// SHARD-428: a start says once what happened to the staging a cut pause left, and never calls kept one the provider removes.
func TestReconcileSaysOnceWhatHappenedToTheStagingOfACutPause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keeps bool
		want  string
	}{
		{name: "a provider that never reads it", want: "removed"},
		{name: "a provider that finishes it at a resume", keeps: true, want: "kept"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &deps{cfg: Config{Root: t.TempDir()}}
			repo, err := d.repo()
			if err != nil {
				t.Fatalf("open the repository: %v", err)
			}
			sb, err := repo.Create(models.Sandbox{State: models.StateRunning, PID: 42, Pausing: true})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			dir, err := repo.CheckpointDir(sb.ID)
			if err != nil {
				t.Fatalf("CheckpointDir: %v", err)
			}
			staging := dir + ".tmp"
			if err := os.MkdirAll(staging, 0o700); err != nil {
				t.Fatalf("plant the staging: %v", err)
			}

			provider := stagingProvider{keeps: tc.keeps}
			d.providerSvc = provider
			l := &lifecycle{deps: d, base: t.Context(), svc: sandbox.New(sandbox.Config{Repo: repo, Provider: provider})}
			r := reconciler{deps: d, lifecycle: l}

			var lines []string
			if err := r.Reconcile(t.Context(), func(line string) { lines = append(lines, line) }); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			named := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return !strings.Contains(line, staging) })
			if len(named) != 1 || !strings.Contains(named[0], tc.want) {
				t.Errorf("the start named the staging in %q, want one line that says %s", named, tc.want)
			}
			if !tc.keeps && slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "kept") }) {
				t.Errorf("the start reported %q, want no line that calls kept the staging it removed", lines)
			}
		})
	}
}

// hostsGuest is one running guest whose /etc/hosts it serves as shard-init would.
type hostsGuest struct {
	models.Provider

	mu    sync.Mutex
	hosts string
}

func (*hostsGuest) Name() string { return "fake" }

func (*hostsGuest) Status(context.Context, string) (models.Status, error) {
	return models.Status{Exists: true, State: models.StateRunning, PID: 42}, nil
}

func (*hostsGuest) AdoptStaging(string) error { return nil }

func (g *hostsGuest) Exec(_ context.Context, _ string, spec models.ExecSpec) (models.ExitStatus, error) {
	var header supervisor.FileHeader
	if err := supervisor.ReadHeader(spec.Stdin, &header); err != nil {
		return models.ExitStatus{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if header.Op == supervisor.OpPut {
		body := make([]byte, header.Size)
		if _, err := io.ReadFull(spec.Stdin, body); err != nil {
			return models.ExitStatus{}, err
		}
		g.hosts = string(body)

		return models.ExitStatus{}, supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular, Size: header.Size}})
	}
	if err := supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular, Size: int64(len(g.hosts))}}); err != nil {
		return models.ExitStatus{}, err
	}
	_, err := io.WriteString(spec.Stdout, g.hosts)

	return models.ExitStatus{}, err
}

func (g *hostsGuest) file() string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.hosts
}

// A remove the last daemon stopped in took the link off the record but left its line in the guest, which the next start takes out though no link is left.
func TestReconcileTakesTheLineOfAGoneLinkOutOfARunningGuest(t *testing.T) {
	const own = "127.0.0.1\tlocalhost\n10.200.0.2\tagent1\n"
	d := &deps{cfg: Config{Root: t.TempDir()}}
	repo, err := d.repo()
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	if _, err := repo.Create(models.Sandbox{Name: "agent1", State: models.StateRunning, PID: 42, Address: netip.MustParsePrefix("10.200.0.2/24")}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	guest := &hostsGuest{hosts: own + "# BEGIN shard links: shard rewrites the lines up to the END line as the links change\n10.86.0.2\tweb1\n# END shard links\n"}
	d.providerSvc = guest
	var reports []string
	svc := sandbox.New(sandbox.Config{Repo: repo, Provider: guest, Network: hostlessNetwork{}, Report: func(line string) { reports = append(reports, line) }})
	l := &lifecycle{deps: d, base: t.Context(), svc: svc}
	r := reconciler{deps: d, lifecycle: l}

	if err := r.Reconcile(t.Context(), func(string) {}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	l.wait()

	if got := guest.file(); got != own {
		t.Errorf("the guest's /etc/hosts is %q after the start, want %q with no line for the link that went", got, own)
	}
	if len(reports) > 0 {
		t.Errorf("the start reported %q, want nothing", reports)
	}
}
