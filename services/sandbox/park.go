package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"sync"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

const (
	// HostShutdownReason is the StoppedReason a park writes. It sets neither StoppedByOperator nor a process's Killed,
	// so the daemon start after the reboot owes the sandbox its start, and a daemon that predates it reads the same.
	HostShutdownReason = "host shutdown"

	// DefaultParkWorkers is how many sandboxes a park stops at once; a stop mostly waits on its guest.
	DefaultParkWorkers = 32
	// DefaultParkBudget bounds the whole park, inside the shutdown unit's TimeoutStopSec of 120 s.
	DefaultParkBudget = 90 * time.Second
	// parkGrace is each guest's time after SIGTERM before the KILL; a shutdown cannot wait out a sandbox's own grace.
	parkGrace = 5 * time.Second
	// parkPasses bounds how often a park lists again for a fork whose copy got its record during the last pass.
	parkPasses = 3
	// parkOverrun is how long past the deadline a park waits for workers to see it before it answers.
	parkOverrun = time.Second
)

// ParkedError refuses a start, create, resume or fork once a host shutdown has parked the sandboxes.
type ParkedError struct{}

func (*ParkedError) Error() string {
	return "the host is shutting down: shard parked its sandboxes and starts none until the daemon restarts"
}

func (e *ParkedError) Public() string { return e.Error() }

// ParkResult counts what a park did to each sandbox it found.
type ParkResult struct {
	// Parked stopped and let go of the host; Stuck did not, or could not be read; Skipped ran nothing to park.
	Parked  int `json:"parked"`
	Stuck   int `json:"stuck"`
	Skipped int `json:"skipped"`
}

// upGate admits each bring-up of a runtime until a park closes it, and lets the park wait for those it admitted.
type upGate struct {
	mu     sync.Mutex
	closed bool
	// admitted holds the sandbox of each bring-up under way; a fork's copy has no id yet, so it holds "".
	admitted map[int]string
	next     int
	idle     chan struct{}
	// unsure holds each sandbox whose bring-up failed: its runtime may be up while its record says it is not.
	unsure map[string]bool
}

// admit is the one check every path that brings a runtime up passes, under the sandbox's lock, before it builds anything.
// The caller calls done with its outcome once its record says what it brought up, so a park that waited for it reads it.
func (s *Service) admit(id string) (done func(error), err error) {
	g := &s.up
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed {
		return nil, &ParkedError{}
	}
	if g.admitted == nil {
		g.admitted = map[int]string{}
	}
	g.next++
	token := g.next
	g.admitted[token] = id

	var once sync.Once

	return func(err error) { once.Do(func() { g.leave(token, err) }) }, nil
}

func (g *upGate) leave(token int, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if err != nil && g.admitted[token] != "" {
		if g.unsure == nil {
			g.unsure = map[string]bool{}
		}
		g.unsure[g.admitted[token]] = true
	}
	delete(g.admitted, token)
	if len(g.admitted) == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// close refuses every later bring-up, and answers a channel that closes once the admitted ones are done.
func (g *upGate) close() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.closed = true
	if len(g.admitted) == 0 {
		done := make(chan struct{})
		close(done)

		return done
	}
	if g.idle == nil {
		g.idle = make(chan struct{})
	}

	return g.idle
}

// underWay answers the sandboxes whose bring-up has not finished.
func (g *upGate) underWay() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	ids := make([]string, 0, len(g.admitted))
	for _, id := range g.admitted {
		ids = append(ids, id)
	}

	return ids
}

// unsureIDs answers the sandboxes whose bring-up failed, which a park checks against the runtime before it skips one.
func (g *upGate) unsureIDs() map[string]bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	return maps.Clone(g.unsure)
}

// refuseParked lets a verb that would leave a record behind before its admit refuse early.
func (s *Service) refuseParked() error {
	s.up.mu.Lock()
	defer s.up.mu.Unlock()

	if s.up.closed {
		return &ParkedError{}
	}

	return nil
}

// Park stops every live sandbox for a host shutdown and lets go of what the host holds for it, so the reboot cuts
// nothing a start must repair. From its first line it refuses every bring-up until the daemon restarts, waits for the
// ones under way, and the daemon start after it brings each parked sandbox back. A paused, pending or stopped sandbox
// runs nothing, so it is skipped. The error is a list that failed, which leaves the sweep incomplete; a sandbox that
// would not park is counted stuck and named in the log.
func (s *Service) Park(ctx context.Context, report func(string)) (ParkResult, error) {
	began := time.Now()
	budget := cmp.Or(s.cfg.ParkBudget, DefaultParkBudget)
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var result ParkResult
	seen := map[string]bool{}

	// A third of the budget, so a hung create leaves the rest of it to the sandboxes that run.
	drain := time.NewTimer(budget / 3)
	defer drain.Stop()
	select {
	case <-s.up.close():
	case <-drain.C:
	case <-ctx.Done():
	}
	for _, id := range s.up.underWay() {
		result.Stuck++
		if id != "" {
			seen[id] = true
		}
		report(fmt.Sprintf("park: a bring-up of sandbox %q is still under way, so the reboot may cut it", id))
	}
	unsure := s.up.unsureIDs()

	var errs []error
	for pass := range parkPasses {
		// Before the first list nothing was reached, so the sweep failed; after it, every listed sandbox is counted, the late ones stuck.
		if err := ctx.Err(); err != nil {
			if pass == 0 {
				errs = append(errs, fmt.Errorf("park: %w", err))
			}

			break
		}
		sandboxes, err := s.cfg.Repo.List()
		for _, id := range unreadableIDs(err) {
			if !seen[id] {
				seen[id] = true
				result.Stuck++
				report(fmt.Sprintf("park: sandbox %s cannot be read, so it is not parked", id))
			}
		}
		if fatal := withoutUnreadable(err); fatal != nil {
			report("park: list the sandboxes: " + fatal.Error())
			errs = append(errs, fatal)

			break
		}

		var fresh []string
		for _, sb := range sandboxes {
			if !seen[sb.ID] {
				seen[sb.ID] = true
				fresh = append(fresh, sb.ID)
			}
		}
		if len(fresh) == 0 {
			break
		}

		got := s.parkAll(ctx, fresh, unsure, report)
		result.Parked += got.Parked
		result.Stuck += got.Stuck
		result.Skipped += got.Skipped
	}

	report(fmt.Sprintf("park: %d parked, %d stuck, %d skipped, in %.1fs; nothing starts until the daemon restarts",
		result.Parked, result.Stuck, result.Skipped, time.Since(began).Seconds()))

	return result, errors.Join(errs...)
}

// unreadableIDs names each record a List could not read; it still answered every other one.
func unreadableIDs(err error) []string {
	var ids []string
	for _, e := range flatten(err) {
		if unreadable, ok := errors.AsType[*sandboxstate.UnreadableError](e); ok {
			ids = append(ids, unreadable.ID)
		}
	}

	return ids
}

// withoutUnreadable is what is left of a List error past its unreadable records: a directory it could not read.
func withoutUnreadable(err error) error {
	var rest []error
	for _, e := range flatten(err) {
		if _, ok := errors.AsType[*sandboxstate.UnreadableError](e); !ok {
			rest = append(rest, e)
		}
	}

	return errors.Join(rest...)
}

// flatten opens the joins List builds, which nest one per record, down to one error per record.
func flatten(err error) []error {
	if err == nil {
		return nil
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}
	var out []error
	for _, e := range joined.Unwrap() {
		out = append(out, flatten(e)...)
	}

	return out
}

// parkAll parks ids, DefaultParkWorkers at once, and counts each outcome. It answers by the park's deadline even if a
// provider call ignores it: a sandbox still being parked then is counted stuck, so the unit never outlasts the budget.
func (s *Service) parkAll(ctx context.Context, ids []string, unsure map[string]bool, report func(string)) ParkResult {
	var mu sync.Mutex
	var result ParkResult
	finished := 0
	next := make(chan string)
	done := make(chan struct{})

	go func() {
		defer close(done)

		var wg sync.WaitGroup
		for range min(cmp.Or(s.cfg.ParkWorkers, DefaultParkWorkers), len(ids)) {
			wg.Go(func() {
				for id := range next {
					outcome := s.parkGuarded(ctx, id, unsure[id], report)
					mu.Lock()
					finished++
					switch outcome {
					case parked:
						result.Parked++
					case stuck:
						result.Stuck++
					case skipped:
						result.Skipped++
					}
					mu.Unlock()
				}
			})
		}
		// The feed stops at the deadline, so an id no worker took is counted stuck below.
	feed:
		for _, id := range ids {
			select {
			case next <- id:
			case <-ctx.Done():
				break feed
			}
		}
		close(next)
		wg.Wait()
	}()

	select {
	case <-done:
	case <-ctx.Done():
		// A moment for the workers to see the deadline, then whatever is still going is stuck.
		select {
		case <-done:
		case <-time.After(parkOverrun):
		}
	}

	mu.Lock()
	defer mu.Unlock()
	answer := result
	if late := len(ids) - finished; late > 0 {
		answer.Stuck += late
		report(fmt.Sprintf("park: %d sandboxes were still being parked at the deadline", late))
	}

	return answer
}

type parkOutcome int

const (
	skipped parkOutcome = iota
	parked
	stuck
)

// parkGuarded makes a panic in one sandbox's park that sandbox's failure, and names each one that would not park.
func (s *Service) parkGuarded(ctx context.Context, id string, unsure bool, report func(string)) (outcome parkOutcome) {
	defer func() {
		if r := recover(); r != nil {
			report(fmt.Sprintf("park: sandbox %s panicked: %v\n%s", id, r, debug.Stack()))
			outcome = stuck
		}
	}()

	outcome, err := s.park(ctx, id, unsure)
	if err != nil {
		report(fmt.Sprintf("park: park sandbox %s: %v", id, err))
	}

	return outcome
}

// park stops one live sandbox, read again under its lock so a verb that moved it since the list is seen. An unsure one
// is a failed bring-up, whose stopped or paused record may sit over a guest that runs, so the runtime is asked first.
func (s *Service) park(ctx context.Context, id string, unsure bool) (parkOutcome, error) {
	// Nothing becomes live without an admit, which the park closed and drained, so a record that is not live stays so.
	// Reading it unlocked passes over a create that holds its lock through a pull.
	sb, err := s.cfg.Repo.Get(id)
	if errors.Is(err, sandboxstate.ErrNotFound) {
		return skipped, nil
	}
	if err != nil {
		return stuck, err
	}
	if !sb.State.Live() && !unsure {
		return skipped, nil
	}

	unlock, err := s.lock(ctx, id)
	if err != nil {
		return stuck, err
	}
	defer unlock()

	sb, err = s.cfg.Repo.Get(id)
	if err != nil {
		return stuck, err
	}
	if !sb.State.Live() {
		if !unsure || (sb.State != models.StateStopped && sb.State != models.StatePaused) {
			return skipped, nil
		}
		// Reconcile records a guest that runs as running, and says so; one that does not leaves the record alone.
		err := Reconcile(ctx, s.cfg.Repo, s.cfg.Provider, id, sb.State == models.StatePaused)
		if err == nil {
			return skipped, nil
		}
		if _, anyway := errors.AsType[*runningAnyway](err); !anyway {
			return stuck, err
		}
	}

	// The record is written only once the stop held, so a sandbox the budget cut short reads live, and a start finds it.
	// An unresponsive one goes through the same stop, which kills a silent guest or fails, and so is counted stuck.
	if err := s.stopAs(ctx, id, false, parkGrace, hostShutdown); err != nil {
		return stuck, err
	}

	// Firecracker is no HostReleaser: its Remove deletes the disk, and a stopped microVM holds nothing a reboot cuts.
	if releaser, ok := s.cfg.Provider.(models.HostReleaser); ok {
		if err := releaser.ReleaseHost(ctx, id); err != nil {
			return stuck, err
		}
	}

	return parked, nil
}

// hostShutdown marks a stop as the host's, which a daemon start brings back like any stop no operator made.
func hostShutdown(sb *models.Sandbox) error {
	sb.StoppedReason = HostShutdownReason

	return nil
}
