package sshd

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

const (
	// unreadRequest is OpenSSH's word that whatever read the command's output has gone, as in `ssh ... | head`.
	unreadRequest = "eow@openssh.com"
	// unreadGrace lets a command that is nearly done finish, since runc passes a broken pipe on to its shell too.
	unreadGrace = time.Second
	// stderrGrace bounds a stderr write after that, since such a client opens the window they share no further.
	stderrGrace = 5 * time.Second
)

// outlet is one stream of the command's output on its way to the client.
type outlet struct {
	s *session
	w io.Writer
	// grace is how long a write may still take once the output is unread.
	grace time.Duration
	// any notes whether a byte ever went through, and stuck that a write was left behind, so no other may follow it.
	any   atomic.Bool
	stuck atomic.Bool
}

// Write drops what an unread client cannot take, rather than hold up the command for it.
func (o *outlet) Write(p []byte) (int, error) {
	if len(p) > 0 {
		o.any.Store(true)
	}
	if o.stuck.Load() || o.grace == 0 && closed(o.s.unread) {
		return len(p), nil
	}

	var n int
	var err error
	done := make(chan struct{})
	// Only the channel's close ends a write the client opens no window for, and the session waits for it then.
	o.s.work.Go(func() {
		defer close(done)
		n, err = o.w.Write(p)
	})
	select {
	case <-done:
		return n, err
	case <-o.s.unread:
	}
	select {
	case <-done:
		return n, err
	case <-time.After(o.grace):
		o.stuck.Store(true)

		return len(p), nil
	}
}

// endOutput breaks the command's output once unreadGrace is over, so its next write fails as at any broken pipe.
func (s *session) endOutput(execID string) {
	select {
	case <-s.ctx.Done():
		return
	case <-time.After(unreadGrace):
	}

	ctx, cancel := context.WithTimeout(s.ctx, cleanupBudget)
	defer cancel()
	if err := s.conn.srv.sandboxes.BreakExecOutput(ctx, s.conn.opts.Sandbox, execID); err != nil && s.ctx.Err() == nil && !over(err) {
		s.report("break the output of exec "+execID, err)
	}
}

// nobodyReads takes the client's word that its reader left, once, from when a command runs.
func (s *session) nobodyReads() (bool, func()) {
	s.mu.Lock()
	execID := s.execID
	s.mu.Unlock()
	if execID == "" || closed(s.unread) {
		return false, nil
	}
	close(s.unread)

	return true, func() { s.endOutput(execID) }
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}
