package models_test

import (
	"errors"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
)

// The daemon default stays 30 seconds (SHARD-460), and a sandbox or a stop may name up to 15 minutes.
func TestStopGraceIsThirtySecondsUpToFifteenMinutes(t *testing.T) {
	if models.StopGrace != 30*time.Second || models.MaxStopGrace != 15*time.Minute {
		t.Errorf("StopGrace is %s and MaxStopGrace %s, want 30s and 15m", models.StopGrace, models.MaxStopGrace)
	}
}

// A record from before the setting, or a create that named none, takes the default; a named 0 kills at once.
func TestASandboxGraceIsTheDefaultUnlessCreateNamedOne(t *testing.T) {
	cases := []struct {
		seconds *int
		want    time.Duration
	}{
		{nil, models.StopGrace},
		{new(0), 0},
		{new(120), 2 * time.Minute},
	}
	for _, c := range cases {
		if got := (models.Sandbox{StopGraceSeconds: c.seconds}).StopGrace(); got != c.want {
			t.Errorf("StopGrace of %v = %s, want %s", c.seconds, got, c.want)
		}
	}
}

// Only Stop takes a sandbox out of Alive, which is the whole keep-alive default.
func TestStatusIsAliveInEveryStateButStopped(t *testing.T) {
	cases := map[models.State]bool{
		models.StateCreated: true,
		models.StateRunning: true,
		models.StatePaused:  true,
		models.StateStopped: false,
	}

	for state, want := range cases {
		if got := (models.Status{Exists: true, State: state}).Alive(); got != want {
			t.Errorf("a sandbox that is %s reports alive=%v, want %v", state, got, want)
		}
	}

	if (models.Status{State: models.StateRunning}).Alive() {
		t.Error("a sandbox the substrate does not hold reports alive")
	}
}

// Refuse, never downgrade: a refusal must name the provider and the verb, not only match a sentinel.
func TestUnsupportedNamesTheProviderAndTheVerb(t *testing.T) {
	err := models.Unsupported("gvisor", "fork")

	if !errors.Is(err, models.ErrUnsupported) {
		t.Fatalf("got %v, want ErrUnsupported", err)
	}

	var refusal *models.UnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("got %v, want an UnsupportedError", err)
	}
	if refusal.Provider != "gvisor" || refusal.Verb != "fork" {
		t.Errorf("got provider %q verb %q, want gvisor and fork", refusal.Provider, refusal.Verb)
	}
}
