package sandbox_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/supervisor"
)

const (
	guestHosts  = "127.0.0.1\tlocalhost\n10.200.0.2\tagent1\n"
	hostsBegin  = "# BEGIN shard links: shard rewrites the lines up to the END line as the links change\n"
	hostsEnd    = "# END shard links\n"
	myDBLine    = "10.86.0.1\tmy_db my-db\n"
	webLine     = "10.86.0.2\tweb1\n"
	linkedHosts = guestHosts + hostsBegin + myDBLine + hostsEnd
)

func TestLinkHostsGiveANameWithAnUnderscoreItsDNSSpelling(t *testing.T) {
	link := func(target string) models.Link { return models.Link{Target: target, Address: addr("10.86.0.1")} }
	cases := []struct {
		name   string
		self   string
		target []string
		want   [][]string
	}{
		{"a name with an underscore", "agent1", []string{"my_db"}, [][]string{{"my_db", "my-db"}}},
		{"a name that is already a hostname", "agent1", []string{"web-1"}, [][]string{{"web-1"}}},
		{"an alias another target holds", "agent1", []string{"my_db", "my-db"}, [][]string{{"my_db"}, {"my-db"}}},
		{"an alias the sandbox itself holds", "my-db", []string{"my_db"}, [][]string{{"my_db"}}},
		{"an alias two targets spell alike", "agent1", []string{"a_-b", "a-_b"}, [][]string{{"a_-b"}, {"a-_b"}}},
		{"an alias that starts with a hyphen", "agent1", []string{"_db"}, [][]string{{"_db"}}},
		{"an alias that ends with a hyphen", "agent1", []string{"db_"}, [][]string{{"db_"}}},
		{"an alias over 63 characters", "agent1", []string{strings.Repeat("a", 63) + "_"}, [][]string{{strings.Repeat("a", 63) + "_"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var links []models.Link
			for _, target := range tc.target {
				links = append(links, link(target))
			}

			hosts := sandbox.LinkHosts(tc.self, links)

			var got [][]string
			for _, h := range hosts {
				got = append(got, h.Names)
			}
			if !slices.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("names = %v, want %v", got, tc.want)
			}
		})
	}
}

// guestFiles serves each guest's /etc/hosts as shard-init would, and keeps the user every exec ran as and how many writes it took.
type guestFiles struct {
	hosts  map[string]string
	users  []string
	writes int
	// irregular answers each read as shard-init answers a FIFO or a device, which it will not read.
	irregular bool
}

func (g *guestFiles) serve(t *testing.T, p *fakeProvider) func(models.ExecSpec) (models.ExitStatus, error) {
	return guest(t, func(header supervisor.FileHeader, spec models.ExecSpec) error {
		g.users = append(g.users, spec.User)
		if header.Path != "/etc/hosts" {
			t.Errorf("the guest got %s %s, want /etc/hosts", header.Op, header.Path)
		}
		if header.Op == supervisor.OpPut {
			body := make([]byte, header.Size)
			if _, err := io.ReadFull(spec.Stdin, body); err != nil {
				return err
			}
			g.hosts[p.execID] = string(body)
			g.writes++

			return supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular, Size: header.Size}})
		}
		if g.irregular {
			return supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Error: "/etc/hosts is not a regular file", Code: supervisor.FileInvalid})
		}
		hosts, ok := g.hosts[p.execID]
		if !ok {
			return supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Error: "no /etc/hosts", Code: supervisor.FileNotFound})
		}
		if err := supervisor.WriteMessage(spec.Stdout, supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular, Size: int64(len(hosts))}}); err != nil {
			return err
		}
		_, err := io.WriteString(spec.Stdout, hosts)

		return err
	})
}

// runningLinkHost is a link host whose named sandboxes run, each guest holding guestHosts.
func runningLinkHost(t *testing.T, names []string, running ...string) (linkHost, *guestFiles) {
	t.Helper()

	h := newLinkHost(t, names...)
	g := &guestFiles{hosts: map[string]string{}}
	for _, name := range running {
		h.setState(t, name, models.StateRunning)
		g.hosts[h.ids[name]] = guestHosts
	}
	h.provider.status = models.Status{Exists: true, State: models.StateRunning, PID: 42}
	h.provider.serve = g.serve(t, h.provider)

	return h, g
}

func (h linkHost) setState(t *testing.T, name string, state models.State) {
	t.Helper()

	err := h.repo.Update(h.ids[name], func(sb *models.Sandbox) error {
		sb.State, sb.PID = state, 42
		if state == models.StatePaused {
			sb.PID, sb.Checkpoint = 0, "/checkpoints/"+name
		}

		return nil
	})
	if err != nil {
		t.Fatalf("set %s %s: %v", name, state, err)
	}
}

func TestLinksOfARunningSourceReachItsHostsAsRoot(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "my_db", "web1"}, "agent1")

	h.link(t, "agent1", "my_db")
	if got := g.hosts[h.ids["agent1"]]; got != linkedHosts {
		t.Fatalf("after the link agent1's hosts = %q, want %q", got, linkedHosts)
	}
	h.link(t, "agent1", "web1")
	if got, want := g.hosts[h.ids["agent1"]], guestHosts+hostsBegin+myDBLine+webLine+hostsEnd; got != want {
		t.Fatalf("after the second link agent1's hosts = %q, want %q", got, want)
	}

	if err := h.svc.RemoveLink(t.Context(), "agent1", "my_db"); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if got, want := g.hosts[h.ids["agent1"]], guestHosts+hostsBegin+webLine+hostsEnd; got != want {
		t.Fatalf("after the unlink agent1's hosts = %q, want %q", got, want)
	}
	if err := h.svc.RemoveLink(t.Context(), "agent1", "web1"); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if got := g.hosts[h.ids["agent1"]]; got != guestHosts {
		t.Fatalf("with no link agent1's hosts = %q, want the guest's own %q", got, guestHosts)
	}
	if i := slices.IndexFunc(g.users, func(u string) bool { return u != "0" }); i >= 0 {
		t.Errorf("an exec ran as %q, want root for the file root owns", g.users[i])
	}
}

func TestALinkOfAStoppedSourceExecsNothing(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "my_db"})

	h.link(t, "agent1", "my_db")

	if len(g.users) != 0 {
		t.Errorf("the link ran %d execs in a stopped source, want none", len(g.users))
	}
}

func TestRemoveOfATargetTakesItsLineOutOfEveryRunningSource(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "agent2", "my_db", "web1"}, "agent1", "agent2")
	h.link(t, "agent1", "my_db")
	h.link(t, "agent1", "web1")
	h.link(t, "agent2", "web1")
	// One status answers for every sandbox: web1 is down as the remove asks, and the sources are up as their writes ask.
	live := h.provider.status
	h.provider.status = models.Status{Exists: true, State: models.StateStopped}
	h.provider.onRemove = func() { h.provider.status = live }

	if err := h.svc.Remove(t.Context(), "web1", false); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if got := g.hosts[h.ids["agent1"]]; got != linkedHosts {
		t.Errorf("agent1's hosts = %q, want my_db alone %q", got, linkedHosts)
	}
	if got := g.hosts[h.ids["agent2"]]; got != guestHosts {
		t.Errorf("agent2's hosts = %q, want the guest's own %q", got, guestHosts)
	}
}

func TestAHostsWriteThatFailsKeepsTheLinkAndARetryWritesIt(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "my_db"}, "agent1")
	files := h.provider.serve
	h.provider.serve = guest(t, refuse(""))

	_, err := h.svc.AddLink(t.Context(), "agent1", "my_db")

	if err == nil || !strings.Contains(err.Error(), "/etc/hosts") {
		t.Fatalf("link = %v, want the hosts write's failure", err)
	}
	if got := h.links(t, "agent1"); len(got) != 1 {
		t.Fatalf("agent1 holds %+v, want the link the seam serves", got)
	}

	h.provider.serve = files
	if _, err := h.svc.AddLink(t.Context(), "agent1", "my_db"); err != nil {
		t.Fatalf("retry the link: %v", err)
	}
	if got := g.hosts[h.ids["agent1"]]; got != linkedHosts {
		t.Errorf("after the retry agent1's hosts = %q, want %q", got, linkedHosts)
	}
}

func TestAHostsFileTheGuestWillNotReadIsNeverReplaced(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "my_db"}, "agent1")
	g.irregular = true

	_, err := h.svc.AddLink(t.Context(), "agent1", "my_db")

	if err == nil || !strings.Contains(err.Error(), "/etc/hosts") {
		t.Errorf("link = %v, want the refused read of /etc/hosts", err)
	}
	if g.writes != 0 {
		t.Errorf("the guest took %d writes, want none over a file it would not read", g.writes)
	}
}

// upVerbs bring agent1 up from the state each names, the two ways a guest comes back holding the lines it had.
type upVerb struct {
	name  string
	state models.State
	verb  func(*sandbox.Service, *testing.T) (models.Sandbox, error)
}

var upVerbs = []upVerb{
	{"start", models.StateStopped, func(s *sandbox.Service, t *testing.T) (models.Sandbox, error) { return s.Start(t.Context(), "agent1") }},
	{"resume", models.StatePaused, func(s *sandbox.Service, t *testing.T) (models.Sandbox, error) { return s.Resume(t.Context(), "agent1") }},
}

func TestStartAndResumeWriteTheLinksTheGuestMissed(t *testing.T) {
	for _, tc := range upVerbs {
		t.Run(tc.name, func(t *testing.T) {
			h, g := runningLinkHost(t, []string{"agent1", "my_db"})
			h.link(t, "agent1", "my_db")
			h.setState(t, "agent1", tc.state)
			g.hosts[h.ids["agent1"]] = guestHosts

			if _, err := tc.verb(h.svc, t); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			if got := g.hosts[h.ids["agent1"]]; got != linkedHosts {
				t.Errorf("after the %s agent1's hosts = %q, want %q", tc.name, got, linkedHosts)
			}
		})
	}
}

func TestAStartWhoseHostsWriteFailsRunsOnAndReportsIt(t *testing.T) {
	h, _ := runningLinkHost(t, []string{"agent1", "my_db"})
	h.link(t, "agent1", "my_db")
	h.provider.serve = guest(t, refuse(""))

	sb, err := h.svc.Start(t.Context(), "agent1")

	if err != nil || sb.State != models.StateRunning {
		t.Fatalf("start = %s, %v, want it running", sb.State, err)
	}
	if got := *h.reports; len(got) != 1 || !strings.Contains(got[0], "did not reach its /etc/hosts") {
		t.Errorf("the service reported %q, want the hosts write's failure", got)
	}
}

// linkDrop takes agent1's link to my_db away while agent1 is down.
type linkDrop struct {
	name string
	drop func(*testing.T, linkHost) error
}

func TestStartAndResumeTakeOutTheLineOfTheLastLinkDroppedWhileDown(t *testing.T) {
	drops := []linkDrop{
		{"unlink", func(t *testing.T, h linkHost) error { return h.svc.RemoveLink(t.Context(), "agent1", "my_db") }},
		{"remove the target", func(t *testing.T, h linkHost) error {
			// One status answers for every sandbox: my_db is down as the remove asks, and agent1 is up as its start asks.
			live := h.provider.status
			h.provider.status = models.Status{Exists: true, State: models.StateStopped}
			defer func() { h.provider.status = live }()

			return h.svc.Remove(t.Context(), "my_db", false)
		}},
	}
	for _, up := range upVerbs {
		for _, d := range drops {
			t.Run(up.name+" after "+d.name, func(t *testing.T) { dropWhileDown(t, up, d) })
		}
	}
}

// dropWhileDown drops agent1's last link while it is down, brings it up, and wants the guest's own lines back.
func dropWhileDown(t *testing.T, up upVerb, d linkDrop) {
	t.Helper()
	h, g := runningLinkHost(t, []string{"agent1", "my_db"}, "agent1")
	h.link(t, "agent1", "my_db")
	h.setState(t, "agent1", up.state)

	if err := d.drop(t, h); err != nil {
		t.Fatalf("%s: %v", d.name, err)
	}
	if got := g.hosts[h.ids["agent1"]]; got != linkedHosts {
		t.Fatalf("while down agent1's hosts = %q, want the lines it went down with %q", got, linkedHosts)
	}
	if _, err := up.verb(h.svc, t); err != nil {
		t.Fatalf("%s: %v", up.name, err)
	}

	if got := g.hosts[h.ids["agent1"]]; got != guestHosts {
		t.Errorf("after the %s agent1's hosts = %q, want the guest's own %q", up.name, got, guestHosts)
	}
}

func TestAStartWithNoLinksLeavesAHostsFileWithNoBlockUnwritten(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1"})
	g.hosts[h.ids["agent1"]] = guestHosts

	if _, err := h.svc.Start(t.Context(), "agent1"); err != nil {
		t.Fatalf("start: %v", err)
	}

	if got := g.hosts[h.ids["agent1"]]; got != guestHosts || g.writes != 0 {
		t.Errorf("after the start agent1's hosts = %q after %d writes, want the guest's own %q and no write", got, g.writes, guestHosts)
	}
	if len(*h.reports) != 0 {
		t.Errorf("the service reported %q, want nothing", *h.reports)
	}
}

func TestCreateWithLinksHandsTheProviderTheirHosts(t *testing.T) {
	h := newLinkHost(t, "my_db")
	req := alpine()
	req.Links = []string{"my_db"}

	if _, err := h.svc.Create(t.Context(), req); err != nil {
		t.Fatalf("create: %v", err)
	}

	want := []models.Host{{Address: addr("10.86.0.1"), Names: []string{"my_db", "my-db"}}}
	if got := h.provider.spec.Network.Hosts; !slices.EqualFunc(got, want, sameHost) {
		t.Errorf("the provider got hosts %+v, want %+v", got, want)
	}
}

func sameHost(a, b models.Host) bool { return a.Address == b.Address && slices.Equal(a.Names, b.Names) }

// The create read its links before the pull, so a target removed since is still among the lines its guest booted with.
func TestCreateTakesOutTheLineOfATargetRemovedWhileItCameUp(t *testing.T) {
	h, g := runningLinkHost(t, []string{"my_db"})
	req := alpine()
	req.Name, req.Links = "agent2", []string{"my_db"}
	sb, err := h.svc.Prepare(t.Context(), req)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	g.hosts[sb.ID] = linkedHosts
	gate, entered := make(chan struct{}), make(chan struct{})
	h.provider.gate, h.provider.entered = gate, entered
	completed := make(chan error, 1)
	go func() { completed <- h.svc.Complete(t.Context(), sb.ID, req) }()

	<-entered
	removeStopped(t, h, "my_db")
	close(gate)
	if err := <-completed; err != nil {
		t.Fatalf("complete: %v", err)
	}

	if got := h.provider.spec.Network.Hosts; len(got) != 1 {
		t.Fatalf("the guest booted with hosts %+v, want the line of the link the create read", got)
	}
	if got := g.hosts[sb.ID]; got != guestHosts {
		t.Errorf("after the create agent2's hosts = %q, want the guest's own %q", got, guestHosts)
	}
}

func TestForkTakesOutTheLineOfATargetRemovedWhileItCameUp(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "my_db"}, "agent1")
	h.link(t, "agent1", "my_db")
	h.provider.onFork = func() {
		fork, err := h.repo.Resolve("fork1")
		if err != nil {
			t.Errorf("resolve the fork: %v", err)

			return
		}
		g.hosts[fork] = linkedHosts
		removeStopped(t, h, "my_db")
	}

	sb, err := h.svc.Fork(t.Context(), "agent1", sandbox.CopyRequest{Name: "fork1"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	if got := h.provider.spec.Network.Hosts; len(got) != 1 {
		t.Fatalf("the fork came up with hosts %+v, want the line of the link it copied", got)
	}
	if got := g.hosts[sb.ID]; got != guestHosts {
		t.Errorf("after the fork its hosts = %q, want the guest's own %q", got, guestHosts)
	}
}

// removeStopped removes the named sandbox, which the one status the fake answers must call stopped meanwhile.
func removeStopped(t *testing.T, h linkHost, name string) {
	t.Helper()
	live := h.provider.status
	h.provider.status = models.Status{Exists: true, State: models.StateStopped}
	defer func() { h.provider.status = live }()

	if err := h.svc.Remove(t.Context(), name, false); err != nil {
		t.Fatalf("remove %s: %v", name, err)
	}
}

func TestADaemonStartRewritesEveryGuestThoughOneGuestsExecStalls(t *testing.T) {
	h := tunedLinkHost(t, func(cfg *sandbox.Config) { cfg.HostsBudget = 50 * time.Millisecond }, "agent1", "agent2")
	g := &guestFiles{hosts: map[string]string{}}
	for _, name := range []string{"agent1", "agent2"} {
		h.setState(t, name, models.StateRunning)
		g.hosts[h.ids[name]] = guestHosts + hostsBegin + webLine + hostsEnd
	}
	h.provider.status = models.Status{Exists: true, State: models.StateRunning, PID: 42}
	// agent1 answers Status, but its shard-init never takes a files exec.
	files := g.serve(t, h.provider)
	h.provider.serve = func(spec models.ExecSpec) (models.ExitStatus, error) {
		ctx := h.provider.execCtx
		if h.provider.execID != h.ids["agent1"] {
			return files(spec)
		}
		<-ctx.Done()

		return models.ExitStatus{}, ctx.Err()
	}

	adopted := make(chan struct{})
	go func() {
		defer close(adopted)
		h.svc.AdoptHosts(t.Context(), []models.Sandbox{{ID: h.ids["agent1"]}, {ID: h.ids["agent2"]}})
	}()
	select {
	case <-adopted:
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon start still waits on agent1's stalled exec")
	}

	if got := g.hosts[h.ids["agent2"]]; got != guestHosts {
		t.Errorf("agent2's hosts = %q, want the guest's own %q", got, guestHosts)
	}
	if !slices.ContainsFunc(*h.reports, func(line string) bool { return strings.Contains(line, h.ids["agent1"]) }) {
		t.Errorf("reports = %q, want one naming agent1's rewrite that ran out of time", *h.reports)
	}
}

func TestAGuestThatAnswersAgainLosesTheLineOfALinkDroppedWhileItDidNot(t *testing.T) {
	h, g := runningLinkHost(t, []string{"agent1", "my_db"}, "agent1")
	h.link(t, "agent1", "my_db")
	h.setState(t, "agent1", models.StateUnresponsive)
	removeStopped(t, h, "my_db")
	if got := g.hosts[h.ids["agent1"]]; got != linkedHosts {
		t.Fatalf("while unresponsive agent1's hosts = %q, want the lines it stopped answering with %q", got, linkedHosts)
	}
	sb, err := h.repo.Get(h.ids["agent1"])
	if err != nil {
		t.Fatalf("get agent1: %v", err)
	}

	if err := h.svc.Liveness(t.Context(), []models.Sandbox{sb}, time.Now().UTC(), func(string) {}); err != nil {
		t.Fatalf("liveness: %v", err)
	}

	if got, err := h.repo.Get(h.ids["agent1"]); err != nil || got.State != models.StateRunning {
		t.Fatalf("agent1 = %s, %v, want running once it answers", got.State, err)
	}
	if got := g.hosts[h.ids["agent1"]]; got != guestHosts {
		t.Errorf("once agent1 answers again its hosts = %q, want the guest's own %q", got, guestHosts)
	}
}

// heldLinks holds each change until the test answers it, as host rules slow to go on.
type heldLinks struct {
	entered chan struct{}
	answer  chan error
}

func (l heldLinks) Changed(ctx context.Context, _ string) error {
	l.entered <- struct{}{}
	select {
	case err := <-l.answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestALinkTheRulesRefuseLeavesNoLineThoughADaemonStartRewroteTheBlockMeanwhile(t *testing.T) {
	held := heldLinks{entered: make(chan struct{}, 1), answer: make(chan error)}
	h := tunedLinkHost(t, func(cfg *sandbox.Config) { cfg.Links = held }, "agent1", "my_db")
	g := &guestFiles{hosts: map[string]string{}}
	h.setState(t, "agent1", models.StateRunning)
	g.hosts[h.ids["agent1"]] = guestHosts
	h.provider.status = models.Status{Exists: true, State: models.StateRunning, PID: 42}
	h.provider.serve = g.serve(t, h.provider)

	added := make(chan error, 1)
	go func() {
		_, err := h.svc.AddLink(t.Context(), "agent1", "my_db")
		added <- err
	}()
	select {
	case <-held.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the link never reached its rules")
	}
	adopted := make(chan struct{})
	go func() {
		defer close(adopted)
		h.svc.AdoptHosts(t.Context(), []models.Sandbox{{ID: h.ids["agent1"]}})
	}()
	// A rewrite that does not wait for the rules is done well inside this.
	select {
	case <-adopted:
	case <-time.After(200 * time.Millisecond):
	}
	refused := errors.New("the host refused the rule")
	held.answer <- refused
	if err := <-added; !errors.Is(err, refused) {
		t.Fatalf("AddLink = %v, want the rules' refusal", err)
	}
	<-adopted

	if links := h.links(t, "agent1"); len(links) != 0 {
		t.Errorf("agent1's links = %+v, want none once the rules refused", links)
	}
	if got := g.hosts[h.ids["agent1"]]; got != guestHosts {
		t.Errorf("agent1's hosts = %q, want the guest's own %q", got, guestHosts)
	}
}
