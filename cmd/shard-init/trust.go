package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/presmihaylov/shard/services/supervisor"
)

// writeTrustIn lays the merged CA bundle down under root by rename, at the path the image reads its roots from, then the store's other files.
func writeTrustIn(root string, t supervisor.Trust) error {
	for _, file := range append([]supervisor.TrustFile{{Path: t.Path, Data: t.Roots}}, t.Also...) {
		target := filepath.Join(root, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { //nolint:gosec // every TLS client reads the store
			return fmt.Errorf("create %s: %w", filepath.Dir(target), err)
		}
		if err := writeGuestFile(target, file.Data, 0o644); err != nil { //nolint:gosec // every TLS client reads the store
			return fmt.Errorf("write the trust store %s: %w", file.Path, err)
		}
	}

	return nil
}
