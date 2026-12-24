package setup

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/pkg/vzshim"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/kernel"
)

// fakeHost runs file commands for real under a temp root and answers the service managers from canned output.
type fakeHost struct {
	t        *testing.T
	root     string
	calls    []string
	isActive string
	launchd  string
	// launchdErr makes launchctl print fail with launchd as its output.
	launchdErr bool
	// starting is how many state reads still find the daemon coming up.
	starting int
	// rebuilt are the files daemon status writes, as a provider build does.
	rebuilt []string
	// listeners is what ss prints for the proxy ports, and tables what nft list tables prints.
	listeners string
	tables    string
	// rules is what iptables -S prints, and zones and policies what firewalld lists.
	rules    string
	zones    string
	policies string
	// foreign holds the --zone= and --policy= flags whose description is not shard's marker.
	foreign []string
	// asRoot is root itself, with no person who started setup through sudo.
	asRoot bool
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	servedByServe(t)
	return &fakeHost{t: t, root: t.TempDir(), isActive: "active"}
}

// host runs as root for a person who started setup with sudo, so privileged runs each command as it is.
func (f *fakeHost) host(rs *releaseServer) Host {
	h := Host{Root: f.root, OS: "linux", Arch: "amd64", Executable: filepath.Join(f.root, "/home/u/.local/bin/shard"), Version: "v0.1.0", Env: f.env, Run: f.run}
	if rs != nil {
		h.Releases, h.Downloads, h.HTTP = rs.URL+"/releases", rs.URL+"/download", rs.Client()
	}

	return h
}

func (f *fakeHost) env(name string) string {
	if name == "HOME" {
		return filepath.Join(f.root, "/home/u")
	}
	if name == "SUDO_USER" && !f.asRoot {
		return "u"
	}

	return ""
}

func (f *fakeHost) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))

	switch name {
	case shardBinary:
		if slices.Equal(args, []string{"--version"}) {
			return []byte("client v0.0.9\n"), nil
		}
		for _, p := range f.rebuilt {
			f.write(f.t, p, "rebuilt")
		}
		return nil, nil
	case "systemctl":
		if args[0] != "is-active" {
			return nil, nil
		}
		if f.starting > 0 {
			f.starting--
			return []byte("activating\n"), errors.New("exit status 3")
		}
		if f.isActive == "active" {
			return []byte("active\n"), nil
		}
		return []byte(f.isActive + "\n"), errors.New("exit status 3")
	case "launchctl":
		if args[0] == "print" && f.launchdErr {
			return []byte(f.launchd), errors.New("exit status 113")
		}
		if args[0] == "print" && f.starting > 0 {
			f.starting--
			return []byte("state = spawn scheduled\n"), nil
		}
		return []byte(f.launchd), nil
	case "systemd-analyze":
		return nil, nil
	case "id":
		return []byte(serveUID + "\n"), nil
	case "ss":
		return []byte(f.listeners), nil
	case "nft":
		if args[0] == "list" {
			return []byte(f.tables), nil
		}
		return nil, nil
	case "ip":
		return nil, nil
	case "iptables":
		if slices.Contains(args, "-S") {
			return []byte(f.rules), nil
		}
		return nil, nil
	case "firewall-cmd":
		switch {
		case slices.Contains(args, "--version"):
			return []byte("1.3.4\n"), nil
		case slices.Contains(args, "--get-policies"):
			return []byte(f.policies), nil
		case slices.Contains(args, "--get-zones"):
			return []byte(f.zones), nil
		case slices.Contains(args, "--get-description") && slices.ContainsFunc(f.foreign, func(flag string) bool { return slices.Contains(args, flag) }):
			return []byte("the admin's own\n"), nil
		case slices.Contains(args, "--get-description"):
			return []byte(hostMarker + "\n"), nil
		}
		return nil, nil
	case "install":
		// A test cannot chown to root, so the owner flags go and the mode and copy stay.
		return exec.CommandContext(ctx, name, withoutOwner(args)...).CombinedOutput()
	case "mkdir", "mv", "rm", "rmdir", "find", "sh":
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}
	if filepath.IsAbs(name) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}
	f.t.Errorf("unexpected command %s %v", name, args)

	return nil, errors.New("unexpected command")
}

func (f *fakeHost) called(prefix string) bool {
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func (f *fakeHost) write(t *testing.T, path, body string) {
	t.Helper()
	full := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(full, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func (f *fakeHost) read(t *testing.T, path string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, path))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data), true
}

// installed writes the files of a setup install, the manifest that names them, the provider's tools and the shard the user runs.
func (f *fakeHost) installed(t *testing.T, m Manifest) {
	t.Helper()
	f.write(t, "/home/u/.local/bin/shard", "old cli")
	for _, o := range m.Files {
		if o.Kind != KindData {
			f.write(t, o.Path, "old "+filepath.Base(o.Path))
		}
	}
	for _, tl := range toolsFor(f.host(nil), m.Provider) {
		if _, ok := lookPath(f.host(nil), tl.Name); ok {
			continue
		}
		script := "#!/bin/sh\n"
		if tl.Name == "sysbox-runc" {
			script = sysboxScript(sysboxFixed)
		}
		f.write(t, "/usr/bin/"+tl.Name, script)
	}
	if err := saveManifest(t.Context(), f.host(nil), m); err != nil {
		t.Fatalf("save manifest: %v", err)
	}
	f.calls = nil
}

func linuxInstall(version string) Manifest {
	return Manifest{Version: version, Provider: "gvisor", StartAtBoot: true, Files: []Owned{
		{Path: "/usr/sbin/nft", Kind: KindTool, Package: "nftables"},
		{Path: "/usr/local/bin/shard", Kind: KindBinary},
		{Path: "/usr/local/bin/shard-init", Kind: KindBinary},
		{Path: "/etc/systemd/system/shard.service", Kind: KindService},
		{Path: shutdownUnit, Kind: KindService},
		{Path: "/etc/shard/serve.env", Kind: KindConfig},
	}}
}

// preShutdownInstall is an installation from before the shutdown unit, which an upgrade or a repair adds.
func preShutdownInstall(version string) Manifest {
	m := linuxInstall(version)
	m.Files = slices.DeleteFunc(m.Files, func(o Owned) bool { return o.Path == shutdownUnit })

	return m
}

// watchUI records the default of each Confirm and calls onPrint before it keeps a printed line.
type watchUI struct {
	*fakeUI
	defaults []bool
	onPrint  func(lines []string)
}

func (u *watchUI) Confirm(ctx context.Context, q Question, text string, yes bool) (bool, error) {
	u.defaults = append(u.defaults, yes)
	return u.fakeUI.Confirm(ctx, q, text, yes)
}

func (u *watchUI) Print(lines ...string) error {
	if u.onPrint != nil {
		u.onPrint(lines)
	}
	return u.fakeUI.Print(lines...)
}

func confirming(yes bool) *fakeUI {
	return &fakeUI{confirms: map[Question]bool{AskConfirm: yes}}
}

func said(t *testing.T, ui *fakeUI, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !slices.ContainsFunc(ui.printed, func(p string) bool { return strings.Contains(p, line) }) {
			t.Errorf("output %q lacks %q", ui.printed, line)
		}
	}
}

func TestDetect(t *testing.T) {
	t.Run("nothing installed", func(t *testing.T) {
		f := newFakeHost(t)
		f.write(t, "/var/lib/shard/images/index.json", "{}")

		_, ok, err := Detect(t.Context(), f.host(nil))
		if err != nil || ok {
			t.Fatalf("Detect = %v, %v; the data dir alone is no installation", ok, err)
		}
	})

	t.Run("setup install", func(t *testing.T) {
		f := newFakeHost(t)
		f.installed(t, linuxInstall("v0.1.0"))
		f.isActive = "failed"

		inst, ok, err := Detect(t.Context(), f.host(nil))
		if err != nil || !ok {
			t.Fatalf("Detect = %v, %v", ok, err)
		}
		if inst.Manifest == nil || inst.Manifest.Version != "v0.1.0" || inst.Service != ServiceInactive {
			t.Fatalf("Detect = %+v, want the manifest and an inactive service", inst)
		}
	})

	t.Run("manual startup asks no service manager", func(t *testing.T) {
		f := newFakeHost(t)
		m := linuxInstall("v0.1.0")
		m.StartAtBoot = false
		f.installed(t, m)

		inst, _, err := Detect(t.Context(), f.host(nil))
		if err != nil || inst.Service != ServiceNone || len(f.calls) != 0 {
			t.Fatalf("Detect = %+v, %v, calls %v", inst, err, f.calls)
		}
	})

	// The serve unit outlives an uninstall, and runs no daemon of its own (SHARD-774).
	t.Run("the serve unit alone", func(t *testing.T) {
		f := newFakeHost(t)
		f.write(t, serveUnit, "unit")

		_, ok, err := Detect(t.Context(), f.host(nil))
		if err != nil || ok {
			t.Fatalf("Detect = %v, %v; the serve unit alone is no installation", ok, err)
		}
	})

	t.Run("manual install", func(t *testing.T) {
		f := newFakeHost(t)
		f.write(t, "/usr/local/bin/shard", "bin")
		f.write(t, "/etc/systemd/system/shard.service", "unit")
		f.write(t, serveUnit, "unit")

		inst, ok, err := Detect(t.Context(), f.host(nil))
		if err != nil || !ok || inst.Manifest != nil {
			t.Fatalf("Detect = %+v, %v, %v", inst, ok, err)
		}
		want := []string{"/usr/local/bin/shard", "/etc/systemd/system/shard.service"}
		if !slices.Equal(inst.Manual, want) {
			t.Fatalf("Manual = %v, want %v", inst.Manual, want)
		}
	})
}

func TestServiceStateOnMac(t *testing.T) {
	cases := map[string]struct {
		out     string
		fails   bool
		want    ServiceState
		wantErr bool
	}{
		"running":   {out: "system/shard.daemon = {\n\tstate = running\n}", want: ServiceActive},
		"loaded":    {out: "system/shard.daemon = {\n\tstate = not running\n}", want: ServiceInactive},
		"not found": {out: "Could not find service \"shard.daemon\" in domain for system", fails: true, want: ServiceInactive},
		"other":     {out: "Operation not permitted", fails: true, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeHost(t)
			f.launchd, f.launchdErr = tc.out, tc.fails
			h := f.host(nil)
			h.OS = "darwin"

			got, err := serviceState(t.Context(), h, Manifest{StartAtBoot: true})
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("serviceState = %q, %v; want %q, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestExistingShowsTheSummaryAndExits(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	ui := &fakeUI{selects: map[Question]string{AskExisting: "exit"}}

	err := (&Setup{Host: f.host(nil), UI: ui}).existing(t.Context(), Installation{Manifest: &m, Service: ServiceActive})
	if err != nil {
		t.Fatalf("existing: %v", err)
	}
	want := []string{"This machine already has shard installed", "", "Version:  v0.1.0", "Provider: " + providerTitle("gvisor"), "Service:  Active", "HTTP API: Not set up", ""}
	if !slices.Equal(ui.printed, want) {
		t.Fatalf("summary = %q, want %q", ui.printed, want)
	}
	var names []string
	for _, o := range ui.options[AskExisting] {
		names = append(names, o.Name)
	}
	if !slices.Equal(names, []string{"repair", "upgrade", ExistingHTTPAPI, "uninstall", "exit"}) || !ui.options[AskExisting][0].Default {
		t.Fatalf("the menu offers %v, want repair (the default), upgrade, http-api, uninstall, exit", names)
	}
	if len(f.calls) != 0 {
		t.Fatalf("Exit ran %v", f.calls)
	}
}

func TestManualInstallChangesNothing(t *testing.T) {
	f := newFakeHost(t)
	f.write(t, "/usr/local/bin/shard", "bin")
	f.write(t, "/etc/systemd/system/shard.service", "[Service]\nKillMode=process\n")
	f.write(t, "/var/lib/shard/sandboxes/sb_1/sandbox.json", `{"id":"sb_1","provider":"gvisor"}`)
	h := f.host(nil)
	inst, _, err := Detect(t.Context(), h)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	ui := &fakeUI{}

	err = (&Setup{Host: h, UI: ui}).existing(t.Context(), inst)
	if stopped, ok := errors.AsType[*StoppedError](err); !ok || stopped.Step != "Existing shard installation" {
		t.Fatalf("existing = %v, want the refusal a script reads as exit 1 (SHARD-780)", err)
	}
	want := []string{"Manual installation detected.", "",
		"Installed:      shard v0.0.9",
		"Setup installs: shard v0.1.0", "",
		"Found:", "  /usr/local/bin/shard", "  /etc/systemd/system/shard.service", "",
		"Setup did not install these files, so it does not change or remove them.", "",
		"Inspect the installation:", "  sudo shard version", "  systemctl status shard", "",
		"In setup, choose gVisor, the provider your sandboxes use.",
		"Your sandboxes keep running: the service ends only the daemon, and the new daemon adopts them.", "",
		"To move it to setup, run:",
		"  sudo systemctl disable --now shard",
		"  sudo rm /etc/systemd/system/shard.service /usr/local/bin/shard",
		"  sudo systemctl daemon-reload",
		"  " + h.Executable + " setup", "",
		"To remove it instead, remove every sandbox first (sudo shard list --all), then run the lines above without the last.", "",
		"Your saved data in /var/lib/shard is not part of this."}
	if !slices.Equal(ui.printed, want) {
		t.Fatalf("output = %q, want %q", ui.printed, want)
	}
	if !slices.Equal(f.calls, []string{"/usr/local/bin/shard --version"}) || len(ui.asked) != 0 {
		t.Fatalf("a manual install ran %v and asked %v, want only the version read", f.calls, ui.asked)
	}
	if _, ok := f.read(t, "/usr/local/bin/shard"); !ok {
		t.Fatal("a manual install lost its binary")
	}
}

func TestManualInstallClaimsOnlyWhatItFound(t *testing.T) {
	const record = `{"id":"sb_1","provider":"gvisor"}`
	const keep = "Your sandboxes keep running"
	tests := []struct {
		name  string
		os    string
		files map[string]string
		// fromManual runs setup from the manual binary, which the route's rm removes.
		fromManual bool
		// locked makes the sandboxes unreadable, as they are to a user who is not root.
		locked bool
		want   []string
		never  []string
	}{
		{name: "unit without KillMode", os: "linux",
			files: map[string]string{systemdUnit: "[Service]\nExecStart=/usr/local/bin/shard daemon\n", "/var/lib/shard/sandboxes/sb_1/sandbox.json": record},
			want:  []string{"Your sandboxes stop with the daemon, because the service does not keep them (no KillMode=process)."},
			never: []string{keep}},
		{name: "a later KillMode wins", os: "linux",
			files: map[string]string{systemdUnit: "[Service]\nKillMode=process\nKillMode = control-group\n", "/var/lib/shard/sandboxes/sb_1/sandbox.json": record},
			want:  []string{"(no KillMode=process)"},
			never: []string{keep}},
		{name: "plist that abandons the group", os: "darwin",
			files: map[string]string{launchdPlist: "<dict>\n\t<key>AbandonProcessGroup</key>\n\t<true/>\n</dict>\n", "/var/lib/shard/sandboxes/sb_1/sandbox.json": `{"id":"sb_1","provider":"vz"}`},
			want:  []string{"  shard version", "sudo launchctl print " + launchdLabel, keep, "  sudo launchctl bootout " + launchdLabel, "(shard list --all)"},
			never: []string{"sudo shard", "systemctl"}},
		{name: "plist that keeps the group", os: "darwin",
			files: map[string]string{launchdPlist: "<dict></dict>\n", "/var/lib/shard/sandboxes/sb_1/sandbox.json": `{"id":"sb_1","provider":"vz"}`},
			want:  []string{"Your sandboxes stop with the daemon, because the service does not keep them (no AbandonProcessGroup)."},
			never: []string{keep}},
		{name: "no service", os: "linux",
			files: map[string]string{"/var/lib/shard/sandboxes/sb_1/sandbox.json": record},
			want:  []string{"Stop the daemon you started by hand first. Setup cannot tell whether your sandboxes outlive it."},
			never: []string{keep, "systemctl disable"}},
		{name: "no sandboxes", os: "linux",
			files: map[string]string{systemdUnit: "KillMode=process\n"},
			never: []string{"Your sandboxes", "In setup, choose"}},
		{name: "unreadable sandboxes", os: "linux", locked: true,
			files: map[string]string{systemdUnit: "KillMode=process\n", "/var/lib/shard/sandboxes/sb_1/sandbox.json": record},
			want:  []string{"In setup, choose the provider your sandboxes use: sudo shard daemon status names it.", keep}},
		{name: "the serve unit stays out of the route", os: "linux",
			files: map[string]string{systemdUnit: "KillMode=process\n", serveUnit: "unit"},
			want: []string{"  sudo rm /etc/systemd/system/shard.service /usr/local/bin/shard",
				"The shard serve unit remains at " + serveUnit + ", because setup did not install it.",
				"After you set up shard again, start it with: sudo systemctl start shard-serve"},
			never: []string{"  " + serveUnit}},
		{name: "setup runs from the manual binary", os: "linux", fromManual: true,
			files: map[string]string{systemdUnit: "KillMode=process\n"},
			want:  []string{"  sudo rm /etc/systemd/system/shard.service /usr/local/bin/shard", "  curl -fsSL https://useshards.com/install | sh"},
			never: []string{"bin/shard setup"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHost(t)
			f.write(t, shardBinary, "bin")
			for path, body := range tt.files {
				f.write(t, path, body)
			}
			if tt.locked {
				if os.Geteuid() == 0 {
					t.Skip("root reads a directory whatever its mode")
				}
				dir := filepath.Join(f.root, DataDir, "sandboxes")
				if err := os.Chmod(dir, 0); err != nil {
					t.Fatalf("lock: %v", err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(dir, 0o755); err != nil {
						t.Errorf("unlock: %v", err)
					}
				})
			}
			h := f.host(nil)
			h.OS = tt.os
			if tt.fromManual {
				h.Executable = filepath.Join(f.root, shardBinary)
			}
			inst, _, err := Detect(t.Context(), h)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			ui := &fakeUI{}

			if _, ok := errors.AsType[*StoppedError]((&Setup{Host: h, UI: ui}).manual(t.Context(), inst)); !ok {
				t.Fatal("manual did not stop")
			}
			said(t, ui, tt.want...)
			for _, line := range tt.never {
				if slices.ContainsFunc(ui.printed, func(p string) bool { return strings.Contains(p, line) }) {
					t.Errorf("output %q says %q", ui.printed, line)
				}
			}
		})
	}
}

func TestRepairFindsNothingToDo(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	ui := &fakeUI{}

	if err := (&Setup{Host: f.host(nil), UI: ui}).repair(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("repair: %v", err)
	}
	said(t, ui, "No problems found")
	if len(ui.asked) != 0 {
		t.Fatalf("repair asked %v", ui.asked)
	}
}

func TestRepairShowsTheProblemsBeforeItAsks(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	if err := os.Remove(filepath.Join(f.root, "/usr/local/bin/shard-init")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	ui := confirming(false)
	removal := "  Remove the saved connection to https://shard.example.com."

	err := (&Setup{Host: f.host(nil), UI: ui}).repair(t.Context(), m, ServiceInactive, removal)
	if !errors.Is(err, ErrDeclined) {
		t.Fatalf("repair = %v, want ErrDeclined", err)
	}
	// The review names the removal the switch question agreed to (SHARD-741).
	said(t, ui, "/usr/local/bin/shard-init is missing.", "The background service is not running.", removal)
}

// Check or repair and upgrade refuse before any change over a data image another provider made, with both ways out (SHARD-742).
func TestRepairAndUpgradeStopOverAnotherProvidersData(t *testing.T) {
	want := []string{
		"The data in /var/lib/shard belongs to Firecracker.",
		"This installation uses gVisor, so the daemon cannot start over that data.",
		"To keep the data, uninstall shard, which keeps it, and run shard setup again with Firecracker.",
		"It lives in the 0.0 GiB disk image /var/lib/shard.xfs, which this line in /etc/fstab mounts at boot:",
		"  /var/lib/shard.xfs /var/lib/shard xfs loop 0 0",
		"To delete the saved data, first remove its sandboxes so their network and cgroups go too:", "",
		"  Start the daemon on that data:", "    sudo shard daemon --provider firecracker", "",
		"  List sandboxes:", "    sudo shard list --all", "",
		"  Remove a sandbox:", "    sudo shard remove --force <name>", "",
		"  Then stop that daemon and free the disk:",
		"    sudo umount /var/lib/shard",
		"    sudo sed -i '\\|^/var/lib/shard\\.xfs[[:space:]]|d' /etc/fstab",
		"    sudo systemctl daemon-reload",
		"    sudo rm /var/lib/shard.xfs",
		"    sudo rm -r /var/lib/shard",
		"Then run shard setup again and check or repair the installation.",
		"",
		"No installation changes were made.",
	}
	for name, job := range map[string]func(*Setup, Manifest) error{
		"repair":  func(s *Setup, m Manifest) error { return s.repair(t.Context(), m, ServiceInactive, "") },
		"upgrade": func(s *Setup, m Manifest) error { return s.upgrade(t.Context(), m, ServiceInactive, "") },
	} {
		t.Run(name, func(t *testing.T) {
			rs := newReleaseServer(t)
			rs.add("v0.2.0", false, false, true, map[string]string{"shard-linux-amd64": "#!/bin/sh\necho client v0.2.0\n", "shard-init-linux-amd64": "new init"})
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			f.installed(t, m)
			if err := os.Remove(filepath.Join(f.root, "/usr/local/bin/shard-init")); err != nil {
				t.Fatalf("remove: %v", err)
			}
			f.write(t, "/var/lib/shard.xfs", "")
			f.write(t, "/etc/fstab", "/var/lib/shard.xfs /var/lib/shard xfs loop 0 0\n")
			ui := &fakeUI{}

			var stopped *StoppedError
			if err := job(&Setup{Host: f.host(rs), UI: ui}, m); !errors.As(err, &stopped) {
				t.Fatalf("%s = %v, want a stop", name, err)
			}
			if !slices.Equal(ui.printed, want) {
				t.Errorf("printed %q, want %q", ui.printed, want)
			}
			if len(ui.asked) != 0 || len(f.calls) != 0 || rs.downloads.Load() != 0 {
				t.Errorf("asked %v, ran %v and downloaded %d before the stop", ui.asked, f.calls, rs.downloads.Load())
			}
		})
	}
}

func TestRepairFindsADeletedVMShimAndKernel(t *testing.T) {
	f := newFakeHost(t)
	h := f.host(nil)
	h.OS, h.Arch, h.Env = "darwin", "arm64", func(string) string { return "u" }
	m := Manifest{Version: "v0.1.0", Provider: VZ, StartAtBoot: true, Files: []Owned{
		{Path: "/usr/local/bin/shard", Kind: KindBinary},
		{Path: launchdPlist, Kind: KindService},
	}}
	f.installed(t, m)
	// The service was installed for u, who runs this repair.
	f.write(t, launchdPlist, launchdPlistText("u"))
	f.write(t, "/var/lib/shard/vz/shard-init", "init")
	k, err := kernel.Path(DataDir, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	ui := confirming(false)

	if err := (&Setup{Host: h, UI: ui}).repair(t.Context(), m, ServiceActive, ""); !errors.Is(err, ErrDeclined) {
		t.Fatalf("repair = %v, want ErrDeclined", err)
	}
	said(t, ui, "/var/lib/shard/vz/shard-vz-shim is missing.", k+" is missing.")
	if slices.Contains(ui.printed, "  /var/lib/shard/vz/shard-init is missing.") {
		t.Errorf("repair reports the guest init it has: %q", ui.printed)
	}
	restart, verify := slices.Index(ui.printed, "  Restart the daemon"), slices.Index(ui.printed, "  Verify the daemon connection")
	if restart < 0 || verify < restart {
		t.Fatalf("a running daemon is not restarted before the verify: %q", ui.printed)
	}
	if restore := slices.Index(ui.printed, "  Restore the provider's files"); restore != verify+1 {
		t.Fatalf("the files are not restored right after the verify: %q", ui.printed)
	}
}

func TestRepairRestoresTheRuntimeFiles(t *testing.T) {
	k, err := kernel.Path(DataDir, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	files := append(vzshim.Paths(filepath.Join(DataDir, vzshim.Dir)), k)
	for _, c := range []struct {
		name    string
		rebuilt []string
		want    string
	}{
		{name: "all back", rebuilt: files},
		{name: "kernel still gone", rebuilt: files[:len(files)-1], want: "The daemon did not put back " + k + "."},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeHost(t)
			f.rebuilt = c.rebuilt
			h := f.host(nil)
			h.OS, h.Arch = "darwin", "arm64"

			err := (&Setup{Host: h, UI: &fakeUI{}}).restoreRuntime(t.Context(), VZ)
			if !f.called(shardBinary + " --remote  daemon status") {
				t.Fatalf("calls = %v, want a daemon status that builds the provider", f.calls)
			}
			if c.want == "" && err != nil {
				t.Fatalf("restore = %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("restore = %v, want %q", err, c.want)
			}
		})
	}
}

func TestRestartServiceWaitsForTheDaemon(t *testing.T) {
	wait, poll := restartWait, verifyPoll
	restartWait, verifyPoll = 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { restartWait, verifyPoll = wait, poll })
	for _, c := range []struct {
		name, os, restart string
		starting          int
		// up is the state the daemon settles in once it stops starting.
		up   bool
		want string
	}{
		{name: "systemd", os: "linux", restart: "systemctl restart shard", starting: 3, up: true},
		{name: "launchd", os: "darwin", restart: "launchctl kickstart -k " + launchdLabel, starting: 3, up: true},
		{name: "systemd never up", os: "linux", restart: "systemctl restart shard", want: "the daemon is inactive 50ms after the restart"},
		{name: "launchd never up", os: "darwin", restart: "launchctl kickstart -k " + launchdLabel, want: "the daemon is inactive 50ms after the restart"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeHost(t)
			f.starting = c.starting
			f.isActive, f.launchd = "failed", "state = not running"
			if c.up {
				f.isActive, f.launchd = "active", "state = running"
			}
			h := f.host(nil)
			h.OS = c.os

			err := restartService(t.Context(), h, Manifest{StartAtBoot: true})
			if !f.called(c.restart) {
				t.Fatalf("calls = %v, want %q", f.calls, c.restart)
			}
			if c.want == "" && err != nil {
				t.Fatalf("restart = %v", err)
			}
			if c.want != "" && (err == nil || err.Error() != c.want) {
				t.Fatalf("restart = %v, want %q", err, c.want)
			}
			if f.starting != 0 {
				t.Fatalf("restart returned with %d state reads left of the start", f.starting)
			}
		})
	}
}

func TestRepairFindsADeletedTool(t *testing.T) {
	k, err := kernel.Path(DataDir, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		provider, tool string
		// restart is the runtime file the daemon puts back once it is restarted, if the provider keeps one.
		restart string
	}{
		{provider: GVisor, tool: "runsc"},
		{provider: Sysbox, tool: "sysbox-runc"},
		{provider: Runc, tool: "runc"},
		{provider: Firecracker, tool: "jailer", restart: k},
	} {
		t.Run(c.provider, func(t *testing.T) {
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			m.Provider = c.provider
			f.installed(t, m)
			if err := os.Remove(filepath.Join(f.root, "/usr/bin", c.tool)); err != nil {
				t.Fatalf("remove: %v", err)
			}
			ui := confirming(false)

			if err := (&Setup{Host: f.host(nil), UI: ui}).repair(t.Context(), m, ServiceActive, ""); !errors.Is(err, ErrDeclined) {
				t.Fatalf("repair = %v, want ErrDeclined", err)
			}
			said(t, ui, "  "+c.tool+" is missing.", c.restart)
			if restarts := slices.Contains(ui.printed, "  Restart the daemon"); restarts != (c.restart != "") {
				t.Errorf("restart the daemon = %t, want %t: %q", restarts, c.restart != "", ui.printed)
			}
			if restores := slices.Contains(ui.printed, "  Restore the provider's files"); restores != (c.restart != "") {
				t.Errorf("restore the provider's files = %t, want %t: %q", restores, c.restart != "", ui.printed)
			}
		})
	}
}

func TestUpgradeVerifiesBeforeItReplaces(t *testing.T) {
	rs := newReleaseServer(t)
	rs.add("v0.1.0", false, false, true, nil)
	rs.add("v0.2.0", false, false, true, map[string]string{
		"shard-linux-amd64":      "#!/bin/sh\necho client v0.2.0\n",
		"shard-init-linux-amd64": "new init",
	})
	f := newFakeHost(t)
	m := preShutdownInstall("v0.1.0")
	f.installed(t, m)
	ui := &watchUI{fakeUI: confirming(true)}
	ui.onPrint = func(lines []string) {
		if slices.Contains(lines, "Latest release: v0.2.0") && rs.downloads.Load() != 0 {
			t.Errorf("the version printed after %d downloads", rs.downloads.Load())
		}
	}

	removal := "  Remove the saved connection to https://shard.example.com."

	if err := (&Setup{Host: f.host(rs), UI: ui}).upgrade(t.Context(), m, ServiceActive, removal); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for path, want := range map[string]string{
		"/usr/local/bin/shard":      "#!/bin/sh\necho client v0.2.0\n",
		"/usr/local/bin/shard-init": "new init",
		"/home/u/.local/bin/shard":  "#!/bin/sh\necho client v0.2.0\n",
	} {
		if got, _ := f.read(t, path); got != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	got, _, err := LoadManifest(f.host(nil))
	if err != nil || got.Version != "v0.2.0" || got.Provider != "gvisor" {
		t.Fatalf("manifest = %+v, %v", got, err)
	}
	if !f.called("systemctl restart shard") || f.called("systemctl enable shard.service") {
		t.Fatalf("calls = %v, want one restart and no change to shard.service", f.calls)
	}
	// An installation from before the shutdown unit gets it, owned, so uninstall takes it away again.
	unit, ok := f.read(t, shutdownUnit)
	if !ok || unit != shutdownUnitTemplate || !f.called("systemctl enable --now shard-shutdown.service") {
		t.Fatalf("the shutdown unit is %q (present %t) with calls %v, want it installed and started", unit, ok, f.calls)
	}
	if !slices.ContainsFunc(got.Files, func(o Owned) bool { return o.Path == shutdownUnit && o.Kind == KindService }) {
		t.Fatalf("the manifest owns %+v, want the shutdown unit among them", got.Files)
	}
	// The review names the removal the switch question agreed to (SHARD-741).
	said(t, ui.fakeUI, "Your sandboxes keep running while the daemon restarts.", "Upgraded to shard v0.2.0, and the daemon is running.", removal)
	steps := ui.lists[len(ui.lists)-1].steps
	if !slices.Equal(steps[len(steps)-2:], []string{"Restart the daemon", "Verify the daemon connection"}) {
		t.Fatalf("the steps are %q, want the restart and then the verify last", steps)
	}
	restart, verify := slices.Index(f.calls, "systemctl restart shard"), slices.Index(f.calls, "/usr/local/bin/shard --remote  daemon status --format json")
	if restart < 0 || verify < restart {
		t.Fatalf("calls = %v, want the daemon asked after the restart", f.calls)
	}
}

func TestUpgradeKeepsTheOldBinaries(t *testing.T) {
	cases := map[string]struct {
		cli     string
		confirm bool
		want    error
		wantMsg string
	}{
		"wrong version": {cli: "#!/bin/sh\necho client v0.1.9\n", wantMsg: `reports "client v0.1.9"`},
		"declined":      {cli: "#!/bin/sh\necho client v0.2.0\n", want: ErrDeclined},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rs := newReleaseServer(t)
			rs.add("v0.2.0", false, false, true, map[string]string{"shard-linux-amd64": tc.cli, "shard-init-linux-amd64": "new init"})
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			f.installed(t, m)

			err := (&Setup{Host: f.host(rs), UI: confirming(tc.confirm)}).upgrade(t.Context(), m, ServiceActive, "")
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("upgrade = %v, want %v", err, tc.want)
			}
			if tc.wantMsg != "" && (err == nil || !strings.Contains(err.Error(), tc.wantMsg)) {
				t.Fatalf("upgrade = %v, want %q", err, tc.wantMsg)
			}
			if got, _ := f.read(t, "/usr/local/bin/shard"); got != "old shard" {
				t.Fatalf("the old binary became %q", got)
			}
			if got, _, err := LoadManifest(f.host(nil)); err != nil || got.Version != "v0.1.0" {
				t.Fatalf("manifest = %+v, %v", got, err)
			}
			if f.called("systemctl restart") {
				t.Fatalf("calls = %v", f.calls)
			}
		})
	}
}

// A runsc from before --allow-suid would refuse every call of the new daemon, stop included, so the upgrade stops before it replaces anything.
func TestUpgradeRefusesARunscWithoutAllowSUID(t *testing.T) {
	rs := newReleaseServer(t)
	rs.add("v0.2.0", false, false, true, map[string]string{"shard-linux-amd64": "#!/bin/sh\necho client v0.2.0\n", "shard-init-linux-amd64": "new init"})
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	f.write(t, "/usr/bin/runsc", oldRunscScript)

	err := (&Setup{Host: f.host(rs), UI: confirming(true)}).upgrade(t.Context(), m, ServiceActive, "")
	if err == nil || !strings.Contains(err.Error(), "/usr/bin/runsc does not take --allow-suid") || !strings.Contains(err.Error(), "Replace it with runsc release-20251006.0 or newer") {
		t.Fatalf("upgrade = %v, want the refusal naming the runsc and the release to replace it with", err)
	}
	if got, _ := f.read(t, "/usr/local/bin/shard"); got != "old shard" {
		t.Fatalf("the old binary became %q", got)
	}
	if rs.downloads.Load() != 0 || f.called("systemctl restart") {
		t.Fatalf("the upgrade downloaded %d files and ran %v", rs.downloads.Load(), f.calls)
	}
}

// Setup installs Sysbox only where there is none, so check or repair and upgrade refuse the one a host kept from before the SyncJack fix.
func TestRepairAndUpgradeRefuseASysboxBeforeTheFix(t *testing.T) {
	for _, c := range []struct {
		verb, wayOut string
		run          func(s *Setup, m Manifest) error
	}{
		{verb: "repair", wayOut: "remove the sysbox-ce package so setup installs one", run: func(s *Setup, m Manifest) error {
			return s.repair(t.Context(), m, ServiceActive, "")
		}},
		{verb: "upgrade", wayOut: "Upgrade it to Sysbox 0.7.2 or newer, then run shard setup again", run: func(s *Setup, m Manifest) error {
			return s.upgrade(t.Context(), m, ServiceActive, "")
		}},
	} {
		t.Run(c.verb, func(t *testing.T) {
			rs := newReleaseServer(t)
			rs.add("v0.2.0", false, false, true, map[string]string{"shard-linux-amd64": "#!/bin/sh\necho client v0.2.0\n", "shard-init-linux-amd64": "new init"})
			f := newFakeHost(t)
			m := linuxInstall("v0.2.0")
			m.Provider = Sysbox
			f.installed(t, m)
			f.write(t, "/usr/bin/sysbox-runc", sysboxScript("0.7.1"))
			ui := confirming(true)

			err := c.run(&Setup{Host: f.host(rs), UI: ui}, m)
			if err == nil || !strings.Contains(err.Error(), "/usr/bin/sysbox-runc is Sysbox 0.7.1, and shard needs 0.7.2 or newer") || !strings.Contains(err.Error(), c.wayOut) {
				t.Fatalf("%s = %v, want the refusal naming the sysbox-runc and the way out", c.verb, err)
			}
			if len(ui.asked) != 0 || slices.Contains(ui.printed, "✓ No problems found") {
				t.Fatalf("%s asked %v and printed %q", c.verb, ui.asked, ui.printed)
			}
			if rs.downloads.Load() != 0 || f.called("systemctl restart") {
				t.Fatalf("%s downloaded %d files and ran %v", c.verb, rs.downloads.Load(), f.calls)
			}
		})
	}
}

func TestRepairKeepsAFixedSysbox(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	m.Provider = Sysbox
	f.installed(t, m)
	ui := &fakeUI{}

	if err := (&Setup{Host: f.host(nil), UI: ui}).repair(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("repair: %v", err)
	}
	said(t, ui, "No problems found")
}

func TestUpgradeStopsAtTheLatestRelease(t *testing.T) {
	rs := newReleaseServer(t)
	rs.add("v0.2.0", false, false, true, nil)
	f := newFakeHost(t)
	m := linuxInstall("v0.2.0")
	f.installed(t, m)
	ui := &fakeUI{}

	if err := (&Setup{Host: f.host(rs), UI: ui}).upgrade(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	said(t, ui, "Up to date: shard v0.2.0.")
	if len(ui.asked) != 0 || rs.downloads.Load() != 0 {
		t.Fatalf("upgrade asked %v and downloaded %d files", ui.asked, rs.downloads.Load())
	}
}

func TestUpgradeLeavesAnInactiveServiceStopped(t *testing.T) {
	rs := newReleaseServer(t)
	rs.add("v0.2.0", false, false, true, map[string]string{"shard-linux-amd64": "#!/bin/sh\necho client v0.2.0\n", "shard-init-linux-amd64": "new init"})
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	ui := confirming(true)

	if err := (&Setup{Host: f.host(rs), UI: ui}).upgrade(t.Context(), m, ServiceInactive, ""); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	said(t, ui, "Setup does not start it.", "Upgraded to shard v0.2.0.")
	if f.called("systemctl restart") || f.called("systemctl start") || f.called("/usr/local/bin/shard --remote") {
		t.Fatalf("calls = %v", f.calls)
	}
	if slices.ContainsFunc(ui.printed, func(l string) bool { return strings.Contains(l, "the daemon is running") }) {
		t.Fatalf("output %q says a stopped daemon runs", ui.printed)
	}
}

// The commands the refusal names reach the daemon: on Linux its socket is root's, so they carry sudo. (SHARD-675)
func TestUninstallRefusesWhileASandboxRemains(t *testing.T) {
	for _, tt := range []struct {
		name string
		os   string
		ids  []string
		left string
		want []string
	}{
		{"one on linux", "linux", []string{"sb_1"}, "1 sandbox left", []string{
			"This machine still has 1 sandbox.", "Remove it before you uninstall shard:",
			"    sudo shard list --all", "    sudo shard remove --force <name>",
		}},
		{"two on darwin", "darwin", []string{"sb_1", "sb_2"}, "2 sandboxes left", []string{
			"This machine still has 2 sandboxes.", "Remove them before you uninstall shard:",
			"    shard list --all", "    shard remove --force <name>",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			f.installed(t, m)
			for _, id := range tt.ids {
				f.write(t, "/var/lib/shard/sandboxes/"+id+"/sandbox.json", "{}")
			}
			f.write(t, "/var/lib/shard/images/sb_3/sandbox.json", "{}")
			ui := &fakeUI{}
			h := f.host(nil)
			h.OS = tt.os

			err := (&Setup{Host: h, UI: ui}).uninstall(t.Context(), m)
			if err == nil || !strings.Contains(err.Error(), tt.left) {
				t.Fatalf("uninstall = %v, want %q", err, tt.left)
			}
			for _, line := range tt.want {
				if !slices.Contains(ui.printed, line) {
					t.Errorf("output %q lacks the line %q", ui.printed, line)
				}
			}
			if _, ok := f.read(t, "/usr/local/bin/shard"); !ok || len(ui.asked) != 0 {
				t.Fatalf("uninstall removed a file or asked %v while a sandbox remains", ui.asked)
			}
		})
	}
}

func TestUninstallRemovesOnlyWhatSetupOwns(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	f.write(t, "/var/lib/shard/images/index.json", "{}")
	ui := &watchUI{fakeUI: confirming(true)}

	if err := (&Setup{Host: f.host(nil), UI: ui}).uninstall(t.Context(), m); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if !slices.Equal(ui.defaults, []bool{false}) {
		t.Fatalf("Confirm defaults = %v, want one No", ui.defaults)
	}
	for _, gone := range []string{"/usr/local/bin/shard", "/usr/local/bin/shard-init", "/etc/systemd/system/shard.service", "/etc/shard/serve.env", ManifestPath, filepath.Dir(ManifestPath)} {
		if _, err := os.Lstat(filepath.Join(f.root, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still there: %v", gone, err)
		}
	}
	for _, kept := range []string{"/usr/sbin/nft", "/var/lib/shard/images/index.json"} {
		if _, ok := f.read(t, kept); !ok {
			t.Fatalf("uninstall removed %s", kept)
		}
	}
	if !f.called("systemctl disable --now shard") || !f.called("systemctl daemon-reload") {
		t.Fatalf("calls = %v", f.calls)
	}
	said(t, ui.fakeUI, "Your saved data remains in /var/lib/shard.", "sudo apt-get remove nftables", "rm "+f.host(nil).Executable)
}

func TestUninstallDeclinedChangesNothing(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	ui := confirming(false)

	err := (&Setup{Host: f.host(nil), UI: ui}).uninstall(t.Context(), m)
	if !errors.Is(err, ErrDeclined) {
		t.Fatalf("uninstall = %v, want ErrDeclined", err)
	}
	want := []string{"Uninstall shard?", "",
		"This will stop and remove the background service,",
		"remove shard's network bridge and firewall tables,",
		"and remove files installed by shard setup.", "",
		"Your saved data will remain.",
		"Shared tools will remain.", ""}
	if !slices.Equal(ui.printed, want) {
		t.Fatalf("output = %q, want %q", ui.printed, want)
	}
	if _, ok, err := LoadManifest(f.host(nil)); err != nil || !ok || len(f.calls) != 0 {
		t.Fatalf("a declined uninstall ran %v (manifest %v, %v)", f.calls, ok, err)
	}
}

func TestUninstallRunsAgainAfterAHalfDoneOne(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	for _, unit := range []string{"/etc/systemd/system/shard.service", shutdownUnit} {
		if err := os.Remove(filepath.Join(f.root, unit)); err != nil {
			t.Fatalf("remove: %v", err)
		}
	}

	if err := (&Setup{Host: f.host(nil), UI: confirming(true)}).uninstall(t.Context(), m); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if f.called("systemctl disable") {
		t.Fatalf("uninstall stopped a unit that is gone: %v", f.calls)
	}
	if _, ok, err := LoadManifest(f.host(nil)); err != nil || ok {
		t.Fatalf("the manifest outlived the uninstall: %v, %v", ok, err)
	}
}

// A setup that chose No for automatic startup installed no service, so uninstall neither offers nor runs a service step. (SHARD-664)
func TestUninstallAfterABootNoSetupHasNoServiceStep(t *testing.T) {
	f := newFakeHost(t)
	m := Manifest{Version: "v0.1.0", Provider: VZ, Files: []Owned{
		{Path: "/usr/local/bin/shard", Kind: KindBinary},
		{Path: "/usr/local/bin/shard-init", Kind: KindBinary},
	}}
	f.installed(t, m)
	ui := confirming(true)
	h := f.host(nil)
	h.OS, h.Arch = "darwin", "arm64"

	if err := (&Setup{Host: h, UI: ui}).uninstall(t.Context(), m); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	want := []string{"Uninstall shard?", "", "This will remove files installed by shard setup.", "", "Your saved data will remain.", "Shared tools will remain.", ""}
	if !slices.Equal(ui.printed[:len(want)], want) {
		t.Fatalf("output = %q, want it to start %q", ui.printed, want)
	}
	if steps := ui.lists[0].steps; !slices.Equal(steps, []string{"Remove files installed by shard setup"}) {
		t.Fatalf("the steps are %q, want only the file removal", steps)
	}
	if f.called("launchctl") {
		t.Fatalf("uninstall touched launchd: %v", f.calls)
	}
}

// With no daemon left on the host, uninstall takes the shared bridge and tables as pkg/hostclean does, and leaves IP forwarding as it is. (SHARD-669)
func TestUninstallRemovesTheSharedNetwork(t *testing.T) {
	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	f.write(t, "/sys/class/net/shard0/address", "02:00:00:00:00:01")
	f.write(t, ipForward, "1\n")
	f.tables = "table inet filter\ntable inet shard\ntable bridge shard\n"
	ui := confirming(true)

	if err := (&Setup{Host: f.host(nil), UI: ui}).uninstall(t.Context(), m); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	stop := slices.Index(f.calls, "systemctl disable --now shard")
	inet := slices.Index(f.calls, "nft delete table inet shard")
	if stop < 0 || inet < stop || !f.called("nft delete table bridge shard") || !f.called("ip link delete shard0") {
		t.Fatalf("calls = %v, want the service stopped, then both tables and the bridge deleted", f.calls)
	}
	if f.called("nft delete table inet filter") {
		t.Fatalf("uninstall deleted a table it does not own: %v", f.calls)
	}
	said(t, ui, "IP forwarding remains on (net.ipv4.ip_forward = 1). Other software may need it.", "Turn it off with: sudo sysctl -w net.ipv4.ip_forward=0")
}

func firewallHost(t *testing.T) (*fakeHost, Manifest) {
	t.Helper()

	f := newFakeHost(t)
	m := linuxInstall("v0.1.0")
	f.installed(t, m)
	f.write(t, "/sys/class/net/shard0/address", "02:00:00:00:00:01")
	f.write(t, "/usr/sbin/iptables", "#!/bin/sh\n")
	f.write(t, "/usr/bin/firewall-cmd", "#!/bin/sh\n")
	f.rules = "-P INPUT DROP\n-A INPUT -p tcp -m tcp --dport 22 -m comment --comment shard -j ACCEPT\n-A FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT\n"
	f.zones = "public shard trusted\n"
	f.policies = "allow-host-ipv6 shard-forwarding\n"

	return f, m
}

// Uninstall drops the iptables rules and the firewalld zone and policy the daemon marked, and nothing else. (SHARD-758)
func TestUninstallClosesTheHostFirewall(t *testing.T) {
	f, m := firewallHost(t)

	if err := (&Setup{Host: f.host(nil), UI: confirming(true)}).uninstall(t.Context(), m); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	for _, want := range []string{
		"iptables -w -D FORWARD -i shard0 -m comment --comment managed-by-shard -j ACCEPT",
		"firewall-cmd --permanent --delete-policy=shard-forwarding",
		"firewall-cmd --permanent --delete-zone=shard",
		"firewall-cmd --reload",
	} {
		if !f.called(want) {
			t.Fatalf("calls = %v, want %q", f.calls, want)
		}
	}
	if f.called("iptables -w -D INPUT") {
		t.Fatalf("uninstall dropped a rule it does not own: %v", f.calls)
	}
	if slices.Index(f.calls, "firewall-cmd --reload") > slices.Index(f.calls, "ip link delete shard0") {
		t.Fatalf("calls = %v, want the firewall closed before the bridge goes", f.calls)
	}
}

// A zone named shard that the daemon did not mark is the host's own, and uninstall leaves it. (SHARD-758)
func TestUninstallLeavesAForeignShardZone(t *testing.T) {
	f, m := firewallHost(t)
	f.foreign = []string{"--zone=shard"}

	if err := (&Setup{Host: f.host(nil), UI: confirming(true)}).uninstall(t.Context(), m); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if f.called("firewall-cmd --permanent --delete-zone=shard") {
		t.Fatalf("uninstall deleted the host's own zone: %v", f.calls)
	}
	if !f.called("firewall-cmd --permanent --delete-policy=shard-forwarding") {
		t.Fatalf("calls = %v, want the marked policy deleted", f.calls)
	}
}

// A daemon that still has a sandbox port on the bridge or serves the proxy keeps the network, and uninstall says so. (SHARD-272, SHARD-669)
func TestUninstallLeavesANetworkADaemonStillUses(t *testing.T) {
	cases := map[string]func(f *fakeHost){
		"a port on the bridge": func(f *fakeHost) { f.write(t, "/sys/class/net/shard0/brif/veth1", "") },
		"the proxy listening":  func(f *fakeHost) { f.listeners = "LISTEN 0 4096 *:30080 *:*\n" },
	}
	for name, held := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			f.installed(t, m)
			f.write(t, "/sys/class/net/shard0/address", "02:00:00:00:00:01")
			f.write(t, ipForward, "1\n")
			f.tables = "table inet shard\ntable bridge shard\n"
			held(f)
			ui := confirming(true)

			if err := (&Setup{Host: f.host(nil), UI: ui}).uninstall(t.Context(), m); err != nil {
				t.Fatalf("uninstall: %v", err)
			}
			if f.called("nft") || f.called("ip link delete") {
				t.Fatalf("uninstall took a network a daemon uses: %v", f.calls)
			}
			said(t, ui, "A shard daemon still uses the network bridge shard0 and its firewall tables, so they remain.")
			if slices.ContainsFunc(ui.printed, func(l string) bool { return strings.Contains(l, "ip_forward") }) {
				t.Fatalf("output %q names IP forwarding while a daemon uses it", ui.printed)
			}
		})
	}
}

// Uninstall names the data it keeps, and the commands that delete it. (SHARD-668, SHARD-726, SHARD-730, SHARD-734)
func TestUninstallNamesTheDataItKeeps(t *testing.T) {
	const kept = "Your saved data remains in /var/lib/shard."
	cases := map[string]struct {
		os     string
		asRoot bool
		files  map[string]string
		// want are the lines right after kept, in order.
		want  []string
		never []string
	}{
		"mac logs": {os: "darwin", files: map[string]string{"/var/log/shard/daemon.log": "log"},
			want: []string{"To delete the saved data, run: sudo rm -r /var/lib/shard", "The daemon's logs remain in /var/log/shard.", "Remove them with: sudo rm -r /var/log/shard"}},
		"mac without logs": {os: "darwin", want: []string{"To delete the saved data, run: sudo rm -r /var/lib/shard"}, never: []string{"/var/log/shard"}},
		"linux image with its fstab line": {os: "linux", files: map[string]string{
			"/var/lib/shard.xfs": "img",
			"/etc/fstab":         "UUID=1 / ext4 defaults 0 1\n/var/lib/shard.xfs /var/lib/shard xfs loop,nofail 0 0\n",
		}, want: []string{
			"It lives in the 0.0 GiB disk image /var/lib/shard.xfs, which this line in /etc/fstab mounts at boot:",
			"  /var/lib/shard.xfs /var/lib/shard xfs loop,nofail 0 0",
			"To free the disk and delete the saved data, run:",
			"  sudo umount /var/lib/shard",
			`  sudo sed -i '\|^/var/lib/shard\.xfs[[:space:]]|d' /etc/fstab`,
			"  sudo systemctl daemon-reload",
			"  sudo rm /var/lib/shard.xfs",
			"  sudo rm -r /var/lib/shard",
		}},
		"linux fstab line without its image": {os: "linux", files: map[string]string{
			"/etc/fstab": "UUID=1 / ext4 defaults 0 1\n/var/lib/shard.xfs /var/lib/shard xfs loop,nofail 0 0\n",
		}, want: []string{
			"The disk image /var/lib/shard.xfs is gone, but this line in /etc/fstab still mounts it at boot:",
			"  /var/lib/shard.xfs /var/lib/shard xfs loop,nofail 0 0",
			"To remove the line and delete the saved data, run:",
			`  sudo sed -i '\|^/var/lib/shard\.xfs[[:space:]]|d' /etc/fstab`,
			"  sudo systemctl daemon-reload",
			"  sudo rm -r /var/lib/shard",
		}},
		"linux mount left of a deleted image": {os: "linux", files: map[string]string{
			"/proc/self/mountinfo": "36 25 7:0 / /var/lib/shard rw,relatime shared:1 - xfs /dev/loop0 rw,attr2,inode64\n",
		}, want: []string{
			"To delete the saved data, run:",
			"  sudo umount /var/lib/shard",
			"  sudo rm -r /var/lib/shard",
		}},
		"linux fstab line and mount without its image": {os: "linux", files: map[string]string{
			"/etc/fstab":           "/var/lib/shard.xfs /var/lib/shard xfs loop,nofail 0 0\n",
			"/proc/self/mountinfo": "36 25 7:0 / /var/lib/shard rw,relatime shared:1 - xfs /dev/loop0 rw,attr2,inode64\n",
		}, want: []string{
			"The disk image /var/lib/shard.xfs is gone, but this line in /etc/fstab still mounts it at boot:",
			"  /var/lib/shard.xfs /var/lib/shard xfs loop,nofail 0 0",
			"To remove the line and delete the saved data, run:",
			"  sudo umount /var/lib/shard",
			`  sudo sed -i '\|^/var/lib/shard\.xfs[[:space:]]|d' /etc/fstab`,
			"  sudo systemctl daemon-reload",
			"  sudo rm -r /var/lib/shard",
		}},
		"linux image with its lock": {os: "linux", files: map[string]string{"/var/lib/shard.xfs": "img", "/var/lib/shard.xfs.lock": ""}, want: []string{
			"It lives in the 0.0 GiB disk image /var/lib/shard.xfs.",
			"To free the disk and delete the saved data, run:",
			"  sudo umount /var/lib/shard",
			"  sudo rm /var/lib/shard.xfs",
			"  sudo rm -r /var/lib/shard /var/lib/shard.xfs.lock",
		}},
		"linux image without an fstab line": {os: "linux", files: map[string]string{"/var/lib/shard.xfs": "img"}, want: []string{
			"It lives in the 0.0 GiB disk image /var/lib/shard.xfs.",
			"To free the disk and delete the saved data, run:",
			"  sudo umount /var/lib/shard",
			"  sudo rm /var/lib/shard.xfs",
			"  sudo rm -r /var/lib/shard",
		}},
		"linux image as root": {os: "linux", asRoot: true, files: map[string]string{"/var/lib/shard.xfs": "img"}, want: []string{
			"It lives in the 0.0 GiB disk image /var/lib/shard.xfs.",
			"To free the disk and delete the saved data, run:",
			"  umount /var/lib/shard",
			"  rm /var/lib/shard.xfs",
			"  rm -r /var/lib/shard",
		}},
		"linux on a filesystem that clones": {os: "linux", want: []string{"To delete the saved data, run: sudo rm -r /var/lib/shard"}, never: []string{"disk image", "/etc/fstab"}},
		"linux on a filesystem that clones, with the lock": {os: "linux", files: map[string]string{"/var/lib/shard.xfs.lock": ""},
			want: []string{"To delete the saved data, run: sudo rm -r /var/lib/shard /var/lib/shard.xfs.lock"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeHost(t)
			f.asRoot = tc.asRoot
			for path, body := range tc.files {
				f.write(t, path, body)
			}
			h := f.host(nil)
			h.OS = tc.os

			lines, err := uninstalled(h, linuxInstall("v0.1.0"), false)
			if err != nil {
				t.Fatalf("uninstalled: %v", err)
			}
			i := slices.Index(lines, kept)
			if i < 0 || len(lines) < i+1+len(tc.want) || !slices.Equal(lines[i+1:i+1+len(tc.want)], tc.want) {
				t.Fatalf("output = %q, want %q right after %q", lines, tc.want, kept)
			}
			for _, line := range tc.never {
				if slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, line) }) {
					t.Errorf("output %q names %q", lines, line)
				}
			}
		})
	}
}

// A new setup starts the daemon and not the serve unit that BindsTo it, so uninstall names the restart (SHARD-774).
func TestUninstallNamesTheServeUnitItKeeps(t *testing.T) {
	want := []string{"",
		"The shard serve unit remains at /etc/systemd/system/shard-serve.service, because setup did not install it.",
		"It stops with the daemon, and a new setup does not start it.",
		"After you set up shard again, start it with: sudo systemctl start shard-serve",
		"To remove it, run:",
		"  sudo systemctl disable --now shard-serve",
		"  sudo rm /etc/systemd/system/shard-serve.service",
		"  sudo systemctl daemon-reload",
	}
	for _, tc := range []struct {
		name  string
		os    string
		serve bool
		want  []string
	}{
		{name: "linux with the unit", os: "linux", serve: true, want: want},
		{name: "linux without the unit", os: "linux"},
		{name: "mac", os: "darwin", serve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHost(t)
			if tc.serve {
				f.write(t, serveUnit, "unit")
			}
			h := f.host(nil)
			h.OS = tc.os

			lines, err := uninstalled(h, linuxInstall("v0.1.0"), false)
			if err != nil {
				t.Fatalf("uninstalled: %v", err)
			}
			i := slices.Index(lines, want[1])
			if tc.want == nil && i >= 0 {
				t.Fatalf("output %q names the serve unit", lines)
			}
			if tc.want != nil && (i < 1 || len(lines) < i-1+len(tc.want) || !slices.Equal(lines[i-1:i-1+len(tc.want)], tc.want)) {
				t.Fatalf("output = %q, want %q", lines, tc.want)
			}
		})
	}
}

func TestUninstallNamesTheShardCommandsLeft(t *testing.T) {
	cases := map[string]struct {
		executable string
		keepCopy   bool
		want       []string
	}{
		"the installer copy":       {"/usr/local/bin/shard", true, []string{"", "The shard command remains at {home}.", "Remove it with: rm {home}"}},
		"the copy and another one": {"/opt/shard/shard", true, []string{"", "These shard commands remain:", "  {opt}", "    Remove it with: rm {opt}", "  {home}", "    Remove it with: rm {home}"}},
		"none":                     {"/usr/local/bin/shard", false, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			f.installed(t, m)
			f.write(t, "/opt/shard/shard", "cli")
			home := filepath.Join(f.root, "/home/u/.local/bin/shard")
			if !tc.keepCopy {
				if err := os.Remove(home); err != nil {
					t.Fatalf("remove: %v", err)
				}
			}
			ui := confirming(true)
			h := f.host(nil)
			h.Executable = filepath.Join(f.root, tc.executable)

			if err := (&Setup{Host: h, UI: ui}).uninstall(t.Context(), m); err != nil {
				t.Fatalf("uninstall: %v", err)
			}
			want := make([]string, 0, len(tc.want))
			for _, l := range tc.want {
				want = append(want, strings.NewReplacer("{home}", home, "{opt}", filepath.Join(f.root, "/opt/shard/shard")).Replace(l))
			}
			rmLine := func(l string) bool { return strings.Contains(l, "Remove it with: rm") }
			if got := ui.printed[len(ui.printed)-len(want):]; !slices.Equal(got, want) || slices.ContainsFunc(ui.printed[:len(ui.printed)-len(want)], rmLine) {
				t.Fatalf("output = %q, want its only rm lines at the end, as %q", ui.printed, want)
			}
			if slices.ContainsFunc(ui.printed, func(l string) bool { return strings.Contains(l, "/usr/local/bin/shard") }) {
				t.Fatalf("output %q names the removed /usr/local/bin/shard", ui.printed)
			}
		})
	}
}

// A repair is local setup too, so it offers to drop a saved remote and drops it once the repair succeeds; Exit asks nothing.
func TestTheExistingMenuOffersToDropASavedRemote(t *testing.T) {
	saved := client.Config{Remote: "https://shard.example.com", APIKey: testKey}

	for _, tc := range []struct {
		choice string
		asks   bool
		want   client.Config
	}{
		{choice: "repair", asks: true, want: client.Config{}},
		{choice: "exit", want: saved},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			f := newFakeHost(t)
			m := linuxInstall("v0.1.0")
			f.installed(t, m)
			env, path := testHost(t, nil)
			saveConnection(t, path, saved)
			host := f.host(nil)
			host.Env = env.Env
			ui := &fakeUI{selects: map[Question]string{AskExisting: tc.choice}, confirms: map[Question]bool{AskSwitch: true}}

			if err := (&Setup{Host: host, UI: ui}).existing(t.Context(), Installation{Manifest: &m, Service: ServiceActive}); err != nil {
				t.Fatalf("existing: %v", err)
			}
			if got := slices.Contains(ui.asked, AskSwitch); got != tc.asks {
				t.Errorf("asked %v, want the switch asked: %v", ui.asked, tc.asks)
			}
			if got := savedConnection(t, path); got != tc.want {
				t.Errorf("the saved connection is %v, want %v", got, tc.want)
			}
		})
	}
}

// A Mac upgrade replaces the newsyslog file that had root signal a pid the daemon's user can write, and keeps a copy of one setup never wrote.
func TestUpgradeRewritesTheMacRotationFile(t *testing.T) {
	old := strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", "u")
	cases := map[string]struct {
		held     string
		owned    bool
		rewrite  bool
		backedUp bool
		service  string
	}{
		"the old line":         {held: old, owned: true, rewrite: true},
		"an admin's own lines": {held: old + "/var/log/other.log  root:wheel 644 3 100 * -\n", owned: true, rewrite: true, backedUp: true},
		"already current":      {held: newsyslogText("u"), owned: true},
		"not setup's file":     {held: old},
		// Alice installed the service and u runs the upgrade: the line keeps naming the account the daemon runs as.
		"another admin's service": {held: strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", "alice"), owned: true, rewrite: true, service: "alice"},
		// With no UserName in the plist, the data directory's owner or else the person running setup is the account.
		"a service that names no one": {held: old, owned: true, rewrite: true, service: "-"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rs := newReleaseServer(t)
			rs.add("v0.2.0", false, false, true, map[string]string{"shard-darwin-arm64": "#!/bin/sh\necho client v0.2.0\n"})
			f := newFakeHost(t)
			m := Manifest{Version: "v0.1.0", Provider: VZ, StartAtBoot: true, Files: []Owned{
				{Path: "/usr/local/bin/shard", Kind: KindBinary},
				{Path: launchdPlist, Kind: KindService},
			}}
			if c.owned {
				m.Files = append(m.Files, Owned{Path: newsyslog, Kind: KindConfig})
			}
			f.installed(t, m)
			f.write(t, newsyslog, c.held)
			service := cmp.Or(c.service, "u")
			plist := launchdPlistText(service)
			if service == "-" {
				plist = "<plist><dict></dict></plist>"
			}
			f.write(t, launchdPlist, plist)
			h := f.host(rs)
			h.OS, h.Arch = "darwin", "arm64"
			ui := confirming(true)

			if err := (&Setup{Host: h, UI: ui}).upgrade(t.Context(), m, ServiceInactive, ""); err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			want := c.held
			if account := map[bool]string{true: "u", false: service}[service == "-"]; c.rewrite {
				want = newsyslogText(account)
			}
			if got, _ := f.read(t, newsyslog); got != want {
				t.Errorf("%s holds %q, want %q", newsyslog, got, want)
			}
			if listed := slices.Contains(ui.printed, "  "+newsyslog); listed != c.rewrite {
				t.Errorf("the review lists %s: %v, want %v", newsyslog, listed, c.rewrite)
			}
			copies, err := filepath.Glob(filepath.Join(f.root, newsyslog+".bak-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(copies) != map[bool]int{true: 1, false: 0}[c.backedUp] {
				t.Fatalf("copies %v, want one only when the file held lines setup did not write", copies)
			}
			if c.backedUp {
				if got, _ := os.ReadFile(copies[0]); string(got) != c.held {
					t.Errorf("the copy holds %q, want the admin's file %q", got, c.held)
				}
				if !slices.ContainsFunc(ui.printed, func(l string) bool { return strings.Contains(l, "setup keeps a copy at "+newsyslog+".bak-") }) {
					t.Errorf("the review does not name the copy: %q", ui.printed)
				}
			}
		})
	}
}

// macInstall is a current VZ install on a Mac whose service runs as u, with the vz files the daemon wrote, so only the rotation file can be wrong.
func macInstall(t *testing.T, f *fakeHost, rs *releaseServer, held string) (Host, Manifest) {
	t.Helper()
	m := Manifest{Version: "v0.2.0", Provider: VZ, StartAtBoot: true, Files: []Owned{
		{Path: "/usr/local/bin/shard", Kind: KindBinary},
		{Path: launchdPlist, Kind: KindService},
		{Path: newsyslog, Kind: KindConfig},
	}}
	f.installed(t, m)
	f.write(t, launchdPlist, launchdPlistText("u"))
	f.write(t, newsyslog, held)
	h := f.host(rs)
	h.OS, h.Arch, h.Env = "darwin", "arm64", func(string) string { return "u" }
	runtime, err := runtimeFiles(h, VZ)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range runtime {
		f.write(t, p, "x")
	}

	return h, m
}

// v0.1.21's own upgrade records the new version and keeps the old file: repair finds it and replaces it alone, and an upgrade that is up to date points there.
func TestRepairReplacesTheOldMacRotationFile(t *testing.T) {
	old := strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", "u")
	f := newFakeHost(t)
	h, m := macInstall(t, f, nil, old)
	ui := confirming(true)

	if err := (&Setup{Host: h, UI: ui}).repair(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("repair: %v", err)
	}
	said(t, ui, rotationChange{}.problem(), "  Update the log rotation file")
	if got, _ := f.read(t, newsyslog); got != newsyslogText("u") {
		t.Errorf("%s holds %q, want the current file", newsyslog, got)
	}
	if slices.Contains(ui.printed, "  "+verifyDaemonTitle) {
		t.Errorf("repair runs the install steps again for the rotation file alone: %q", ui.printed)
	}
	if again := (&fakeUI{}); (&Setup{Host: h, UI: again}).repair(t.Context(), m, ServiceActive, "") != nil || !slices.Contains(again.printed, "✓ No problems found") {
		t.Errorf("a second repair still finds a problem: %q", again.printed)
	}
}

func TestAnUpToDateUpgradePointsToRepairForTheOldMacRotationFile(t *testing.T) {
	rs := newReleaseServer(t)
	rs.add("v0.2.0", false, false, true, map[string]string{"shard-darwin-arm64": "#!/bin/sh\necho client v0.2.0\n"})
	f := newFakeHost(t)
	h, m := macInstall(t, f, rs, strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", "u"))
	ui := &fakeUI{}

	if err := (&Setup{Host: h, UI: ui}).upgrade(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	said(t, ui, "Up to date: shard v0.2.0.", "Run shard setup again and choose to check or repair the installation.")
}

// An edit made while the review waits is never overwritten: the rewrite checks the file against what the review showed.
func TestTheRotationRewriteStopsIfTheFileChangedAfterTheReview(t *testing.T) {
	f := newFakeHost(t)
	h, m := macInstall(t, f, nil, strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", "u"))
	c, err := ownedRotation(h, m)
	if err != nil || !c.rewrite || c.backup != "" {
		t.Fatalf("plan = %+v, %v; want a rewrite without a copy", c, err)
	}
	edited := c.held + "/var/log/other.log  root:wheel 644 3 100 * -\n"
	f.write(t, newsyslog, edited)

	var p *Problem
	if err := rewriteRotation(t.Context(), h, c); !errors.As(err, &p) {
		t.Fatalf("rewrite = %v, want a Problem", err)
	}
	if got, _ := f.read(t, newsyslog); got != edited {
		t.Errorf("%s holds %q, want the edit kept", newsyslog, got)
	}
}

// A shard.conf the manifest does not record is never read, so a hand-managed one root alone can read blocks no upgrade.
func TestAnUnrecordedRotationFileIsNotRead(t *testing.T) {
	f := newFakeHost(t)
	h, m := macInstall(t, f, nil, "managed by hand\n")
	m.Files = slices.DeleteFunc(m.Files, func(o Owned) bool { return o.Path == newsyslog })
	if err := os.Chmod(filepath.Join(f.root, newsyslog), 0); err != nil {
		t.Fatal(err)
	}

	if c, err := ownedRotation(h, m); err != nil || c.rewrite {
		t.Fatalf("ownedRotation = %+v, %v; want nothing to do and no read", c, err)
	}
}

// An upgrade an older CLI ran records the new version without the shutdown unit, so the up-to-date answer points to repair.
func TestUpToDateWithoutTheShutdownUnitPointsToRepair(t *testing.T) {
	rs := newReleaseServer(t)
	rs.add("v0.2.0", false, false, true, map[string]string{"shard-linux-amd64": "#!/bin/sh\necho client v0.2.0\n", "shard-init-linux-amd64": "new init"})
	f := newFakeHost(t)
	m := preShutdownInstall("v0.2.0")
	f.installed(t, m)
	ui := confirming(true)

	if err := (&Setup{Host: f.host(rs), UI: ui}).upgrade(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	said(t, ui, "Up to date: shard v0.2.0.", shutdownUnitProblem, "Run shard setup again and choose to check or repair the installation.")
}

// A repair of an installation that lacks only the shutdown unit installs it, owns it, and touches nothing else.
func TestRepairAddsAMissingShutdownUnit(t *testing.T) {
	f := newFakeHost(t)
	f.isActive = "active"
	m := preShutdownInstall("v0.2.0")
	f.installed(t, m)
	ui := confirming(true)

	if err := (&Setup{Host: f.host(nil), UI: ui}).repair(t.Context(), m, ServiceActive, ""); err != nil {
		t.Fatalf("repair: %v", err)
	}
	said(t, ui, "  "+shutdownUnitProblem, "  "+shutdownStepTitle)
	if unit, ok := f.read(t, shutdownUnit); !ok || unit != shutdownUnitTemplate || !f.called("systemctl enable --now shard-shutdown.service") {
		t.Fatalf("the unit is %q (present %t) with calls %v, want it installed and started", unit, ok, f.calls)
	}
	if f.called("systemctl restart") || f.called("systemctl enable shard.service") {
		t.Fatalf("calls = %v, want shard.service left alone", f.calls)
	}
	got, _, err := LoadManifest(f.host(nil))
	if err != nil || !slices.ContainsFunc(got.Files, func(o Owned) bool { return o.Path == shutdownUnit }) {
		t.Fatalf("manifest = %+v, %v, want the shutdown unit owned", got, err)
	}
}
