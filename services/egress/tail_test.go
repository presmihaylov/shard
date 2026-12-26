package egress

import (
	"context"
	"errors"
	"io"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/kmsg"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// fakeRing hands the tailer canned records the way /dev/kmsg would on the box, and then stops.
type fakeRing struct {
	records  []kmsg.Record
	caughtUp int
}

func (f *fakeRing) Follow(_ context.Context, yield func(kmsg.Record) error, caughtUp func()) error {
	for _, record := range f.records {
		if err := yield(record); err != nil {
			return err
		}
	}
	f.caughtUp++
	caughtUp()

	return nil
}

type fakeSandboxes struct {
	sandboxes []models.Sandbox
	listed    int
	gen       uint64
}

func (f *fakeSandboxes) List() ([]models.Sandbox, error) {
	f.listed++

	return f.sandboxes, nil
}

func (f *fakeSandboxes) Generation() uint64 { return f.gen }

// fakeRules gives every sandbox the same effective rules, or an error, as the policy store would.
type fakeRules struct {
	rules []EffectiveRule
	err   error
}

func (f fakeRules) Effective(models.Sandbox) (Effective, error) {
	return Effective{Rules: f.rules}, f.err
}

func newTailer(t *testing.T, out io.Writer, sandboxes ...models.Sandbox) (*Tailer, string, *Log) {
	t.Helper()

	root := t.TempDir()
	decisions := NewLog(fakeDirs{root: root})

	return NewTailer(root, decisions, &fakeSandboxes{sandboxes: sandboxes}, fakeRules{}, nil, log.New(out, "", 0)), root, decisions
}

func drops(sequence uint64, at int64, rule string) kmsg.Record {
	return kmsg.Record{
		Sequence: sequence,
		Time:     time.Unix(at, 0).UTC(),
		Message:  "shard-egress rule=" + rule + " SRC=10.87.0.2 DST=203.0.113.7 PROTO=TCP DPT=25",
	}
}

func TestTailWritesEveryDropTheRingHolds(t *testing.T) {
	sb := sandbox(t)
	tailer, root, decisions := newTailer(t, io.Discard, sb)

	ring := &fakeRing{records: []kmsg.Record{drops(7, 110, "2"), drops(8, 120, "default")}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 2 || records[0].Rule != "2" || records[1].Rule != "default" {
		t.Fatalf("the log holds %+v", records)
	}
	if records[0].Source != SourceHost || !records[0].Time.Equal(time.Unix(110, 0).UTC()) {
		t.Errorf("the first record became %+v", records[0])
	}

	if cursor := readCursor(t, root); cursor != "8" {
		t.Errorf("the cursor holds %q", cursor)
	}
}

// A host drop names the policy rule behind its id as a proxy decision does, and a fixed id or a rule the policy since changed names none (SHARD-773).
func TestTailNamesThePolicyRuleOfADrop(t *testing.T) {
	sb := sandbox(t)
	deny := EffectiveRule{ID: "2", Rule: models.Rule{Action: models.ActionDeny, Destination: models.Destination{Kind: models.DestinationCIDR, Value: "203.0.113.0/24"}, Protocol: "tcp", Ports: []int{25}}}
	before := models.Rule{Action: models.ActionDeny, Destination: models.Destination{Kind: models.DestinationCIDR, Value: "198.51.100.0/24"}}
	root := t.TempDir()
	decisions := NewLog(fakeDirs{root: root})
	tailer := NewTailer(root, decisions, &fakeSandboxes{sandboxes: []models.Sandbox{sb}}, fakeRules{rules: []EffectiveRule{deny}}, nil, log.New(io.Discard, "", 0))

	ring := &fakeRing{records: []kmsg.Record{
		drops(7, 110, "2 sum="+RuleSum(deny.Rule)),
		drops(8, 120, "2 sum="+RuleSum(before)),
		drops(9, 130, "2"),
		drops(10, 140, "private"),
	}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	texts := make([]string, 0, len(records))
	for _, record := range records {
		texts = append(texts, record.RuleText)
	}
	if want := []string{FormatRule(deny.Rule), "", "", ""}; !slices.Equal(texts, want) {
		t.Errorf("the records carry the rule texts %q, want %q", texts, want)
	}
}

// A policy the tailer cannot read fails the run, as a log it cannot write does, and a fixed id never reads it.
func TestTailFailsOnAPolicyItCannotRead(t *testing.T) {
	sb := sandbox(t)
	root := t.TempDir()
	decisions := NewLog(fakeDirs{root: root})
	tailer := NewTailer(root, decisions, &fakeSandboxes{sandboxes: []models.Sandbox{sb}}, fakeRules{err: errors.New("the policy file is torn")}, nil, log.New(io.Discard, "", 0))

	err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "private"), drops(8, 120, "2 sum=0123456789ab")}})
	if err == nil || !strings.Contains(err.Error(), "the policy file is torn") || !strings.Contains(err.Error(), "sandbox sb") {
		t.Fatalf("Run returned %v, want the policy read named", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0].Rule != "private" {
		t.Errorf("the log holds %+v, want the private drop alone", records)
	}
}

// The cursor is what a restart stands on: the ring still holds what was already written.
func TestTailSkipsTheSequencesTheCursorAlreadyNames(t *testing.T) {
	sb := sandbox(t)
	tailer, root, decisions := newTailer(t, io.Discard, sb)
	writeCursor(t, root, "8")

	ring := &fakeRing{records: []kmsg.Record{drops(7, 110, "2"), drops(8, 120, "3"), drops(9, 130, "4")}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0].Rule != "4" {
		t.Fatalf("the log holds %+v", records)
	}
}

// A duplicate line is better than a drop nobody ever sees, so an unreadable cursor writes the ring whole.
func TestTailWritesTheRingWholeWhenTheCursorCannotBeRead(t *testing.T) {
	sb := sandbox(t)
	var out strings.Builder
	tailer, root, decisions := newTailer(t, &out, sb)
	writeCursor(t, root, "not a sequence")

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "2")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("the log holds %+v", records)
	}
	if !strings.Contains(out.String(), "holds no sequence") {
		t.Errorf("the tailer said %q", out.String())
	}
}

// A sandbox removed while the daemon was down leaves lines nothing can be done with. They are counted
// once, never logged one by one: the ring rate-limits at 2 lines a second per rule and no more.
func TestTailCountsTheDropsOfASandboxThatIsGone(t *testing.T) {
	var out strings.Builder
	tailer, root, decisions := newTailer(t, &out)
	writeCursor(t, root, "6")

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "2"), drops(8, 120, "3")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail("sb")
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("the log holds %+v", records)
	}
	if got := out.String(); !strings.Contains(got, "2 host drops named a sandbox that no longer exists") || strings.Count(got, "\n") != 1 {
		t.Errorf("the tailer said %q", got)
	}
}

// The ring is host-wide and the cursor is per root, so the backlog a root finds at its first start was
// dropped for someone else's sandboxes. It is not blamed on this root, and the cursor starts past it.
func TestTailStartsAFreshRootAtTheRingsEnd(t *testing.T) {
	var out strings.Builder
	tailer, root, decisions := newTailer(t, &out)

	ring := &fakeRing{records: []kmsg.Record{
		drops(7, 110, "2"),
		drops(8, 120, "3"),
		{Sequence: 9, Time: time.Unix(130, 0).UTC(), Message: "usb 1-1: new device"},
	}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail("sb")
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("the log holds %+v", records)
	}
	if cursor := readCursor(t, root); cursor != "9" {
		t.Errorf("the cursor holds %q, not the ring's end", cursor)
	}
	got := out.String()
	if !strings.Contains(got, "the cursor starts at the ring's end, sequence 9, past 2 host drops") || strings.Count(got, "\n") != 1 {
		t.Errorf("the tailer said %q", got)
	}
	if strings.Contains(got, "no longer exists") {
		t.Errorf("a fresh root blamed a sandbox it never held: %q", got)
	}
}

// A restart reads the backlog past its cursor once: the strays it counts there must not be counted again.
func TestTailSettlesTheCursorPastTheStrays(t *testing.T) {
	sb := sandbox(t)
	var out strings.Builder
	tailer, root, decisions := newTailer(t, &out, sb)
	writeCursor(t, root, "6")

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "2"), drops(8, 90, "3")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0].Rule != "2" {
		t.Fatalf("the log holds %+v", records)
	}
	if cursor := readCursor(t, root); cursor != "8" {
		t.Errorf("the cursor holds %q, so the stray would be counted again", cursor)
	}
	if got := out.String(); !strings.Contains(got, "1 host drops named a sandbox that no longer exists") {
		t.Errorf("the tailer said %q", got)
	}
}

// The ring's end is announced by a callback that returns nothing, and a cursor that cannot settle there
// still has to end the run: the next start would read the backlog again.
func TestTailFailsWhenTheCursorCannotSettle(t *testing.T) {
	var out strings.Builder
	tailer, root, _ := newTailer(t, &out)
	// A directory where the file goes: the read is not a missing file, and the rename onto it fails.
	if err := os.Mkdir(filepath.Join(root, CursorFile), 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "2")}})
	if err == nil || !strings.Contains(err.Error(), CursorFile) {
		t.Fatalf("Run: %v", err)
	}
}

// An IPv6 packet dies at the port before it is routed, so its address names nobody and the port must.
func TestTailNamesAnIPv6DropByThePortItDiedOn(t *testing.T) {
	sb := sandbox(t)
	sb.HostInterface = "shardv2"
	tailer, _, decisions := newTailer(t, io.Discard, sb)

	ring := &fakeRing{records: []kmsg.Record{{
		Sequence: 7,
		Time:     time.Unix(110, 0).UTC(),
		Message:  "shard-egress rule=ipv6 IN=shardv2 SRC=fe80:0000:0000:0000:50f0:2aff:fe51:7d92 DST=ff02:0000:0000:0000:0000:0000:0000:0002 PROTO=ICMPv6",
	}}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0].Rule != network.RuleIPv6 {
		t.Fatalf("the log holds %+v", records)
	}
}

// goneDirs is a sandbox removed between the drop and the write: the daemon holds no directory for it.
type goneDirs struct{ root string }

func (g goneDirs) Dir(id string) (string, error) { return filepath.Join(g.root, id), nil }

// A removed sandbox must not fail the tailer: the task would restart and read the whole ring again.
func TestTailCountsADropWhoseSandboxWentAwayFirst(t *testing.T) {
	var out strings.Builder
	root := t.TempDir()
	decisions := NewLog(goneDirs{root: root})
	tailer := NewTailer(root, decisions, &fakeSandboxes{sandboxes: []models.Sandbox{sandbox(t)}}, fakeRules{}, nil, log.New(&out, "", 0))

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "2")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := out.String(); !strings.Contains(got, "1 host drops") {
		t.Errorf("the tailer said %q", got)
	}
}

// An address is reused, so a line older than the sandbox belongs to whoever held the address before it.
func TestTailCountsADropOlderThanTheSandbox(t *testing.T) {
	sb := sandbox(t)
	var out strings.Builder
	tailer, root, decisions := newTailer(t, &out, sb)
	writeCursor(t, root, "6")

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 90, "2")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 0 {
		t.Errorf("the log holds %+v", records)
	}
	// The address was held by a sandbox that is gone, so the summary counts the drop with the other orphans.
	if got := out.String(); !strings.Contains(got, "1 host drops named a sandbox that no longer exists") {
		t.Errorf("the predecessor's drop was discarded without a count: %q", got)
	}
}

func TestTailLeavesTheLinesTheKernelWroteForSomethingElse(t *testing.T) {
	sb := sandbox(t)
	tailer, root, decisions := newTailer(t, io.Discard, sb)

	ring := &fakeRing{records: []kmsg.Record{{Sequence: 7, Time: time.Unix(110, 0).UTC(), Message: "usb 1-1: new device"}}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 0 {
		t.Errorf("the log holds %+v", records)
	}
	// Nothing was written, and the cursor still settles at the ring's end, so the line is not read twice.
	if cursor := readCursor(t, root); cursor != "7" {
		t.Errorf("the cursor holds %q", cursor)
	}
}

func readCursor(t *testing.T, root string) string {
	t.Helper()

	blob, err := os.ReadFile(filepath.Join(root, CursorFile))
	if err != nil {
		t.Fatalf("read the cursor: %v", err)
	}

	return strings.TrimSpace(string(blob))
}

func writeCursor(t *testing.T, root, value string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(root, CursorFile), []byte(value), 0o640); err != nil {
		t.Fatalf("write the cursor: %v", err)
	}
}

// staleDirs is the moment a sandbox was removed and its address re-leased: one id holds no directory.
type staleDirs struct {
	root string
	gone string
}

func (s staleDirs) Dir(id string) (string, error) {
	dir := filepath.Join(s.root, id)
	if id == s.gone {
		return dir, nil
	}

	return dir, os.MkdirAll(dir, 0o700)
}

// relet hands out the removed sandbox once, then the one that took its address, as the records would.
type relet struct {
	sandboxes []models.Sandbox
	listed    int
}

func (r *relet) List() ([]models.Sandbox, error) {
	r.listed++
	if r.listed == 1 {
		return r.sandboxes[:1], nil
	}

	return r.sandboxes[1:], nil
}

func (r *relet) Generation() uint64 { return 0 }

// A cached holder that is gone must not eat the line: the sandbox that took its address gets the drop.
func TestTailWritesADropToTheSandboxThatTookTheAddress(t *testing.T) {
	var out strings.Builder
	root := t.TempDir()
	gone := sandbox(t)
	took := models.Sandbox{ID: "sb2", Address: gone.Address, CreatedAt: time.Unix(105, 0).UTC()}
	decisions := NewLog(staleDirs{root: root, gone: gone.ID})
	tailer := NewTailer(root, decisions, &relet{sandboxes: []models.Sandbox{gone, took}}, fakeRules{}, nil, log.New(&out, "", 0))

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "default")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(took.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0].Rule != "default" {
		t.Fatalf("the log of the sandbox that took the address holds %+v", records)
	}
	if got := out.String(); strings.Contains(got, "no longer exists") {
		t.Errorf("the tailer counted the drop as unattributed: %q", got)
	}
}

// A failed create keeps the address its teardown gave back, so a drop from that address belongs to the sandbox that holds it now (SHARD-545).
func TestTailWritesADropToTheLiveSandboxNotTheFailedOne(t *testing.T) {
	var out strings.Builder
	failed := sandbox(t)
	failed.State = models.StateFailed
	live := models.Sandbox{ID: "sb2", State: models.StateRunning, Address: failed.Address, CreatedAt: time.Unix(105, 0).UTC()}
	tailer, root, decisions := newTailer(t, &out, live, failed)
	writeCursor(t, root, "6")

	if err := tailer.Run(t.Context(), &fakeRing{records: []kmsg.Record{drops(7, 110, "default")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(live.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 {
		t.Errorf("the live sandbox's log holds %+v, want the one drop", records)
	}
	records, _, err = decisions.Tail(failed.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 0 {
		t.Errorf("the failed sandbox's log holds %+v", records)
	}
}

// turnRing runs turn between two lines, the moment the records change under a cached holder.
type turnRing struct {
	records []kmsg.Record
	turn    func()
}

func (r turnRing) Follow(_ context.Context, yield func(kmsg.Record) error, caughtUp func()) error {
	for i, record := range r.records {
		if i > 0 {
			r.turn()
		}
		if err := yield(record); err != nil {
			return err
		}
	}
	caughtUp()

	return nil
}

// A holder cached while pending can fail, keep its log and give its address to the next create, whose drops are its own (SHARD-545).
func TestTailWritesADropToTheCreateThatTookAPendingHoldersAddress(t *testing.T) {
	pending := sandbox(t)
	pending.State = models.StatePending
	took := models.Sandbox{ID: "sb2", State: models.StateRunning, Address: pending.Address, CreatedAt: time.Unix(115, 0).UTC()}
	repo := &fakeSandboxes{sandboxes: []models.Sandbox{pending}}
	root := t.TempDir()
	decisions := NewLog(fakeDirs{root: root})
	tailer := NewTailer(root, decisions, repo, fakeRules{}, nil, log.New(io.Discard, "", 0))
	writeCursor(t, root, "6")

	ring := turnRing{records: []kmsg.Record{drops(7, 110, "a"), drops(8, 120, "b")}, turn: func() {
		failed := pending
		failed.State = models.StateFailed
		repo.sandboxes = []models.Sandbox{failed, took}
		repo.gen++
	}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	for id, rule := range map[string]string{pending.ID: "a", took.ID: "b"} {
		records, _, err := decisions.Tail(id)
		if err != nil {
			t.Fatalf("Tail %s: %v", id, err)
		}
		if len(records) != 1 || records[0].Rule != rule {
			t.Errorf("the log of %s holds %+v, want the one drop with rule %s", id, records, rule)
		}
	}
}

// liveRing hands its lines once the backlog is spent, dated by a wall mark that can trail the tailer's own clock.
type liveRing struct {
	records []kmsg.Record
}

func (l liveRing) Follow(_ context.Context, yield func(kmsg.Record) error, caughtUp func()) error {
	caughtUp()
	for _, record := range l.records {
		if err := yield(record); err != nil {
			return err
		}
	}

	return nil
}

// keyedLate is a create the records list once before it has written the address, then with it.
type keyedLate struct {
	sandbox models.Sandbox
	listed  int
}

func (k *keyedLate) List() ([]models.Sandbox, error) {
	k.listed++
	if k.listed == 1 {
		return []models.Sandbox{{ID: k.sandbox.ID, CreatedAt: k.sandbox.CreatedAt}}, nil
	}

	return []models.Sandbox{k.sandbox}, nil
}

func (k *keyedLate) Generation() uint64 { return 0 }

// SHARD-327: the port's own drop lists the records mid-create, and the guest's first drop comes well inside a second.
func TestTailListsAgainForALiveDrop(t *testing.T) {
	sb := sandbox(t)
	root := t.TempDir()
	decisions := NewLog(fakeDirs{root: root})
	repo := &keyedLate{sandbox: sb}
	tailer := NewTailer(root, decisions, repo, fakeRules{}, nil, log.New(io.Discard, "", 0))

	ring := liveRing{records: []kmsg.Record{drops(7, 110, "ipv6"), drops(8, 110, "private")}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 1 || records[0].Rule != "private" {
		t.Fatalf("the log holds %+v after %d lists, want the private drop", records, repo.listed)
	}
}

func TestTailListsTheRecordsOnceForTheBacklogsStrays(t *testing.T) {
	repo := &fakeSandboxes{}
	root := t.TempDir()
	tailer := NewTailer(root, NewLog(fakeDirs{root: root}), repo, fakeRules{}, nil, log.New(io.Discard, "", 0))

	ring := &fakeRing{records: []kmsg.Record{drops(7, 110, "2"), drops(8, 111, "2"), drops(9, 112, "2")}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if repo.listed != 1 {
		t.Errorf("three strays listed the records %d times, want once", repo.listed)
	}
}

// SHARD-403: the live miss path lists on every drop, so an unreadable record there logs once, not per drop.
func TestTailLogsAnUnreadableRecordOnceOverLiveDrops(t *testing.T) {
	var out strings.Builder
	root := t.TempDir()
	logger := log.New(&out, "", 0)
	ulog := sandboxstate.NewUnreadableLog(logger.Printf)
	repo := partialRecords{unreadable: &sandboxstate.UnreadableError{ID: "broken", Err: errors.New("decode sandbox.json: unexpected end of JSON input")}}
	tailer := NewTailer(root, NewLog(fakeDirs{root: root}), repo, fakeRules{}, ulog, logger)

	ring := liveRing{records: []kmsg.Record{drops(7, 110, "a"), drops(8, 111, "b"), drops(9, 112, "c")}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if n := strings.Count(out.String(), "broken cannot be read"); n != 1 {
		t.Fatalf("the unreadable record logged %d times over three live drops, want once:\n%s", n, out.String())
	}
	if strings.Contains(out.String(), "cannot be listed") {
		t.Errorf("a partial list logged the whole-failure line: %q", out.String())
	}
}

// fakeNames answers every sandbox's lookups from one table.
type fakeNames map[string][]string

func (f fakeNames) Names(id string, addr netip.Addr) []string { return f[id+"/"+addr.String()] }

// A raw port a name rule opened is logged as an allow that names what the sandbox resolved, and a drop by a name rule names it too.
func TestTailNamesTheNameARawPortWasJudgedBy(t *testing.T) {
	sb := sandbox(t)
	allow := EffectiveRule{ID: "3", Rule: models.Rule{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationDomainSuffix, Value: "supabase.co"}, Protocol: "tcp", Ports: []int{5432}}}
	deny := EffectiveRule{ID: "2", Rule: models.Rule{Action: models.ActionDeny, Destination: models.Destination{Kind: models.DestinationCIDR, Value: "203.0.113.0/24"}, Protocol: "tcp", Ports: []int{25}}}
	root := t.TempDir()
	decisions := NewLog(fakeDirs{root: root})
	tailer := NewTailer(root, decisions, &fakeSandboxes{sandboxes: []models.Sandbox{sb}}, fakeRules{rules: []EffectiveRule{deny, allow}}, nil, log.New(io.Discard, "", 0)).
		WithNames(fakeNames{"sb/203.0.113.7": {"db.supabase.co"}})

	ring := &fakeRing{records: []kmsg.Record{
		drops(7, 110, "3 sum="+RuleSum(allow.Rule)+" verdict=allow"),
		// An address rule's drop carries no name, even to an address the sandbox resolved.
		drops(8, 120, "2 sum="+RuleSum(deny.Rule)),
	}}
	if err := tailer.Run(t.Context(), ring); err != nil {
		t.Fatalf("Run: %v", err)
	}

	records, _, err := decisions.Tail(sb.ID)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("the log holds %+v", records)
	}
	if got := records[0]; got.Verdict != string(models.ActionAllow) || got.Host != "db.supabase.co" || got.Address != "203.0.113.7" || got.RuleText != FormatRule(allow.Rule) ||
		got.Reason != "the host chains allowed a tcp connection to an address the sandbox resolved from a name" {
		t.Errorf("the allow became %+v", got)
	}
	if got := records[1]; got.Verdict != string(models.ActionDeny) || got.Host != "" {
		t.Errorf("the address drop became %+v", got)
	}
}
