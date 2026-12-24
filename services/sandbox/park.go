package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/presmihaylov/shard/models"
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
	// parkPasses bounds how often a park lists again for a create or fork that was already past its check.
	parkPasses = 3
)

// ParkedError refuses a start, create, resume or fork once a host shutdown has parked the sandboxes.
type ParkedError struct{}

func (*ParkedError) Error() string {
	return "the host is shutting down: shard parked its sandboxes and starts none until the daemon restarts"
}

func (e *ParkedError) Public() string { return e.Error() }

// ParkResult counts what a park did to each sandbox it found.
type ParkResult struct {
	// Parked stopped and let go of the host; Stuck did not stop within the budget; Skipped ran nothing to park.
	Parked  int `json:"parked"`
	Stuck   int `json:"stuck"`
	Skipped int `json:"skipped"`
}

// refuseParked is the check every path that brings a substrate up makes first.
func (s *Service) refuseParked() error {
	if s.parked.Load() {
		return &ParkedError{}
	}

	return nil
}

// Park stops every running sandbox for a host shutdown and lets go of what the host holds for it, so the reboot cuts
// nothing a start must repair. From its first line it refuses every start until the daemon restarts, and the daemon
// start after it brings each parked sandbox back. A paused or half-created sandbox runs nothing, so it is skipped.
func (s *Service) Park(ctx context.Context, report func(string)) (ParkResult, error) {
	s.parked.Store(true)
	began := time.Now()

	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.cfg.ParkBudget, DefaultParkBudget))
	defer cancel()

	var result ParkResult
	var errs []error
	seen := map[string]bool{}
	for range parkPasses {
		sandboxes, err := s.cfg.Repo.List()
		if err != nil {
			errs = append(errs, err)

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

		pass, passErr := s.parkAll(ctx, fresh, report)
		result.Parked += pass.Parked
		result.Stuck += pass.Stuck
		result.Skipped += pass.Skipped
		errs = append(errs, passErr)
	}

	report(fmt.Sprintf("park: %d parked, %d stuck, %d skipped, in %.1fs; nothing starts until the daemon restarts",
		result.Parked, result.Stuck, result.Skipped, time.Since(began).Seconds()))

	return result, errors.Join(errs...)
}

// parkAll parks ids, DefaultParkWorkers at once, and counts each outcome.
func (s *Service) parkAll(ctx context.Context, ids []string, report func(string)) (ParkResult, error) {
	outcomes := make([]parkOutcome, len(ids))
	errs := make([]error, len(ids))
	next := make(chan int)

	var wg sync.WaitGroup
	for range min(cmp.Or(s.cfg.ParkWorkers, DefaultParkWorkers), len(ids)) {
		wg.Go(func() {
			for i := range next {
				outcomes[i], errs[i] = s.parkGuarded(ctx, ids[i], report)
			}
		})
	}
	for i := range ids {
		next <- i
	}
	close(next)
	wg.Wait()

	var result ParkResult
	for _, o := range outcomes {
		switch o {
		case parked:
			result.Parked++
		case stuck:
			result.Stuck++
		case skipped:
			result.Skipped++
		}
	}

	return result, errors.Join(errs...)
}

type parkOutcome int

const (
	skipped parkOutcome = iota
	parked
	stuck
)

// parkGuarded makes a panic in one sandbox's park that sandbox's failure, its stack in the log.
func (s *Service) parkGuarded(ctx context.Context, id string, report func(string)) (outcome parkOutcome, err error) {
	defer func() {
		if r := recover(); r != nil {
			report(fmt.Sprintf("park: sandbox %s panicked: %v\n%s", id, r, debug.Stack()))
			outcome, err = stuck, fmt.Errorf("park sandbox %s: panicked: %v", id, r)
		}
	}()

	outcome, err = s.park(ctx, id)
	if err != nil {
		err = fmt.Errorf("park sandbox %s: %w", id, err)
		report("park: " + err.Error())
	}

	return outcome, err
}

// park stops one running sandbox, read under its lock so a verb that moved it since the list is seen.
func (s *Service) park(ctx context.Context, id string) (parkOutcome, error) {
	unlock, err := s.lock(ctx, id)
	if err != nil {
		return stuck, err
	}
	defer unlock()

	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return stuck, err
	}
	if sb.State != models.StateRunning {
		return skipped, nil
	}

	// The record is written only once the stop held, so a sandbox the budget cut short reads running, and a start finds it.
	if err := s.stopAs(ctx, id, false, parkGrace, hostShutdown); err != nil {
		return stuck, err
	}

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
