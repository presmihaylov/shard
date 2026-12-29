package sandbox_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandbox"
)

const (
	oldRef    = "index.docker.io/library/alpine:3.20"
	newRef    = "index.docker.io/library/debian:13"
	newDigest = "sha256:0c2d"
)

// twoImages holds the image a sandbox runs on and pulls the one it moves to.
type twoImages struct {
	r *recorder
	// onPull runs inside the pull, so a test reads the record while it is under way.
	onPull func()
	// gone says the store no longer holds the old image.
	gone bool
}

func (f twoImages) Pull(_ context.Context, ref string) (image.Image, error) {
	if f.onPull != nil {
		f.onPull()
	}
	if err := f.r.record("images.Pull"); err != nil {
		return image.Image{}, err
	}

	return image.Image{Reference: ref, Digest: newDigest, RootFS: "/images/debian", Config: models.ImageConfig{User: "app"}}, nil
}

func (f twoImages) Lookup(ref string) (image.Image, bool, error) {
	return cachedImage(ref), !f.gone, nil
}

// serving is a sandbox on the old image with one process a start brings back and one it does not.
func serving(sb models.Sandbox) models.Sandbox {
	sb.Name = "web"
	sb.Processes = []models.Process{proc("api", models.RestartUnlessStopped), proc("job", models.RestartNo)}
	sb.Processes[0].User = "app"

	return withImage(sb)
}

func rebuilding(t *testing.T, r *recorder, sb models.Sandbox) (*sandbox.Service, layers) {
	t.Helper()

	return newService(t, r, sb, func(cfg *sandbox.Config) { cfg.Images = twoImages{r: r} })
}

func toDebian() sandbox.RebuildRequest {
	return sandbox.RebuildRequest{Image: "debian:13", Keep: []string{"/home"}}
}

func substrateCalls(r *recorder) []string {
	return keep(r.snapshot(), "provider.CheckRebuild", "provider.Stop", "provider.Rebuild", "provider.Start", "provider.RollbackRebuild", "provider.SettleRebuild")
}

func TestRebuildMovesARunningSandboxToTheNewImage(t *testing.T) {
	r := &recorder{}
	sb := serving(running())
	sb.Snapshot = "snap-1"
	sb.Policy = "locked"
	svc, l := rebuilding(t, r, sb)

	got, err := svc.Rebuild(t.Context(), "web", toDebian())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	if got.State != models.StateRunning || got.Image != newRef || got.Digest != newDigest || got.Snapshot != "" || got.Rebuild != nil || got.StoppedByOperator {
		t.Errorf("the record reads %+v, want it running on the new image with no journal", got)
	}
	want := []string{"provider.CheckRebuild", "provider.Stop", "provider.Rebuild", "provider.Start", "provider.SettleRebuild"}
	if calls := substrateCalls(r); !slices.Equal(calls, want) {
		t.Errorf("the substrate saw %v, want %v", calls, want)
	}
	if names := specNames(l.provider.specs); !slices.Equal(names, []string{"api"}) {
		t.Errorf("the rebuild ran %v again, want api alone", names)
	}

	spec := l.provider.rebuilt[0]
	if spec.RootFS != "/images/debian" || !slices.Equal(spec.Keep, []string{"/home"}) || !slices.Equal(spec.Users, []string{"app"}) {
		t.Errorf("the substrate was handed %+v", spec)
	}
	if len(spec.From.Entrypoint) == 0 || spec.To.User != "app" {
		t.Errorf("the spec carries the configs %+v and %+v, want the old image's and the new one's", spec.From, spec.To)
	}
	if spec.ProxyCA == nil || !slices.Equal(spec.Network.Nameservers, spec.Network.Nameservers[:1]) || spec.Network.Nameservers[0] != spec.Network.Gateway {
		t.Errorf("the spec leaves out the proxy CA or resolves through %v, want the gateway", spec.Network.Nameservers)
	}
}

func TestRebuildStartsAStoppedSandbox(t *testing.T) {
	r := &recorder{}
	sb := serving(stopped())
	sb.StoppedByOperator = true
	svc, _ := rebuilding(t, r, sb)

	got, err := svc.Rebuild(t.Context(), "web", toDebian())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got.State != models.StateRunning || got.StoppedByOperator {
		t.Errorf("the record reads %s, stopped by operator %t, want it running", got.State, got.StoppedByOperator)
	}
	if slices.Contains(r.snapshot(), "provider.Stop") {
		t.Error("the rebuild stopped a stopped sandbox")
	}
}

func TestRebuildThatFailsGoesBackToTheOldImage(t *testing.T) {
	for name, fail := range map[string]string{"the layer": "provider.Rebuild", "the start": "provider.Start#1", "the network": "net.Allocate#1"} {
		t.Run(name, func(t *testing.T) {
			r := &recorder{fail: []string{fail}}
			svc, l := rebuilding(t, r, serving(running()))

			_, err := svc.Rebuild(t.Context(), "web", toDebian())
			if err == nil {
				t.Fatal("the rebuild answered no error")
			}
			if public, ok := sandbox.PublicText(err); !ok || !strings.Contains(public, "sandbox web is back on its old image "+oldRef+" and running") {
				t.Errorf("the public text is %q", public)
			}

			got := l.repo.sb
			if got.State != models.StateRunning || got.Image != oldRef || got.Digest != fakeDigest || got.Rebuild != nil || got.StoppedByOperator {
				t.Errorf("the record reads %+v, want it running on the old image with no journal", got)
			}
			if names := specNames(l.provider.specs); !slices.Equal(names, []string{"api"}) {
				t.Errorf("going back ran %v, want api", names)
			}
			if calls := substrateCalls(r); !slices.Contains(calls, "provider.RollbackRebuild") || slices.Contains(calls, "provider.SettleRebuild") {
				t.Errorf("the substrate saw %v, want a rollback and no settle", calls)
			}
		})
	}
}

func TestRebuildThatFailsLeavesAStoppedSandboxStopped(t *testing.T) {
	r := &recorder{fail: []string{"provider.Start"}}
	svc, l := rebuilding(t, r, serving(stopped()))

	_, err := svc.Rebuild(t.Context(), "web", toDebian())

	if public, ok := sandbox.PublicText(err); !ok || !strings.Contains(public, "and stopped, as before") {
		t.Errorf("Rebuild = %v, want it to say the sandbox is stopped", err)
	}
	if got := l.repo.sb; got.State != models.StateStopped || got.Image != oldRef || got.Rebuild != nil {
		t.Errorf("the record reads %+v, want it stopped on the old image", got)
	}
}

func TestRebuildThatCannotGoBackKeepsItsJournalForTheNextStart(t *testing.T) {
	r := &recorder{fail: []string{"provider.Rebuild", "provider.RollbackRebuild#1"}}
	svc, l := rebuilding(t, r, serving(running()))

	_, err := svc.Rebuild(t.Context(), "web", toDebian())
	if _, ok := errors.AsType[*sandbox.CleanupError](err); !ok {
		t.Fatalf("Rebuild = %v, want a CleanupError", err)
	}
	if got := l.repo.sb.Rebuild; got == nil || got.Phase != models.RebuildSwapping {
		t.Fatalf("the journal reads %+v, want it still swapping", got)
	}

	if _, err := svc.Start(t.Context(), "web"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	calls := substrateCalls(r)
	if tail := calls[len(calls)-2:]; !slices.Equal(tail, []string{"provider.RollbackRebuild", "provider.Start"}) {
		t.Errorf("the start ran %v, want the rollback first", tail)
	}
	if got := l.repo.sb; got.State != models.StateRunning || got.Image != oldRef || got.Rebuild != nil {
		t.Errorf("the record reads %+v, want it running on the old image", got)
	}
}

func TestRebuildLeavesASandboxThatDoesNotStopRunning(t *testing.T) {
	r := &recorder{fail: []string{"provider.Stop"}}
	svc, l := rebuilding(t, r, serving(running()))

	if _, err := svc.Rebuild(t.Context(), "web", toDebian()); err == nil {
		t.Fatal("the rebuild answered no error")
	}
	if got := l.repo.sb; got.State != models.StateRunning || got.Rebuild != nil {
		t.Errorf("the record reads %+v, want it running with no journal", got)
	}
	if calls := substrateCalls(r); slices.Contains(calls, "provider.RollbackRebuild") || slices.Contains(calls, "provider.Rebuild") {
		t.Errorf("the substrate saw %v, want nothing after the stop", calls)
	}
}

func TestRebuildRefusesBeforeItStopsTheSandbox(t *testing.T) {
	paused := serving(pausedSandbox())
	unfit := &models.RebuildRefusedError{Reason: "keep path /home is not in the sandbox"}
	cases := map[string]struct {
		sb   models.Sandbox
		req  sandbox.RebuildRequest
		tune func(*sandbox.Config, layers)
		want string
	}{
		"no image":        {sb: serving(running()), req: sandbox.RebuildRequest{Keep: []string{"/home"}}, want: "names no image"},
		"a relative path": {sb: serving(running()), req: sandbox.RebuildRequest{Image: "debian:13", Keep: []string{"home"}}, want: "not absolute"},
		"a paused one":    {sb: paused, req: toDebian(), want: "rebuild takes a running or a stopped sandbox"},
		"an old provider": {sb: serving(running()), req: toDebian(), want: "rebuild", tune: func(_ *sandbox.Config, l layers) { l.provider.noRebuild = true }},
		"an unfit image":  {sb: serving(running()), req: toDebian(), want: unfit.Reason, tune: func(_ *sandbox.Config, l layers) { l.provider.checkRebuildErr = unfit }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := &recorder{}
			svc, l := rebuilding(t, r, tc.sb)
			if tc.tune != nil {
				tc.tune(nil, l)
			}

			_, err := svc.Rebuild(t.Context(), "web", tc.req)

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Rebuild = %v, want it to say %q", err, tc.want)
			}
			if slices.Contains(r.snapshot(), "provider.Stop") || l.repo.sb.State != tc.sb.State || l.repo.sb.Rebuild != nil {
				t.Errorf("the refusal left %+v", l.repo.sb)
			}
		})
	}
}

func TestRebuildRefusesASandboxWhoseOwnImageIsGone(t *testing.T) {
	r := &recorder{}
	svc, _ := newService(t, r, serving(running()), func(cfg *sandbox.Config) { cfg.Images = twoImages{r: r, gone: true} })

	_, err := svc.Rebuild(t.Context(), "web", toDebian())

	if _, ok := errors.AsType[*sandbox.RequestError](err); !ok || !strings.Contains(err.Error(), "shard pull") {
		t.Errorf("Rebuild = %v, want a refusal that names the pull", err)
	}
	if slices.Contains(r.snapshot(), "images.Pull") {
		t.Error("the refused rebuild pulled the new image")
	}
}

func TestRebuildHoldsTheNewImageDuringThePull(t *testing.T) {
	r := &recorder{}
	var held *models.Rebuild
	var l layers
	svc, l := newService(t, r, serving(running()), func(cfg *sandbox.Config) {
		cfg.Images = twoImages{r: r, onPull: func() { held = l.repo.sb.Rebuild }}
	})

	if _, err := svc.Rebuild(t.Context(), "web", toDebian()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if held == nil || held.Image != newRef || held.Phase != models.RebuildPreparing {
		t.Errorf("the journal read %+v during the pull, want it to name the new image", held)
	}
}

// A daemon that restarts under a rebuild finishes it one way or the other, whatever it had reached.
func TestADaemonStartFinishesACutRebuild(t *testing.T) {
	onNew := func(sb models.Sandbox) models.Sandbox {
		sb.Image, sb.Digest = newRef, newDigest

		return sb
	}
	cases := map[string]struct {
		sb      models.Sandbox
		journal models.Rebuild
		calls   []string
		state   models.State
		image   string
	}{
		"during the pull": {
			serving(running()), models.Rebuild{Phase: models.RebuildPreparing, Image: newRef},
			nil, models.StateRunning, oldRef,
		},
		"with the sandbox still up": {
			serving(running()), models.Rebuild{Phase: models.RebuildSwapping, Image: newRef, WasRunning: true},
			[]string{"provider.RollbackRebuild", "provider.Start"}, models.StateRunning, oldRef,
		},
		"between the layers": {
			serving(stopped()), models.Rebuild{Phase: models.RebuildSwapping, Image: newRef, WasRunning: true},
			[]string{"provider.RollbackRebuild", "provider.Start"}, models.StateRunning, oldRef,
		},
		"between the layers of a stopped one": {
			serving(byOperatorStopped()), models.Rebuild{Phase: models.RebuildSwapping, Image: newRef},
			[]string{"provider.RollbackRebuild"}, models.StateStopped, oldRef,
		},
		"before the old one started again": {
			serving(stopped()), models.Rebuild{Phase: models.RebuildStartOwed},
			[]string{"provider.Start"}, models.StateRunning, oldRef,
		},
		"before the old layer went": {
			onNew(serving(running())), models.Rebuild{Phase: models.RebuildSettling, Image: oldRef, Digest: fakeDigest},
			[]string{"provider.SettleRebuild"}, models.StateRunning, newRef,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := &recorder{}
			tc.sb.Rebuild = &tc.journal
			svc, l := rebuilding(t, r, tc.sb)
			quiet := func(string) {}

			if err := svc.ReconcileAll(t.Context(), []models.Sandbox{tc.sb}, quiet, runOnce); err != nil {
				t.Fatalf("ReconcileAll: %v", err)
			}
			if err := svc.Autostart(t.Context(), []models.Sandbox{l.repo.sb}, quiet); err != nil {
				t.Fatalf("Autostart: %v", err)
			}

			if got := substrateCalls(r); !slices.Equal(got, tc.calls) {
				t.Errorf("the substrate saw %v, want %v", got, tc.calls)
			}
			if got := l.repo.sb; got.State != tc.state || got.Image != tc.image || got.Rebuild != nil {
				t.Errorf("the record reads %+v, want it %s on %s with no journal", got, tc.state, tc.image)
			}
		})
	}
}

func byOperatorStopped() models.Sandbox {
	sb := stopped()
	sb.StoppedByOperator = true

	return sb
}

func TestAnOperatorStopCallsOffTheStartARollbackOwes(t *testing.T) {
	sb := serving(stopped())
	sb.Rebuild = &models.Rebuild{Phase: models.RebuildStartOwed}
	svc, l := rebuilding(t, &recorder{}, sb)

	if _, err := svc.Stop(t.Context(), "web", sandbox.StopRequest{}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if l.repo.sb.Rebuild != nil {
		t.Errorf("the journal reads %+v after the stop, want none", l.repo.sb.Rebuild)
	}
}

func TestRebuildRunsOnTheNewImageWhenTheOldLayerStays(t *testing.T) {
	r := &recorder{fail: []string{"provider.SettleRebuild#1"}}
	svc, l := rebuilding(t, r, serving(running()))

	if _, err := svc.Rebuild(t.Context(), "web", toDebian()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got := l.repo.sb.Rebuild; got == nil || got.Phase != models.RebuildSettling || got.Image != oldRef {
		t.Fatalf("the journal reads %+v, want it to hold the old image", got)
	}

	if err := svc.Autostart(t.Context(), []models.Sandbox{l.repo.sb}, func(string) {}); err != nil {
		t.Fatalf("Autostart: %v", err)
	}
	if l.repo.sb.Rebuild != nil {
		t.Error("the next daemon start left the journal")
	}
}

// unsynced fails the first n writes of a settling record after they land, as a failed directory sync does.
func unsynced(n int) func(models.Sandbox) error {
	return func(sb models.Sandbox) error {
		if n == 0 || sb.Rebuild == nil || sb.Rebuild.Phase != models.RebuildSettling {
			return nil
		}
		n--

		return errors.New("sync the record's folder: input/output error")
	}
}

func TestRebuildFinishesOnTheNewImageOnceItsRecordIsSynced(t *testing.T) {
	r := &recorder{}
	sb := serving(running())
	// With no process to start, nothing but the rebuild itself writes the record again.
	sb.Processes = nil
	svc, l := rebuilding(t, r, sb)
	l.repo.afterUpdate = unsynced(1)

	got, err := svc.Rebuild(t.Context(), "web", toDebian())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got.State != models.StateRunning || got.Image != newRef || got.Rebuild != nil {
		t.Errorf("the record reads %+v, want it running on the new image with no journal", got)
	}
	want := []string{"provider.CheckRebuild", "provider.Stop", "provider.Rebuild", "provider.Start", "provider.SettleRebuild"}
	if calls := substrateCalls(r); !slices.Equal(calls, want) {
		t.Errorf("the substrate saw %v, want %v", calls, want)
	}
}

func TestRebuildKeepsTheOldLayerWhileItsRecordIsNotSynced(t *testing.T) {
	r := &recorder{}
	svc, l := rebuilding(t, r, serving(running()))
	l.repo.afterUpdate = unsynced(-1)

	_, err := svc.Rebuild(t.Context(), "web", toDebian())
	if public, ok := sandbox.PublicText(err); !ok || !strings.Contains(public, "runs on "+newRef+", but the host could not sync its record") {
		t.Errorf("Rebuild = %v, want it to say the record is not synced", err)
	}

	// Neither a daemon start nor another rebuild may drop the layer before a write is synced.
	if err := svc.Autostart(t.Context(), []models.Sandbox{l.repo.sb}, func(string) {}); err == nil {
		t.Error("a daemon start settled an unsynced record")
	}
	if _, err := svc.Rebuild(t.Context(), "web", toDebian()); err == nil {
		t.Error("another rebuild started over an unsynced record")
	}
	want := []string{"provider.CheckRebuild", "provider.Stop", "provider.Rebuild", "provider.Start"}
	if calls := substrateCalls(r); !slices.Equal(calls, want) {
		t.Errorf("the substrate saw %v, want %v", calls, want)
	}
	if got := l.repo.sb; got.State != models.StateRunning || got.Image != newRef || got.Rebuild == nil || got.Rebuild.Phase != models.RebuildSettling {
		t.Fatalf("the record reads %+v, want it running on the new image with the old one held", got)
	}

	l.repo.afterUpdate = nil
	if err := svc.Autostart(t.Context(), []models.Sandbox{l.repo.sb}, func(string) {}); err != nil {
		t.Fatalf("Autostart: %v", err)
	}
	if calls := substrateCalls(r); !slices.Contains(calls, "provider.SettleRebuild") || l.repo.sb.Rebuild != nil {
		t.Errorf("the synced start left the journal %+v after %v", l.repo.sb.Rebuild, calls)
	}
}

func TestRebuildGoesBackWhenItsRecordIsNotWritten(t *testing.T) {
	r := &recorder{}
	svc, l := rebuilding(t, r, serving(running()))
	var before models.Sandbox
	l.repo.afterUpdate = func(sb models.Sandbox) error {
		if sb.Rebuild == nil || sb.Rebuild.Phase != models.RebuildSettling {
			before = sb

			return nil
		}
		l.repo.sb = before

		return errors.New("no space left on device")
	}

	if _, err := svc.Rebuild(t.Context(), "web", toDebian()); err == nil {
		t.Fatal("the rebuild answered no error")
	}
	if got := l.repo.sb; got.State != models.StateRunning || got.Image != oldRef || got.Rebuild != nil {
		t.Errorf("the record reads %+v, want it running on the old image with no journal", got)
	}
	if calls := substrateCalls(r); !slices.Contains(calls, "provider.RollbackRebuild") || slices.Contains(calls, "provider.SettleRebuild") {
		t.Errorf("the substrate saw %v, want a rollback and no settle", calls)
	}
}

// A client that goes away leaves the sandbox on one image or the other, never between them.
func TestRebuildWhoseClientGoesAway(t *testing.T) {
	for name, sb := range map[string]models.Sandbox{"running": serving(running()), "stopped": serving(byOperatorStopped())} {
		t.Run(name+" during the pull", func(t *testing.T) {
			r := &recorder{}
			ctx, hangUp := context.WithCancel(t.Context())
			svc, l := newService(t, r, sb, func(cfg *sandbox.Config) { cfg.Images = leavingImages{twoImages{r: r}, hangUp} })

			if _, err := svc.Rebuild(ctx, "web", toDebian()); !errors.Is(err, context.Canceled) {
				t.Errorf("Rebuild = %v, want the cancelled pull", err)
			}
			if got := l.repo.sb; got.State != sb.State || got.Image != oldRef || got.Rebuild != nil || got.StoppedByOperator != sb.StoppedByOperator {
				t.Errorf("the record reads %+v, want it untouched", got)
			}
			if calls := substrateCalls(r); len(calls) != 0 {
				t.Errorf("the substrate saw %v, want nothing", calls)
			}
		})
		t.Run(name+" during the swap", func(t *testing.T) {
			ctx, hangUp := context.WithCancel(t.Context())
			svc, l := rebuilding(t, &recorder{}, sb)
			l.provider.onRebuild = hangUp

			if _, err := svc.Rebuild(ctx, "web", toDebian()); err != nil {
				t.Errorf("Rebuild: %v", err)
			}
			if got := l.repo.sb; got.State != models.StateRunning || got.Image != newRef || got.Rebuild != nil {
				t.Errorf("the record reads %+v, want it running on the new image", got)
			}
		})
	}
}

// leavingImages is a pull whose client hangs up halfway.
type leavingImages struct {
	twoImages

	hangUp func()
}

func (f leavingImages) Pull(ctx context.Context, _ string) (image.Image, error) {
	f.hangUp()
	<-ctx.Done()

	return image.Image{}, ctx.Err()
}
