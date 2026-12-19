//go:build linux

// Package diskimage makes and mounts a sparse ext4 image, so a directory tree is bounded by a file's size.
package diskimage

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/presmihaylov/shard/pkg/mountinfo"
)

// Create writes a sparse ext4 filesystem of size bytes at path, and leaves one that exists alone.
func Create(path string, size int64) error {
	if size <= 0 {
		return fmt.Errorf("a disk image needs a size in bytes, got %d", size)
	}

	// O_EXCL, so a second create never formats an image a mount already holds.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}

	// Truncate makes the file sparse: the host pays for a block when the guest first writes it.
	if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
		return errors.Join(fmt.Errorf("size %s: %w", path, err), os.Remove(path))
	}

	// No reserved blocks, so the bound is what the guest can fill; lazy init, so mkfs writes almost nothing.
	cmd := exec.Command("mkfs.ext4", "-q", "-F", "-m", "0", "-E", "lazy_itable_init=1,lazy_journal_init=1", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.Join(fmt.Errorf("mkfs.ext4 %s: %w: %s", path, err, out), os.Remove(path))
	}

	return nil
}

// Mount attaches image at dir over a loop device the kernel frees with the mount. It is safe to call twice.
func Mount(image, dir string) error {
	mounted, err := Mounted(image, dir)
	if err != nil {
		return err
	}
	if mounted {
		return nil
	}

	// noinit_itable: the kernel would otherwise zero every inode table in the background, a host block each.
	// discard: each extent the guest frees is punched out of the image when its transaction commits, so the host gets it back.
	cmd := exec.Command("mount", "-t", "ext4", "-o", "loop,noinit_itable,discard", image, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mount %s on %s: %w: %s", image, dir, err, out)
	}

	return nil
}

// Grow makes the image mounted at dir size bytes and grows its ext4 online; each step is idempotent, so a cut grow finishes on the next call.
func Grow(image, dir string, size int64) error {
	device, err := loopAt(image, dir)
	if err != nil {
		return err
	}

	info, err := os.Stat(image)
	if err != nil {
		return fmt.Errorf("stat %s: %w", image, err)
	}
	if info.Size() > size {
		return fmt.Errorf("%s is %d bytes and does not shrink to %d", image, info.Size(), size)
	}
	// Truncate up keeps the file sparse, so the grow costs the host nothing until the guest writes.
	if err := os.Truncate(image, size); err != nil {
		return fmt.Errorf("grow %s to %d bytes: %w", image, size, err)
	}

	if err := setCapacity(device); err != nil {
		return err
	}

	// With no size, resize2fs grows a mounted ext4 to fill its device.
	if out, err := exec.Command("resize2fs", device).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs %s: %w: %s", device, err, out)
	}

	return nil
}

// setCapacity makes the loop device read its file's new size, as losetup -c does.
func setCapacity(device string) error {
	f, err := os.Open(device)
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	defer f.Close()

	if err := unix.IoctlSetInt(int(f.Fd()), unix.LOOP_SET_CAPACITY, 0); err != nil {
		return fmt.Errorf("refresh the size of %s: %w", device, err)
	}

	return nil
}

// loopAt names the loop device that holds image at dir, and refuses a dir that holds nothing.
func loopAt(image, dir string) (string, error) {
	mounted, err := Mounted(image, dir)
	if err != nil {
		return "", err
	}
	if !mounted {
		return "", fmt.Errorf("%s is not mounted at %s", image, dir)
	}

	m, _, err := mountinfo.At(dir)
	if err != nil {
		return "", err
	}

	return m.Source, nil
}

// Trim gives the host back every block the ext4 at dir holds free, and turns discard on for a mount made without it. A dir that holds nothing is left alone.
func Trim(image, dir string) error {
	m, mounted, err := mountOf(image, dir)
	if err != nil || !mounted {
		return err
	}

	if !slices.Contains(strings.Split(m.SuperOptions, ","), "discard") {
		if out, err := exec.Command("mount", "-o", "remount,discard", dir).CombinedOutput(); err != nil {
			// A stop that unmounted dir since the check leaves nothing to trim.
			still, merr := Mounted(image, dir)
			if merr == nil && !still {
				return nil
			}

			return errors.Join(fmt.Errorf("turn on discard for %s: %w: %s", dir, err, out), merr)
		}
	}

	return trimFree(dir, m.Source)
}

// fitrim is FITRIM, _IOWR('X', 121, struct fstrim_range), which x/sys does not name.
const fitrim = 0xc0185879

// fstrimRange is struct fstrim_range: the whole filesystem, and every free extent however small.
type fstrimRange struct {
	start, length, minLength uint64
}

// trimFree asks the ext4 on device to discard its free blocks, which the loop device punches out of the image.
func trimFree(dir, device string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer f.Close()

	// A stop that unmounted dir since the check leaves the host's own directory open here, which is not this disk's to trim.
	on, err := onDevice(f, device)
	if err != nil || !on {
		return err
	}

	if err := fitrimIoctl(f.Fd()); err != nil {
		return fmt.Errorf("trim %s: %w", dir, err)
	}

	return nil
}

// fitrimIoctl is a var so a test can prove which directories reach FITRIM without root.
var fitrimIoctl = func(fd uintptr) error {
	r := fstrimRange{length: math.MaxUint64}
	// #nosec G103 -- FITRIM takes a pointer to struct fstrim_range, and x/sys has no wrapper for it.
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, fitrim, uintptr(unsafe.Pointer(&r))); errno != 0 {
		return errno
	}

	return nil
}

// onDevice reports whether the open file f lives on the block device at device.
func onDevice(f *os.File, device string) (bool, error) {
	var file, dev unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &file); err != nil {
		return false, fmt.Errorf("stat %s: %w", f.Name(), err)
	}
	if err := unix.Stat(device, &dev); err != nil {
		return false, fmt.Errorf("stat %s: %w", device, err)
	}

	return file.Dev == dev.Rdev, nil
}

// Unmount detaches dir. MNT_DETACH, because a file the guest left open must not make a stop fail.
func Unmount(image, dir string) error {
	mounted, err := Mounted(image, dir)
	if err != nil {
		return err
	}
	if !mounted {
		return nil
	}

	if err := syscall.Unmount(dir, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount %s: %w", dir, err)
	}

	return nil
}

// Mounted asks the kernel whether dir holds image, and refuses a mount at dir that is something else.
func Mounted(image, dir string) (bool, error) {
	_, mounted, err := mountOf(image, dir)

	return mounted, err
}

// mountOf is Mounted with the mount it found.
func mountOf(image, dir string) (mountinfo.Mount, bool, error) {
	m, found, err := mountinfo.At(dir)
	if err != nil || !found {
		return mountinfo.Mount{}, false, err
	}

	backing, err := backingFile(m.Source)
	if err != nil {
		return mountinfo.Mount{}, false, err
	}
	if m.FSType != "ext4" || backing != image {
		return mountinfo.Mount{}, false, fmt.Errorf("%s already holds a %s mount of %s that is not %s", dir, m.FSType, m.Source, image)
	}

	return m, true, nil
}

// backingFile is the file behind a loop device, which is how the kernel names the image a mount came from.
func backingFile(source string) (string, error) {
	if !strings.HasPrefix(source, "/dev/loop") {
		return "", nil
	}

	path := filepath.Join("/sys/block", filepath.Base(source), "loop", "backing_file")
	blob, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	// An image removed under its mount is reported with a suffix, and is still the image.
	return strings.TrimSuffix(strings.TrimSpace(string(blob)), " (deleted)"), nil
}
