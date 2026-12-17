package hostinfo

import (
	"slices"
	"strings"
	"testing"
)

const x86CPUInfo = `processor	: 0
vendor_id	: GenuineExample
model name	: Example 7000 32-Core Processor
flags		: sse2 fpu avx2 fpu

processor	: 1
vendor_id	: GenuineExample
model name	: Example 7000 32-Core Processor
flags		: sse2 fpu avx2 extra
`

const arm64CPUInfo = `processor	: 0
BogoMIPS	: 50.00
Features	: fp asimd aes
CPU implementer	: 0x41
CPU architecture: 8
CPU variant	: 0x3
CPU part	: 0xd0c
CPU revision	: 1
`

func TestParseCPUInfoReadsTheFirstProcessorOfAnX86(t *testing.T) {
	cpu, flags, err := parseCPUInfo(strings.NewReader(x86CPUInfo))
	if err != nil {
		t.Fatalf("parseCPUInfo: %v", err)
	}
	if cpu != "Example 7000 32-Core Processor" {
		t.Errorf("cpu = %q, want the model name", cpu)
	}
	if want := []string{"avx2", "fpu", "sse2"}; !slices.Equal(flags, want) {
		t.Errorf("flags = %v, want the first processor's, sorted and once each: %v", flags, want)
	}
}

func TestParseCPUInfoNamesAnArm64ByItsImplementerAndPart(t *testing.T) {
	cpu, flags, err := parseCPUInfo(strings.NewReader(arm64CPUInfo))
	if err != nil {
		t.Fatalf("parseCPUInfo: %v", err)
	}
	if cpu != "implementer 0x41 part 0xd0c" {
		t.Errorf("cpu = %q, want the implementer and the part", cpu)
	}
	if want := []string{"aes", "asimd", "fp"}; !slices.Equal(flags, want) {
		t.Errorf("flags = %v, want the Features line sorted: %v", flags, want)
	}
}

func TestParseCPUInfoRefusesAProcessorWithNoModel(t *testing.T) {
	if _, _, err := parseCPUInfo(strings.NewReader("processor\t: 0\nflags\t: fpu\n")); err == nil {
		t.Fatal("parseCPUInfo took a processor with no model")
	}
}

func TestReadReportsThisHost(t *testing.T) {
	host, err := Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if host.Kernel == "" || host.Arch == "" || host.CPU == "" {
		t.Errorf("Read = %+v, want a kernel, an arch and a CPU", host)
	}
}
