package cli

import (
	"flag"
	"io"
	"testing"

	"github.com/presmihaylov/shard/services/daemon"
)

func TestSizeFlagKeepsWholeMiB(t *testing.T) {
	var memory int64
	flags := flag.NewFlagSet("shard create", flag.ContinueOnError)
	flags.Var(sizeMiB{&memory}, "memory", "")

	if err := flags.Parse([]string{"--memory", "2GiB"}); err != nil {
		t.Fatalf("parse --memory 2GiB: %v", err)
	}
	if memory != 2048 || flags.Lookup("memory").Value.String() != "2048" {
		t.Errorf("--memory 2GiB holds %d, want 2048", memory)
	}
}

func TestACapFlagKeepsBytesAndRefusesZero(t *testing.T) {
	var limits daemon.ImageLimits
	flags := flag.NewFlagSet("shard daemon", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Var(capBytes{&limits.Unpacked}, "image-max-unpacked-size", "")
	flags.Var(capCount{&limits.Files}, "image-max-file-count", "")

	if err := flags.Parse([]string{"--image-max-unpacked-size", "64GiB", "--image-max-file-count", "3000000"}); err != nil {
		t.Fatalf("parse the caps: %v", err)
	}
	if limits.Unpacked != 64<<30 || limits.Files != 3000000 {
		t.Errorf("got %d bytes and %d files, want %d and 3000000", limits.Unpacked, limits.Files, int64(64<<30))
	}

	for _, args := range [][]string{
		{"--image-max-unpacked-size", "0"},
		{"--image-max-unpacked-size", "9223372036854775807MiB"},
		{"--image-max-file-count", "0"},
		{"--image-max-file-count", "-1"},
		{"--image-max-file-count", "many"},
	} {
		if err := flags.Parse(args); err == nil {
			t.Errorf("%v parsed, want it refused", args)
		}
	}
}
