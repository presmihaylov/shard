//go:build linux

package hangup

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/presmihaylov/shard/pkg/pty"
)

const testGrace = 500 * time.Millisecond

// started is a script that runs in a session of its own, as an exec does, and the pids it named on its output.
type started struct {
	cmd  *exec.Cmd
	pids map[string]int
	pair *pty.Pty
}

// run starts script under bash and reads the "name pid" lines it prints before "ready".
func run(t *testing.T, script string, tty bool) *started {
	t.Helper()
	s := &started{cmd: exec.Command("bash", "-c", script), pids: map[string]int{}}
	s.cmd.Env = append(os.Environ(), "PIDFILE="+filepath.Join(t.TempDir(), "pid"))
	var out io.Reader
	if tty {
		pair, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		s.pair, out = pair, pair.Master
		s.cmd.Stdin, s.cmd.Stdout, s.cmd.Stderr = pair.Replica, pair.Replica, pair.Replica
		s.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	}
	if !tty {
		read, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { read.Close(); write.Close() })
		out = read
		s.cmd.Stdout = write
		s.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.pids["leader"] = s.cmd.Process.Pid
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		if err := s.cmd.Wait(); err != nil && !errors.As(err, new(*exec.ExitError)) {
			t.Errorf("wait for the script: %v", err)
		}
	}()
	t.Cleanup(func() {
		for _, pid := range s.pids {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("end the test's process %d: %v", pid, err)
			}
		}
		<-reaped
		if s.pair != nil {
			if err := s.pair.Close(); err != nil {
				t.Error(err)
			}
		}
	})

	lines := bufio.NewScanner(out)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "ready" {
			return s
		}
		name, number, _ := strings.Cut(line, " ")
		pid, err := strconv.Atoi(number)
		if err != nil {
			t.Fatalf("the script said %q, want a name and a pid", line)
		}
		s.pids[name] = pid
	}
	t.Fatalf("the script ended before it was ready: %v", lines.Err())

	return nil
}

func installed(tool string) bool {
	_, err := exec.LookPath(tool)

	return err == nil
}

func alive(t *testing.T, pid int) bool {
	t.Helper()
	p, err := read(pid)
	if missing(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}

	return !p.zombie
}

func TestEnd(t *testing.T) {
	const quiet = " </dev/null >/dev/null 2>&1 & "
	cases := []struct {
		name   string
		script string
		tty    bool
		pipe   bool
		// survive are the processes that must outlive the hangup; every other one the script named must not.
		survive []string
		left    bool
		// graceful says nothing had to wait for the kill.
		graceful bool
		// switches says the script runs a command as another user, which takes root.
		switches bool
	}{
		{name: "a command in the foreground", script: "sleep 300 & echo child $!; echo ready; wait", tty: true, pipe: true, graceful: true},
		{name: "a handler that lingers", script: "(trap '' TERM; trap 'sleep 300' HUP; echo ready; while :; do sleep 0.05; done) & echo child $!; wait", tty: true, pipe: true},
		{name: "a child under nohup", script: "nohup sleep 300" + quiet + "echo nohup $!; sleep 0.2; echo ready; sleep 300", tty: true, pipe: true, survive: []string{"nohup"}, graceful: true},
		{name: "a child under setsid", script: "setsid sh -c 'echo $$ >&3; exec sleep 300' 3>\"$PIDFILE\"" + quiet + "sleep 0.2; echo detached $(cat \"$PIDFILE\"); echo ready; sleep 300", tty: true, pipe: true, survive: []string{"detached"}, graceful: true},
		{name: "the command itself ignores it", script: "trap '' HUP; echo ready; exec sleep 300", tty: true, pipe: true, survive: []string{"leader"}, left: true, graceful: true},
		{name: "a job in front under job control", script: "set -m; echo ready; sleep 300; echo over", tty: true, pipe: true, graceful: true},
		{name: "a background job on a terminal", script: "set -m; sleep 300" + quiet + "echo job $!; echo ready; sleep 300", tty: true, survive: []string{"job"}, graceful: true},
		{name: "a background job without a terminal", script: "set -m; sleep 300" + quiet + "echo job $!; echo ready; sleep 300", pipe: true, graceful: true},
		{name: "a stopped child", script: "sleep 300 & echo child $!; kill -STOP $!; echo ready; wait", tty: true, pipe: true, graceful: true},
		{name: "a child of a command under su", script: "su -s /bin/sh nobody -c 'sleep 300 & echo child $!; echo ready; wait'", tty: true, pipe: true, graceful: true, switches: true},
		{name: "a login shell under su", script: "su -s /bin/sh - daemon -c 'sleep 300 & echo child $!; echo ready; wait'", tty: true, pipe: true, graceful: true, switches: true},
		{name: "a command under runuser", script: "runuser -u nobody -- sh -c 'sleep 300 & echo child $!; echo ready; wait'", tty: true, pipe: true, graceful: true, switches: true},
		{name: "a command under sudo", script: "sudo -u nobody sh -c 'sleep 300 & echo child $!; echo ready; wait'", tty: true, pipe: true, graceful: true, switches: true},
		{name: "su inside su", script: "su -c \"su -s /bin/sh nobody -c 'sleep 300 & echo child \\$!; echo ready; wait'\"", tty: true, pipe: true, graceful: true, switches: true},
		{name: "a handler that lingers under su", script: "su -s /bin/sh nobody -c 'trap \"\" TERM; trap \"sleep 300\" HUP; echo child $$; echo ready; while :; do sleep 0.05; done'", tty: true, pipe: true, switches: true},
		{name: "a child under nohup in su", script: "su -s /bin/sh nobody -c 'nohup sleep 300" + quiet + "echo nohup $!; sleep 0.2; echo ready; sleep 300'", tty: true, pipe: true, survive: []string{"nohup"}, graceful: true, switches: true},
		{name: "a child under setsid in su", script: "su -s /bin/bash nobody -c 'set -m; setsid sleep 300" + quiet + "sleep 0.2; echo detached $(pgrep -nx sleep); echo ready; sleep 300'", pipe: true, tty: true, survive: []string{"detached"}, graceful: true, switches: true},
	}
	for _, tc := range cases {
		for _, tty := range []bool{true, false} {
			if tty && !tc.tty || !tty && !tc.pipe {
				continue
			}
			t.Run(tc.name+map[bool]string{true: "/terminal", false: "/pipes"}[tty], func(t *testing.T) {
				if tc.switches && os.Getuid() != 0 {
					t.Skip("only root switches users without a password")
				}
				if tool, _, _ := strings.Cut(tc.script, " "); tc.switches && !installed(tool) {
					t.Skipf("this host has no %s", tool)
				}
				s := run(t, tc.script, tty)
				time.Sleep(100 * time.Millisecond)
				began := time.Now()
				left, err := End(t.Context(), s.pids["leader"], s.holds, testGrace)
				if err != nil {
					t.Fatalf("End: %v", err)
				}
				took := time.Since(began)
				if left != tc.left {
					t.Errorf("End says the command runs on: %v, want %v", left, tc.left)
				}
				if tc.graceful == (took >= testGrace) {
					t.Errorf("End took %s, want the kill needed: %v", took, !tc.graceful)
				}
				for name, pid := range s.pids {
					if want := slices.Contains(tc.survive, name); alive(t, pid) != want {
						t.Errorf("%s (pid %d) runs on: %v, want %v", name, pid, !want, want)
					}
				}
			})
		}
	}
}

func (s *started) holds() error { return s.cmd.Process.Signal(syscall.Signal(0)) }

func TestEndTouchesNoProcessThatIsNotTheCommand(t *testing.T) {
	s := run(t, "echo ready; exec sleep 300", false)
	for _, gone := range []error{os.ErrProcessDone, unix.ESRCH} {
		left, err := End(t.Context(), s.pids["leader"], func() error { return gone }, testGrace)
		if left || err != nil {
			t.Errorf("End = %v, %v; want false, nil for a command that ended", left, err)
		}
	}
	if !alive(t, s.pids["leader"]) {
		t.Error("End reached a process on a pid that is no longer the command's")
	}
}

func TestEndReachesOnlyItsOwnSession(t *testing.T) {
	other := run(t, "sleep 300 & echo child $!; echo ready; wait", false)
	s := run(t, "echo ready; exec sleep 300", false)
	if _, err := End(t.Context(), s.pids["leader"], s.holds, testGrace); err != nil {
		t.Fatal(err)
	}
	if !alive(t, other.pids["leader"]) || !alive(t, other.pids["child"]) {
		t.Error("the hangup of one command ended another's")
	}
}
