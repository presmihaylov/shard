package sandbox

import (
	"context"
	"time"

	"github.com/presmihaylov/shard/models"
)

// ExitedExecCap exposes the retention cap to the external test package, so a test pins to the real value.
const ExitedExecCap = exitedExecCap

// Locks counts the sandbox locks a verb still holds or waits on, so a test proves none outlives its verbs.
func (s *Service) Locks() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.locks)
}

// Hold takes the lock of one sandbox as a verb does, so a test lines other verbs up behind it.
func (s *Service) Hold(ctx context.Context, id string) (func(), error) {
	return s.lock(ctx, id)
}

// Waiters counts the verbs that hold or wait on the lock of one sandbox.
func (s *Service) Waiters(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	l, ok := s.locks[id]
	if !ok {
		return 0
	}

	return l.refs
}

// ExecsHeld counts the execs the service still holds for one sandbox, which no route reaches once its record is gone.
func (s *Service) ExecsHeld(id string) int {
	s.execMu.Lock()
	defer s.execMu.Unlock()

	held := 0
	for _, session := range s.execs {
		if session.sandboxID == id {
			held++
		}
	}

	return held
}

// The running-exec bounds, so a test pins to the real values.
const (
	MaxRunningExecsPerSandbox = DefaultMaxExecsPerSandbox
	MaxRunningExecs           = DefaultMaxExecs
)

// AdmitExec takes a running slot as a create does, so a test fills the daemon bound with sandboxes the fake repository does not hold.
func (s *Service) AdmitExec(id string) error { return s.admitExec(id, id) }

// AdmitSSHExec takes a running slot as an ssh session does.
func (s *Service) AdmitSSHExec(id string) error { return s.takeSSHExec(context.Background(), id, id) }

// ReleaseExec frees a slot that AdmitExec took.
func (s *Service) ReleaseExec(id string) { s.releaseExec(id) }

// RunningExecs counts the running slots one sandbox holds, and the daemon holds in all.
func (s *Service) RunningExecs(id string) (int, int) {
	s.execMu.Lock()
	defer s.execMu.Unlock()

	return s.execSlots.per[id], s.execSlots.all
}

// AdmitFile takes a file operation slot as a write does.
func (s *Service) AdmitFile(id string) error { return s.takeFile(false)(context.Background(), id, id) }

// ReleaseFile frees a slot that AdmitFile took.
func (s *Service) ReleaseFile(id string) { s.releaseFile(id) }

// OOMBackoff exposes the wait after a kill in a row, so a test pins the doubling and the cap.
var OOMBackoff = oomBackoff

// SetExecHandoff shortens how long an awaited exec keeps its output; call it before any exec.
func (s *Service) SetExecHandoff(d time.Duration) { s.handoff = d }

// ReserveSnapshot holds bytes against the snapshot budget, as a copy still running does.
func (s *Service) ReserveSnapshot(source string, bytes int64) (func(), error) {
	hold, err := s.reserveSnapshot(source, bytes)
	if err != nil {
		return nil, err
	}

	return func() { s.releaseSnapshot(hold) }, nil
}

// HoldSnapshot holds bytes for a copy already tied to the snapshot id, as one whose record is out but whose create has not returned.
func (s *Service) HoldSnapshot(id string, bytes int64) func() {
	hold := &snapshotHold{bytes: bytes, id: id}
	s.snapMu.Lock()
	s.snapHolds[hold] = struct{}{}
	s.snapMu.Unlock()

	return func() { s.releaseSnapshot(hold) }
}

// AutostartEach runs the daemon-start fan-out over sandboxes with one standing in for the start of each.
func (s *Service) AutostartEach(ctx context.Context, sandboxes []models.Sandbox, report func(string), one func(context.Context, string, func(string)) error) error {
	return s.autostartAll(ctx, autostartOrder(sandboxes), report, one)
}

// AutostartOne is the start a daemon start gives one owed sandbox, past the fleet's own check.
func (s *Service) AutostartOne(ctx context.Context, id string) error {
	return s.autostart(ctx, id, func(string) {})
}

// SetParkBudget shortens a park, so a test outlasts its drain in milliseconds.
func (s *Service) SetParkBudget(budget time.Duration) { s.cfg.ParkBudget = budget }
