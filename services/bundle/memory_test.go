package bundle_test

import (
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
)

func TestAnUnboundedSandboxGetsNoBound(t *testing.T) {
	for _, r := range []models.Resources{{}, {MemoryMiB: 0}} {
		if got := bundle.MemoryBound(r); got != 0 {
			t.Fatalf("MemoryBound(%v) = %d, want 0", r, got)
		}
	}
}
