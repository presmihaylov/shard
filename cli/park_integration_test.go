//go:build integration

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// TestAParkedSandboxComesBackWhole parks three running sandboxes, as the shutdown unit does before a reboot, and checks
// that the park let go of each runtime, refused a start, and that the next daemon start brought each back with its files.
// unless-stopped is the policy an operator mark keeps down, so the start after proves the park never set one.
func TestAParkedSandboxComesBackWhole(t *testing.T) {
	newCreateApp(t)
	if err := daemonUnderTest.halt(); err != nil {
		t.Fatalf("halt the package's daemon: %v", err)
	}
	t.Cleanup(func() {
		resumed, err := daemonOver(daemonUnderTest.root)
		if err != nil {
			t.Errorf("serve the package's root again: %v", err)
			return
		}
		daemonUnderTest = resumed
	})
	d, err := spawnDaemon()
	if err != nil {
		t.Fatalf("start a daemon of this test's own: %v", err)
	}
	t.Cleanup(func() {
		if err := errors.Join(removeEverySandbox(d.root), d.stop()); err != nil {
			t.Errorf("stop the daemon of this test: %v", err)
		}
	})
	app, out := appFor(d.root)

	var ids []string
	for range 3 {
		id := runDetachedWith(t, app, out, nil, []string{"--restart", "unless-stopped"}, "sleep", "1000000")
		guest(t, app, out, id, "sh", "-c", "touch /mine && chown 65534:65534 /mine")
		ids = append(ids, id)
	}
	// A sandbox the operator stopped stays down through the park and the start after it.
	held := runDetachedWith(t, app, out, nil, []string{"--restart", "unless-stopped"}, "sleep", "1000000")
	if err := app.Run(t.Context(), []string{"stop", held}); err != nil {
		t.Fatalf("stop %s: %v", held, err)
	}
	out.Reset()

	c, err := app.localClient("daemon park")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	// The route, not the verb: the verb parks only while systemd has a shutdown queued.
	parked, err := c.Park(t.Context())
	if err != nil {
		t.Fatalf("park: %v", err)
	}
	if parked != (sandbox.ParkResult{Parked: 3, Skipped: 1}) {
		t.Errorf("park answered %+v, want 3 parked and 1 skipped", parked)
	}
	awaitLogged(t, d, "park: 3 parked, 0 stuck, 1 skipped, in ")

	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatalf("read the mounts: %v", err)
	}
	for _, id := range ids {
		sb := record(t, app, id)
		if sb.State != models.StateStopped || sb.StoppedReason != sandbox.HostShutdownReason || sb.StoppedByOperator {
			t.Errorf("sandbox %s reads %s for %q with the operator mark %t, want stopped for %q without it",
				id, sb.State, sb.StoppedReason, sb.StoppedByOperator, sandbox.HostShutdownReason)
		}
		// The release unmounts, so a reboot cuts no mount a start must repair.
		if dir := filepath.Join(d.root, "sandboxes", id) + "/"; strings.Contains(string(mounts), " "+dir) {
			t.Errorf("sandbox %s still has a mount under %s after the park", id, dir)
		}
	}
	if err := app.Run(t.Context(), []string{"start", ids[0]}); err == nil || !strings.Contains(err.Error(), "the host is shutting down") {
		t.Errorf("a start after the park answered %v, want the shutdown's refusal", err)
	}
	out.Reset()

	// A shutdown that never came: a daemon restart brings every parked sandbox back.
	if err := d.halt(); err != nil {
		t.Fatalf("halt the daemon: %v", err)
	}
	resumed, err := daemonOver(d.root)
	if err != nil {
		t.Fatalf("serve the root again: %v", err)
	}
	d = resumed
	awaitAllRunning(t, app, d, ids)
	for _, id := range ids {
		if got := guest(t, app, out, id, "stat", "-c", "%u:%g", "/", "/mine"); got != "0:0\n65534:65534" {
			t.Errorf("sandbox %s sees its root and /mine owned by %q, want 0:0 and 65534:65534", id, got)
		}
	}
	if sb := record(t, app, held); sb.State != models.StateStopped || !sb.StoppedByOperator {
		t.Errorf("the sandbox the operator stopped reads %s with the mark %t, want it still stopped", sb.State, sb.StoppedByOperator)
	}
}
