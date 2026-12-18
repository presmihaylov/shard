//go:build !darwin || !cgo

package vz

// ScreenLocked knows nothing off a cgo build on a Mac, where no restore runs either.
func ScreenLocked() (locked, known bool) { return false, false }
