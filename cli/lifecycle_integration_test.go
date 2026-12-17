//go:build integration

package cli

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netns"
	"github.com/presmihaylov/shard/services/client"
)

// stubbornProcess ignores SIGTERM, so only the kill after the fixed grace ends it.
var stubbornProcess = []string{"/bin/sh", "-c", "trap '' TERM; while true; do sleep 1; done"}

// TestStopKeepsTheAddressAndTheRecordOnTheHost is the boundary between the two verbs. The processes end and the
// record, the lease, the address, the namespace and the link all stay, so a start can follow.
func TestStopKeepsTheAddressAndTheRecordOnTheHost(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	t.Cleanup(func() { cleanUp(t, app, id) })

	before := record(t, app, id)

	started := time.Now()
	if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// The process exits on SIGTERM, so the stop ends with it and never waits the grace out (SHARD-460).
	if took := time.Since(started); took > models.StopGrace/3 {
		t.Errorf("the stop took %s of the %s grace, so it waited past a process that exited on SIGTERM", took, models.StopGrace)
	}
	if alive(t, before.PID) {
		t.Errorf("the sandbox process %d outlived the stop", before.PID)
	}

	after := record(t, app, id)
	if after.State != models.StateStopped {
		t.Errorf("the record says %q, want stopped", after.State)
	}
	if after.Address != before.Address {
		t.Errorf("the record holds the address %s, want the %s a start would keep", after.Address, before.Address)
	}

	// The process answered the SIGTERM the supervisor forwarded, so the supervisor reported it.
	if p := processOf(t, after); p.Status.State != models.ProcessStopped || p.Status.Exit == nil || p.Status.Exit.Signal != 15 {
		t.Errorf("the record holds the process %+v, want it stopped by the SIGTERM the stop sent", p.Status)
	}

	if held := leases(t, app.Root); !slices.Contains(held, id) {
		t.Errorf("the stop left the leases %v, want the one the sandbox keeps", held)
	}
	if exists, err := netns.NamespaceExists(id); err != nil || !exists {
		t.Errorf("the stop took the namespace of %s with it: %v", id, err)
	}
	if !hasLink(t, before.HostInterface) {
		t.Errorf("the stop took the host interface %s with it", before.HostInterface)
	}
}

// The link is deleted on the stop and made again on the start, so the two race. iproute2 has two
// phrasings for a device that is gone, and only one of them used to read as the not-found case.
func TestStopAndStartAgainNeverTripOverTheLinkTheOtherTook(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	t.Cleanup(func() { cleanUp(t, app, id) })

	for round := range 20 {
		if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
			t.Fatalf("stop on round %d: %v", round, err)
		}
		if err := app.Run(t.Context(), []string{"start", id}); err != nil {
			t.Fatalf("start on round %d: %v", round, err)
		}
	}

	after := record(t, app, id)
	if after.State != models.StateRunning {
		t.Fatalf("the record says %q, want running", after.State)
	}
	if !hasLink(t, after.HostInterface) {
		t.Errorf("the last start left no host interface %s", after.HostInterface)
	}
}

// TestStopKillsAProcessThatIgnoresTheSignal is the other half of the grace: a process that
// never answers is killed once the default grace runs out, and nothing then records how it ended.
func TestStopKillsAProcessThatIgnoresTheSignal(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, stubbornProcess...)
	t.Cleanup(func() { cleanUp(t, app, id) })

	before := record(t, app, id)

	started := time.Now()
	if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	took := time.Since(started)

	// The slack covers the kill, the unmount and the settle after the grace (SHARD-460).
	if took < models.StopGrace || took > models.StopGrace+15*time.Second {
		t.Errorf("the stop took %s, want it to wait out the %s grace and then kill", took, models.StopGrace)
	}
	if alive(t, before.PID) {
		t.Errorf("the sandbox process %d outlived the kill", before.PID)
	}

	sb := record(t, app, id)
	if sb.State != models.StateStopped {
		t.Errorf("the record says %q, want stopped", sb.State)
	}

	// The kill takes the supervisor too, so nothing was left to report how the process ended.
	if p := processOf(t, sb); p.Status.State != models.ProcessStopped || p.Status.Exit != nil {
		t.Errorf("the record holds the process %+v, want it stopped with no exit status", p.Status)
	}
}

// TestStopWithAGraceKillsAtThatGrace: --grace replaces the sandbox's grace for one stop, so a stubborn process dies at it.
func TestStopWithAGraceKillsAtThatGrace(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, stubbornProcess...)
	t.Cleanup(func() { cleanUp(t, app, id) })

	const grace = 3 * time.Second
	started := time.Now()
	if err := app.Run(t.Context(), []string{"stop", "--grace", grace.String(), id}); err != nil {
		t.Fatalf("stop --grace %s: %v", grace, err)
	}

	if took := time.Since(started); took < grace || took > grace+15*time.Second {
		t.Errorf("the stop took %s, want it to wait out the %s grace and then kill", took, grace)
	}
	if sb := record(t, app, id); sb.State != models.StateStopped {
		t.Errorf("the record says %q, want stopped", sb.State)
	}
}

// TestASecondStopChangesNothingOnTheHost: the second stop must change nothing, and the exit status the first one
// recorded is the one that happened.
func TestASecondStopChangesNothingOnTheHost(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	t.Cleanup(func() { cleanUp(t, app, id) })

	if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
		t.Fatalf("the first stop: %v", err)
	}

	first := record(t, app, id)

	if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
		t.Fatalf("the second stop: %v", err)
	}

	second := record(t, app, id)
	if second.State != first.State || !reflect.DeepEqual(processOf(t, second).Status, processOf(t, first).Status) {
		t.Errorf("the second stop left %+v, want the %+v the first one wrote", processOf(t, second).Status, processOf(t, first).Status)
	}
}

func TestStopRefusesAnIDTheHostNeverHeld(t *testing.T) {
	app, _ := newCreateApp(t)

	err := app.Run(t.Context(), []string{"stop", "no-such-sandbox"})
	if err == nil {
		t.Fatal("the stop of an id that never existed returned no error")
	}
	if !strings.Contains(err.Error(), "no-such-sandbox") {
		t.Errorf("the stop failed with %v, want it to name the id", err)
	}
}

func TestRemoveRefusesASandboxThatIsStillUp(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	t.Cleanup(func() { cleanUp(t, app, id) })

	err := app.Run(t.Context(), []string{"remove", id})
	if err == nil {
		t.Fatal("the remove of a running sandbox returned no error")
	}
	if !strings.Contains(err.Error(), "shard stop "+id) {
		t.Errorf("the remove failed with %v, want it to say to stop the sandbox first", err)
	}

	if sb := record(t, app, id); sb.State != models.StateRunning {
		t.Errorf("the refused remove left the record %q, want the running sandbox it refused to touch", sb.State)
	}
	if got, err := runExec(t, app, "exec", id, "--", "/bin/echo", "alive"); err != nil || !strings.Contains(got, "alive") {
		t.Errorf("an exec after the refused remove wrote %q and failed with %v, want a live sandbox", got, err)
	}
}

// TestRemoveFreesEveryHolding is the SHARD-24 acceptance criterion: nothing is left on the host.
func TestRemoveFreesEveryHolding(t *testing.T) {
	app, out := newCreateApp(t)

	before := holdings(t, app)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	// A step below that fails ends the test with the sandbox still up, and the devbox is shared.
	t.Cleanup(func() { cleanUp(t, app, id) })

	sb := record(t, app, id)

	if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := app.Run(t.Context(), []string{"remove", id}); err != nil {
		t.Fatalf("remove: %v", err)
	}

	assertNothingLeft(t, app, before, sb)
}

// TestRemoveForceEndsASandboxThatIsStillUp: --force is the shorthand for the stop the operator would type first.
func TestRemoveForceEndsASandboxThatIsStillUp(t *testing.T) {
	app, out := newCreateApp(t)

	before := holdings(t, app)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	t.Cleanup(func() { cleanUp(t, app, id) })

	sb := record(t, app, id)

	if err := app.Run(t.Context(), []string{"remove", "--force", id}); err != nil {
		t.Fatalf("remove --force: %v", err)
	}

	assertNothingLeft(t, app, before, sb)
}

// SHARD-137: stop returns only once the substrate reports the sandbox gone, so the remove behind it never
// sees one that is still up. The race was rare, so the pair runs enough times to catch it.
func TestStopThenRemoveNeverRacesTheSubstrate(t *testing.T) {
	app, out := newCreateApp(t)

	for i := range 20 {
		id := runDetached(t, app, out, "/bin/sleep", "600")
		t.Cleanup(func() { cleanUp(t, app, id) })

		if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
			t.Fatalf("stop %d: %v", i, err)
		}
		if err := app.Run(t.Context(), []string{"remove", id}); err != nil {
			t.Fatalf("remove %d right after the stop: %v", i, err)
		}

		// stop and remove each print the id, and the next create reads what the buffer holds.
		out.Reset()
	}
}

// TestASecondRemoveFindsNothingToFree: the record dies last, so a second remove fails on the id and a second remove --force only warns.
func TestASecondRemoveFindsNothingToFree(t *testing.T) {
	app, out := newCreateApp(t)

	id := runDetached(t, app, out, "/bin/sleep", "600")
	t.Cleanup(func() { cleanUp(t, app, id) })

	if err := app.Run(t.Context(), []string{"remove", "--force", id}); err != nil {
		t.Fatalf("the first remove: %v", err)
	}

	var missing *client.NotFoundError
	if err := app.Run(t.Context(), []string{"remove", id}); !errors.As(err, &missing) {
		t.Errorf("the second remove returned %v, want the id not found", err)
	}
	if err := app.Run(t.Context(), []string{"remove", "--force", id}); err != nil {
		t.Fatalf("the second remove --force: %v", err)
	}
}

// assertNothingLeft checks every holding a sandbox has, which is what the ticket asks a stranger to verify.
func assertNothingLeft(t *testing.T, app App, before []string, sb models.Sandbox) {
	t.Helper()

	if after := holdings(t, app); !slices.Equal(after, before) {
		t.Errorf("the remove left %v, want the %v the host held before the create", after, before)
	}

	if exists, err := netns.NamespaceExists(sb.ID); err != nil || exists {
		t.Errorf("the remove left the namespace of %s: %v", sb.ID, err)
	}
	if hasLink(t, sb.HostInterface) {
		t.Errorf("the remove left the host interface %s", sb.HostInterface)
	}

	// The whole root, so the null-netns runsc binds into its own root counts too.
	if points := mountsUnder(t, app.Root); len(points) > 0 {
		t.Errorf("the remove left the mounts %v under %s", points, app.Root)
	}
}

// mountsUnder skips the root's own mount: Firecracker makes a root off reflink the loop mount of <root>.xfs, and it outlives every remove.
func mountsUnder(t *testing.T, root string) []string {
	t.Helper()

	mounts, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		t.Fatalf("read the mount table: %v", err)
	}

	var points []string
	for line := range strings.Lines(string(mounts)) {
		if fields := strings.Fields(line); len(fields) > 1 && strings.HasPrefix(fields[1], root+"/") {
			points = append(points, fields[1])
		}
	}

	return points
}
