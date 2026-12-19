package diskimage

import (
	"os"
	"testing"
)

// A stop can detach the disk between the mount lookup and the open, so the open dir is the host's own and must never reach FITRIM.
func TestTrimFreeSkipsADirNoLongerOnTheDevice(t *testing.T) {
	called := false
	saved := fitrimIoctl
	fitrimIoctl = func(uintptr) error {
		called = true

		return nil
	}
	t.Cleanup(func() { fitrimIoctl = saved })

	// /dev/null is a device no directory lives on, as the loop device is once its mount is gone.
	if err := trimFree(t.TempDir(), os.DevNull); err != nil {
		t.Fatalf("trimFree of a host dir: %v, want nil", err)
	}
	if called {
		t.Error("FITRIM reached a directory that is not on the loop device")
	}
}
