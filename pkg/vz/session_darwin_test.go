//go:build darwin && cgo

package vz

import (
	"encoding/xml"
	"fmt"
	"os/exec"
	"testing"
)

// plistNode is one element of ioreg's XML plist; a dict holds its keys and their values in turn.
type plistNode struct {
	XMLName xml.Name
	Text    string      `xml:",chardata"`
	Nodes   []plistNode `xml:",any"`
}

// value is the node after key in a dict, or a zero node when the dict has no such key.
func (n plistNode) value(key string) plistNode {
	for i := 0; i+1 < len(n.Nodes); i += 2 {
		if n.Nodes[i].XMLName.Local == "key" && n.Nodes[i].Text == key {
			return n.Nodes[i+1]
		}
	}

	return plistNode{}
}

func (n plistNode) isTrue() bool { return n.XMLName.Local == "true" }

// consoleUser reads both flags from the one IOConsoleUsers entry on the console, as ScreenLocked does.
func consoleUser(t *testing.T, plist []byte) (locked, found bool) {
	t.Helper()

	var doc plistNode
	if err := xml.Unmarshal(plist, &doc); err != nil {
		t.Fatalf("decode the plist: %v", err)
	}
	if len(doc.Nodes) != 1 {
		t.Fatalf("the plist holds %d top-level values, want the registry root's dict", len(doc.Nodes))
	}
	for _, user := range doc.Nodes[0].value("IOConsoleUsers").Nodes {
		if user.value("kCGSSessionOnConsoleKey").isTrue() {
			return user.value("CGSSessionScreenIsLocked").isTrue(), true
		}
	}

	return false, false
}

// consoleEntry is one IOConsoleUsers entry; macOS writes the lock flag only while the screen is locked.
func consoleEntry(name string, onConsole, locked bool) string {
	entry := fmt.Sprintf("<dict><key>kCGSSessionUserNameKey</key><string>%s</string><key>kCGSSessionOnConsoleKey</key><%t/>", name, onConsole)
	if locked {
		entry += "<key>CGSSessionScreenIsLocked</key><true/>"
	}

	return entry + "</dict>"
}

// A locked session in the background leaves the console unlocked, so each flag comes from the entry it belongs to.
func TestTheConsoleUserIsReadFromItsOwnEntry(t *testing.T) {
	const registry = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>IOConsoleLocked</key>
	<false/>
	<key>IOConsoleUsers</key>
	<array>%s</array>
</dict>
</plist>`
	cases := []struct {
		name          string
		users         string
		locked, found bool
	}{
		{"an unlocked console and a locked background session", consoleEntry("user1", true, false) + consoleEntry("user2", false, true), false, true},
		{"a locked background session listed first", consoleEntry("user2", false, true) + consoleEntry("user1", true, false), false, true},
		{"a locked console", consoleEntry("user2", false, false) + consoleEntry("user1", true, true), true, true},
		{"no one on the console", consoleEntry("user2", false, true), false, false},
	}
	for _, c := range cases {
		locked, found := consoleUser(t, fmt.Appendf(nil, registry, c.users))
		if locked != c.locked || found != c.found {
			t.Errorf("%s: consoleUser = %t, %t, want %t, %t", c.name, locked, found, c.locked, c.found)
		}
	}
}

// The IORegistry read is ioreg's own, so the two agree on whether a session is on the console and whether its screen is locked.
func TestScreenLockedReadsWhatIoregReports(t *testing.T) {
	out, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		t.Fatalf("ioreg: %v", err)
	}
	ioregLocked, onConsole := consoleUser(t, out)

	locked, known := ScreenLocked()
	if known != onConsole {
		t.Fatalf("ScreenLocked knows the session %t, and ioreg finds one on the console %t", known, onConsole)
	}
	if locked != ioregLocked {
		t.Errorf("ScreenLocked = %t, and ioreg reports the console locked %t", locked, ioregLocked)
	}
}
