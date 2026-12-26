//go:build linux

package hangup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	firstLook = 20 * time.Millisecond
	lastLook  = time.Second
)

// scans shares one walk of the process table between every hangup that waits for it, so many at once cost one.
var scans struct {
	mu    sync.Mutex
	began time.Time
	table []process
}

// process is one line of the process table; its pid and start time together name it.
type process struct {
	pid, parent, group, session int
	terminal                    int
	foreground                  int
	name                        string
	start                       string
	zombie                      bool
}

// switchers start a command as another user, su -c in a session of its own that a hangup of the first never reaches.
var switchers = map[string]bool{"su": true, "runuser": true, "sudo": true}

// target is what one command's disconnect reaches: its session, and each one a switcher in it started for its own command.
type target struct {
	leader process
	parts  []*part
}

// part is the reach into one session, which stops at the groups in front when the session has a terminal.
type part struct {
	leader process
	// whole takes every group of the session, for a command with no terminal to say which one is in front.
	whole  bool
	groups map[int]bool
}

func newPart(leader process) *part {
	s := &part{leader: leader, whole: leader.session == leader.pid && leader.terminal == 0, groups: map[int]bool{}}
	if leader.group == leader.pid {
		s.groups[leader.pid] = true
	}

	return s
}

// End hangs up the command on pid and what runs in front of it, kills what outlives grace, and returns once all of it is gone.
// What ignores a hangup, left its session or was put behind a terminal runs on; left says the command itself does.
// holds must fail with os.ErrProcessDone or ESRCH once pid is no longer the command.
func End(ctx context.Context, pid int, holds func() error, grace time.Duration) (left bool, err error) {
	leader, err := read(pid)
	if missing(err) || leader.zombie {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Asked after the read, so what was read is the command and not a later process on its pid.
	err = holds()
	if missing(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check that pid %d is still the command: %w", pid, err)
	}

	t := &target{leader: leader, parts: []*part{newPart(leader)}}
	deadline := time.Now().Add(grace)
	hung := map[process]bool{}
	for look := firstLook; ; look = min(2*look, lastLook) {
		members, alive, err := t.look()
		if err != nil {
			return false, err
		}
		busy, err := signalAll(members, hung, time.Now().After(deadline))
		if err != nil {
			return false, err
		}
		if !busy {
			return alive, nil
		}

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(look):
		}
	}
}

// signalAll hangs up each member once and kills it past the deadline; busy is false when only processes that ignore a hangup are left.
func signalAll(members []process, hung map[process]bool, late bool) (busy bool, err error) {
	for _, p := range members {
		ignores, err := ignoresHangup(p.pid)
		if missing(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if ignores {
			continue
		}
		busy = true

		name := p.identity()
		var sigs []syscall.Signal
		if !hung[name] {
			hung[name] = true
			// A stopped process takes the hangup only once it continues.
			sigs = append(sigs, syscall.SIGHUP, syscall.SIGCONT)
		}
		if late {
			sigs = append(sigs, syscall.SIGKILL)
		}
		if err := send(p, sigs); err != nil {
			return false, err
		}
	}

	return busy, nil
}

// look answers the live processes the disconnect reaches, and whether the command itself is one of them.
func (t *target) look() (members []process, alive bool, err error) {
	table, err := scan()
	if err != nil {
		return nil, false, err
	}

	live := make(map[int]process, len(table))
	for _, p := range table {
		if !p.zombie {
			live[p.pid] = p
		}
	}
	// The kernel reuses a pid only once no process is left in its session or group.
	t.parts = slices.DeleteFunc(t.parts, func(s *part) bool {
		p, found := live[s.leader.pid]

		return found && p.start != s.leader.start
	})
	for _, s := range t.parts {
		s.front(live)
	}
	t.follow(live)
	for _, p := range live {
		if t.reaches(p) {
			members = append(members, p)
		}
	}
	command, found := live[t.leader.pid]

	return members, found && command.start == t.leader.start, nil
}

// follow adds the session of each command a reached switcher runs, and of what that command switches to in turn.
func (t *target) follow(live map[int]process) {
	for more := true; more; {
		more = false
		for _, p := range live {
			parent, found := live[p.parent]
			if p.session != p.pid || !found || !switchers[parent.name] || !t.reaches(parent) || t.reaches(p) {
				continue
			}
			s := newPart(p)
			s.front(live)
			t.parts = append(t.parts, s)
			more = true
		}
	}
}

func (t *target) reaches(p process) bool {
	return slices.ContainsFunc(t.parts, func(s *part) bool { return s.reaches(p) })
}

// front remembers the group in front of the terminal, since the terminal forgets it once the shell ends.
func (s *part) front(live map[int]process) {
	leader, found := live[s.leader.pid]
	if found && leader.session == leader.pid && leader.foreground > 0 {
		s.groups[leader.foreground] = true
	}
}

func (s *part) reaches(p process) bool {
	if p.pid == s.leader.pid {
		return true
	}
	if p.session != s.leader.session {
		return false
	}

	return s.whole || s.groups[p.group]
}

func (p process) identity() process { return process{pid: p.pid, start: p.start} }

// send signals p by a pidfd checked against its start time, so no signal reaches a later process on its pid.
func send(p process, sigs []syscall.Signal) (err error) {
	if len(sigs) == 0 {
		return nil
	}
	fd, err := unix.PidfdOpen(p.pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open a pidfd on pid %d: %w", p.pid, err)
	}
	defer func() { err = errors.Join(err, unix.Close(fd)) }()

	now, err := read(p.pid)
	if missing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if now.start != p.start {
		return nil
	}
	for _, sig := range sigs {
		err := unix.PidfdSendSignal(fd, sig, nil, 0)
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("send %s to pid %d: %w", sig, p.pid, err)
		}
	}

	return nil
}

// scan answers a process table no older than the call, which the caller must not change.
func scan() ([]process, error) {
	asked := time.Now()
	scans.mu.Lock()
	defer scans.mu.Unlock()
	if scans.began.After(asked) {
		return scans.table, nil
	}

	began := time.Now()
	table, err := walk()
	if err != nil {
		return nil, err
	}
	scans.began, scans.table = began, table

	return table, nil
}

func walk() ([]process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list the processes: %w", err)
	}
	table := make([]process, 0, len(entries))
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		p, err := read(pid)
		if missing(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		table = append(table, p)
	}

	return table, nil
}

func read(pid int) (process, error) {
	path := fmt.Sprintf("/proc/%d/stat", pid)
	raw, err := os.ReadFile(path)
	if err != nil {
		return process{}, fmt.Errorf("read the process on pid %d: %w", pid, err)
	}
	// The command name may hold spaces and parentheses, so the fields count from its last one.
	_, name, _ := strings.Cut(string(raw[:max(0, bytes.LastIndexByte(raw, ')'))]), "(")
	fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(fields) < 20 {
		return process{}, fmt.Errorf("read %s: it holds %d fields", path, len(fields))
	}

	p := process{pid: pid, name: name, start: fields[19]}
	threads := 0
	numbers := map[int]*int{1: &p.parent, 2: &p.group, 3: &p.session, 4: &p.terminal, 5: &p.foreground, 17: &threads}
	for at, into := range numbers {
		if *into, err = strconv.Atoi(fields[at]); err != nil {
			return process{}, fmt.Errorf("read %s: %w", path, err)
		}
	}
	// A process whose first thread ended reads as a zombie while its other threads run.
	p.zombie = (fields[0] == "Z" || fields[0] == "X") && threads <= 1

	return p, nil
}

func ignoresHangup(pid int) (bool, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false, fmt.Errorf("read the signals of pid %d: %w", pid, err)
	}
	for line := range strings.Lines(string(raw)) {
		mask, found := strings.CutPrefix(line, "SigIgn:")
		if !found {
			continue
		}
		bits, err := strconv.ParseUint(strings.TrimSpace(mask), 16, 64)
		if err != nil {
			return false, fmt.Errorf("read the signals of pid %d: %w", pid, err)
		}

		return bits&(1<<(uint(syscall.SIGHUP)-1)) != 0, nil
	}

	return false, fmt.Errorf("the status of pid %d names no ignored signals", pid)
}

// missing says a process went away, which a read of its files answers in either form.
func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) || errors.Is(err, os.ErrProcessDone)
}

// Behind answers the session a relay on pid started for its command, or pid when its command line does not begin with relay.
func Behind(pid int, relay []string) (int, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if missing(err) {
		return pid, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the command line of pid %d: %w", pid, err)
	}
	argv := strings.Split(string(raw), "\x00")
	if len(argv) < len(relay) || !slices.Equal(argv[:len(relay)], relay) {
		return pid, nil
	}

	table, err := scan()
	if err != nil {
		return 0, err
	}
	for _, p := range table {
		if p.parent == pid && p.session == p.pid {
			return p.pid, nil
		}
	}

	return pid, nil
}
