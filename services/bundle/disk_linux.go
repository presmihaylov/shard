//go:build linux

package bundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/diskimage"
)

// Provision makes the disk if none exists, sized to the bound, and mounts it, so Build and Fork write the layers into it.
func (b Bundle) Provision(r models.Resources) error {
	if err := os.MkdirAll(b.Disk, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", b.Disk, err)
	}

	if err := diskimage.Create(b.Image, DiskBytes(r)); err != nil {
		return err
	}

	return b.MountDisk()
}

// MountDisk mounts the disk alone, which a snapshot needs of its stopped source to copy the layers off.
func (b Bundle) MountDisk() error {
	if _, err := os.Stat(b.Image); err != nil {
		return fmt.Errorf("the sandbox has no disk: %w", err)
	}

	return diskimage.Mount(b.Image, b.Disk)
}

// UnmountDisk detaches the disk. The overlay stacks on it, so the overlay goes first.
func (b Bundle) UnmountDisk() error {
	return diskimage.Unmount(b.Image, b.Disk)
}

// KeepDisk mounts a stopped sandbox's disk and leaves it up until the next start or remove, so the logs on it read; a bundle never provisioned has none.
func (b Bundle) KeepDisk() error {
	defer b.lockDisk()()

	if _, err := os.Stat(b.Image); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return b.MountDisk()
}

// TrimDisk gives the host back what the guest freed on a mounted disk; a stopped sandbox's disk waits for its next start.
func (b Bundle) TrimDisk() error {
	// A snapshot can hold the disk for a whole copy, so a busy disk waits for the next pass and never holds up the others.
	release, ok := b.tryLockDisk()
	if !ok {
		return nil
	}
	defer release()

	if _, err := os.Stat(b.Image); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return diskimage.Trim(b.Image, b.Disk)
}

// withDisk runs fn over a mounted disk and leaves it as found; a bundle never provisioned, as a unit test's, keeps its layers on the host.
func (b Bundle) withDisk(fn func() error) error {
	defer b.lockDisk()()

	if _, err := os.Stat(b.Image); errors.Is(err, fs.ErrNotExist) {
		return fn()
	}

	mounted, err := diskimage.Mounted(b.Image, b.Disk)
	if err != nil {
		return err
	}
	if mounted {
		return fn()
	}

	if err := b.MountDisk(); err != nil {
		return err
	}

	return errors.Join(fn(), b.UnmountDisk())
}

// growDisk grows the disk and its ext4 to the bound of r, mounting it when it is down; like a create it takes no free-space admission, as only the VM substrates admit a disk.
func (b Bundle) growDisk(r models.Resources) error {
	if _, err := os.Stat(b.Image); err != nil {
		return fmt.Errorf("the sandbox has no disk to grow: %w", err)
	}

	return b.withDisk(func() error { return diskimage.Grow(b.Image, b.Disk, DiskBytes(r)) })
}
