//go:build !linux

package conntrack

import (
	"context"
	"net/netip"
)

// DeleteFrom has no kernel table to delete from off Linux.
func DeleteFrom(context.Context, []netip.Addr) error { return ErrNotLinux }
