//go:build linux

package hostinfo

import (
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// Read reports this host's kernel release and its CPU.
func Read() (Host, error) {
	var name unix.Utsname
	if err := unix.Uname(&name); err != nil {
		return Host{}, fmt.Errorf("read the kernel release: %w", err)
	}
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return Host{}, fmt.Errorf("read the host CPU: %w", err)
	}
	defer f.Close()
	cpu, flags, err := parseCPUInfo(f)
	if err != nil {
		return Host{}, err
	}

	return Host{Kernel: unix.ByteSliceToString(name.Release[:]), Arch: runtime.GOARCH, CPU: cpu, Flags: flags}, nil
}
