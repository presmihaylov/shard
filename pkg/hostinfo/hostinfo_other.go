//go:build !linux && !darwin

package hostinfo

import (
	"fmt"
	"runtime"
)

func Read() (Host, error) {
	return Host{}, fmt.Errorf("read the host: %s is not supported", runtime.GOOS)
}
