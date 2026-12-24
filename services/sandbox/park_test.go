package sandbox_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// releasing is a provider that lets go of the host on ReleaseHost, as sysbox, runc and gVisor do.
type releasing struct {
	*fakeProvider
	released []string
}

func (p *releasing) ReleaseHost(_ context.Context, id string) error {
	p.released = append(p.released, id)

	return nil
}

// parking is a service over a running supervised sandbox whose provider releases, and the record the park writes.
func parking(t *testing.T, r *recorder, sb models.Sandbox) (*sandbox.Service, layers, *releasing) {
	t.Helper()

	var p *releasing
	svc, l := newService(t, r, sb, func(cfg *sandbox.Config) {
		p = &releasing{fakeProvider: cfg.Provider.(*fakeProvider)}
		cfg.Provider = p
	})
	l.repo.left = []models.Sandbox{sb}

	return svc, l, p
}

func TestParkStopsARunningSandboxAndLeavesItOwedAStart(t *testing.T) {
	svc, l, p := parking(t, &recorder{}, supervised())
	guestOf(l, supervised())
	var lines []string

	got, err := svc.Park(t.Context(), func(line string) { lines = append(lines, line) })
	if err != nil {
		t.Fatalf("park: %v", err)
	}

	if got != (sandbox.ParkResult{Parked: 1}) {
		t.Errorf("park counted %+v, want one parked", got)
	}
	if l.provider.grace != 5*time.Second {
		t.Errorf("the stop gave the guest %s, want 5 s before the KILL", l.provider.grace)
	}
	if len(p.released) != 1 || p.released[0] != "sandbox1" {
		t.Errorf("the park released %v, want sandbox1", p.released)
	}
	sb := l.repo.sb
	if sb.State != models.StateStopped || sb.StoppedReason != sandbox.HostShutdownReason {
		t.Errorf("the record says %s for %q, want stopped for %q", sb.State, sb.StoppedReason, sandbox.HostShutdownReason)
	}
	// A daemon from before the park reads these two alone, so neither may be set, or a rollback leaves the sandbox down.
	if sb.StoppedByOperator {
		t.Error("the park marked the stop as an operator's, which keeps unless-stopped processes down after the reboot")
	}
	for _, proc := range sb.Processes {
		if proc.Killed {
			t.Errorf("the park marked %s killed, which keeps it down after the reboot", proc.Name)
		}
	}
	if !sandbox.Owed(sb) {
		t.Error("the daemon start after the reboot owes the parked sandbox nothing, want its start")
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "park: 1 parked, 0 stuck, 0 skipped, in ") {
		t.Errorf("the park logged %q, want one line with its counts", lines)
	}
}

func TestParkSkipsASandboxThatRunsNothing(t *testing.T) {
	for _, sb := range []models.Sandbox{stopped(), pausedSandbox(), {ID: "sandbox1", State: models.StatePending}} {
		r := &recorder{}
		svc, _, p := parking(t, r, sb)

		got, err := svc.Park(t.Context(), func(string) {})
		if err != nil {
			t.Fatalf("park a %s sandbox: %v", sb.State, err)
		}

		if got != (sandbox.ParkResult{Skipped: 1}) || len(p.released) != 0 || slices.Contains(r.snapshot(), "provider.Stop") {
			t.Errorf("park of a %s sandbox counted %+v and released %v, want it skipped untouched", sb.State, got, p.released)
		}
	}
}

func TestParkCountsASandboxThatWouldNotStopAsStuck(t *testing.T) {
	svc, l, p := parking(t, &recorder{fail: []string{"provider.Stop"}}, supervised())
	var lines []string

	got, err := svc.Park(t.Context(), func(line string) { lines = append(lines, line) })

	if err == nil || got != (sandbox.ParkResult{Stuck: 1}) {
		t.Errorf("park answered %+v, %v, want one stuck and its error", got, err)
	}
	if l.repo.sb.State != models.StateRunning || len(p.released) != 0 {
		t.Errorf("the stuck sandbox reads %s and was released %v, want it still running and held", l.repo.sb.State, p.released)
	}
	// The shutdown unit sees only the counts, so the daemon log is where the stuck one is named.
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "park: park sandbox sandbox1: ") {
		t.Errorf("the park logged %q, want the stuck sandbox named, then the counts", lines)
	}
}

func TestAParkedDaemonRefusesEveryStart(t *testing.T) {
	svc, _, _ := parking(t, &recorder{}, stopped())
	if _, err := svc.Park(t.Context(), func(string) {}); err != nil {
		t.Fatalf("park: %v", err)
	}

	var parked *sandbox.ParkedError
	if _, err := svc.Start(t.Context(), "sandbox1"); !errors.As(err, &parked) {
		t.Errorf("start answered %v, want the park's refusal", err)
	}
	if _, err := svc.Create(t.Context(), sandbox.CreateRequest{Image: "alpine:3.20"}); !errors.As(err, &parked) {
		t.Errorf("create answered %v, want the park's refusal", err)
	}
	if _, err := svc.Resume(t.Context(), "sandbox1"); !errors.As(err, &parked) {
		t.Errorf("resume answered %v, want the park's refusal", err)
	}
	if _, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{}); !errors.As(err, &parked) {
		t.Errorf("fork answered %v, want the park's refusal", err)
	}
	owed := withProcesses(stopped(), proc("web", models.RestartAlways))
	if err := svc.Autostart(t.Context(), []models.Sandbox{owed}, func(string) {}); !errors.As(err, &parked) {
		t.Errorf("autostart answered %v, want the park's refusal", err)
	}
}
