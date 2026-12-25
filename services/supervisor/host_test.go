package supervisor_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/supervisor"
)

// logsGuest serves the logs port of a fake guest: the output it holds of each name, and a hang-up for a name it holds none of.
type logsGuest struct {
	mu     sync.Mutex
	output map[string]string
	// opens counts the logs connections each name was opened by.
	opens map[string]int
	// live counts the logs connections the guest holds now.
	live int
	// hangs is every name whose connection the guest ends once its output is sent, as a guest that power-cycles does.
	hangs map[string]bool
}

func (g *logsGuest) holding() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.live
}

func (g *logsGuest) hold(name, output string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.output[name] = output
}

func (g *logsGuest) opened(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.opens[name]
}

func (g *logsGuest) dial(_ context.Context, port uint32) (net.Conn, error) {
	if port != supervisor.LogsPort {
		return nil, fmt.Errorf("dialed port %d, want the logs port", port)
	}
	host, guest := net.Pipe()
	go g.serve(guest)

	return host, nil
}

func (g *logsGuest) serve(conn net.Conn) {
	defer conn.Close()
	var open supervisor.LogsOpen
	if err := supervisor.ReadHeader(conn, &open); err != nil {
		return
	}
	g.mu.Lock()
	g.opens[open.Name]++
	output, ok := g.output[open.Name]
	if ok {
		g.live++
	}
	g.mu.Unlock()
	if !ok {
		return
	}
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.live--
	}()
	if _, err := conn.Write(supervisor.LogsHeader(0, uint64(len(output)))); err != nil {
		return
	}
	var at uint64
	if err := binary.Read(conn, binary.BigEndian, &at); err != nil || at == supervisor.LogsStopped {
		return
	}
	if _, err := conn.Write([]byte(output[at:])); err != nil {
		return
	}
	g.mu.Lock()
	hang := g.hangs[open.Name]
	g.mu.Unlock()
	if hang {
		return
	}
	// The guest holds the connection until the host lets go of it, as a live process's sink does.
	for {
		if err := binary.Read(conn, binary.BigEndian, &at); err != nil {
			return
		}
	}
}

// newHost answers the host and what it lost so far, read under the lock its Lost writes under.
func newHost(t *testing.T, dir string, dial supervisor.Dialer) (*supervisor.Host, func() []error) {
	t.Helper()
	h, lost, _ := newHostWith(t, dir, dial, func(ctx context.Context) bool { return ctx.Err() == nil })

	return h, lost
}

// newHostWith is newHost over its own Again, and also answers what the host warned of so far.
func newHostWith(t *testing.T, dir string, dial supervisor.Dialer, again func(context.Context) bool) (*supervisor.Host, func() []error, func() []error) {
	t.Helper()
	var mu sync.Mutex
	var lost, warned []error
	h := supervisor.NewHost(supervisor.HostConfig{
		Dir:   dir,
		Dial:  dial,
		Again: again,
		Lost: func(err error) {
			mu.Lock()
			defer mu.Unlock()
			lost = append(lost, err)
		},
		Warn: func(err error) {
			t.Log(err)
			mu.Lock()
			defer mu.Unlock()
			warned = append(warned, err)
		},
		Pace: 10 * time.Millisecond,
	})
	t.Cleanup(h.Close)
	read := func(errs *[]error) func() []error {
		return func() []error {
			mu.Lock()
			defer mu.Unlock()

			return slices.Clone(*errs)
		}
	}

	return h, read(&lost), read(&warned)
}

// about is the errors in errs that name the process.
func about(errs []error, name string) []error {
	return slices.DeleteFunc(errs, func(err error) bool { return !strings.Contains(err.Error(), "process "+name+" ") })
}

// awaitLost waits for the host's first loss.
func awaitLost(t *testing.T, lost func() []error) error {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := lost(); len(got) > 0 {
			return got[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("the host lost nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func report(name string, seq uint64, state models.ProcessState) *models.ProcessReport {
	return &models.ProcessReport{Name: name, Seq: seq, ProcessStatus: models.ProcessStatus{State: state}}
}

func states(t *testing.T, dir string) string {
	t.Helper()
	table, err := supervisor.ReadProcesses(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range table {
		got = append(got, fmt.Sprintf("%s:%d:%s", p.Name, p.Seq, p.State))
	}

	return strings.Join(got, " ")
}

// awaitLog waits for a process's log to hold want.
func awaitLog(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := os.ReadFile(path)
		if err == nil && string(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("log %s = %q, %v; want %q", path, got, err, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Each name keeps its latest report by seq, an older one arriving late changes nothing, and the table reads in seq order.
func TestTheTableKeepsEachNamesLatestReport(t *testing.T) {
	dir := t.TempDir()
	h, _ := newHost(t, dir, (&logsGuest{output: map[string]string{}, opens: map[string]int{}}).dial)
	for _, r := range []*models.ProcessReport{
		report("web", 1, models.ProcessRunning),
		report("worker", 2, models.ProcessRunning),
		report("web", 4, models.ProcessExited),
		report("web", 3, models.ProcessRestarting),
	} {
		if err := h.Report(r); err != nil {
			t.Fatal(err)
		}
	}
	if got := states(t, dir); got != "worker:2:running web:4:exited" {
		t.Fatalf("table = %q", got)
	}
}

// A replay replaces the table: a name the guest let go of goes, and a later report the host already holds stays.
func TestAReplayReplacesTheTable(t *testing.T) {
	dir := t.TempDir()
	h, _ := newHost(t, dir, (&logsGuest{output: map[string]string{}, opens: map[string]int{}}).dial)
	for _, r := range []*models.ProcessReport{report("gone", 1, models.ProcessExited), report("web", 5, models.ProcessExited)} {
		if err := h.Report(r); err != nil {
			t.Fatal(err)
		}
	}
	state := supervisor.Message{
		Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion,
		Processes: []models.ProcessReport{*report("web", 2, models.ProcessRunning), *report("cron", 3, models.ProcessRunning)},
	}
	if err := h.Replay(state); err != nil {
		t.Fatal(err)
	}
	if got := states(t, dir); got != "cron:3:running web:5:exited" {
		t.Fatalf("table = %q", got)
	}
	if err := h.Outdated("sb"); err != nil {
		t.Fatalf("Outdated after a replay of version %d = %v", supervisor.ProcessVersion, err)
	}
}

// A replay of what the host holds writes nothing, so a full disk fails no attach (SHARD-341).
func TestAReplayOfTheSameTableWritesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := t.TempDir()
	h, _ := newHost(t, dir, (&logsGuest{output: map[string]string{}, opens: map[string]int{}}).dial)
	state := supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion, Processes: []models.ProcessReport{*report("web", 1, models.ProcessRunning)}}
	if err := h.Replay(state); err != nil {
		t.Fatal(err)
	}
	h.Close()

	// A directory that refuses a new file fails the write the way a full disk does.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	if err := h.Replay(state); err != nil {
		t.Fatalf("a replay of the same table = %v, want no write at all", err)
	}
	if err := h.Report(report("web", 2, models.ProcessExited)); err == nil {
		t.Fatal("a new report wrote into a directory that refuses a new file")
	}
}

// A guest from before named processes replays version zero, and every process verb on it is refused as too old.
func TestAGuestFromBeforeProcessesIsTooOld(t *testing.T) {
	h, _ := newHost(t, t.TempDir(), (&logsGuest{output: map[string]string{}, opens: map[string]int{}}).dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Ready: true, Logs: 1}); err != nil {
		t.Fatal(err)
	}
	err := h.Outdated("sb")
	if _, ok := errors.AsType[*models.SupervisorTooOldError](err); !ok {
		t.Fatalf("Outdated = %v, want SupervisorTooOldError", err)
	}
}

// A name the guest could forge into a path, or a report with none, is refused before it touches the table.
func TestAReportOfABadNameIsRefused(t *testing.T) {
	dir := t.TempDir()
	h, _ := newHost(t, dir, (&logsGuest{output: map[string]string{}, opens: map[string]int{}}).dial)
	if err := h.Report(report("../vm", 1, models.ProcessRunning)); err == nil {
		t.Fatal("a report named ../vm was taken")
	}
	if err := h.Report(nil); err == nil {
		t.Fatal("a process event with no report was taken")
	}
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Processes: []models.ProcessReport{*report("A", 1, models.ProcessRunning)}}); err == nil {
		t.Fatal("a replay of a process named A was taken")
	}
	if got := states(t, dir); got != "" {
		t.Fatalf("table = %q, want none", got)
	}
}

// A table past the bound drops its oldest ended report, as the guest drops it from its own.
func TestTheTableDropsItsOldestEndedReportPastTheBound(t *testing.T) {
	dir := t.TempDir()
	h, _ := newHost(t, dir, (&logsGuest{output: map[string]string{}, opens: map[string]int{}}).dial)
	for i := range models.MaxProcesses {
		state := models.ProcessRunning
		if i == 3 || i == 5 {
			state = models.ProcessExited
		}
		if err := h.Report(report(fmt.Sprintf("p%d", i), uint64(i+1), state)); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Report(report("late", 100, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	table, err := supervisor.ReadProcesses(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(table))
	for _, p := range table {
		names = append(names, p.Name)
	}
	if len(table) != models.MaxProcesses || slices.Contains(names, "p3") || !slices.Contains(names, "p5") || !slices.Contains(names, "late") {
		t.Fatalf("table = %v, want p3 dropped for late", names)
	}
}

// A report starts the follower of its name, whose output lands in its own log; one the guest holds nothing of is let go, and a later report follows it again.
func TestEachProcessLandsInItsOwnLog(t *testing.T) {
	dir := t.TempDir()
	guest := &logsGuest{output: map[string]string{"web": "web says hi\n", "worker": "worker says hi\n"}, opens: map[string]int{}}
	h, lost := newHost(t, dir, guest.dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*models.ProcessReport{report("web", 1, models.ProcessRunning), report("worker", 2, models.ProcessRunning), report("later", 3, models.ProcessRunning)} {
		if err := h.Report(r); err != nil {
			t.Fatal(err)
		}
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\n")
	awaitLog(t, supervisor.ProcessLogPath(dir, "worker"), "worker says hi\n")

	// The guest held nothing of later, so its follower left after one dial and never dials again on its own.
	deadline := time.Now().Add(5 * time.Second)
	for guest.opened("later") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if opens := guest.opened("later"); opens != 1 {
		t.Fatalf("later was opened %d times, want once", opens)
	}
	guest.hold("later", "now it speaks\n")
	if err := h.Report(report("later", 4, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "later"), "now it speaks\n")
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A guest whose logs protocol this host cannot read loses the sandbox, since a redial meets the same guest.
func TestAnUnknownLogsVersionLosesTheSandbox(t *testing.T) {
	guest := &logsGuest{output: map[string]string{"web": "hi\n"}, opens: map[string]int{}}
	h, lost := newHost(t, t.TempDir(), guest.dial)
	state := supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion + 1, Processes: []models.ProcessReport{*report("web", 1, models.ProcessRunning)}}
	if err := h.Replay(state); err != nil {
		t.Fatal(err)
	}
	if err := awaitLost(t, lost); !errors.Is(err, supervisor.ErrLogsVersion) {
		t.Fatalf("lost %v, want ErrLogsVersion", err)
	}
}

// A log whose cursor cannot be written loses the sandbox, and its follower dials no more, since a redial meets the same file.
func TestALogThatRefusesItsCursorLosesTheSandbox(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, supervisor.ProcessLogs, "web.cursor"), 0o700); err != nil {
		t.Fatal(err)
	}
	guest := &logsGuest{output: map[string]string{"web": "hi\n"}, opens: map[string]int{}}
	h, lost := newHost(t, dir, guest.dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 1, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	if err := awaitLost(t, lost); !strings.Contains(err.Error(), "the log of process web stopped") {
		t.Fatalf("lost %v, want the log of web stopped", err)
	}
	time.Sleep(100 * time.Millisecond)
	if opens := guest.opened("web"); opens != 1 {
		t.Fatalf("web was opened %d times, want once", opens)
	}
}

// A fresh boot forgets the table and every cursor, and keeps the logs, which outlive the run.
func TestForgetBootKeepsTheLogsAndDropsTheCursors(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, supervisor.ProcessLogs), 0o700); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(dir, supervisor.ProcessLogs)
	for _, name := range []string{"web.log", "web.cursor", "worker.cursor"} {
		if err := os.WriteFile(filepath.Join(logs, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, supervisor.ProcessTable), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.ForgetBoot(dir); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(logs)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != "web.log" {
		t.Fatalf("left %v, want web.log alone", left)
	}
	if _, err := os.Stat(filepath.Join(dir, supervisor.ProcessTable)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the table is still there: %v", err)
	}
	if err := supervisor.ForgetBoot(t.TempDir()); err != nil {
		t.Fatalf("ForgetBoot of a directory that holds none = %v", err)
	}
}

// Each process log a daemon before the bound left past it is cut to its last bytes.
func TestBoundProcessLogsBoundsEachLog(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, supervisor.ProcessLogs)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(supervisor.ProcessLogPath(dir, "web"), []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(supervisor.ProcessLogPath(dir, "worker"), []byte("0123"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.BoundProcessLogs(dir, 4); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int64{"web": 0, "worker": 4} {
		info, err := os.Stat(supervisor.ProcessLogPath(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != want {
			t.Errorf("%s is %d bytes, want %d", name, info.Size(), want)
		}
	}
}

// A process takes the sandbox's env under its own, its workdir and its user, unless it names its own; a named user is resolved in the guest.
func TestRunOfPutsAProcessWhereAnExecRuns(t *testing.T) {
	base := supervisor.Base{Env: []string{"PATH=/bin", "A=1"}, WorkDir: "/app", User: "1000:1000", Groups: []uint32{27}}
	run := base.RunOf(models.ProcessSpec{Name: "web", Argv: []string{"serve"}, Env: []string{"A=2"}, Restart: models.RestartSpec{Policy: models.RestartOnFailure, Retries: 3, Backoff: 2}})
	if run.Name != "web" || !slices.Equal(run.Env, []string{"PATH=/bin", "A=2"}) || run.WorkDir != "/app" || run.User != "1000:1000" || run.Lookup || !slices.Equal(run.Groups, []uint32{27}) {
		t.Fatalf("run = %+v", run)
	}
	if run.Restart != models.RestartOnFailure || run.Retries != 3 || run.Backoff != 2*time.Second {
		t.Fatalf("restart = %s %d %s", run.Restart, run.Retries, run.Backoff)
	}
	named := supervisor.Base{}.RunOf(models.ProcessSpec{Name: "web", Argv: []string{"serve"}, User: "app", WorkDir: "/srv"})
	if named.User != "app" || !named.Lookup || named.Groups != nil || named.WorkDir != "/srv" || named.Backoff != 0 {
		t.Fatalf("run = %+v", named)
	}
	if root := (supervisor.Base{}).RunOf(models.ProcessSpec{Name: "web", Argv: []string{"serve"}}); root.WorkDir != "/" {
		t.Fatalf("workdir = %q, want /", root.WorkDir)
	}
}

// await polls cond until it holds.
func await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processLogs(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, supervisor.ProcessLogs, "*.log"))
	if err != nil {
		t.Fatal(err)
	}

	return paths
}

// A replay keeps MaxProcesses, as a report does, and follows only the names it kept, so a forged state opens no more than the bound.
func TestAReplayKeepsTheBoundAndFollowsOnlyWhatItKept(t *testing.T) {
	dir := t.TempDir()
	guest := &logsGuest{output: map[string]string{}, opens: map[string]int{}}
	var replayed []models.ProcessReport
	for i := range 3 * models.MaxProcesses {
		name := fmt.Sprintf("p%d", i)
		guest.hold(name, name+" says hi\n")
		replayed = append(replayed, *report(name, uint64(i+1), models.ProcessRunning))
	}
	h, lost := newHost(t, dir, guest.dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion, Processes: replayed}); err != nil {
		t.Fatal(err)
	}
	table, err := supervisor.ReadProcesses(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(table) != models.MaxProcesses {
		t.Fatalf("the table holds %d reports, want %d", len(table), models.MaxProcesses)
	}
	for _, p := range table {
		awaitLog(t, supervisor.ProcessLogPath(dir, p.Name), p.Name+" says hi\n")
	}
	time.Sleep(100 * time.Millisecond)
	if logs := processLogs(t, dir); len(logs) != models.MaxProcesses {
		t.Fatalf("the host keeps %d logs, want %d", len(logs), models.MaxProcesses)
	}
	if held := guest.holding(); held != models.MaxProcesses {
		t.Fatalf("the host holds %d logs connections, want %d", held, models.MaxProcesses)
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A guest that keeps reporting new names past the bound keeps no more followers than the table holds: each name the table drops is let go.
func TestANameTheTableDropsIsNoLongerFollowed(t *testing.T) {
	dir := t.TempDir()
	guest := &logsGuest{output: map[string]string{}, opens: map[string]int{}}
	h, lost := newHost(t, dir, guest.dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	for i := range 4 * models.MaxProcesses {
		name := fmt.Sprintf("p%d", i)
		guest.hold(name, name+" says hi\n")
		if err := h.Report(report(name, uint64(i+1), models.ProcessRunning)); err != nil {
			t.Fatal(err)
		}
	}
	await(t, "the dropped names' followers to leave", func() bool { return guest.holding() <= models.MaxProcesses })
	if logs := processLogs(t, dir); len(logs) > supervisor.MaxProcessLogs {
		t.Fatalf("the host keeps %d logs, past %d", len(logs), supervisor.MaxProcessLogs)
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A name the table dropped and a later report holds again is followed again, from where its log left off.
func TestANameTheTableHoldsAgainIsFollowedAgain(t *testing.T) {
	dir := t.TempDir()
	guest := &logsGuest{output: map[string]string{"web": "web says hi\n"}, opens: map[string]int{}}
	h, _ := newHost(t, dir, guest.dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 1, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\n")
	for i := range models.MaxProcesses {
		if err := h.Report(report(fmt.Sprintf("p%d", i), uint64(i+2), models.ProcessRunning)); err != nil {
			t.Fatal(err)
		}
	}
	if got := states(t, dir); strings.Contains(got, "web:") {
		t.Fatalf("table = %q, want web dropped", got)
	}
	await(t, "web's follower to leave", func() bool { return guest.holding() == 0 })

	guest.hold("web", "web says hi\nand again\n")
	if err := h.Report(report("web", 100, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\nand again\n")
}

// A new log first deletes the least recently written logs of names the sandbox no longer holds, so the logs stay under MaxProcessLogs across boots; held names keep theirs.
func TestANewLogKeepsTheLogsUnderTheirBound(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, supervisor.ProcessLogs)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	// What a daemon before the bound left: more logs than the bound, oldest first, each with its rotated file and cursor.
	old := time.Now().Add(-time.Hour)
	var stale []string
	for i := range 3 * supervisor.MaxProcessLogs {
		name := fmt.Sprintf("old%d", i)
		stale = append(stale, name)
		path := supervisor.ProcessLogPath(dir, name)
		for _, file := range []string{path, path + ".1", filepath.Join(logs, name+".cursor")} {
			if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		at := old.Add(time.Duration(i) * time.Second)
		for _, file := range []string{path, path + ".1"} {
			if err := os.Chtimes(file, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	guest := &logsGuest{output: map[string]string{"web": "web says hi\n"}, opens: map[string]int{}}
	h, lost := newHost(t, dir, guest.dial)
	// The oldest log of all belongs to a name the guest still holds, so it stays.
	held := []models.ProcessReport{*report("old0", 1, models.ProcessExited)}
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion, Processes: held}); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 2, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\n")

	left := processLogs(t, dir)
	if len(left) != supervisor.MaxProcessLogs {
		t.Fatalf("the host keeps %d logs, want %d", len(left), supervisor.MaxProcessLogs)
	}
	newest := stale[len(stale)-supervisor.MaxProcessLogs+2:]
	for _, name := range append([]string{"old0", "web"}, newest...) {
		if !slices.Contains(left, supervisor.ProcessLogPath(dir, name)) {
			t.Errorf("the log of %s is gone, want it kept", name)
		}
	}
	for _, name := range stale[1 : len(stale)-len(newest)] {
		path := supervisor.ProcessLogPath(dir, name)
		for _, file := range []string{path, path + ".1", filepath.Join(logs, name+".cursor")} {
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s is still there: %v", file, err)
			}
		}
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A report decided on an older table never stops the follower a newer replay started: both reconcile under one lock.
func TestAReportAndAReplayTogetherLeaveTheReplayedNameFollowed(t *testing.T) {
	for i := range 50 {
		dir := t.TempDir()
		guest := &logsGuest{output: map[string]string{"web": "web says hi\n"}, opens: map[string]int{}}
		h, _ := newHost(t, dir, guest.dial)
		if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
			t.Fatal(err)
		}
		state := supervisor.Message{
			Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion,
			Processes: []models.ProcessReport{*report("cron", 1, models.ProcessRunning), *report("web", 2, models.ProcessRunning)},
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := h.Report(report("cron", 1, models.ProcessRunning)); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := h.Replay(state); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		if got := states(t, dir); !strings.Contains(got, "web:2:running") {
			t.Fatalf("run %d: table = %q, want web", i, got)
		}
		await(t, "web to stay followed", func() bool { return guest.holding() == 1 })
		h.Close()
	}
}

// With every slot held, a new name skips only its own log: one warning, no file, nothing lost, and the host goes on taking reports.
// Once a slot frees up, the name's next report gets it its log.
func TestAFullBoundSkipsOnlyTheNewLog(t *testing.T) {
	dir := t.TempDir()
	guest := &logsGuest{output: map[string]string{}, opens: map[string]int{}, hangs: map[string]bool{}}
	release := make(chan struct{})
	var waiting atomic.Int32
	// Each follower waits here after its guest hangs up, still holding its name, even once the table lets go of it.
	again := func(ctx context.Context) bool {
		waiting.Add(1)
		<-release

		return ctx.Err() == nil
	}
	h, lost, warned := newHostWith(t, dir, guest.dial, again)
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	for i := range supervisor.MaxProcessLogs {
		name := fmt.Sprintf("p%d", i)
		guest.hold(name, name+" says hi\n")
		guest.mu.Lock()
		guest.hangs[name] = true
		guest.mu.Unlock()
		if err := h.Report(report(name, uint64(i+1), models.ProcessRunning)); err != nil {
			t.Fatal(err)
		}
		await(t, name+"'s follower to wait", func() bool { return waiting.Load() == int32(i+1) }) //nolint:gosec // a small count
	}

	guest.hold("late", "late says hi\n")
	for seq := range 2 {
		if err := h.Report(report("late", uint64(100+seq), models.ProcessRunning)); err != nil {
			t.Fatalf("a report with the bound full = %v", err)
		}
	}
	await(t, "late's log to be skipped", func() bool { return len(about(warned(), "late")) > 0 })
	time.Sleep(time.Second)
	if got := about(warned(), "late"); len(got) != 1 {
		t.Fatalf("late warned %d times, want once: %v", len(got), got)
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v, want the sandbox kept", got)
	}
	if _, err := os.Stat(supervisor.ProcessLogPath(dir, "late")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("late opened a log past the bound: %v", err)
	}
	if logs := processLogs(t, dir); len(logs) != supervisor.MaxProcessLogs {
		t.Fatalf("the host keeps %d logs, want %d", len(logs), supervisor.MaxProcessLogs)
	}
	// Every verb the host serves still works: the table takes reports, and the guest is not too old.
	if err := h.Report(report("p31", 200, models.ProcessExited)); err != nil {
		t.Fatal(err)
	}
	if got := states(t, dir); !strings.Contains(got, "late:101:running") || !strings.Contains(got, "p31:200:exited") {
		t.Fatalf("table = %q", got)
	}
	if err := h.Outdated("sb"); err != nil {
		t.Fatalf("Outdated = %v", err)
	}

	// The followers the table let go of leave, their logs make room, and late's next report gets its log.
	free()
	if err := h.Report(report("late", 300, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "late"), "late says hi\n")
	if logs := processLogs(t, dir); len(logs) > supervisor.MaxProcessLogs {
		t.Fatalf("the host keeps %d logs, past %d", len(logs), supervisor.MaxProcessLogs)
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A name whose log a rotation renamed counts toward the bound, and goes with the rest when it is the least recently written.
func TestARotatedLogCountsTowardTheBound(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, supervisor.ProcessLogs)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	write := func(file string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// Only its rotated file, as between a rotation's rename and its next open, and the oldest of all.
	write(supervisor.ProcessLogPath(dir, "rotating")+".1", old)
	for i := range supervisor.MaxProcessLogs - 1 {
		write(supervisor.ProcessLogPath(dir, fmt.Sprintf("old%d", i)), old.Add(time.Duration(i+1)*time.Second))
	}

	guest := &logsGuest{output: map[string]string{"web": "web says hi\n"}, opens: map[string]int{}}
	h, lost := newHost(t, dir, guest.dial)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 1, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\n")
	if _, err := os.Stat(supervisor.ProcessLogPath(dir, "rotating") + ".1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the rotated log is still there: %v", err)
	}
	if _, err := os.Stat(supervisor.ProcessLogPath(dir, "old0")); err != nil {
		t.Fatalf("old0 went before the older rotated log: %v", err)
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A delete that fails while making room skips only the new log: one warning, nothing lost, and the name that failed keeps its log, so no cursor outlives it.
// Once the delete can go through, the name's next report gets its log.
func TestAFailedDeleteSkipsOnlyTheNewLog(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, supervisor.ProcessLogs)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for i := range supervisor.MaxProcessLogs {
		path := supervisor.ProcessLogPath(dir, fmt.Sprintf("old%d", i))
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := old.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// A cursor no delete removes: a directory with a file in it.
	cursor := filepath.Join(logs, "old0.cursor")
	if err := os.MkdirAll(filepath.Join(cursor, "x"), 0o700); err != nil {
		t.Fatal(err)
	}

	guest := &logsGuest{output: map[string]string{"web": "web says hi\n"}, opens: map[string]int{}}
	h, lost, warned := newHostWith(t, dir, guest.dial, func(ctx context.Context) bool { return ctx.Err() == nil })
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 1, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	await(t, "web's log to be skipped", func() bool { return len(about(warned(), "web")) > 0 })
	if got := about(warned(), "web"); len(got) != 1 || !strings.Contains(got[0].Error(), "delete the log of process old0") {
		t.Fatalf("warned %v, want the failed delete of old0 once", got)
	}
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v, want the sandbox kept", got)
	}
	if _, err := os.Stat(supervisor.ProcessLogPath(dir, "old0")); err != nil {
		t.Fatalf("old0 lost its log while its cursor stayed: %v", err)
	}
	if _, err := os.Stat(supervisor.ProcessLogPath(dir, "web")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("web opened a log past the bound: %v", err)
	}
	if err := h.Report(report("cron", 2, models.ProcessExited)); err != nil {
		t.Fatalf("a report after the skip = %v", err)
	}

	if err := os.RemoveAll(cursor); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 3, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\n")
	if got := lost(); len(got) != 0 {
		t.Fatalf("lost = %v", got)
	}
}

// A report that lands while the host warns of a skipped log still gets the name its log, with no report after it.
func TestAReportDuringTheSkipWarningIsNotLost(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, supervisor.ProcessLogs)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range supervisor.MaxProcessLogs {
		if err := os.WriteFile(supervisor.ProcessLogPath(dir, fmt.Sprintf("old%d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A cursor no delete removes, so the first try at web's log finds no room.
	cursor := filepath.Join(logs, "old0.cursor")
	if err := os.MkdirAll(filepath.Join(cursor, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(supervisor.ProcessLogPath(dir, "old0"), time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}

	warning, release := make(chan struct{}), make(chan struct{})
	var warned, released sync.Once
	free := func() { released.Do(func() { close(release) }) }
	guest := &logsGuest{output: map[string]string{"web": "web says hi\n"}, opens: map[string]int{}}
	h := supervisor.NewHost(supervisor.HostConfig{
		Dir:   dir,
		Dial:  guest.dial,
		Again: func(ctx context.Context) bool { return ctx.Err() == nil },
		Lost:  func(err error) { t.Errorf("lost %v", err) },
		// The first warning holds until the test has made room and reported web again.
		Warn: func(err error) {
			t.Log(err)
			if strings.Contains(err.Error(), "process web ") {
				warned.Do(func() { close(warning) })
				<-release
			}
		},
		Pace: 10 * time.Millisecond,
	})
	// Cleanups run last first, so the warning is released before Close waits for its follower.
	t.Cleanup(h.Close)
	t.Cleanup(free)
	if err := h.Replay(supervisor.Message{Kind: supervisor.KindState, Version: supervisor.ProcessVersion, Logs: supervisor.LogsVersion}); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 1, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-warning:
	case <-time.After(5 * time.Second):
		t.Fatal("the host never warned of web's skipped log")
	}
	if err := os.RemoveAll(cursor); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(report("web", 2, models.ProcessRunning)); err != nil {
		t.Fatal(err)
	}
	free()
	awaitLog(t, supervisor.ProcessLogPath(dir, "web"), "web says hi\n")
}
