package cli

import (
	"slices"
	"testing"
)

func TestParseStopTakesAGraceInWholeSecondsUpToFifteenMinutes(t *testing.T) {
	for value, want := range map[string]int{"0s": 0, "90s": 90, "2m": 120, "15m": 900} {
		opts, err := parseStop([]string{"--grace", value, "web"})
		if err != nil {
			t.Fatalf("parseStop --grace %s: %v", value, err)
		}
		if opts.req.GraceSeconds == nil || *opts.req.GraceSeconds != want {
			t.Errorf("parseStop --grace %s gave %v, want %d seconds", value, opts.req.GraceSeconds, want)
		}
	}

	opts, err := parseStop([]string{"web"})
	if err != nil || opts.req.GraceSeconds != nil {
		t.Errorf("parseStop with no --grace gave %v, %v; want no grace, so the sandbox's applies", opts.req.GraceSeconds, err)
	}
}

// A grace the daemon would refuse is refused before any request, worded as the help spells the flag.
func TestParseStopRefusesAGraceOutsideTheBound(t *testing.T) {
	cases := map[string]string{
		"5":      `invalid value "5" for --grace: want a duration such as 2m`,
		"-1s":    `invalid value "-1s" for --grace: want 0s to 15m`,
		"15m1s":  `invalid value "15m1s" for --grace: want 0s to 15m`,
		"1500ms": `invalid value "1500ms" for --grace: want whole seconds`,
	}
	for value, want := range cases {
		if _, err := parseStop([]string{"--grace", value, "web"}); err == nil || err.Error() != want {
			t.Errorf("parseStop --grace %s = %v, want %q", value, err, want)
		}
	}
}

func TestParseStopTakesEveryID(t *testing.T) {
	opts, err := parseStop([]string{"sandbox1", "sandbox2"})
	if err != nil {
		t.Fatalf("parseStop: %v", err)
	}

	if !slices.Equal(opts.ids, []string{"sandbox1", "sandbox2"}) {
		t.Errorf("parseStop gave %+v, want both sandboxes", opts)
	}
}

// After a -- every argument is a sandbox, the ones that look like flags too.
func TestParseStopTakesANameThatLooksLikeAFlagAfterADoubleDash(t *testing.T) {
	opts, err := parseStop([]string{"web", "--", "-x"})
	if err != nil {
		t.Fatalf("parseStop: %v", err)
	}

	if !slices.Equal(opts.ids, []string{"web", "-x"}) {
		t.Errorf("parseStop gave %+v, want web and -x", opts)
	}
}

func TestParseStopRejections(t *testing.T) {
	cases := map[string][]string{
		"no id":           {},
		"a flag after id": {"sandbox1", "-x"},
		"an unknown flag": {"--forever", "sandbox1"},
	}

	for name, args := range cases {
		if _, err := parseStop(args); err == nil {
			t.Errorf("parseStop(%s) returned no error", name)
		}
	}
}
