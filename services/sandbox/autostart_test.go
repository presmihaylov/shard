package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// withProcesses is sb running the given processes, each stopped when sb is.
func withProcesses(sb models.Sandbox, procs ...models.Process) models.Sandbox {
	sb.Processes = procs
	for i := range sb.Processes {
		if sb.State != models.StateRunning {
			sb.Processes[i].Status.State = models.ProcessStopped
		}
	}

	return sb
}

func TestOwedNamesASandboxADaemonStartHasWorkIn(t *testing.T) {
	byOperator := withProcesses(stopped(), proc("web", models.RestartUnlessStopped))
	byOperator.StoppedByOperator = true
	paused := withProcesses(pausedSandbox(), proc("web", models.RestartAlways))
	created := withProcesses(models.Sandbox{ID: "sandbox1", State: models.StateCreated}, proc("web", models.RestartAlways))

	cases := map[string]struct {
		sb   models.Sandbox
		want bool
	}{
		"stopped under always":                     {withProcesses(stopped(), proc("web", models.RestartAlways)), true},
		"stopped by the host under unless-stopped": {withProcesses(stopped(), proc("web", models.RestartUnlessStopped)), true},
		"stopped by the operator":                  {byOperator, false},
		"running under unless-stopped":             {withProcesses(running(), proc("web", models.RestartUnlessStopped)), true},
		"stopped under on-failure and no":          {withProcesses(stopped(), proc("api", models.RestartOnFailure), proc("job", models.RestartNo)), false},
		"paused":                                   {paused, false},
		"created":                                  {created, false},
	}
	for name, c := range cases {
		if got := sandbox.Owed(c.sb); got != c.want {
			t.Errorf("%s: owed %t, want %t", name, got, c.want)
		}
	}
}

func TestAutostartStartsAStoppedSandboxAndWhatItOwes(t *testing.T) {
	sb := withProcesses(stopped(), proc("web", models.RestartAlways), proc("job", models.RestartNo))
	r := &recorder{}
	svc, l := newService(t, r, sb)
	var reports []string

	if err := svc.Autostart(t.Context(), []models.Sandbox{sb}, func(line string) { reports = append(reports, line) }); err != nil {
		t.Fatalf("autostart: %v", err)
	}

	if len(keep(r.calls, "provider.Start")) != 1 || l.repo.sb.State != models.StateRunning {
		t.Errorf("the autostart left the sandbox %s after %v, want it started once", l.repo.sb.State, r.calls)
	}
	if got := specNames(l.provider.specs); !slices.Equal(got, []string{"web"}) {
		t.Errorf("the autostart ran %v, want web alone", got)
	}
	if len(reports) != 2 || !strings.Contains(reports[0], "started as the daemon came up") ||
		!strings.Contains(reports[1], "autostart: 1 sandboxes owed a start, 0 failed, 0 not reached") {
		t.Errorf("the autostart reported %v, want one line on the start and one summary", reports)
	}
}

func TestAutostartLeavesASandboxTheOperatorStopped(t *testing.T) {
	sb := withProcesses(stopped(), proc("web", models.RestartUnlessStopped))
	sb.StoppedByOperator = true
	r := &recorder{}
	svc, _ := newService(t, r, sb)

	if err := svc.Autostart(t.Context(), []models.Sandbox{sb}, func(string) {}); err != nil {
		t.Fatalf("autostart: %v", err)
	}
	if got := keep(r.calls, "provider.Start", "provider.StartProcess"); len(got) != 0 {
		t.Errorf("the autostart made %v, want nothing", got)
	}
}

// The guest starts again what it knows, so only a run the daemon died before handing over is started here.
func TestAutostartHandsARunningSandboxOnlyWhatItsGuestLacks(t *testing.T) {
	sb := withProcesses(running(), proc("web", models.RestartAlways), proc("api", models.RestartAlways))
	r := &recorder{}
	svc, l := newService(t, r, sb)
	l.provider.report(models.ProcessReport{Name: "web", ProcessStatus: models.ProcessStatus{State: models.ProcessRestarting}})

	if err := svc.Autostart(t.Context(), []models.Sandbox{sb}, func(string) {}); err != nil {
		t.Fatalf("autostart: %v", err)
	}

	if got := specNames(l.provider.specs); !slices.Equal(got, []string{"api"}) {
		t.Errorf("the autostart ran %v, want api alone", got)
	}
	if len(keep(r.calls, "provider.Start")) != 0 {
		t.Errorf("the autostart started a running sandbox: %v", r.calls)
	}
}

// A kill ends the guest's entry, and only the policy then decides: always comes back, unless-stopped stays down.
func TestAutostartBringsBackAKilledAlwaysProcessInARunningSandbox(t *testing.T) {
	web, keeper := killed(proc("web", models.RestartAlways)), killed(proc("keeper", models.RestartUnlessStopped))
	sb := withProcesses(running(), web, keeper)
	svc, l := newService(t, &recorder{}, sb)
	l.provider.report(models.ProcessReport{Name: "web", ProcessStatus: web.Status})
	l.provider.report(models.ProcessReport{Name: "keeper", ProcessStatus: keeper.Status})

	if err := svc.Autostart(t.Context(), []models.Sandbox{sb}, func(string) {}); err != nil {
		t.Fatalf("autostart: %v", err)
	}
	if got := specNames(l.provider.specs); !slices.Equal(got, []string{"web"}) {
		t.Errorf("the autostart ran %v, want web alone", got)
	}
}

// Guest root can break the table, and a start of every name then would run a second copy of what still runs.
func TestAutostartStartsNothingInASandboxWhoseTableIsBroken(t *testing.T) {
	sb := withProcesses(running(), proc("web", models.RestartAlways))
	svc, l := newService(t, &recorder{}, sb)
	l.provider.tableErr = fmt.Errorf("fd 0 of PID 1 is not a regular file: %w", models.ErrExitChannelReplaced)

	err := svc.Autostart(t.Context(), []models.Sandbox{sb}, func(string) {})

	if err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Errorf("autostart returned %v, want the broken table named", err)
	}
	if len(l.provider.specs) != 0 {
		t.Errorf("the autostart ran %+v under a broken table", l.provider.specs)
	}
}

// killed is p as shard kill leaves it.
func killed(p models.Process) models.Process {
	p.Killed = true
	p.Status.State = models.ProcessKilled

	return p
}

func specNames(specs []models.ProcessSpec) []string {
	var out []string
	for _, spec := range specs {
		out = append(out, spec.Name)
	}

	return out
}

// owedFleet is n stopped sandboxes a daemon start owes, sandbox0 to sandbox<n-1>.
func owedFleet(n int) []models.Sandbox {
	fleet := make([]models.Sandbox, n)
	for i := range fleet {
		fleet[i] = withProcesses(stopped(), proc("web", models.RestartAlways))
		fleet[i].ID, fleet[i].Name = fmt.Sprintf("sandbox%d", i), ""
	}

	return fleet
}

// workers is a service whose daemon start brings back n sandboxes at once, with tune applied after.
func workers(t *testing.T, n int, tune ...func(*sandbox.Config)) *sandbox.Service {
	svc, _ := newService(t, &recorder{}, stopped(), append([]func(*sandbox.Config){func(cfg *sandbox.Config) { cfg.AutostartWorkers = n }}, tune...)...)

	return svc
}

func TestAutostartStartsNoMoreThanItsWorkersAtOnce(t *testing.T) {
	svc := workers(t, 4)
	entered, release := make(chan string, 20), make(chan struct{})
	var mu sync.Mutex
	active, peak := 0, 0
	one := func(_ context.Context, id string, _ func(string)) error {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		entered <- id
		<-release
		mu.Lock()
		active--
		mu.Unlock()

		return nil
	}

	done := make(chan error)
	go func() { done <- svc.AutostartEach(t.Context(), owedFleet(20), func(string) {}, one) }()
	for range 4 {
		<-entered
	}
	select {
	case id := <-entered:
		t.Fatalf("%s started while four were under way, want four at a time", id)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("autostart: %v", err)
	}
	if got := len(entered) + 4; got != 20 || peak != 4 {
		t.Errorf("the autostart started %d sandboxes with at most %d at once, want 20 with 4", got, peak)
	}
}

func TestAutostartGoesOnPastASandboxThatFails(t *testing.T) {
	svc := workers(t, 3)
	var mu sync.Mutex
	var started []string
	var reports []string
	one := func(_ context.Context, id string, _ func(string)) error {
		mu.Lock()
		started = append(started, id)
		mu.Unlock()
		if id == "sandbox2" {
			return errors.New("the runtime refused it")
		}

		return nil
	}

	err := svc.AutostartEach(t.Context(), owedFleet(8), func(line string) { reports = append(reports, line) }, one)

	if err == nil || !strings.Contains(err.Error(), "sandbox sandbox2: the runtime refused it") {
		t.Errorf("autostart returned %v, want the failed sandbox named", err)
	}
	if len(started) != 8 {
		t.Errorf("the autostart started %v, want all 8 past the one that failed", started)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "8 sandboxes owed a start, 1 failed, 0 not reached") {
		t.Errorf("the autostart reported %v, want one summary naming the failure", reports)
	}
}

// A start that hangs holds one worker, and the rest of the fleet still comes back past it.
func TestAutostartBringsBackTheRestPastASandboxThatHangs(t *testing.T) {
	svc := workers(t, 2)
	hung := make(chan struct{})
	var mu sync.Mutex
	done := map[string]bool{}
	one := func(ctx context.Context, id string, _ func(string)) error {
		if id == "sandbox0" {
			<-hung

			return errors.New("the runtime never answered")
		}
		mu.Lock()
		done[id] = true
		left := 9 - len(done)
		mu.Unlock()
		if left == 0 {
			close(hung)
		}

		return nil
	}

	err := svc.AutostartEach(t.Context(), owedFleet(10), func(string) {}, one)

	if len(done) != 9 {
		t.Errorf("the autostart brought back %d sandboxes past the one that hung, want 9", len(done))
	}
	if err == nil || !strings.Contains(err.Error(), "sandbox sandbox0: the runtime never answered") {
		t.Errorf("autostart returned %v, want the hung sandbox named", err)
	}
}

// A daemon stopping mid-way lets the starts under way finish, since a cut one can strand half a container, and hands out no more.
func TestAutostartFinishesTheStartsUnderWayAndHandsOutNoMoreOnceTheDaemonStops(t *testing.T) {
	svc := workers(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	var started []string
	var reports []string
	one := func(startCtx context.Context, id string, _ func(string)) error {
		mu.Lock()
		started = append(started, id)
		if len(started) == 2 {
			cancel()
		}
		mu.Unlock()
		<-ctx.Done()
		if startCtx.Err() != nil {
			return fmt.Errorf("the start of %s was cut: %w", id, startCtx.Err())
		}

		return nil
	}

	err := svc.AutostartEach(ctx, owedFleet(10), func(line string) { reports = append(reports, line) }, one)

	if err != nil {
		t.Errorf("autostart returned %v, want the two under way finished", err)
	}
	if len(started) != 2 {
		t.Errorf("the autostart started %v after the daemon stopped, want the two under way alone", started)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "0 failed, 8 not reached before the daemon stopped") {
		t.Errorf("the autostart reported %v, want the eight it never reached counted", reports)
	}
}

// What was serving comes back first: running sandboxes, then those the host went down under, each newest first.
func TestAutostartStartsWhatWasServingFirst(t *testing.T) {
	now := time.Now()
	at := func(sb models.Sandbox, id string, started time.Duration) models.Sandbox {
		sb.ID, sb.Name, sb.StartedAt = id, "", now.Add(-started)

		return sb
	}
	lost := withProcesses(stopped(), proc("web", models.RestartAlways))
	lost.StoppedReason = sandbox.LostReason
	byOperator := withProcesses(stopped(), proc("web", models.RestartAlways))
	byOperator.StoppedByOperator = true
	oom := withProcesses(stopped(), proc("web", models.RestartAlways))
	oom.StoppedReason = sandbox.OOMKilledReason
	parked := withProcesses(stopped(), proc("web", models.RestartAlways))
	parked.StoppedReason = sandbox.HostShutdownReason
	fleet := []models.Sandbox{
		at(parked, "parked", 30*time.Minute),
		at(byOperator, "operator-new", time.Minute),
		at(lost, "lost-old", time.Hour),
		at(oom, "oom-old", 2*time.Hour),
		at(withProcesses(running(), proc("web", models.RestartAlways)), "running-old", 3*time.Hour),
		at(lost, "lost-new", 2*time.Minute),
		at(withProcesses(stopped(), proc("web", models.RestartNo)), "owes-nothing", 0),
	}
	svc := workers(t, 1)
	var order []string
	one := func(_ context.Context, id string, _ func(string)) error {
		order = append(order, id)

		return nil
	}

	if err := svc.AutostartEach(t.Context(), fleet, func(string) {}, one); err != nil {
		t.Fatalf("autostart: %v", err)
	}
	if want := []string{"running-old", "lost-new", "parked", "lost-old", "operator-new", "oom-old"}; !slices.Equal(order, want) {
		t.Errorf("the autostart went %v, want %v", order, want)
	}
}

// A launch that hangs ends at its sandbox's own deadline, and the rest come back meanwhile.
func TestAutostartEndsAHungSandboxAtItsOwnDeadline(t *testing.T) {
	svc := workers(t, 2, func(cfg *sandbox.Config) { cfg.AutostartBudget = 50 * time.Millisecond })
	var mu sync.Mutex
	done := 0
	one := func(ctx context.Context, id string, _ func(string)) error {
		if id == "sandbox0" {
			<-ctx.Done()

			return ctx.Err()
		}
		mu.Lock()
		done++
		mu.Unlock()

		return nil
	}

	err := svc.AutostartEach(t.Context(), owedFleet(6), func(string) {}, one)

	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "sandbox sandbox0") {
		t.Errorf("autostart returned %v, want the hung sandbox ended at its deadline", err)
	}
	if done != 5 {
		t.Errorf("the autostart brought back %d sandboxes beside the hung one, want 5", done)
	}
}

// Once the daemon stops, the starts under way get the stop grace in all, so a stop never waits on a hung one.
func TestAutostartGivesTheStartsUnderWayOnlyTheStopGrace(t *testing.T) {
	svc := workers(t, 2, func(cfg *sandbox.Config) { cfg.AutostartStopGrace = 50 * time.Millisecond })
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	started := 0
	var reports []string
	one := func(startCtx context.Context, _ string, _ func(string)) error {
		mu.Lock()
		started++
		if started == 2 {
			cancel()
		}
		mu.Unlock()
		<-startCtx.Done()

		return startCtx.Err()
	}

	began := time.Now()
	err := svc.AutostartEach(ctx, owedFleet(10), func(line string) { reports = append(reports, line) }, one)

	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the autostart held the stop for %s, want about the 50 ms grace", took)
	}
	if !errors.Is(err, context.Canceled) || started != 2 {
		t.Errorf("autostart returned %v after %d starts, want the two under way cut by the grace", err, started)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "2 failed, 8 not reached before the daemon stopped") {
		t.Errorf("the autostart reported %v, want the two cut and the eight never reached", reports)
	}
}

// A panic in one sandbox's start is that sandbox's failure, with its stack in the log; the rest come back.
func TestAutostartCountsAPanicAsThatSandboxsFailure(t *testing.T) {
	svc := workers(t, 3)
	var mu sync.Mutex
	done := 0
	var reports []string
	one := func(_ context.Context, id string, _ func(string)) error {
		if id == "sandbox3" {
			panic("a nil record")
		}
		mu.Lock()
		done++
		mu.Unlock()

		return nil
	}
	report := func(line string) {
		mu.Lock()
		reports = append(reports, line)
		mu.Unlock()
	}

	err := svc.AutostartEach(t.Context(), owedFleet(9), report, one)

	if err == nil || !strings.Contains(err.Error(), "sandbox sandbox3: the autostart panicked: a nil record") {
		t.Errorf("autostart returned %v, want the panic as sandbox3's failure", err)
	}
	if done != 8 {
		t.Errorf("the autostart brought back %d sandboxes past the panic, want 8", done)
	}
	joined := strings.Join(reports, "\n")
	if !strings.Contains(joined, "sandbox sandbox3: the autostart panicked: a nil record") || !strings.Contains(joined, "goroutine ") {
		t.Errorf("the autostart reported %q, want the panic with its stack", joined)
	}
}
