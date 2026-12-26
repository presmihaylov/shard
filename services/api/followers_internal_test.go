package api

import (
	"errors"
	"testing"
)

// The cap over every sandbox refuses a sandbox still under its own, and a released slot is taken again.
func TestFollowsPastTheDaemonCapAreRefused(t *testing.T) {
	f := newFollowers(2, 3)
	var releases []func()
	for _, id := range []string{"a", "a", "b"} {
		release, err := f.take(id, id)
		if err != nil {
			t.Fatalf("take %s: %v", id, err)
		}
		releases = append(releases, release)
	}

	var limit *FollowLimitError
	if _, err := f.take("c", "web"); !errors.As(err, &limit) || !limit.Daemon || limit.Limit != 3 {
		t.Fatalf("a fourth follow returned %v, want the daemon's cap of 3", err)
	}
	releases[0]()
	releases[0]()
	if _, err := f.take("c", "web"); err != nil {
		t.Fatalf("a follow after one released returned %v", err)
	}
	if _, err := f.take("d", "d"); !errors.As(err, &limit) || !limit.Daemon {
		t.Fatalf("a release counted twice freed two slots: %v", err)
	}
}
