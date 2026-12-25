package bundle

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	capabilityXattr = "security.capability"
	accessACL       = "system.posix_acl_access"
	defaultACL      = "system.posix_acl_default"
	// keptXattr is trusted, so the guest can neither read nor plant it: a mode, then the capability if there was one.
	keptXattr   = "trusted.shard.kept"
	keptModeLen = 4
	// aclUser and aclGroup are the two ACL tags that carry an id. An entry is a 16-bit tag, a 16-bit mode and a 32-bit id.
	aclUser, aclGroup         = 0x02, 0x08
	aclHeaderLen, aclEntryLen = 4, 8
)

// unshiftLayer gives a layer that sysbox-mgr never chowned back its guest owners. A host that went down under a running
// sandbox leaves one, and sysbox-runc maps the image only under a root of 0:0, so the guest would see every image file as nobody.
func (b Bundle) unshiftLayer() error {
	shift, err := b.layerShift()
	if err != nil || shift.Size == 0 {
		return err
	}

	err = filepath.WalkDir(b.Upper, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == b.Upper {
			return err
		}

		return shift.unshift(path)
	})
	if err != nil {
		return fmt.Errorf("chown the writable layer %s back: %w", b.Upper, err)
	}

	// The root goes last, because its owner is what says the layer is still shifted when this is cut short.
	return shift.unshift(b.Upper)
}

// unshift moves only an id of the namespace, so a file sysbox-mgr or a cut walk moved already stays as it is. The chown
// comes after the ACLs, because the owner of the layer's root is what says there is work left.
func (s idShift) unshift(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	uid, gid, err := owner(info)
	if err != nil {
		return err
	}
	guestUID, guestGID := s.guestID(uid), s.guestID(gid)
	moves := guestUID != uid || guestGID != gid

	if info.Mode()&fs.ModeSymlink == 0 {
		if err := errors.Join(s.unshiftACL(path, accessACL), s.unshiftACL(path, defaultACL)); err != nil {
			return err
		}
	}
	if !info.Mode().IsRegular() {
		if !moves {
			return nil
		}

		return os.Lchown(path, int(guestUID), int(guestGID))
	}

	kept, err := keepPrivileges(path, info, moves)
	if err != nil {
		return err
	}
	if moves {
		if err := os.Lchown(path, int(guestUID), int(guestGID)); err != nil {
			return err
		}
	}
	if kept == nil {
		return nil
	}

	return restorePrivileges(path, kept)
}

// keepPrivileges notes on the file itself what a chown makes the kernel drop: the setuid and setgid bits and the file
// capability. A note found there is from a walk cut short, and it wins, because the file may have lost them since.
func keepPrivileges(path string, info fs.FileInfo, moves bool) ([]byte, error) {
	kept, err := readXattr(path, keptXattr)
	if err != nil || kept != nil || !moves {
		return kept, err
	}

	capability, err := readXattr(path, capabilityXattr)
	if err != nil {
		return nil, err
	}
	if capability == nil && info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) == 0 {
		return nil, nil
	}

	kept = binary.LittleEndian.AppendUint32(nil, uint32(info.Mode()))
	kept = append(kept, capability...)
	if err := unix.Lsetxattr(path, keptXattr, kept, 0); err != nil {
		return nil, fmt.Errorf("note the privileges of %s: %w", path, err)
	}

	return kept, nil
}

func restorePrivileges(path string, kept []byte) error {
	if len(kept) < keptModeLen {
		return fmt.Errorf("the privileges noted on %s are cut short", path)
	}
	if err := os.Chmod(path, fs.FileMode(binary.LittleEndian.Uint32(kept))); err != nil {
		return err
	}
	if capability := kept[keptModeLen:]; len(capability) != 0 {
		if err := unix.Lsetxattr(path, capabilityXattr, capability, 0); err != nil {
			return fmt.Errorf("put %s back on %s: %w", capabilityXattr, path, err)
		}
	}
	if err := unix.Lremovexattr(path, keptXattr); err != nil {
		return fmt.Errorf("drop the note on %s: %w", path, err)
	}

	return nil
}

func (s idShift) unshiftACL(path, name string) error {
	acl, err := readXattr(path, name)
	if err != nil || len(acl) < aclHeaderLen {
		return err
	}

	moved := false
	for entry := acl[aclHeaderLen:]; len(entry) >= aclEntryLen; entry = entry[aclEntryLen:] {
		if tag := binary.LittleEndian.Uint16(entry); tag != aclUser && tag != aclGroup {
			continue
		}
		id := binary.LittleEndian.Uint32(entry[4:])
		if guest := s.guestID(id); guest != id {
			binary.LittleEndian.PutUint32(entry[4:], guest)
			moved = true
		}
	}
	if !moved {
		return nil
	}

	if err := unix.Lsetxattr(path, name, acl, 0); err != nil {
		return fmt.Errorf("write %s of %s: %w", name, path, err)
	}

	return nil
}

// readXattr answers nil for an attribute the file does not carry.
func readXattr(path, name string) ([]byte, error) {
	size, err := unix.Lgetxattr(path, name, nil)
	if errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.EOPNOTSUPP) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s of %s: %w", name, path, err)
	}

	value := make([]byte, size)
	n, err := unix.Lgetxattr(path, name, value)
	if err != nil {
		return nil, fmt.Errorf("read %s of %s: %w", name, path, err)
	}

	return value[:n], nil
}

// guestID is the id the guest knows a host id of the namespace by; an id outside it is the guest's own already.
func (s idShift) guestID(id uint32) uint32 {
	if !s.mapsHost(id) {
		return id
	}

	return id - s.HostID
}
