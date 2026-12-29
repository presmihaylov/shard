package bundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// tiedXattrs are the overlayfs marks that make an upper file lean on the image below it, by the module parameter that turns each on.
var tiedXattrs = map[string]string{
	"redirect_dir": "trusted.overlay.redirect",
	"metacopy":     "trusted.overlay.metacopy",
}

// refuseTied refuses kept paths that hold only part of a file or a renamed folder, the rest being in the old image.
func refuseTied(upper string, moved []string) error {
	for param, xattr := range tiedXattrs {
		on, err := os.ReadFile(filepath.Join("/sys/module/overlay/parameters", param))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read the overlay parameter %s: %w", param, err)
		}
		// The walk costs a pass over every kept file, and a kernel with the feature off never leaves the mark.
		if !strings.HasPrefix(string(on), "Y") {
			continue
		}
		for _, rel := range moved {
			if err := refuseMarked(upper, rel, xattr); err != nil {
				return err
			}
		}
	}

	return nil
}

func refuseMarked(upper, rel, xattr string) error {
	return filepath.WalkDir(filepath.Join(upper, rel), func(name string, entry fs.DirEntry, err error) error {
		// A running sandbox deletes files under the walk.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return nil
		}
		value, err := readXattr(name, xattr)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if value == nil {
			return nil
		}

		return refused("/%s still leans on the old image (%s), so it cannot be kept; copy it to a new folder and keep that", strings.TrimPrefix(name, upper+"/"), xattr)
	})
}

// clearOpaque drops the opaque mark off the directory's own handle, as opaqueDir reads it.
func clearOpaque(layer *os.Root, rel string) error {
	// The kernel refuses the removal to a caller that is not root, mark or no mark.
	marked, err := opaqueDir(layer, rel)
	if err != nil || !marked {
		return err
	}

	dir, err := layer.OpenFile(rel, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	err = unix.Fremovexattr(int(dir.Fd()), opaqueXattr)
	if err != nil {
		err = fmt.Errorf("drop %s of %s: %w", opaqueXattr, filepath.Join(layer.Name(), rel), err)
	}

	return errors.Join(err, dir.Close())
}

// syncDisk puts every rename and write so far on the disk that holds dir.
func syncDisk(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	if err := unix.Syncfs(int(handle.Fd())); err != nil {
		return errors.Join(fmt.Errorf("sync the disk of %s: %w", dir, err), handle.Close())
	}

	return handle.Close()
}
