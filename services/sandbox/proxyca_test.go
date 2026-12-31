package sandbox_test

import (
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/services/sandbox"
)

// namedCA plants the name it was asked for, so a test reads which CA a guest was handed.
func namedCA(cfg *sandbox.Config) {
	cfg.ProxyCA = func(name string) ([]byte, error) { return []byte("ca:" + name), nil }
}

// Every create names the current CA, fronted or not, so a later grant plants the one the proxy signs with.
func TestCreateTrustsTheCurrentCA(t *testing.T) {
	for _, policy := range []string{"", "locked"} {
		svc, l := newService(t, &recorder{}, models.Sandbox{}, namedCA)
		if err := l.policies.Set(models.Policy{Name: "locked"}); err != nil {
			t.Fatal(err)
		}
		req := alpine()
		req.Policy = policy

		sb, err := svc.Create(t.Context(), req)
		if err != nil {
			t.Fatalf("create with policy %q: %v", policy, err)
		}
		if sb.ProxyCA != proxy.CurrentCA {
			t.Errorf("with policy %q the record names the CA %q, want the current one", policy, sb.ProxyCA)
		}
		if got := string(l.provider.spec.ProxyCA); policy != "" && got != "ca:"+proxy.CurrentCA {
			t.Errorf("the guest was handed %q, want the current CA", got)
		}
	}
}

// A snapshot's files may hold its source's CA where shard cannot swap it, in a Java keystore for one.
func TestASnapshotAndACreateFromItKeepTheCAOfTheSource(t *testing.T) {
	for _, name := range []string{"", proxy.CurrentCA} {
		source := snapshotSource()
		source.ProxyCA = name
		svc, _ := newService(t, &recorder{}, source, onDisk(2048))
		snap, err := svc.CreateSnapshot(t.Context(), sandbox.SnapshotRequest{Sandbox: "web", Name: "base"})
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.ProxyCA != name {
			t.Errorf("the snapshot names the CA %q, want the source's %q", snap.ProxyCA, name)
		}

		svc, l := newService(t, &recorder{}, models.Sandbox{}, namedCA)
		if err := l.policies.Set(models.Policy{Name: "locked"}); err != nil {
			t.Fatal(err)
		}
		base := baseSnapshot()
		base.ProxyCA = name
		storedSnapshot(t, l, base)
		sb, err := svc.Create(t.Context(), sandbox.CreateRequest{Snapshot: "base", Policy: "locked"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if got := string(l.provider.spec.ProxyCA); sb.ProxyCA != name || got != "ca:"+name {
			t.Errorf("a create from a snapshot with the CA %q names %q and plants %q", name, sb.ProxyCA, got)
		}
	}
}

func TestRebuildMovesASandboxToTheCurrentCA(t *testing.T) {
	sb := serving(running())
	sb.Policy = "locked"
	r := &recorder{}
	svc, l := newService(t, r, sb, func(cfg *sandbox.Config) { cfg.Images = twoImages{r: r} }, namedCA)

	got, err := svc.Rebuild(t.Context(), "web", toDebian())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if planted := string(l.provider.rebuilt[0].ProxyCA); got.ProxyCA != proxy.CurrentCA || planted != "ca:"+proxy.CurrentCA {
		t.Errorf("the record names %q and the layer holds %q, want the current CA in both", got.ProxyCA, planted)
	}
}

// Going back restores the old layer, which trusts the old CA alone.
func TestARebuildThatGoesBackKeepsTheOldCA(t *testing.T) {
	sb := serving(running())
	sb.Policy = "locked"
	r := &recorder{fail: []string{"provider.Start#1"}}
	svc, l := newService(t, r, sb, func(cfg *sandbox.Config) { cfg.Images = twoImages{r: r} }, namedCA)

	if _, err := svc.Rebuild(t.Context(), "web", toDebian()); err == nil {
		t.Fatal("the rebuild answered no error")
	}
	if l.repo.sb.ProxyCA != "" {
		t.Errorf("the record names the CA %q over the old layer", l.repo.sb.ProxyCA)
	}
}

// A rollback to a shard from before the CA had a name drops it from every record it rewrites, while the guest trusts the current CA still.
func TestADaemonStartRestoresTheCANameAnOlderShardDropped(t *testing.T) {
	for name, c := range map[string]struct {
		planted, want string
		rebuild       *models.Rebuild
	}{
		"planted with the current CA":      {planted: proxy.CurrentCA, want: proxy.CurrentCA},
		"planted with the first CA":        {planted: "", want: ""},
		"during the pull of a rebuild":     {planted: proxy.CurrentCA, want: proxy.CurrentCA, rebuild: &models.Rebuild{Phase: models.RebuildPreparing}},
		"in a cut rebuild":                 {planted: proxy.CurrentCA, want: proxy.CurrentCA, rebuild: &models.Rebuild{Phase: models.RebuildSwapping, WasRunning: true}},
		"in a cut rebuild of the first CA": {planted: "", want: "", rebuild: &models.Rebuild{Phase: models.RebuildSwapping, WasRunning: true}},
		"owed a start after a rebuild":     {planted: proxy.CurrentCA, want: proxy.CurrentCA, rebuild: &models.Rebuild{Phase: models.RebuildStartOwed}},
		"in a committed rebuild":           {planted: proxy.CurrentCA, want: proxy.CurrentCA, rebuild: &models.Rebuild{Phase: models.RebuildSettling}},
	} {
		t.Run(name, func(t *testing.T) {
			sb := running()
			sb.Policy, sb.Rebuild = "locked", c.rebuild
			svc, l, b := grantedWith(t, &recorder{}, sb, []func(*sandbox.Config){namedCA})
			if err := b.TrustProxy([]byte("ca:" + c.planted)); err != nil {
				t.Fatalf("TrustProxy: %v", err)
			}

			var reports []string
			report := func(line string) { reports = append(reports, line) }
			if err := svc.ReconcileAll(t.Context(), []models.Sandbox{l.repo.sb}, report, runOnce); err != nil {
				t.Fatalf("ReconcileAll: %v", err)
			}
			if l.repo.sb.ProxyCA != c.want {
				t.Errorf("the record names the CA %q, want %q", l.repo.sb.ProxyCA, c.want)
			}
			// The undo of a cut rebuild restores the name in its own write, and reports the undo.
			if c.rebuild != nil {
				return
			}
			if restored := strings.Contains(strings.Join(reports, "\n"), "now restored"); restored != (c.want != "") {
				t.Errorf("the daemon reported %q", reports)
			}
		})
	}
}

// The daemon could not undo the cut rebuild at its own start, so the sandbox's next start does and restores the name.
func TestAStartRestoresTheCANameTheDaemonStartCouldNot(t *testing.T) {
	sb := serving(stopped())
	sb.Policy = "locked"
	sb.Rebuild = &models.Rebuild{Phase: models.RebuildSwapping, Image: newRef, WasRunning: true}
	r := &recorder{fail: []string{"provider.RollbackRebuild#1"}}
	svc, l, b := grantedWith(t, r, sb, []func(*sandbox.Config){namedCA, func(cfg *sandbox.Config) { cfg.Images = twoImages{r: r} }})
	if err := b.TrustProxy([]byte("ca:" + proxy.CurrentCA)); err != nil {
		t.Fatalf("TrustProxy: %v", err)
	}

	if err := svc.ReconcileAll(t.Context(), []models.Sandbox{l.repo.sb}, func(string) {}, runOnce); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	if l.repo.sb.ProxyCA != "" || l.repo.sb.Rebuild == nil {
		t.Fatalf("the record reads %+v, want the cut rebuild left for the next start", l.repo.sb)
	}
	if _, err := svc.Start(t.Context(), "web"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if l.repo.sb.ProxyCA != proxy.CurrentCA {
		t.Errorf("the record names the CA %q after the start, want the current one", l.repo.sb.ProxyCA)
	}
}
