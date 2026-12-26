//go:build !linux

package hangup

import (
	"context"
	"errors"
	"time"
)

// End is Linux only, since it reads /proc.
func End(context.Context, int, func() error, time.Duration) (bool, error) {
	return false, errors.New("a command is hung up through /proc, on Linux only")
}

// Behind is Linux only, since it reads /proc.
func Behind(int, []string) (int, error) {
	return 0, errors.New("a command is hung up through /proc, on Linux only")
}
