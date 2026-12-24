package logfile

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// drainEnv runs this binary as a drain StartDrain started; a test binary that starts one asks DrainRole first, or the drain runs its tests.
const drainEnv = "SHARD_LOG_DRAIN"

// drainVerb leads a drain's arguments, so ps names what the process is.
const drainVerb = "log-drain"

// Drain copies what a pipe carries into a log it bounds, from a process in a session of its own, so the bound holds while the process that started it is down.
type Drain struct {
	// Pipe is the end the writer gets; the caller closes it once the writer holds its own copy, and the drain ends when every copy is closed.
	Pipe *os.File
	path string
	// done closes once the drain exited, and err is how it exited.
	done chan struct{}
	err  error
}

// StartDrain opens the log at path and starts its drain, which keeps the log at most max bytes, with one rotated file beside it.
func StartDrain(path string, max int64) (*Drain, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the binary to drain %s: %w", path, err)
	}
	// The log opens here, so a path the drain cannot write fails the caller and not a drain no one waits on.
	log, err := openBound(path, max)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("the pipe to %s: %w", path, err), log.Close())
	}

	cmd := exec.Command(self, drainVerb, path, strconv.FormatInt(max, 10))
	cmd.Env = append(os.Environ(), drainEnv+"=1")
	cmd.Stdin = r
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{log}
	// A session of its own keeps a signal to the caller's group off it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	started := cmd.Start()
	closed := errors.Join(r.Close(), log.Close())
	if started != nil {
		return nil, errors.Join(fmt.Errorf("start the drain of %s: %w", path, started), closed, w.Close())
	}

	d := &Drain{Pipe: w, path: path, done: make(chan struct{})}
	go func() {
		d.err = cmd.Wait()
		close(d.done)
	}()
	if closed != nil {
		return nil, errors.Join(fmt.Errorf("hand the drain of %s its ends: %w", path, closed), w.Close())
	}

	return d, nil
}

// Path is the log the drain writes.
func (d *Drain) Path() string { return d.path }

// Settle waits up to grace for the drain to end, which it does once every writer is gone, so the log holds all they sent; it answers how the drain failed, and nil while it still runs.
func (d *Drain) Settle(grace time.Duration) error {
	select {
	case <-d.done:
		if d.err != nil {
			return fmt.Errorf("the drain of %s: %w", d.path, d.err)
		}

		return nil
	case <-time.After(grace):
		return nil
	}
}

// DrainRole runs this process as a drain when StartDrain started it as one, and then says so with its exit code; main asks it first.
func DrainRole() (bool, int) {
	if os.Getenv(drainEnv) != "1" {
		return false, 0
	}
	if err := drain(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "shard log-drain:", err)

		return true, 1
	}

	return true, 0
}

// drain copies stdin into the log StartDrain handed it on fd 3, until every writer of the pipe is gone.
func drain(args []string) error {
	if len(args) != 3 || args[0] != drainVerb {
		return fmt.Errorf("want %s <path> <max>, got %q", drainVerb, args)
	}
	max, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil {
		return fmt.Errorf("the bound of %s: %w", args[1], err)
	}
	log := &Bounded{path: args[1], max: max, file: os.NewFile(3, args[1])}

	return errors.Join(Copy(log, os.Stdin), log.Close())
}
