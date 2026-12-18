//go:build darwin

package hostinfo

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/unix"
)

// Read reports this Mac's kernel release, its macOS version and build, and its CPU, for which Apple silicon reports no feature flags.
func Read() (Host, error) {
	values := map[string]string{}
	for _, name := range []string{"kern.osrelease", "kern.osproductversion", "kern.osversion", "machdep.cpu.brand_string"} {
		value, err := unix.Sysctl(name)
		if err != nil {
			return Host{}, fmt.Errorf("read the host: sysctl %s: %w", name, err)
		}
		values[name] = value
	}

	return Host{
		Kernel: values["kern.osrelease"],
		OS:     fmt.Sprintf("macOS %s (%s)", values["kern.osproductversion"], values["kern.osversion"]),
		Arch:   runtime.GOARCH,
		CPU:    values["machdep.cpu.brand_string"],
	}, nil
}
