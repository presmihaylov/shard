package setup

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/presmihaylov/shard/pkg/runsc"
)

// oldRunsc says why the runsc the daemon would run is too old for it: one without --allow-suid refuses every call, stop included.
func oldRunsc(ctx context.Context, h Host) (string, bool) {
	binary, ok := lookPath(h, "runsc")
	if !ok {
		return "", false
	}
	if out, err := h.Run(ctx, rooted(h, binary), "--allow-suid", "--version"); err != nil {
		return binary + " does not take --allow-suid" + outputTail(out) + ", so it predates runsc " + runsc.AllowSUIDRelease + ".", true
	}

	return "", false
}

// sysboxFixed is the first Sysbox release whose volume sync cannot reach host files (CVE-2026-138002).
const sysboxFixed = "0.7.2"

// sysboxWayOut ends the refusals a later setup run can clear, since it installs Sysbox wherever there is none.
const sysboxWayOut = "Upgrade it to Sysbox " + sysboxFixed + " or newer, or remove the sysbox-ce package so setup installs one."

var sysboxVersionLine = regexp.MustCompile(`(?m)^\s*version:\s*(\S+)`)

// oldSysbox says why the sysbox-runc already on this host is unsafe to keep, since setup installs Sysbox only where none is.
func oldSysbox(ctx context.Context, h Host) (string, bool) {
	binary, ok := lookPath(h, "sysbox-runc")
	if !ok {
		return "", false
	}
	out, err := h.Run(ctx, rooted(h, binary), "--version")
	m := sysboxVersionLine.FindSubmatch(out)
	if err != nil || m == nil {
		return "Setup could not read the version of " + binary + outputTail(out) + ".", true
	}
	installed, ok := stableVersion("v" + string(m[1]))
	fixed, _ := stableVersion("v" + sysboxFixed)
	if !ok || newer(fixed, installed) {
		return binary + " is Sysbox " + string(m[1]) + ", and shard needs " + sysboxFixed + " or newer, which fixes a sandbox escape to the host (CVE-2026-138002).", true
	}

	return "", false
}

// tool is one program a provider's daemon runs, which setup finds where the root daemon looks or installs.
type tool struct {
	// Name is the command the daemon runs.
	Name string
	// Package is the apt package that gives it, and "" when a pinned download does or setup never installs it.
	Package string
	// Download is the pinned release that gives it.
	Download *download
}

// download is one pinned upstream release; setup checks its sha256 before it installs any file of it.
type download struct {
	// Title names it in a message, as the tool it gives.
	Title  string
	URL    string
	SHA256 string
	// Files maps an entry of the archive to the path it installs at; a .deb has none, apt installs it whole.
	Files map[string]string
}

func (d *download) deb() bool { return strings.HasSuffix(d.URL, ".deb") }

// The pins, one per GOARCH: bump each one with its sha256 from the release page, never by name alone.
var (
	gvisorRelease = map[string]*download{
		"amd64": gvisorDownload("x86_64", "e4423520273a343a3ad51b3147036999553facaec9a06fdf1039282d868b6496"),
		"arm64": gvisorDownload("aarch64", "10e4a3cc4433f6b9877cb3753d9ef696929f0a6dc4060ee04d3fb8dbf1471b09"),
	}
	firecrackerRelease = map[string]*download{
		"amd64": firecrackerDownload("x86_64", "06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558"),
		"arm64": firecrackerDownload("aarch64", "e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256"),
	}
	sysboxRelease = map[string]*download{
		"amd64": sysboxDownload("amd64", "50cde0e1124c2f028792ca66ab6b3949730ec38768dca1ef93d669802275ddd9"),
		"arm64": sysboxDownload("arm64", "b565c1ae4fbd4df4892e771edf121e4308db5b4699402b45768d00cda52ea2e9"),
	}
)

func gvisorDownload(arch, sha256 string) *download {
	return &download{
		Title:  "runsc",
		URL:    "https://storage.googleapis.com/gvisor/releases/release/20261222.0/" + arch + "/gvisor.tar.zstd",
		SHA256: sha256,
		// runsc execs its sidecars from gvisor-bin beside itself, so they move together; the containerd shim is for containerd only.
		Files: map[string]string{
			"runsc":                              "/usr/local/bin/runsc",
			"gvisor-bin/checkpointgofer":         "/usr/local/bin/gvisor-bin/checkpointgofer",
			"gvisor-bin/gvisor-proc-umounter":    "/usr/local/bin/gvisor-bin/gvisor-proc-umounter",
			"gvisor-bin/gvisor-sentry-prewarmer": "/usr/local/bin/gvisor-bin/gvisor-sentry-prewarmer",
			"gvisor-bin/gvisor_sentry":           "/usr/local/bin/gvisor-bin/gvisor_sentry",
			"gvisor-bin/runsc-fd-parking":        "/usr/local/bin/gvisor-bin/runsc-fd-parking",
			"gvisor-bin/runsc-metric-server":     "/usr/local/bin/gvisor-bin/runsc-metric-server",
			"gvisor-bin/runsc-netgofer":          "/usr/local/bin/gvisor-bin/runsc-netgofer",
		},
	}
}

func firecrackerDownload(arch, sha256 string) *download {
	dir := "release-v1.17.0-" + arch + "/"
	return &download{
		Title:  "firecracker",
		URL:    "https://github.com/firecracker-microvm/firecracker/releases/download/v1.17.0/firecracker-v1.17.0-" + arch + ".tgz",
		SHA256: sha256,
		Files: map[string]string{
			dir + "firecracker-v1.17.0-" + arch: "/usr/local/bin/firecracker",
			dir + "jailer-v1.17.0-" + arch:      "/usr/local/bin/jailer",
		},
	}
}

func sysboxDownload(arch, sha256 string) *download {
	return &download{
		Title:  "sysbox",
		URL:    "https://github.com/nestybox/sysbox/releases/download/v" + sysboxFixed + "/sysbox-ce_" + sysboxFixed + ".linux_" + arch + ".deb",
		SHA256: sha256,
	}
}

// linuxTools are what every Linux provider runs: the sandbox network, its policy and the sandbox disks.
var linuxTools = []tool{
	{Name: "ip", Package: "iproute2"},
	{Name: "nft", Package: "nftables"},
	{Name: "mkfs.ext4", Package: "e2fsprogs"},
}

// providerTools are what the daemon of each provider runs beyond linuxTools, with the pins of arch.
func providerTools(arch string) map[string][]tool {
	return map[string][]tool{
		Firecracker: {
			{Name: "firecracker", Download: firecrackerRelease[arch]},
			{Name: "jailer", Download: firecrackerRelease[arch]},
			{Name: "mkfs.erofs", Package: "erofs-utils"},
			{Name: "mkfs.xfs", Package: "xfsprogs"},
		},
		GVisor: {{Name: "runsc", Download: gvisorRelease[arch]}},
		Sysbox: {{Name: "sysbox-runc", Download: sysboxRelease[arch]}},
		Runc:   {{Name: "runc", Package: "runc"}},
		// codesign signs the VM shim on first use, and it ships with macOS.
		VZ: {{Name: "codesign"}},
	}
}

// apparmorTool loads the profile runc confines a sandbox with, on a kernel that enforces AppArmor.
var apparmorTool = tool{Name: "apparmor_parser", Package: "apparmor"}

// toolsFor are the tools the daemon of provider runs on this host.
func toolsFor(h Host, provider string) []tool {
	var tools []tool
	if provider != VZ {
		tools = append(tools, linuxTools...)
	}
	tools = append(tools, providerTools(h.Arch)[provider]...)
	if provider == Runc && apparmorEnabled(h) {
		tools = append(tools, apparmorTool)
	}

	return tools
}

func apparmorEnabled(h Host) bool {
	enabled, err := os.ReadFile(filepath.Join(h.Root, "sys", "module", "apparmor", "parameters", "enabled"))

	return err == nil && strings.HasPrefix(string(enabled), "Y")
}

// missing is what setup has to install for a provider: the absent tools, the packages and the downloads that give them.
type missing struct {
	tools     []tool
	packages  []string
	downloads []*download
	// manual are absent tools setup cannot install.
	manual []string
}

func missingTools(h Host, provider string) missing {
	var m missing
	for _, t := range toolsFor(h, provider) {
		if _, ok := lookPath(h, t.Name); ok {
			continue
		}
		m.tools = append(m.tools, t)
		switch {
		case t.Download != nil:
			if !slices.Contains(m.downloads, t.Download) {
				m.downloads = append(m.downloads, t.Download)
			}
		case t.Package != "":
			m.packages = append(m.packages, t.Package)
		default:
			m.manual = append(m.manual, t.Name)
		}
	}

	return m
}

func (m missing) names() []string {
	names := make([]string, 0, len(m.tools))
	for _, t := range m.tools {
		names = append(names, t.Name)
	}

	return names
}

// apt is whether installing m runs apt-get: a package, or a .deb it resolves the dependencies of.
func (m missing) apt() bool {
	if len(m.packages) > 0 {
		return true
	}

	return slices.ContainsFunc(m.downloads, (*download).deb)
}
