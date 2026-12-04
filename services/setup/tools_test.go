package setup

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSupportedPlatform(t *testing.T) {
	cases := []struct {
		os, arch string
		ok       bool
	}{
		{"linux", "amd64", true},
		{"linux", "arm64", true},
		{"darwin", "arm64", true},
		{"darwin", "amd64", false},
		{"linux", "riscv64", false},
		{"windows", "amd64", false},
	}
	for _, c := range cases {
		f := supportedPlatform(t.Context(), Host{OS: c.os, Arch: c.arch}, Local{})
		if (f == nil) != c.ok {
			t.Errorf("%s/%s: finding %v, want supported %v", c.os, c.arch, f, c.ok)
		}
	}
}

// Each pin names its arch the way its upstream spells it, and the files it installs come from that arch's archive.
func TestEveryLinuxArchHasItsOwnPins(t *testing.T) {
	cases := []struct {
		provider string
		arch     string
		url      string
		files    []string
	}{
		{GVisor, "amd64", "/x86_64/gvisor.tar.zstd", []string{"runsc", "gvisor-bin/gvisor_sentry"}},
		{GVisor, "arm64", "/aarch64/gvisor.tar.zstd", []string{"runsc", "gvisor-bin/gvisor_sentry"}},
		{Firecracker, "amd64", "/firecracker-v1.17.0-x86_64.tgz", []string{"release-v1.17.0-x86_64/firecracker-v1.17.0-x86_64", "release-v1.17.0-x86_64/jailer-v1.17.0-x86_64"}},
		{Firecracker, "arm64", "/firecracker-v1.17.0-aarch64.tgz", []string{"release-v1.17.0-aarch64/firecracker-v1.17.0-aarch64", "release-v1.17.0-aarch64/jailer-v1.17.0-aarch64"}},
		{Sysbox, "amd64", "/sysbox-ce_0.7.1.linux_amd64.deb", nil},
		{Sysbox, "arm64", "/sysbox-ce_0.7.1.linux_arm64.deb", nil},
	}
	for _, c := range cases {
		h := Host{Root: t.TempDir(), OS: "linux", Arch: c.arch}
		m := missingTools(h, c.provider)
		if len(m.manual) > 0 || len(m.downloads) != 1 {
			t.Fatalf("%s on %s: downloads %v, manual %v", c.provider, c.arch, m.downloads, m.manual)
		}
		d := m.downloads[0]
		if !strings.HasSuffix(d.URL, c.url) {
			t.Errorf("%s on %s downloads %s, want one ending %s", c.provider, c.arch, d.URL, c.url)
		}
		if sum, err := hex.DecodeString(d.SHA256); err != nil || len(sum) != 32 {
			t.Errorf("%s on %s pins sha256 %q", c.provider, c.arch, d.SHA256)
		}
		assertArchiveFiles(t, d, c.files)
	}
	if gvisorRelease["amd64"].SHA256 == gvisorRelease["arm64"].SHA256 {
		t.Fatal("the two gVisor pins share one sha256")
	}
}

func assertArchiveFiles(t *testing.T, d *download, files []string) {
	t.Helper()
	for _, f := range files {
		if _, ok := d.Files[f]; !ok {
			t.Errorf("%s installs %v, without %s", d.URL, d.Files, f)
		}
	}
}

func TestAnArchWithNoPinCannotInstallItsTool(t *testing.T) {
	m := missingTools(Host{Root: t.TempDir(), OS: "linux", Arch: "riscv64"}, GVisor)
	if len(m.downloads) != 0 || !slices.Equal(m.manual, []string{"runsc"}) {
		t.Fatalf("downloads %v, manual %v", m.downloads, m.manual)
	}
}

func TestLocalSetsUpGVisorOnLinuxArm64(t *testing.T) {
	l := newLocalHost(t)
	l.arch = "arm64"
	l.env["SUDO_USER"] = "u"
	l.pinGVisor()
	ui := newLocalUI("true", true, GVisor)

	if err := (&Setup{Host: l.host(), UI: ui}).local(t.Context(), stay); err != nil {
		t.Fatalf("local = %v; printed %q", err, ui.printed)
	}

	finished(t, ui.lists[0])
	finished(t, ui.lists[1])
	if !l.exists("/usr/local/bin/runsc") {
		t.Fatal("runsc is not installed")
	}
	got, err := os.ReadFile(filepath.Join(l.root, initBinary))
	if err != nil || string(got) != "shard-init arm64 v0.1.0" {
		t.Fatalf("shard-init is %q, %v; want the arm64 asset", got, err)
	}
}
