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
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// releasing is a provider that lets go of the host on ReleaseHost, as sysbox, runc and gVisor do.
type releasing struct {
	*fakeProvider
	released []string
	// hang, when set, holds every Stop until it is closed, whatever the context says, as a wedged runtime call does.
	hang chan struct{}
}

func (p *releasing) Stop(ctx context.Context, id string, grace time.Duration) error {
	if p.hang != nil {
		<-p.hang
	}

	return p.fakeProvider.Stop(ctx, id, grace)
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

	// A stuck sandbox is counted and named, and is no error of the sweep, which reached every sandbox.
	if err != nil || got != (sandbox.ParkResult{Stuck: 1}) {
		t.Errorf("park answered %+v, %v, want one stuck and no error", got, err)
	}
	if l.repo.sb.State != models.StateRunning || len(p.released) != 0 {
		t.Errorf("the stuck sandbox reads %s and was released %v, want it still running and held", l.repo.sb.State, p.released)
	}
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "park: park sandbox sandbox1: ") {
		t.Errorf("the park logged %q, want the stuck sandbox named, then the counts", lines)
	}
}

// One broken record must not cost every other sandbox its park.
func TestParkParksTheReadableRecordsAndCountsAnUnreadableOneStuck(t *testing.T) {
	svc, l, _ := parking(t, &recorder{}, supervised())
	guestOf(l, supervised())
	l.repo.listErr = &sandboxstate.UnreadableError{ID: "broken", Err: errors.New("unexpected end of JSON input")}
	var lines []string

	got, err := svc.Park(t.Context(), func(line string) { lines = append(lines, line) })

	if err != nil || got != (sandbox.ParkResult{Parked: 1, Stuck: 1}) {
		t.Errorf("park answered %+v, %v, want sandbox1 parked and broken stuck", got, err)
	}
	if !slices.Contains(lines, "park: sandbox broken cannot be read, so it is not parked") {
		t.Errorf("the park logged %q, want the unreadable record named once", lines)
	}
}

// A list that fails after an earlier pass parked some leaves the sweep incomplete, which the error says.
func TestParkFailsWhenALaterListFails(t *testing.T) {
	svc, l, _ := parking(t, &recorder{}, supervised())
	guestOf(l, supervised())
	l.repo.listFailsFrom = 2

	got, err := svc.Park(t.Context(), func(string) {})

	if err == nil || got != (sandbox.ParkResult{Parked: 1}) {
		t.Errorf("park answered %+v, %v, want sandbox1 parked and the second list's error", got, err)
	}
}

// An unresponsive sandbox still has a live guest, so the park stops it like a running one.
func TestParkStopsAnUnresponsiveSandbox(t *testing.T) {
	sb := supervised()
	sb.State = models.StateUnresponsive
	svc, l, _ := parking(t, &recorder{}, sb)
	guestOf(l, sb)

	got, err := svc.Park(t.Context(), func(string) {})

	if err != nil || got != (sandbox.ParkResult{Parked: 1}) || !l.provider.stopped {
		t.Errorf("park answered %+v, %v with the provider stopped %t, want it stopped and parked", got, err, l.provider.stopped)
	}
}

// A start the gate let in before the park finishes first, and the park then parks what it brought up.
func TestParkWaitsForAStartUnderWayAndParksIt(t *testing.T) {
	owed := withProcesses(stopped(), proc("web", models.RestartAlways))
	svc, l, _ := parking(t, &recorder{}, owed)
	gate := make(chan struct{})
	l.provider.gate, l.provider.entered = gate, make(chan struct{})
	entered := l.provider.entered
	// The park lists only once the start is done, so the list answers the record the start left.
	l.repo.left = []models.Sandbox{owed}
	started := make(chan error, 1)
	go func() {
		_, err := svc.Start(t.Context(), "sandbox1")
		started <- err
	}()
	<-entered

	parkedAt := make(chan sandbox.ParkResult, 1)
	go func() {
		got, _ := svc.Park(t.Context(), func(string) {})
		parkedAt <- got
	}()
	select {
	case got := <-parkedAt:
		t.Fatalf("the park answered %+v while a start was under way, want it to wait", got)
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)

	if err := <-started; err != nil {
		t.Fatalf("the start the gate let in: %v", err)
	}
	if got := <-parkedAt; got != (sandbox.ParkResult{Parked: 1}) {
		t.Errorf("park answered %+v, want the sandbox the start brought up parked", got)
	}
}

// A start that outlasts the drain is counted stuck, so the park keeps the rest of its budget for the others.
func TestParkCountsAStartThatOutlastsTheDrainAsStuck(t *testing.T) {
	owed := withProcesses(stopped(), proc("web", models.RestartAlways))
	svc, l, _ := parking(t, &recorder{}, owed)
	gate := make(chan struct{})
	l.provider.gate, l.provider.entered = gate, make(chan struct{})
	entered := l.provider.entered
	started := make(chan error, 1)
	go func() {
		_, err := svc.Start(t.Context(), "sandbox1")
		started <- err
	}()
	<-entered
	svc.SetParkBudget(300 * time.Millisecond)
	var lines []string

	got, err := svc.Park(t.Context(), func(line string) { lines = append(lines, line) })
	close(gate)
	<-started

	if err != nil || got != (sandbox.ParkResult{Stuck: 1}) {
		t.Errorf("park answered %+v, %v, want the start under way stuck and nothing else touched", got, err)
	}
	if len(lines) == 0 || lines[0] != `park: a bring-up of sandbox "sandbox1" is still under way, so the reboot may cut it` {
		t.Errorf("the park logged %q, want the start under way named first", lines)
	}
}

// Every path that brings a runtime up meets the one gate after a park.
func TestAParkedDaemonRefusesEveryStart(t *testing.T) {
	owed := withProcesses(stopped(), proc("web", models.RestartAlways))
	paths := []struct {
		name string
		sb   models.Sandbox
		run  func(svc *sandbox.Service) error
	}{
		{"start", stopped(), func(svc *sandbox.Service) error { _, err := svc.Start(t.Context(), "sandbox1"); return err }},
		{"create", models.Sandbox{}, func(svc *sandbox.Service) error {
			_, err := svc.Create(t.Context(), sandbox.CreateRequest{Image: "alpine:3.20"})
			return err
		}},
		{"prepare, the daemon's create of an uncached image", models.Sandbox{}, func(svc *sandbox.Service) error {
			_, err := svc.Prepare(t.Context(), sandbox.CreateRequest{Image: "alpine:3.20"})
			return err
		}},
		{"resume", pausedSandbox(), func(svc *sandbox.Service) error { _, err := svc.Resume(t.Context(), "sandbox1"); return err }},
		{"fork", forkSource(), func(svc *sandbox.Service) error {
			_, err := svc.Fork(t.Context(), "sandbox1", sandbox.CopyRequest{})
			return err
		}},
		{"autostart", owed, func(svc *sandbox.Service) error {
			return svc.Autostart(t.Context(), []models.Sandbox{owed}, func(string) {})
		}},
		{"autostart, one sandbox", owed, func(svc *sandbox.Service) error {
			return svc.AutostartOne(t.Context(), "sandbox1")
		}},
	}
	for _, path := range paths {
		svc, l, _ := parking(t, &recorder{}, path.sb)
		l.repo.left = nil
		if _, err := svc.Park(t.Context(), func(string) {}); err != nil {
			t.Fatalf("%s: park: %v", path.name, err)
		}

		var parked *sandbox.ParkedError
		if err := path.run(svc); !errors.As(err, &parked) {
			t.Errorf("%s answered %v, want the park's refusal", path.name, err)
		}
		if l.provider.started {
			t.Errorf("%s started the runtime after the park", path.name)
		}
	}
}

// A create the daemon prepared before the park meets the gate in Complete, after its pull, and builds nothing.
func TestACreatePreparedBeforeTheParkIsRefusedAtItsStart(t *testing.T) {
	svc, l, _ := parking(t, &recorder{}, models.Sandbox{})
	req := sandbox.CreateRequest{Image: "alpine:3.20"}
	sb, err := svc.Prepare(t.Context(), req)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	l.repo.left = []models.Sandbox{sb}

	got, err := svc.Park(t.Context(), func(string) {})
	if err != nil || got != (sandbox.ParkResult{Skipped: 1}) {
		t.Fatalf("park answered %+v, %v, want the pending sandbox skipped", got, err)
	}

	var parked *sandbox.ParkedError
	if err := svc.Complete(t.Context(), sb.ID, req); !errors.As(err, &parked) {
		t.Errorf("complete answered %v, want the park's refusal", err)
	}
	if l.provider.started || slices.Contains(l.net.r.snapshot(), "net.Allocate") {
		t.Errorf("the refused create brought up a runtime or a network: %v", l.net.r.snapshot())
	}
}

// A runtime call that ignores the deadline must not hold the shutdown: the park answers by its budget, the sandbox stuck.
func TestParkAnswersByItsBudgetWhenAStopIgnoresIt(t *testing.T) {
	svc, l, p := parking(t, &recorder{}, supervised())
	guestOf(l, supervised())
	p.hang = make(chan struct{})
	defer close(p.hang)
	svc.SetParkBudget(300 * time.Millisecond)
	began := time.Now()

	got, err := svc.Park(t.Context(), func(string) {})

	if took := time.Since(began); took > 300*time.Millisecond+2*time.Second {
		t.Errorf("the park took %s, want its budget and the one second overrun at most", took)
	}
	// The sweep reached every sandbox, so the unit gets the counts, and the stuck one fails it.
	if got != (sandbox.ParkResult{Stuck: 1}) || err != nil {
		t.Errorf("park answered %+v, %v, want the hung sandbox stuck and no error", got, err)
	}
}

// A caller gone before the first list reached no sandbox, which is a failed sweep, not a clean one.
func TestParkFailsWhenItsCallerWentBeforeAnyList(t *testing.T) {
	svc, _, _ := parking(t, &recorder{}, supervised())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if got, err := svc.Park(ctx, func(string) {}); err == nil || got != (sandbox.ParkResult{}) {
		t.Errorf("park answered %+v, %v, want nothing parked and the context's error", got, err)
	}
}

// A start whose runtime came up but whose status read failed leaves a stopped record over a live guest; the park asks the runtime.
func TestParkStopsAGuestAFailedStartLeftRunning(t *testing.T) {
	svc, l, _ := parking(t, &recorder{fail: []string{"provider.Status#1"}}, stopped())
	if _, err := svc.Start(t.Context(), "sandbox1"); err == nil {
		t.Fatal("the start answered nil, want its failed status read")
	}
	if l.repo.sb.State != models.StateStopped {
		t.Fatalf("the record reads %s, want stopped over the guest that runs", l.repo.sb.State)
	}

	got, err := svc.Park(t.Context(), func(string) {})

	if err != nil || got != (sandbox.ParkResult{Parked: 1}) || !l.provider.stopped {
		t.Errorf("park answered %+v, %v with the guest stopped %t, want it found and parked", got, err, l.provider.stopped)
	}
}

// List nests its joins one record at a time, so every unreadable record is counted, not only the outer pair.
func TestParkCountsEveryUnreadableRecordInANestedJoin(t *testing.T) {
	svc, l, _ := parking(t, &recorder{}, supervised())
	guestOf(l, supervised())
	bad := func(id string) error {
		return &sandboxstate.UnreadableError{ID: id, Err: errors.New("unexpected end of JSON input")}
	}
	l.repo.listErr = errors.Join(errors.Join(bad("a"), bad("b")), bad("c"))

	got, err := svc.Park(t.Context(), func(string) {})

	if err != nil || got != (sandbox.ParkResult{Parked: 1, Stuck: 3}) {
		t.Errorf("park answered %+v, %v, want sandbox1 parked and a, b and c stuck", got, err)
	}
}

// A create that fails after building its runtime holds the gate until the teardown has let go of it.
func TestParkWaitsForAFailedCreateToTearDown(t *testing.T) {
	svc, l, _ := parking(t, &recorder{}, models.Sandbox{})
	req := sandbox.CreateRequest{Image: "alpine:3.20"}
	sb, err := svc.Prepare(t.Context(), req)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	l.repo.left = []models.Sandbox{sb}
	l.provider.startErr = errors.New("the guest never booted")
	removing, release := make(chan struct{}), make(chan struct{})
	l.provider.onRemove = func() {
		close(removing)
		<-release
	}
	completed := make(chan error, 1)
	go func() { completed <- svc.Complete(t.Context(), sb.ID, req) }()
	<-removing

	parkedAt := make(chan sandbox.ParkResult, 1)
	go func() {
		got, _ := svc.Park(t.Context(), func(string) {})
		parkedAt <- got
	}()
	select {
	case got := <-parkedAt:
		t.Fatalf("the park answered %+v while the teardown still held the runtime, want it to wait", got)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)

	if err := <-completed; err == nil {
		t.Error("the create answered nil, want its failed start")
	}
	<-parkedAt
	if !l.provider.removed {
		t.Error("the park answered before the runtime was removed")
	}
}
