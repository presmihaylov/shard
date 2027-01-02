//go:build !linux

package xfs

// DirectIO is a no-op off Linux, which has no loop device to set.
func DirectIO(string, string) error { return nil }
