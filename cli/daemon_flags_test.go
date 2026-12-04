package cli

import (
	"slices"
	"testing"
)

// --egress-allow-private and --nameserver take a comma list and repeat, as a systemd drop-in writes either.
func TestACommaListSplitsAndRepeats(t *testing.T) {
	flags := newFlags("daemon")
	var got commaList
	flags.Var(&got, "egress-allow-private", "")
	if err := flags.Parse([]string{"--egress-allow-private", "10.20.0.0/16, 100.64.0.0/10,", "--egress-allow-private=192.168.5.0/24"}); err != nil {
		t.Fatal(err)
	}
	if want := (commaList{"10.20.0.0/16", "100.64.0.0/10", "192.168.5.0/24"}); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
