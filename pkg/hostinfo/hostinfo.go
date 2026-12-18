// Package hostinfo reads what a saved VM's restore leans on that the host holds and the checkpoint does not: the kernel, the OS and the CPU.
package hostinfo

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Host is the kernel, the OS and the CPU this process runs on, each in the host's own words.
type Host struct {
	// Kernel is the kernel release, as uname -r prints it.
	Kernel string
	// OS is the macOS version and build; Linux leaves it empty.
	OS   string
	Arch string
	// CPU is the model the kernel reports, and Flags the features it reports for it, sorted.
	CPU   string
	Flags []string
}

// parseCPUInfo reads the model and the features of the first processor in /proc/cpuinfo, which x86 and arm64 kernels word each their own way.
func parseCPUInfo(r io.Reader) (string, []string, error) {
	fields := map[string]string{}
	scanner := bufio.NewScanner(r)
	// The flags line of a recent x86 is a few KiB, so the cap is only a bound on a kernel that adds many more.
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		// A blank line ends the first processor, and the kernel reports the same model for every other one.
		if strings.TrimSpace(line) == "" && len(fields) > 0 {
			break
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		if _, seen := fields[key]; !seen {
			fields[key] = strings.TrimSpace(value)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", nil, fmt.Errorf("read /proc/cpuinfo: %w", err)
	}

	model := fields["model name"]
	if model == "" && fields["CPU implementer"] != "" {
		model = fmt.Sprintf("implementer %s part %s", fields["CPU implementer"], fields["CPU part"])
	}
	if model == "" {
		return "", nil, errors.New("read /proc/cpuinfo: the first processor has no model name and no CPU implementer")
	}
	flags := strings.Fields(fields["flags"])
	if len(flags) == 0 {
		flags = strings.Fields(fields["Features"])
	}
	slices.Sort(flags)

	return model, slices.Compact(flags), nil
}
