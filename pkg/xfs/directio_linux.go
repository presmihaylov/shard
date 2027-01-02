//go:build linux

package xfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/presmihaylov/shard/pkg/mountinfo"
)

// DirectIO has the loop device under point read and write image past the host's page cache; a point that is not that loop mount is left alone.
func DirectIO(image, point string) error {
	m, found, err := mountinfo.At(point)
	if err != nil || !found || !strings.HasPrefix(m.Source, "/dev/loop") {
		return err
	}
	// An operator may have loop-mounted another image here, and its settings are theirs.
	backing, err := loopAttr(m.Source, "backing_file")
	if err != nil || backing != image {
		return err
	}
	// Turning it on flushes the device and freezes its queue, so a daemon restart skips that when it is on.
	if on, err := loopAttr(m.Source, "dio"); err != nil || on == "1" {
		return err
	}

	f, err := os.OpenFile(m.Source, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", m.Source, err)
	}
	defer f.Close()
	if err := unix.IoctlSetInt(int(f.Fd()), unix.LOOP_SET_DIRECT_IO, 1); err != nil {
		return fmt.Errorf("turn on direct io for %s, which holds %s: %w", m.Source, image, err)
	}

	return nil
}

// loopAttr reads one value the kernel keeps about a bound loop device.
func loopAttr(device, name string) (string, error) {
	path := filepath.Join("/sys/block", filepath.Base(device), "loop", name)
	blob, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	return strings.TrimSpace(string(blob)), nil
}
