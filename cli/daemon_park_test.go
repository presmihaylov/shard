package cli

import (
	"bytes"
	"context"
	"testing"
)

func TestOnlyAQueuedShutdownTargetIsAHostGoingDown(t *testing.T) {
	cases := map[string]bool{
		"":                                     false,
		"1234 shard.service restart running\n": false,
		"88 reboot.target start waiting\n":     true,
		"9 poweroff.target start waiting\n":    true,
		"9 halt.target start waiting\n":        true,
		"9 kexec.target start waiting\n":       true,
		"9 reboot.target stop waiting\n":       false,
		"7 sysbox.service stop running\n12 reboot.target start waiting\n": true,
	}
	for jobs, want := range cases {
		if got := hostGoingDown(jobs); got != want {
			t.Errorf("hostGoingDown(%q) = %t, want %t", jobs, got, want)
		}
	}
}

// A stop of the unit alone, or a restart of shard, must leave every sandbox running: park asks the daemon nothing then.
func TestParkWithNoShutdownQueuedAsksTheDaemonNothing(t *testing.T) {
	saved := queuedJobs
	t.Cleanup(func() { queuedJobs = saved })
	queuedJobs = func(context.Context) (string, error) { return "1234 shard.service restart running\n", nil }

	var out bytes.Buffer
	// No daemon listens on this root, so a call to it would fail the verb.
	a := App{Root: t.TempDir(), Out: &out}
	if err := a.daemonPark(t.Context(), nil); err != nil {
		t.Fatalf("park: %v", err)
	}
	if got := out.String(); got != "no reboot, poweroff, halt or kexec is queued, so the sandboxes keep running\n" {
		t.Errorf("park printed %q, want the note that nothing was queued", got)
	}
}
