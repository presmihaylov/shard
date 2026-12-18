//go:build darwin && cgo

package vz

import (
	"os/exec"
	"regexp"
	"testing"
)

// The IORegistry read is ioreg's own, so the two agree on whether a session is on the console and whether its screen is locked.
func TestScreenLockedReadsWhatIoregReports(t *testing.T) {
	out, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		t.Fatalf("ioreg: %v", err)
	}
	onConsole := regexp.MustCompile(`kCGSSessionOnConsoleKey</key>\s*<true/>`).Match(out)
	ioregLocked := regexp.MustCompile(`CGSSessionScreenIsLocked</key>\s*<true/>`).Match(out)

	locked, known := ScreenLocked()
	if known != onConsole {
		t.Fatalf("ScreenLocked knows the session %t, and ioreg finds one on the console %t", known, onConsole)
	}
	if known && locked != ioregLocked {
		t.Errorf("ScreenLocked = %t, and ioreg reports the screen locked %t", locked, ioregLocked)
	}
}
