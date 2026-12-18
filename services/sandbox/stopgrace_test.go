package sandbox_test

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// The tags spell the bound as 900 for the API schema, and this holds them to the one constant.
func TestTheGraceBoundInSecondsIsFifteenMinutes(t *testing.T) {
	if sandbox.MaxStopGraceSeconds != 900 || time.Duration(sandbox.MaxStopGraceSeconds)*time.Second != models.MaxStopGrace {
		t.Errorf("MaxStopGraceSeconds is %d, want 900, which the minimum and maximum tags spell", sandbox.MaxStopGraceSeconds)
	}
}

func TestCreateRecordsTheStopGraceItNamed(t *testing.T) {
	for _, seconds := range []*int{nil, new(0), new(600)} {
		svc, _ := newService(t, &recorder{}, models.Sandbox{})
		req := alpine()
		req.StopGraceSeconds = seconds

		sb, err := svc.Create(t.Context(), req)
		if err != nil {
			t.Fatalf("create: %v", err)
		}

		got := sb.StopGraceSeconds
		if (got == nil) != (seconds == nil) || (got != nil && *got != *seconds) {
			t.Errorf("create with %v recorded %v, want the same, so a record says whether create named one", seconds, got)
		}
	}
}

// A grace past the bound would pin every client's stop for longer than any of them waits, so create refuses it before any pull.
func TestCreateRefusesAStopGraceOutsideTheBound(t *testing.T) {
	for _, seconds := range []int{-1, 901} {
		r := &recorder{}
		svc, _ := newService(t, r, models.Sandbox{})
		req := alpine()
		req.StopGraceSeconds = new(seconds)

		_, err := svc.Create(t.Context(), req)
		var refused *sandbox.RequestError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "stop_grace_seconds is "+strconv.Itoa(seconds)) || !strings.Contains(err.Error(), "0 to 900 seconds") {
			t.Errorf("create with stop_grace_seconds %d = %v, want a request error naming the field and the bound", seconds, err)
		}
		if slices.Contains(r.calls, "repo.Create") || slices.Contains(r.calls, "image.Pull") {
			t.Errorf("a refused grace still ran %v", r.calls)
		}
	}
}

func TestStopGivesTheProviderTheSandboxGrace(t *testing.T) {
	sb := running()
	sb.StopGraceSeconds = new(120)
	svc, l := newService(t, &recorder{}, sb)

	if _, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if l.provider.grace != 2*time.Minute {
		t.Errorf("the provider got the grace %s, want the 2m the sandbox was created with", l.provider.grace)
	}
}

// One stop may name its own grace, even 0, which wins over the sandbox's for that stop alone.
func TestStopGivesTheProviderTheGraceItNamed(t *testing.T) {
	for _, seconds := range []int{0, 900} {
		sb := running()
		sb.StopGraceSeconds = new(120)
		svc, l := newService(t, &recorder{}, sb)

		if _, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{GraceSeconds: new(seconds)}); err != nil {
			t.Fatalf("stop: %v", err)
		}

		if want := time.Duration(seconds) * time.Second; l.provider.grace != want {
			t.Errorf("the provider got the grace %s, want the %s the stop named", l.provider.grace, want)
		}
		if got := l.repo.sb.StopGraceSeconds; got == nil || *got != 120 {
			t.Errorf("the record's grace is %v after the stop, want the sandbox's 120 kept", got)
		}
	}
}

func TestStopRefusesAGraceOutsideTheBoundBeforeTheSubstrate(t *testing.T) {
	for _, seconds := range []int{-1, 901} {
		r := &recorder{}
		svc, _ := newService(t, r, running())

		_, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{GraceSeconds: new(seconds)})
		var refused *sandbox.RequestError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "grace_seconds is "+strconv.Itoa(seconds)) {
			t.Errorf("stop with grace_seconds %d = %v, want a request error naming the field", seconds, err)
		}
		if slices.Contains(r.calls, "provider.Stop") {
			t.Errorf("a refused grace still reached the substrate: %v", r.calls)
		}
	}
}

func TestRemoveForceStopsWithTheSandboxGrace(t *testing.T) {
	sb := running()
	sb.StopGraceSeconds = new(5)
	svc, l := newService(t, &recorder{}, sb)

	if err := svc.Remove(t.Context(), "sandbox1", true); err != nil {
		t.Fatalf("rm --force: %v", err)
	}

	if !l.provider.stopped || l.provider.grace != 5*time.Second {
		t.Errorf("rm --force stopped=%v with the grace %s, want the sandbox's 5s", l.provider.stopped, l.provider.grace)
	}
}

func TestKillGivesTheProcessTheSandboxGrace(t *testing.T) {
	for force, grace := range map[bool]string{false: "web:1m0s", true: "web:0s"} {
		svc, l := killable(t, &recorder{})
		l.repo.sb.StopGraceSeconds = new(60)

		if _, err := svc.Kill(t.Context(), "sandbox1", "web", force); err != nil {
			t.Fatalf("kill: %v", err)
		}

		if !slices.Equal(l.provider.killed, []string{grace}) {
			t.Errorf("force %t stopped %v, want %s", force, l.provider.killed, grace)
		}
	}
}

// A paused sandbox runs nothing a grace could reach, so a stop ends it at once: stopped, its checkpoint gone, and no error.
func TestStopOfAPausedSandboxEndsItWhateverTheGrace(t *testing.T) {
	paused := pausedSandbox()
	paused.StopGraceSeconds = new(600)
	svc, l := newService(t, &recorder{}, paused)
	l.provider.status = models.Status{}

	sb, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{GraceSeconds: new(900)})
	if err != nil {
		t.Fatalf("stop of a paused sandbox: %v", err)
	}

	if sb.State != models.StateStopped || sb.Checkpoint != "" || !l.provider.stopped {
		t.Errorf("the record is %s with checkpoint %q and the provider stopped=%v, want stopped, none, and the stop", sb.State, sb.Checkpoint, l.provider.stopped)
	}
}
