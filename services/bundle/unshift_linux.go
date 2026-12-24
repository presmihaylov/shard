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

// unshift moves only an id of the namespace, so a file sysbox-mgr or a cut walk moved already stays as it is.
func (s idShift) unshift(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	uid, gid, err := owner(info)
	if err != nil {
		return err
	}

	if guestUID, guestGID := s.guestID(uid), s.guestID(gid); guestUID != uid || guestGID != gid {
		if err := s.chownKeeping(path, info, guestUID, guestGID); err != nil {
			return err
		}
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil
	}

	return errors.Join(s.unshiftACL(path, accessACL), s.unshiftACL(path, defaultACL))
}

// chownKeeping puts back the setuid and setgid bits and the file capabilities, which the kernel drops on a chown.
func (s idShift) chownKeeping(path string, info fs.FileInfo, uid, gid uint32) error {
	var capability []byte
	if info.Mode().IsRegular() {
		var err error
		if capability, err = readXattr(path, capabilityXattr); err != nil {
			return err
		}
	}

	if err := os.Lchown(path, int(uid), int(gid)); err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}

	if info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		if err := os.Chmod(path, info.Mode()); err != nil {
			return err
		}
	}
	if capability == nil {
		return nil
	}

	if err := unix.Lsetxattr(path, capabilityXattr, capability, 0); err != nil {
		return fmt.Errorf("put %s back on %s: %w", capabilityXattr, path, err)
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
