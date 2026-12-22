package egress

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/kmsg"
	"github.com/presmihaylov/shard/pkg/store"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// CursorFile holds the last kernel sequence the tailer is past, so a daemon that restarts reads the
// ring's backlog once and no more.
const CursorFile = "egress.cursor"

const cursorPerm = 0o640

// Ring is the kernel ring buffer the host chains log their drops into.
type Ring interface {
	Follow(ctx context.Context, yield func(kmsg.Record) error, caughtUp func()) error
}

// Sandboxes is the part of the repository the tailer needs: who holds which address, and a generation that moves on every record write.
type Sandboxes interface {
	List() ([]models.Sandbox, error)
	Generation() uint64
}

// Rules is the part of the service the tailer needs: the effective rules a drop's id points into.
type Rules interface {
	Effective(sb models.Sandbox) (Effective, error)
}

// Names is what a sandbox resolved an address from, which the line of a name rule carries.
type Names interface {
	Names(id string, addr netip.Addr) []string
}

// Tailer makes a host drop as durable as a proxy decision. The ring is shared with the whole host and
// short, so a drop that is only ever read at print time is gone within minutes on a busy box.
type Tailer struct {
	root  string
	log   *Log
	repo  Sandboxes
	rules Rules
	names Names
	out   *log.Logger
	// ulog is the daemon-wide dedup, so a record this miss path cannot read logs once, not on every drop (SHARD-403).
	ulog *sandboxstate.UnreadableLog

	// holders is the sandbox behind each address and each host interface, rebuilt on a miss: a sandbox
	// that has just started is the ordinary miss, and a drop names one of those and never an id.
	holders   map[string]models.Sandbox
	refreshed time.Time
	// listedGen is the record generation the holders were listed at.
	listedGen uint64
	// live is set once the backlog is spent, and a line read after it can name a create the last list missed.
	live bool

	// unattributed counts the drops of one Run that name no sandbox of this root, for the one line it prints.
	unattributed int
}

func NewTailer(root string, decisions *Log, repo Sandboxes, rules Rules, ulog *sandboxstate.UnreadableLog, out *log.Logger) *Tailer {
	return &Tailer{root: root, log: decisions, repo: repo, rules: rules, out: out, ulog: ulog}
}

// WithNames has the line of a name rule carry the names the sandbox resolved its address from.
func (t *Tailer) WithNames(names Names) *Tailer {
	t.names = names

	return t
}

// refreshEvery bounds how often a backlog miss rebuilds the address map, so its strays do not list the records once per drop.
const refreshEvery = time.Second

// Run writes every host drop the ring holds into the sandbox it belongs to, then follows the ring.
func (t *Tailer) Run(ctx context.Context, ring Ring) error {
	// The ring's end is handed to a callback that returns nothing, so the cancel cause carries its error out.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	cursor, seen := t.cursor()
	// The ring is host-wide, and a root with no cursor wrote no drop before this run: the backlog's strays are not its own.
	fresh := !seen
	var last uint64
	var read bool

	t.unattributed = 0
	t.live = false
	err := ring.Follow(ctx, func(line kmsg.Record) error {
		if seen && line.Sequence <= cursor {
			return nil
		}
		last, read = line.Sequence, true

		record, ok := hostDrop(line.Message)
		if !ok {
			return nil
		}

		record.Time = line.Time
		written, err := t.attribute(record)
		if err != nil {
			return err
		}
		if !written {
			return nil
		}

		cursor, seen = line.Sequence, true

		return t.writeCursor(line.Sequence)
	}, func() {
		t.live = true
		if !read {
			return
		}
		t.report(fresh, last)
		// The cursor settles at the ring's end, so a restart reads none of the backlog again, strays included.
		if seen && last == cursor {
			return
		}
		if err := t.writeCursor(last); err != nil {
			cancel(err)
		}
	})
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}

	return err
}

// report prints the one line for the backlog's strays. A fresh root never held them, so its line names
// where the cursor starts rather than a sandbox that never existed under this root.
func (t *Tailer) report(fresh bool, end uint64) {
	if t.unattributed == 0 {
		return
	}
	if fresh {
		t.out.Printf("egress log: the cursor starts at the ring's end, sequence %d, past %d host drops that name no sandbox of this root", end, t.unattributed)

		return
	}

	t.out.Printf("egress log: %d host drops named a sandbox that no longer exists", t.unattributed)
}

// sandboxFor answers whose drop this is. A routed drop names the sandbox's address, and an IPv6 one
// dies at the port before it is routed, so the port is the only thing that names it.
func (t *Tailer) sandboxFor(keys ...string) (models.Sandbox, bool) {
	// A pending holder can fail after the list, keep its log and give its address to the next create (SHARD-545).
	if t.repo.Generation() != t.listedGen {
		t.holders = nil
		t.refreshed = time.Time{}
	}
	if sb, ok := t.holder(keys); ok {
		return sb, true
	}
	// A create writes the address after its port is up, so a live miss always lists; each log statement's limit bounds the rate.
	if !t.live && time.Since(t.refreshed) < refreshEvery {
		return models.Sandbox{}, false
	}

	listed := time.Now()
	// The generation is read first, so a write that lands during the list moves it past this one.
	gen := t.repo.Generation()
	// ListReadable drops the unreadable records through the shared dedup, so a corrupt one logs once, not per drop.
	sandboxes, err := sandboxstate.ListReadable(t.repo, t.ulog)
	if err != nil {
		// A list that fails whole names no address, so every drop is counted unattributed and not lost twice.
		t.out.Printf("egress log: the sandbox records cannot be listed: %v", err)
	}

	t.refreshed = listed
	t.listedGen = gen
	t.holders = map[string]models.Sandbox{}
	for _, each := range sandboxes {
		// A failed create keeps the address its teardown gave back, and the next create may hold it now (SHARD-545).
		if each.State == models.StateFailed {
			continue
		}
		if each.Address.IsValid() {
			t.holders[each.Address.Addr().String()] = each
		}
		if each.HostInterface != "" {
			t.holders[each.HostInterface] = each
		}
	}

	return t.holder(keys)
}

// attribute writes one drop into the sandbox that holds it, and answers false when it wrote nothing.
// A cached holder can name a sandbox that is gone and whose port a new one now holds, and the write
// is the first thing that finds out, so a write that lands on no file asks the records once more.
func (t *Tailer) attribute(record drop) (bool, error) {
	for range 2 {
		sb, found := t.sandboxFor(record.source, record.iface)
		if !found {
			t.unattributed++

			return false, nil
		}
		// An address is reused, so a line older than the sandbox belongs to whoever held it before: gone, so counted.
		if record.Time.Before(sb.CreatedAt) {
			t.unattributed++

			return false, nil
		}

		rule, found, err := t.rule(sb, record.Rule, record.sum)
		if err != nil {
			return false, err
		}
		if found {
			record.RuleText = FormatRule(rule)
			record.Host = t.namesOf(sb.ID, rule, record.Address)
		}

		err = t.log.Append(sb.ID, record.Record)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}

		t.forget(sb)
	}

	t.unattributed++

	return false, nil
}

// rule finds the rule behind a drop's id (SHARD-773); the policy may have changed since, so only the same text under the id dropped it.
func (t *Tailer) rule(sb models.Sandbox, id, sum string) (models.Rule, bool, error) {
	// Only a policy rule's line carries a sum, so a fixed id names no rule.
	if sum == "" {
		return models.Rule{}, false, nil
	}

	effective, err := t.rules.Effective(sb)
	if err != nil {
		return models.Rule{}, false, fmt.Errorf("read the rules of sandbox %s: %w", sb.ID, err)
	}
	for _, rule := range effective.Rules {
		if rule.ID == id && RuleSum(rule.Rule) == sum {
			return rule.Rule, true, nil
		}
	}

	return models.Rule{}, false, nil
}

// namesOf is the names a name rule's line matched its address by; an expired name is gone, so a late line may carry none.
func (t *Tailer) namesOf(id string, rule models.Rule, address string) string {
	if t.names == nil || !named(rule.Destination.Kind) {
		return ""
	}
	addr, err := netip.ParseAddr(address)
	// A line the kernel wrote with no address matched no set, so it has no name to carry.
	if err != nil {
		return ""
	}

	return strings.Join(t.names.Names(id, addr), ",")
}

// forget drops a sandbox the records no longer hold, so the next line rebuilds instead of hitting it.
func (t *Tailer) forget(sb models.Sandbox) {
	for key, held := range t.holders {
		if held.ID == sb.ID {
			delete(t.holders, key)
		}
	}
	t.refreshed = time.Time{}
}

// holder takes the first key that names a sandbox, so a line carrying both is read by its address.
func (t *Tailer) holder(keys []string) (models.Sandbox, bool) {
	for _, key := range keys {
		if key == "" {
			continue
		}
		if sb, ok := t.holders[key]; ok {
			return sb, true
		}
	}

	return models.Sandbox{}, false
}

// cursor reads the last sequence written. An unreadable one means write everything the ring holds: a
// line written twice is better than a drop nobody ever sees.
func (t *Tailer) cursor() (uint64, bool) {
	path := filepath.Join(t.root, CursorFile)

	blob, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false
	}
	if err != nil {
		t.out.Printf("egress log: %s cannot be read, so the ring is written whole: %v", path, err)

		return 0, false
	}

	sequence, err := strconv.ParseUint(strings.TrimSpace(string(blob)), 10, 64)
	if err != nil {
		t.out.Printf("egress log: %s holds no sequence, so the ring is written whole: %v", path, err)

		return 0, false
	}

	return sequence, true
}

func (t *Tailer) writeCursor(sequence uint64) error {
	path := filepath.Join(t.root, CursorFile)

	if err := store.WriteFile(path, []byte(strconv.FormatUint(sequence, 10)+"\n"), cursorPerm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}
