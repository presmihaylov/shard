package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// teardownBudget bounds the whole give-back after a failed claim, on a context the verb's own cannot cancel.
const teardownBudget = 30 * time.Second

// Teardown is what a failed create or fork gives back, in the reverse of the order it was claimed.
type Teardown struct {
	steps []giveBack
}

// giveBack is one thing a verb took on the host, in the words a caller reads when it is left there.
type giveBack struct {
	what string
	give func(context.Context) error
}

func (t *Teardown) Push(what string, give func(context.Context) error) {
	t.steps = append(t.steps, giveBack{what: what, give: give})
}

// Discard is the commit point: what is on the stack now belongs to a sandbox that is live.
func (t *Teardown) Discard() { t.steps = nil }

// After gives the stack back under refusal on a context no cancel ends, and a give-back that fails outranks the refusal, whose fix would meet what is left.
func (t *Teardown) After(ctx context.Context, records Reader, id string, refusal error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownBudget)
	defer cancel()

	for i, step := range slices.Backward(t.steps) {
		err := step.give(ctx)
		if err == nil {
			continue
		}
		if recordGone(records, id) {
			return &CleanupError{
				Refusal: refusal,
				Err:     err,
				Then:    fmt.Sprintf("deleting the record of sandbox %s failed partway, so what is left of its state directory stays on the host", id),
				Fix:     "no shard command reaches it once the record is gone: ask the server administrator to check the daemon log, which names it",
			}
		}
		left := make([]string, 0, i+1)
		for _, rest := range slices.Backward(t.steps[:i+1]) {
			left = append(left, rest.what)
		}

		// The id, never the name: a record delete drops the name first, and another sandbox can take it.
		return &CleanupError{
			Refusal: refusal,
			Err:     err,
			Then:    fmt.Sprintf("giving back what sandbox %s claimed failed, and its %s are left on the host", id, strings.Join(left, ", its ")),
			Fix:     "remove it by its id with shard remove " + id,
		}
	}

	return refusal
}

// recordGone is a record delete that failed past the move of its directory, which leaves nothing a verb can name.
func recordGone(records Reader, id string) bool {
	_, err := records.Get(id)

	return errors.Is(err, sandboxstate.ErrNotFound)
}

// cleanupGeneric stands for a refusal that made nothing public, as the API's own text for a failure does.
const cleanupGeneric = "the daemon could not complete the request"

// CleanupError is a refusal whose cleanup failed; it outranks the refusal, whose fix assumed the cleanup ran.
type CleanupError struct {
	Refusal error
	Err     error
	// Then says in public words what failed after the refusal and what it left, and Fix what to run about it.
	Then, Fix string
}

func (e *CleanupError) Error() string {
	return fmt.Sprintf("%v; then %s: %v", e.Refusal, e.Then, e.Err)
}

// Unwrap lists the cleanup first, so a check for what broke finds it before the refusal.
func (e *CleanupError) Unwrap() []error { return []error{e.Err, e.Refusal} }

// Public keeps the refusal's own words and adds what the cleanup left, never the host's cause.
func (e *CleanupError) Public() string {
	refusal, ok := PublicText(e.Refusal)
	if !ok {
		refusal = cleanupGeneric
	}

	return refusal + "; then " + e.Then + ": " + e.Fix
}

// afterReconcile is refusal with the reconcile after it, which outranks the refusal when it fails, since the refusal's fix assumed the sandbox stayed put.
func afterReconcile(refusal, err error, name string) error {
	if err == nil {
		return refusal
	}
	if _, ok := errors.AsType[*runningAnyway](err); ok {
		return &CleanupError{
			Refusal: refusal,
			Err:     err,
			Then:    fmt.Sprintf("its provider reports sandbox %s running anyway, and its record now says so", name),
			Fix:     fmt.Sprintf("check it with shard inspect %s, and stop it with shard stop %s if it should not run", name, name),
		}
	}

	return &CleanupError{
		Refusal: refusal,
		Err:     err,
		Then:    fmt.Sprintf("checking sandbox %s against its provider failed, so its record may not match what runs", name),
		Fix:     fmt.Sprintf("shard inspect %s shows the saved record, which may be stale, so check its live state with the provider before you retry", name),
	}
}

// runningAnyway is a failed start or resume whose sandbox came up anyway, which Reconcile recorded running.
type runningAnyway struct{ sandbox string }

func (e *runningAnyway) Error() string {
	return fmt.Sprintf("sandbox %s may be running and it stays on the host", e.sandbox)
}

// resolvedThrough turns a policy sandbox's lookups to shard's resolver, the one place its policy lets a name be asked.
func resolvedThrough(spec models.NetworkSpec, policy string) models.NetworkSpec {
	if policy == "" {
		return spec
	}
	spec.Nameservers = []netip.Addr{spec.Gateway}

	return spec
}

// AllocateNetwork names the way out, because nothing expires on its own: only an rm frees an address.
func AllocateNetwork(ctx context.Context, net Network, id string) (models.NetworkSpec, error) {
	spec, err := net.Allocate(ctx, id)
	if errors.Is(err, network.ErrNoFreeAddress) {
		return models.NetworkSpec{}, &noAddressError{err: err}
	}
	if err != nil {
		return models.NetworkSpec{}, &CauseError{Text: "set up the sandbox network on the host", Err: err}
	}

	return spec, nil
}

const noAddressFix = "every sandbox holds one until it is removed, run shard list --all and remove the ones you no longer need"

// noAddressError is a full subnet; its public text leaves out the subnet, which is host configuration.
type noAddressError struct{ err error }

func (e *noAddressError) Error() string { return e.err.Error() + ": " + noAddressFix }

func (e *noAddressError) Unwrap() error { return e.err }

func (e *noAddressError) Public() string {
	return network.ErrNoFreeAddress.Error() + ": " + noAddressFix
}

// Reconcile is for a failed start or resume: the substrate may hold a live sandbox anyway, and only stop ends one.
func Reconcile(ctx context.Context, repo Repository, provider models.Provider, id string, resumed bool) error {
	status, err := provider.Status(ctx, id)
	if err != nil {
		return err
	}
	if !status.Alive() {
		return nil
	}

	if err := RecordRunning(ctx, repo, provider, id, resumed); err != nil {
		return err
	}

	return &runningAnyway{sandbox: id}
}

// RecordRunning writes the substrate's pid into the record; resumed is a run the pause froze, which goes on.
func RecordRunning(ctx context.Context, repo Repository, provider models.Provider, id string, resumed bool) error {
	status, err := provider.Status(ctx, id)
	if err != nil {
		return err
	}

	err = repo.Update(id, func(sb *models.Sandbox) error {
		sb.State = models.StateRunning
		sb.PID = status.PID
		sb.StoppedReason = ""
		sb.UnresponsiveReason = ""
		// A mark an unfinished pause left would vouch for its checkpoint across this new run.
		sb.Pausing = false
		// The run an OOM kill owed has begun, whoever started it.
		callOffOOMRestart(sb)
		if sb.Rebuild.StartOwed() {
			sb.Rebuild = nil
		}
		sb.RunStartedAt = time.Now().UTC()
		// A resume is no start, so the first start stays; a fork has none yet.
		if !resumed || sb.StartedAt.IsZero() {
			sb.StartedAt = sb.RunStartedAt
		}
		// A new run booted the substrate's kernel, where a resume runs the memory image of the one before.
		if !resumed {
			sb.Kernel = guestKernel(provider)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("sandbox %s is running but its record was not updated: %w", id, err)
	}

	return nil
}
