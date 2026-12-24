//go:build integration

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
)

// autostartFleet is past the most a daemon start brings back at once, so some sandboxes wait for a worker.
const autostartFleet = 24

// autostartWorkers is set on the daemon, so the test runs four at a time whatever the box's CPU count.
const autostartWorkers = 4

// autostartFlags gives every daemon of the test the same number of workers.
var autostartFlags = []string{"--autostart-workers", strconv.Itoa(autostartWorkers)}

// autostartBudget covers 24 sysbox starts four at a time on a slow box.
const autostartBudget = 5 * time.Minute

// firstPacket is the process every sandbox runs: its first act dials out past the proxy and notes whether it got through.
const firstPacket = "if nc -w 3 1.1.1.1 853 </dev/null; then echo open; else echo shut; fi >/first-packet; exec sleep 1000000"

// TestADaemonStartBringsBackEverySandboxWithItsOwnersAddressAndPolicy restarts the daemon over 24 stopped sandboxes,
// which it starts several at once, and checks that each came back with what it had.
func TestADaemonStartBringsBackEverySandboxWithItsOwnersAddressAndPolicy(t *testing.T) {
	newCreateApp(t)
	if err := daemonUnderTest.halt(); err != nil {
		t.Fatalf("halt the package's daemon: %v", err)
	}
	// Registered first, so it runs after this test's daemon has given the host back.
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

	if err := app.Run(t.Context(), []string{"policy", "create", "--deny", "any", "autostart-deny"}); err != nil {
		t.Fatalf("policy create: %v", err)
	}
	out.Reset()

	before := map[string]models.Sandbox{}
	var ids []string
	for i := range autostartFleet {
		var create []string
		if i%2 == 0 {
			create = []string{"--policy", "autostart-deny"}
		}
		id := runDetachedWith(t, app, out, create, []string{"--restart", "always"}, "sh", "-c", firstPacket)
		guest(t, app, out, id, "sh", "-c", "touch /mine && chown 65534:65534 /mine")
		if err := app.Run(t.Context(), []string{"stop", id}); err != nil {
			t.Fatalf("stop %s: %v", id, err)
		}
		out.Reset()
		ids = append(ids, id)
		before[id] = record(t, app, id)
	}

	if err := d.halt(); err != nil {
		t.Fatalf("halt the daemon: %v", err)
	}
	// A daemon stopped while its start brings the fleet back must go down cleanly and leave nothing the next one cannot start.
	cut, err := daemonOverWith(d.root, autostartFlags)
	if err != nil {
		t.Fatalf("serve the root again: %v", err)
	}
	d = cut
	awaitLogged(t, d, "started as the daemon came up")
	if err := d.halt(); err != nil {
		t.Fatalf("halt the daemon in the middle of its autostart: %v", err)
	}
	// A daemon killed outright, as the OOM killer would, leaves its starts wherever they were.
	killed, err := daemonOverWith(d.root, autostartFlags)
	if err != nil {
		t.Fatalf("serve the root again: %v", err)
	}
	d = killed
	awaitLogged(t, d, "started as the daemon came up")
	if err := d.kill(); err != nil {
		t.Fatalf("kill the daemon in the middle of its autostart: %v", err)
	}
	began := time.Now()
	resumed, err := daemonOverWith(d.root, autostartFlags)
	if err != nil {
		t.Fatalf("serve the root again: %v", err)
	}
	d = resumed
	awaitAllRunning(t, app, d, ids)
	t.Logf("the daemon start brought back %d sandboxes in %s", len(ids), time.Since(began).Round(100*time.Millisecond))

	// The records read running a moment before the summary, which comes once the last start has returned.
	awaitLogged(t, d, fmt.Sprintf("autostart: %d sandboxes owed a start, 0 failed, 0 not reached", autostartFleet))
	if !strings.Contains(d.logged(), fmt.Sprintf(", %d at a time", autostartWorkers)) {
		t.Errorf("the daemon start logged no %d at a time:\n%s", autostartWorkers, d.logged())
	}

	ruleset, err := exec.Command("nft", "list", "table", "inet", "shard").CombinedOutput()
	if err != nil {
		t.Fatalf("nft list table inet shard: %v: %s", err, ruleset)
	}
	var addresses []string
	opened := 0
	for _, id := range ids {
		sb, was := record(t, app, id), before[id]
		address := sb.Address.Addr().String()
		addresses = append(addresses, address)
		if sb.Address != was.Address || sb.Policy != was.Policy {
			t.Errorf("sandbox %s came back at %s under policy %q, want %s under %q", id, sb.Address, sb.Policy, was.Address, was.Policy)
		}
		if got := guest(t, app, out, id, "stat", "-c", "%u:%g", "/", "/mine"); got != "0:0\n65534:65534" {
			t.Errorf("sandbox %s sees its root and /mine owned by %q, want 0:0 and 65534:65534", id, got)
		}
		if got := guest(t, app, out, id, "ip", "-4", "-o", "addr"); !strings.Contains(got, " "+address+"/") {
			t.Errorf("sandbox %s has %q, want its address %s", id, got, address)
		}
		probe := firstPacketOf(t, app, out, id)
		if sb.Policy != "" && probe != "shut" {
			t.Errorf("sandbox %s under a deny-all policy got its first packet out: %q", id, probe)
		}
		if sb.Policy == "" {
			opened += strings.Count(probe, "open")
		}
		jump := "ip saddr " + address + " jump "
		if has := strings.Contains(string(ruleset), jump); has != (sb.Policy != "") {
			t.Errorf("sandbox %s under policy %q: its policy chain is in the ruleset %t, want %t", id, sb.Policy, has, sb.Policy != "")
		}
	}
	// Without one sandbox getting out, the shut ones would say nothing about the policy.
	if opened == 0 {
		t.Error("no sandbox without a policy got its first packet out, so the probe proves nothing")
	}
	slices.Sort(addresses)
	if len(slices.Compact(addresses)) != autostartFleet {
		t.Errorf("the sandboxes came back at %v, want %d addresses of their own", addresses, autostartFleet)
	}
}

// guest runs argv in a running sandbox and answers what it printed, trimmed.
func guest(t *testing.T, app App, out *bytes.Buffer, id string, argv ...string) string {
	t.Helper()

	app, stderr := ownStderr(app)
	if err := app.Run(t.Context(), append([]string{"exec", id, "--"}, argv...)); err != nil {
		t.Fatalf("exec %v in %s: %v\n%s", argv, id, err, stderr)
	}
	printed := strings.TrimSpace(out.String())
	out.Reset()

	return printed
}

// awaitAllRunning polls the records the daemon start writes until every sandbox and its process run, and names what is left if never.
func awaitAllRunning(t *testing.T, app App, d *testDaemon, ids []string) {
	t.Helper()

	var left []string
	for deadline := time.Now().Add(autostartBudget); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		left = left[:0]
		for _, id := range ids {
			sb := record(t, app, id)
			if sb.State != models.StateRunning || len(sb.Processes) == 0 || sb.Processes[0].Status.State != models.ProcessRunning {
				left = append(left, id+":"+string(sb.State))
			}
		}
		if len(left) == 0 {
			return
		}
	}
	for _, entry := range left {
		sb := record(t, app, strings.SplitN(entry, ":", 2)[0])
		t.Logf("%s: stopped reason %q, by operator %t, processes %+v", sb.ID, sb.StoppedReason, sb.StoppedByOperator, sb.Processes)
	}
	t.Fatalf("after %s these sandboxes were not back: %v; the daemon logged:\n%s", autostartBudget, left, d.logged())
}

// awaitLogged waits for line in what the daemon wrote, and prints the log if it never comes.
func awaitLogged(t *testing.T, d *testDaemon, line string) {
	t.Helper()

	for deadline := time.Now().Add(waitBudget); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if strings.Contains(d.logged(), line) {
			return
		}
	}
	t.Errorf("the daemon logged no %q:\n%s", line, d.logged())
}

// firstPacketOf waits for the probe's verdict, which a refused dial writes only once its 3 s run out.
func firstPacketOf(t *testing.T, app App, out *bytes.Buffer, id string) string {
	t.Helper()

	var probe string
	for deadline := time.Now().Add(waitBudget); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if probe = guest(t, app, out, id, "cat", "/first-packet"); probe != "" {
			return probe
		}
	}

	return probe
}

// kill ends the daemon with SIGKILL and leaves whatever it held, its socket included, for the next daemon to take over.
func (d *testDaemon) kill() error {
	if err := d.cmd.Process.Kill(); err != nil {
		return fmt.Errorf("kill the daemon: %w", err)
	}
	var exit *exec.ExitError
	if err := d.cmd.Wait(); err != nil && !errors.As(err, &exit) {
		return fmt.Errorf("wait for the killed daemon: %w", err)
	}

	return os.Remove(d.log)
}
