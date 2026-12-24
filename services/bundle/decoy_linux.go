//go:build linux

package bundle

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/presmihaylov/shard/pkg/mountinfo"
)

// decoySource names the tmpfs shard lays over a writable layer, so only ours is ever taken down.
const decoySource = "shard-decoy"

// WithLayerHidden runs fn with an empty tmpfs over Upper, rooted at the namespace's first id as a chowned layer is, so
// a chown of the layer by its path, such as sysbox-mgr's on unregister, lands on the tmpfs and never moves the layer.
func (b Bundle) WithLayerHidden(fn func() error) error {
	if err := b.dropDecoy(); err != nil {
		return err
	}
	if err := syscall.Mount(decoySource, b.Upper, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "mode=0700,size=64k"); err != nil {
		return fmt.Errorf("hide the writable layer %s: %w", b.Upper, err)
	}

	err := os.Lchown(b.Upper, int(b.Userns.HostID), int(b.Userns.HostID))
	if err == nil {
		err = fn()
	}

	return errors.Join(err, b.dropDecoy())
}

// dropDecoy takes down a tmpfs WithLayerHidden left over the layer, which only a daemon killed inside it does.
func (b Bundle) dropDecoy() error {
	m, found, err := mountinfo.At(b.Upper)
	if err != nil || !found {
		return err
	}
	if m.FSType != "tmpfs" || m.Source != decoySource {
		return fmt.Errorf("%s holds a %s mount that is not shard's", b.Upper, m.FSType)
	}
	if err := syscall.Unmount(b.Upper, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("uncover the writable layer %s: %w", b.Upper, err)
	}

	return nil
}
