package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/presmihaylov/shard/models"
)

// DefaultAutostartWorkers caps how many sandboxes a daemon start brings back at once when the config names no number.
const DefaultAutostartWorkers = 8

// DefaultAutostartBudget bounds one sandbox's autostart: its lock wait, its start of up to DefaultStartBudget and its launches.
const DefaultAutostartBudget = 2 * DefaultStartBudget

// DefaultAutostartStopGrace is how long a stopping daemon waits for the autostarts under way, inside systemd's 90 s stop timeout.
const DefaultAutostartStopGrace = 60 * time.Second

// Autostart brings back what a daemon start owes, a few sandboxes at a time: each stopped sandbox with a process that start
// launches, and each such process a running sandbox's guest never got. report may be called from several goroutines at once.
func (s *Service) Autostart(ctx context.Context, sandboxes []models.Sandbox, report func(string)) error {
	if err := s.refuseParked(); err != nil {
		return err
	}

	return s.autostartAll(ctx, autostartOrder(sandboxes), report, s.autostart)
}

// autostartAll hands owed to one, in order, to at most autostartWorkers goroutines, and reports one line on how it went.
func (s *Service) autostartAll(ctx context.Context, owed []models.Sandbox, report func(string), one func(context.Context, string, func(string)) error) error {
	if len(owed) == 0 {
		return nil
	}

	began := time.Now()
	workers := min(s.autostartWorkers(), len(owed))
	errs := make([]error, len(owed))
	reached := make([]bool, len(owed))
	next := make(chan int)

	// A start cut midway can leave the substrate holding half a container, so the ones handed out outlive the
	// daemon's stop, but only by autostartStopGrace in all, which keeps the stop inside systemd's 90 s.
	drain, endDrain := context.WithCancel(context.WithoutCancel(ctx))
	defer endDrain()
	stopDrain := context.AfterFunc(ctx, func() { time.AfterFunc(s.autostartStopGrace(), endDrain) })
	defer stopDrain()

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range next {
				// select picks at random between a free worker and the cancel, so the worker checks again.
				if ctx.Err() != nil {
					continue
				}
				reached[i] = true
				if err := s.autostartGuarded(drain, owed[i], report, one); err != nil {
					errs[i] = fmt.Errorf("sandbox %s: %w", nameOf(owed[i].ID, owed[i]), err)
				}
			}
		})
	}

	// A daemon on its way down hands out no further sandbox, and waits for the ones under way.
feed:
	for i := range owed {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()

	failed, missed := 0, 0
	for i := range owed {
		switch {
		case !reached[i]:
			missed++
		case errs[i] != nil:
			failed++
		}
	}
	report(fmt.Sprintf("autostart: %d sandboxes owed a start, %d failed, %d not reached before the daemon stopped, in %.1fs, %d at a time",
		len(owed), failed, missed, time.Since(began).Seconds(), workers))

	return errors.Join(errs...)
}

// autostartGuarded bounds one sandbox's lock wait, start and launches by one deadline, and makes a panic in them that
// sandbox's failure, its stack in the log, so neither a hang nor a bug costs the rest or the daemon.
func (s *Service) autostartGuarded(ctx context.Context, sb models.Sandbox, report func(string), one func(context.Context, string, func(string)) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, s.autostartBudget())
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			report(fmt.Sprintf("sandbox %s: the autostart panicked: %v\n%s", nameOf(sb.ID, sb), r, debug.Stack()))
			err = fmt.Errorf("the autostart panicked: %v", r)
		}
	}()

	return one(ctx, sb.ID, report)
}

// autostartBudget is the configured bound on one sandbox's autostart, or DefaultAutostartBudget.
func (s *Service) autostartBudget() time.Duration {
	return cmp.Or(s.cfg.AutostartBudget, DefaultAutostartBudget)
}

// autostartStopGrace is the configured wait for the starts under way once the daemon stops, or DefaultAutostartStopGrace.
func (s *Service) autostartStopGrace() time.Duration {
	return cmp.Or(s.cfg.AutostartStopGrace, DefaultAutostartStopGrace)
}

// autostartWorkers is the configured number, or one per CPU up to DefaultAutostartWorkers.
func (s *Service) autostartWorkers() int {
	if s.cfg.AutostartWorkers > 0 {
		return s.cfg.AutostartWorkers
	}

	return min(runtime.NumCPU(), DefaultAutostartWorkers)
}

// autostartOrder is what a daemon start owes, running sandboxes and those the host went down under first, so the guests
// that were serving come back soonest; within each, the most recently started goes first.
func autostartOrder(sandboxes []models.Sandbox) []models.Sandbox {
	owed := slices.DeleteFunc(slices.Clone(sandboxes), func(sb models.Sandbox) bool { return !Owed(sb) })
	slices.SortStableFunc(owed, func(a, b models.Sandbox) int {
		return cmp.Or(cmp.Compare(autostartRank(a), autostartRank(b)), b.StartedAt.Compare(a.StartedAt))
	})

	return owed
}

// autostartRank puts a running sandbox first, as it needs only its processes, then one the daemon found lost or a host
// shutdown parked, which was running when the host or the daemon went down, then one shard or the operator stopped.
func autostartRank(sb models.Sandbox) int {
	switch {
	case sb.State == models.StateRunning:
		return 0
	case sb.StoppedReason == LostReason, sb.StoppedReason == HostShutdownReason:
		return 1
	default:
		return 2
	}
}

// Owed says a daemon start may have work in the sandbox: a rebuild to finish, or a process whose policy brings it back, in a sandbox that is stopped or running.
func Owed(sb models.Sandbox) bool {
	if sb.Rebuild != nil {
		return true
	}
	if sb.State != models.StateStopped && sb.State != models.StateRunning {
		return false
	}

	return slices.ContainsFunc(sb.Processes, func(p models.Process) bool { return launchable(p, sb, daemonStart) })
}

// autostart reads the record again under the lock, because a verb may have moved the sandbox since the list.
func (s *Service) autostart(ctx context.Context, id string, report func(string)) error {
	unlock, err := s.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return err
	}
	if !Owed(sb) {
		return nil
	}

	owedStart := sb.Rebuild.StartOwed()
	if sb, err = s.finishRebuild(ctx, id, sb); err != nil {
		return err
	}
	if owedStart && sb.State == models.StateStopped {
		return s.startRolledBack(ctx, id, sb, report)
	}
	if !Owed(sb) {
		return nil
	}

	switch sb.State {
	case models.StateStopped:
		if err := s.start(ctx, id); err != nil {
			return imageGone(nameOf(id, sb), sb.Image, sb.Digest, "start", err)
		}
		report(fmt.Sprintf("sandbox %s: started as the daemon came up, for the processes its restart policies bring back", nameOf(id, sb)))

		return s.launch(ctx, id, daemonStart, nil)
	case models.StateRunning:
		reports, why, err := s.table(ctx, id)
		if err != nil {
			return err
		}
		if why != "" {
			return fmt.Errorf("its processes are not started again while their table is unreadable: %s", why)
		}

		// The guest starts again what it still runs or waits to restart; an ended name goes through the policy like any other.
		live := map[string]bool{}
		for name, r := range latestReports(reports) {
			live[name] = !r.State.Ended()
		}

		return s.launch(ctx, id, daemonStart, live)
	}

	return nil
}

// startRolledBack starts a sandbox that ran before its cut rebuild, and brings its processes back as the rebuild would have.
func (s *Service) startRolledBack(ctx context.Context, id string, sb models.Sandbox, report func(string)) error {
	if err := s.start(ctx, id); err != nil {
		return imageGone(nameOf(id, sb), sb.Image, sb.Digest, "start", err)
	}
	report(fmt.Sprintf("sandbox %s: started on its old image, as it ran before its rebuild", nameOf(id, sb)))

	return s.launch(ctx, id, operatorStart, nil)
}

// launch starts each process a start by `by` brings back, except the names in skip; one that fails is recorded and the rest still start.
func (s *Service) launch(ctx context.Context, id string, by trigger, skip map[string]bool) error {
	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return err
	}

	var errs []error
	// Before the processes, so the first thing they do may be an ssh.
	if err := s.vouchSSH(ctx, id); err != nil {
		errs = append(errs, err)
	}
	for _, p := range sb.Processes {
		if skip[p.Name] || !launchable(p, sb, by) {
			continue
		}

		// Each start rewrites the record, so the next one builds on what the last one wrote.
		rec, err := s.cfg.Repo.Get(id)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if _, err := s.startProcess(ctx, id, rec, slices.Clone(rec.Processes), p); err != nil {
			errs = append(errs, fmt.Errorf("process %s did not start again: %w", p.Name, err))
		}
	}

	return errors.Join(errs...)
}
