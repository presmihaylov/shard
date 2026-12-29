package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestParseRebuildCollectsEveryKeptPath(t *testing.T) {
	ref, req, err := parseRebuild([]string{"--image", "debian:13", "--keep", "/home", "--keep", "/srv/data", "web"})
	if err != nil {
		t.Fatalf("parseRebuild: %v", err)
	}
	if ref != "web" || req.Image != "debian:13" || !slices.Equal(req.Keep, []string{"/home", "/srv/data"}) {
		t.Errorf("parseRebuild gave %q and %+v", ref, req)
	}
}

func TestParseRebuildRejections(t *testing.T) {
	for name, args := range map[string][]string{
		"no image":      {"--keep", "/home", "web"},
		"no sandbox":    {"--image", "debian:13"},
		"two sandboxes": {"--image", "debian:13", "web", "api"},
	} {
		if _, _, err := parseRebuild(args); err == nil {
			t.Errorf("parseRebuild with %s returned no error", name)
		}
	}
}

func TestTheRebuildNoteSaysWhatWasDeleted(t *testing.T) {
	if note := rebuiltNote("debian:13", nil); !strings.Contains(note, "every change to the old filesystem was deleted") {
		t.Errorf("the note with nothing kept reads %q", note)
	}
	if note := rebuiltNote("debian:13", []string{"/home", "/srv"}); !strings.Contains(note, "kept the changes under /home, /srv, and deleted every other change") {
		t.Errorf("the note reads %q", note)
	}
}
