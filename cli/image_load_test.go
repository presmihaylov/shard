package cli

import (
	"strings"
	"testing"
)

func TestImageLoadTakesItsArchiveAndTagAsFlags(t *testing.T) {
	opts, err := parseImageLoad([]string{"-i", "app.tar", "--tag", "app:v1"})
	if err != nil || opts.input != "app.tar" || opts.tag != "app:v1" {
		t.Fatalf("parseImageLoad gave %+v, %v; want app.tar tagged app:v1", opts, err)
	}

	opts, err = parseImageLoad([]string{"--input", "app.tar"})
	if err != nil || opts.input != "app.tar" || opts.tag != "" {
		t.Fatalf("parseImageLoad gave %+v, %v; want app.tar with no tag", opts, err)
	}
}

// The archive is a flag, so a bare path is refused rather than read as stdin's replacement.
func TestImageLoadRefusesAPositionalArchive(t *testing.T) {
	_, err := parseImageLoad([]string{"app.tar"})
	if err == nil || !strings.Contains(err.Error(), "--input") {
		t.Fatalf("parseImageLoad of a bare path gave %v, want a refusal that names --input", err)
	}
}
