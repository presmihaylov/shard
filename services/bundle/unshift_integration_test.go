//go:build integration

package bundle

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestUnshiftLayerGivesTheGuestItsOwnersBack(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("a chown needs root")
	}

	upper := t.TempDir()
	bin := filepath.Join(upper, "bin")
	mkdirOwned(t, bin, 165536)
	// sysbox-mgr copied this one back before the host went down, so it is the guest's already.
	mkdirOwned(t, filepath.Join(upper, "docker"), 0)

	tool := filepath.Join(bin, "tool")
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(tool, filepath.Join(bin, "same")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(bin, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{tool, filepath.Join(bin, "link")} {
		if err := os.Lchown(path, 165536+1000, 165536+1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(tool, 0o755|fs.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	// VFS_CAP_REVISION_2 with cap_net_raw permitted and effective.
	capability := make([]byte, 20)
	binary.LittleEndian.PutUint32(capability, 0x02000001)
	binary.LittleEndian.PutUint32(capability[4:], 1<<13)
	if err := unix.Lsetxattr(tool, capabilityXattr, capability, 0); err != nil {
		t.Fatal(err)
	}
	acl := []byte{2, 0, 0, 0}
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{0x01, 7, ^uint32(0)}, {aclUser, 4, 165536 + 1001}, {0x04, 5, ^uint32(0)}, {0x10, 5, ^uint32(0)}, {0x20, 5, ^uint32(0)}} {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.perm)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}
	if err := unix.Lsetxattr(tool, accessACL, acl, 0); err != nil {
		t.Skipf("no POSIX ACLs on the test's filesystem: %v", err)
	}
	if err := os.Chown(upper, 165536, 165536); err != nil {
		t.Fatal(err)
	}

	b := Bundle{Upper: upper, Userns: sysboxNS}
	// The second run is the walk a crash cut short, which must leave what is right alone.
	for range 2 {
		if err := b.unshiftLayer(); err != nil {
			t.Fatalf("unshiftLayer: %v", err)
		}
	}

	for name, want := range map[string]uint32{"": 0, "bin": 0, "docker": 0, "bin/tool": 1000, "bin/same": 1000, "bin/link": 1000} {
		info, err := os.Lstat(filepath.Join(upper, name))
		if err != nil {
			t.Fatal(err)
		}
		if uid, gid, err := owner(info); err != nil || uid != want || gid != want {
			t.Errorf("%q is owned by %d:%d (%v), want %d", name, uid, gid, err, want)
		}
	}
	info, err := os.Stat(tool)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSetuid == 0 {
		t.Error("the setuid bit went with the chown")
	}
	if got, err := readXattr(tool, capabilityXattr); err != nil || string(got) != string(capability) {
		t.Errorf("the capability is %x, %v; want %x", got, err, capability)
	}
	got, err := readXattr(tool, accessACL)
	if err != nil || len(got) != len(acl) {
		t.Fatalf("the ACL is %x, %v", got, err)
	}
	if id := binary.LittleEndian.Uint32(got[aclHeaderLen+aclEntryLen+4:]); id != 1001 {
		t.Errorf("the ACL names user %d, want 1001", id)
	}
}
