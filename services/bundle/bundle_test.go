package bundle_test

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/runspec"
)

const guestReadyFile = "/.shard/started"

// Build only records the supervisor path, so the tests never need a real binary there.
const supervisorPath = "/usr/local/bin/shard-init"

// PID 1 runs nothing of the image's until the daemon asks, so its argv is the supervisor's flags alone.
func TestBuildRunsTheSupervisorAlone(t *testing.T) {
	_, got := build(t, models.SandboxSpec{}, models.ImageConfig{Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "true"}, User: "app"})

	want := []string{bundle.GuestInitPath, "-ready-file", guestReadyFile}
	if !slices.Equal(got.Process.Args, want) {
		t.Errorf("got args %v, want %v", got.Process.Args, want)
	}
}

func TestBuildBindsTheSupervisorReadOnly(t *testing.T) {
	b, got := build(t, models.SandboxSpec{}, models.ImageConfig{})

	init := mountAt(t, got, bundle.GuestInitPath)
	if init.Source != supervisorPath {
		t.Errorf("got the supervisor from %q, want %q", init.Source, supervisorPath)
	}
	if !slices.Contains(init.Options, "ro") {
		t.Errorf("the supervisor mount is not read-only: %v", init.Options)
	}

	// The bind of the parent must come first, or the runtime has nowhere to put the supervisor.
	shard := mountAt(t, got, "/.shard")
	if indexOfMount(got, "/.shard") > indexOfMount(got, bundle.GuestInitPath) {
		t.Error("/.shard is mounted after /.shard/init")
	}

	// The exit file sits at the state directory root, off the /.shard bind mount and off the disk, so the guest cannot forge or fill it.
	stateDir := filepath.Dir(filepath.Dir(shard.Source))
	if want := filepath.Join(stateDir, "exit.json"); b.ExitFile != want {
		t.Errorf("got the exit file at %q, want %q", b.ExitFile, want)
	}
	if strings.HasPrefix(b.ExitFile, shard.Source+string(filepath.Separator)) {
		t.Errorf("the exit file %q is under the /.shard bind mount %q, so the guest can reach it", b.ExitFile, shard.Source)
	}
	// The handshake lands inside the bind mount, and the host reads it to learn the supervisor came up.
	if want := filepath.Join(shard.Source, "started"); b.ReadyFile != want {
		t.Errorf("got the ready file at %q, want %q", b.ReadyFile, want)
	}
}

// The host follows each process log by path, so the logs sit on the disk and off /.shard, where guest root could swap the directory for a link.
func TestBuildBindsTheProcessLogsOffTheShardDir(t *testing.T) {
	b, got := build(t, newSpec(t), models.ImageConfig{})

	logs := mountAt(t, got, "/.shard/logs")
	if logs.Source != b.Logs {
		t.Errorf("got the logs from %q, want %q", logs.Source, b.Logs)
	}
	if indexOfMount(got, "/.shard") > indexOfMount(got, "/.shard/logs") {
		t.Error("/.shard is mounted after /.shard/logs")
	}
	shard := mountAt(t, got, "/.shard")
	if strings.HasPrefix(b.Logs, shard.Source+string(filepath.Separator)) {
		t.Errorf("the logs %q sit under the /.shard bind mount %q", b.Logs, shard.Source)
	}
	if !strings.HasPrefix(b.Logs, b.Disk+string(filepath.Separator)) {
		t.Errorf("the logs %q sit off the disk %q, so a process could fill the host", b.Logs, b.Disk)
	}
	for _, dir := range []string{b.Logs, filepath.Join(shard.Source, "logs")} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if mode := info.Mode().Perm(); mode != 0o700 {
			t.Errorf("%s is %o, want 700", dir, mode)
		}
	}
}

func TestBuildRootIsWritableAndRelative(t *testing.T) {
	b, got := build(t, models.SandboxSpec{}, models.ImageConfig{})

	if got.Root.Path != "rootfs" {
		t.Errorf("got root path %q, want rootfs", got.Root.Path)
	}
	// A read-only root is what runsc spec gives you, and it is what makes shard-init fail to record an exit.
	if got.Root.Readonly {
		t.Error("the root is read-only, so the sandbox cannot write its own layer")
	}
	if want := filepath.Join(b.Dir, "rootfs"); b.RootFS != want {
		t.Errorf("got rootfs %q, want %q", b.RootFS, want)
	}
}

func TestBuildCreatesTheOverlayLayers(t *testing.T) {
	b, _ := build(t, models.SandboxSpec{}, models.ImageConfig{})

	for _, dir := range []string{b.RootFS, b.Upper, b.Work} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Errorf("%s is not a directory", dir)
		}
	}

	// Overlay takes the mode of the guest root from the upper layer, so a non-root user must traverse it.
	info, err := os.Stat(b.Upper)
	if err != nil {
		t.Fatalf("stat the upper layer: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("got the upper layer mode %o, want 755", info.Mode().Perm())
	}
}

// A non-root user runs /.shard/init, which sysbox looks up as that user, and cannot list or change /.shard (SHARD-415).
func TestAnyGuestUserTraversesTheShardDirAndNoneChangesIt(t *testing.T) {
	b, _ := build(t, models.SandboxSpec{}, models.ImageConfig{})

	info, err := os.Stat(b.ShardDir)
	if err != nil {
		t.Fatalf("stat the shard directory: %v", err)
	}
	if info.Mode().Perm() != 0o751 {
		t.Errorf("got the shard directory mode %o, want 751", info.Mode().Perm())
	}
}

func TestBuildAddsAPathWhenTheImageHasNone(t *testing.T) {
	_, got := build(t, models.SandboxSpec{}, models.ImageConfig{Env: []string{"TZ=UTC"}})

	if !slices.ContainsFunc(got.Process.Env, func(e string) bool { return strings.HasPrefix(e, "PATH=/usr/local/sbin:") }) {
		t.Errorf("got env %v, want a default PATH", got.Process.Env)
	}
}

func TestBuildResolvesANamedUserFromTheImage(t *testing.T) {
	_, got := build(t, models.SandboxSpec{}, models.ImageConfig{User: "app"})

	if want := "1000:2000"; userArg(t, got) != want {
		t.Errorf("got the user %q, want %q", userArg(t, got), want)
	}
}

func TestBuildResolvesAUserAndGroupPair(t *testing.T) {
	_, got := build(t, models.SandboxSpec{User: "app:staff"}, models.ImageConfig{User: "root"})

	if want := "1000:50"; userArg(t, got) != want {
		t.Errorf("got the user %q, want %q", userArg(t, got), want)
	}
}

func TestBuildResolvesNumericIds(t *testing.T) {
	_, got := build(t, models.SandboxSpec{User: "65534:65534"}, models.ImageConfig{})

	if want := "65534:65534"; userArg(t, got) != want {
		t.Errorf("got the user %q, want %q", userArg(t, got), want)
	}
}

// A numeric USER must pick up the primary group of its passwd entry, the way runc does.
func TestBuildResolvesANumericUserThroughPasswd(t *testing.T) {
	_, got := build(t, models.SandboxSpec{User: "1000"}, models.ImageConfig{})

	if want := "1000:2000"; userArg(t, got) != want {
		t.Errorf("got the user %q, want %q from the passwd entry", userArg(t, got), want)
	}
}

func TestBuildAcceptsANumericUserTheImageDoesNotList(t *testing.T) {
	_, got := build(t, models.SandboxSpec{User: "4242"}, models.ImageConfig{})

	if want := "4242:0"; userArg(t, got) != want {
		t.Errorf("got the user %q, want %q", userArg(t, got), want)
	}
}

func TestBuildResolvesRoot(t *testing.T) {
	_, got := build(t, models.SandboxSpec{User: "root"}, models.ImageConfig{})

	if want := "0:0"; userArg(t, got) != want {
		t.Errorf("got the user %q, want %q", userArg(t, got), want)
	}
}

// The supervisor writes into root owned directories, so it must never drop its own ids.
func TestBuildLeavesTheSupervisorAsRoot(t *testing.T) {
	_, got := build(t, models.SandboxSpec{User: "app"}, models.ImageConfig{})

	if got.Process.User.UID != 0 || got.Process.User.GID != 0 {
		t.Errorf("the OCI process runs as %d:%d, want root", got.Process.User.UID, got.Process.User.GID)
	}
}

// An image's sudo or setuid helper works, as on Docker; the bounding set still caps what it gains.
func TestBuildLetsASetuidBinaryGainPrivileges(t *testing.T) {
	_, got := build(t, models.SandboxSpec{}, models.ImageConfig{})

	if got.Process.NoNewPrivileges {
		t.Error("the bundle sets noNewPrivileges, so sudo in the image cannot work")
	}
	if !slices.Contains(got.Process.Capabilities.Bounding, "CAP_SETUID") || slices.Contains(got.Process.Capabilities.Bounding, "CAP_SYS_ADMIN") {
		t.Errorf("the bounding set is %v, want runc's defaults, which cap what a setuid binary gains", got.Process.Capabilities.Bounding)
	}
}

func TestBuildRecordsNoUserWhenNothingAsksForOne(t *testing.T) {
	_, got := build(t, models.SandboxSpec{}, models.ImageConfig{})

	for _, key := range []string{userKey, groupsKey} {
		if value, ok := got.Annotations[key]; ok {
			t.Errorf("got the annotation %s=%q, want none", key, value)
		}
	}
}

// Dropping to a user means adopting its whole identity, so the image's group file comes along too.
func TestBuildPassesTheSecondaryGroups(t *testing.T) {
	cases := map[string]struct{ user, want string }{
		// The primary gid leads the set, then the groups whose member list names the user.
		"a name":         {user: "app", want: "2000,50,10"},
		"a named group":  {user: "app:staff", want: "50,10"},
		"an unlisted id": {user: "4242", want: "0"},
		"root":           {user: "root", want: "0"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, got := build(t, models.SandboxSpec{User: c.user}, models.ImageConfig{})

			if identityOf(t, got, groupsKey) != c.want {
				t.Errorf("got the groups %q, want %q", identityOf(t, got, groupsKey), c.want)
			}
		})
	}
}

// userKey and groupsKey are where config.json keeps the identity every process and exec drops to.
const (
	userKey   = "dev.shard.user"
	groupsKey = "dev.shard.groups"
)

// userArg reads the ids every process and exec drops to by default.
func userArg(t *testing.T, got specs.Spec) string {
	t.Helper()

	return identityOf(t, got, userKey)
}

func identityOf(t *testing.T, got specs.Spec, key string) string {
	t.Helper()

	value, ok := got.Annotations[key]
	if !ok {
		t.Fatalf("got annotations %v, want %s", got.Annotations, key)
	}

	return value
}

func TestBuildRefusesALayerPathOverlayfsCannotParse(t *testing.T) {
	spec := newSpec(t)
	spec.StateDir = filepath.Join(spec.StateDir, "state:dir")
	spec = runspec.Resolve(spec, models.ImageConfig{})

	if _, err := newService(t).Build(spec); err == nil {
		t.Fatal("Build accepted a state directory overlayfs would read as two layers")
	}
}

func TestNewRefusesAnEmptySupervisorPath(t *testing.T) {
	if _, err := bundle.New(""); err == nil {
		t.Fatal("New accepted a service with no supervisor")
	}
}

func TestBuildRefusesAUserTheImageDoesNotHave(t *testing.T) {
	spec := newSpec(t)
	spec = runspec.Resolve(spec, models.ImageConfig{User: "ghost"})

	_, err := newService(t).Build(spec)
	if err == nil {
		t.Fatal("Build accepted a user that is not in the image passwd")
	}
}

func TestBuildJoinsTheNetworkNamespace(t *testing.T) {
	spec := models.SandboxSpec{Network: models.NetworkSpec{NetnsPath: "/var/run/netns/shard-1"}}
	b, got := build(t, spec, models.ImageConfig{})

	i := slices.IndexFunc(got.Linux.Namespaces, func(n specs.LinuxNamespace) bool { return n.Type == specs.NetworkNamespace })
	if i < 0 {
		t.Fatal("the bundle has no network namespace")
	}
	if got.Linux.Namespaces[i].Path != "/var/run/netns/shard-1" {
		t.Errorf("got netns path %q, want /var/run/netns/shard-1", got.Linux.Namespaces[i].Path)
	}
	// A port forward dials in the namespace config.json names, which nothing else records.
	runtime, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}
	if runtime.NetnsPath != "/var/run/netns/shard-1" {
		t.Errorf("Runtime reports the netns %q, want /var/run/netns/shard-1", runtime.NetnsPath)
	}
}

func TestBuildCapsTheCPUFeaturesOnlyOnAnX86Host(t *testing.T) {
	_, got := build(t, models.SandboxSpec{}, models.ImageConfig{})

	if _, ok := got.Annotations["dev.gvisor.internal.cpufeatures"]; ok != (runtime.GOARCH == "amd64") {
		t.Errorf("on %s the bundle carries the cpu feature cap: %v", runtime.GOARCH, ok)
	}
}

func TestBuildCarriesTheResourceLimits(t *testing.T) {
	spec := models.SandboxSpec{Resources: models.Resources{MemoryMiB: 512, VCPUs: 2}}
	_, got := build(t, spec, models.ImageConfig{})

	if got.Linux.Resources.Memory == nil || *got.Linux.Resources.Memory.Limit != 512*1024*1024 {
		t.Errorf("got memory %v, want 536870912", got.Linux.Resources.Memory)
	}
	if got.Linux.Resources.CPU == nil || *got.Linux.Resources.CPU.Quota != 200000 {
		t.Errorf("got cpu %v, want a quota of 200000", got.Linux.Resources.CPU)
	}
	if got.Linux.Resources.Pids == nil || *got.Linux.Resources.Pids.Limit != bundle.PidsMax {
		t.Errorf("got pids %v, want the fixed %d", got.Linux.Resources.Pids, bundle.PidsMax)
	}
}

func TestBuildIsAValidRuntimeSpec(t *testing.T) {
	_, got := build(t, models.SandboxSpec{ID: "s-1", Name: "web"}, models.ImageConfig{})

	if got.Version != specs.Version {
		t.Errorf("got ociVersion %q, want %q", got.Version, specs.Version)
	}
	if got.Root == nil || got.Process == nil || got.Linux == nil {
		t.Fatal("the spec is missing root, process or linux")
	}
	if got.Hostname != "web" {
		t.Errorf("got hostname %q, want web", got.Hostname)
	}
	if got.Process.Cwd != "/" {
		t.Errorf("got cwd %q, want /", got.Process.Cwd)
	}
	// Every destination must be absolute, and the runtime applies them in order.
	for _, m := range got.Mounts {
		if !filepath.IsAbs(m.Destination) {
			t.Errorf("mount destination %q is not absolute", m.Destination)
		}
	}
}

// An exec or a process with no user of its own runs as the sandbox does, and config.json is the only record of it.
func TestRuntimeReadsBackTheUserEveryProcessRunsAs(t *testing.T) {
	b, _ := build(t, models.SandboxSpec{User: "app"}, models.ImageConfig{})

	runtime, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}

	if runtime.User != "1000:2000" {
		t.Errorf("Runtime reports the user %q, want 1000:2000", runtime.User)
	}
	// An exec into the sandbox adopts the same identity, and the groups are half of what that means.
	if want := []uint32{2000, 50, 10}; !slices.Equal(runtime.Groups, want) {
		t.Errorf("Runtime reports the groups %v, want %v", runtime.Groups, want)
	}
}

// Nobody named a user, so nothing may claim one: an empty answer is what makes the exec run as root.
func TestRuntimeReportsNoUserWhenNobodyNamedOne(t *testing.T) {
	b, _ := build(t, models.SandboxSpec{}, models.ImageConfig{})

	runtime, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}

	if runtime.User != "" {
		t.Errorf("Runtime reports the user %q, want none", runtime.User)
	}
	if runtime.Groups != nil {
		t.Errorf("Runtime reports the groups %v, want none", runtime.Groups)
	}
}

// SHARD-764: runc made the cwd under the daemon's umask 0077, so shard-init gets the work directory and runc a cwd that is there.
func TestTheSupervisorGetsTheWorkDirectoryAndRuntimeReadsItBack(t *testing.T) {
	b, got := build(t, models.SandboxSpec{}, models.ImageConfig{WorkDir: "/work/deep"})

	if got.Process.Cwd != "/" {
		t.Errorf("got cwd %q, want / so runc makes nothing", got.Process.Cwd)
	}
	if i := slices.Index(got.Process.Args, "-workdir"); i < 0 || i+1 >= len(got.Process.Args) || got.Process.Args[i+1] != "/work/deep" {
		t.Errorf("got args %v, want -workdir /work/deep", got.Process.Args)
	}
	runtime, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}
	if runtime.WorkDir != "/work/deep" {
		t.Errorf("Runtime reports the work directory %q, want /work/deep for an exec with none of its own", runtime.WorkDir)
	}
}

func TestBuildTwiceLeavesTheSameBundle(t *testing.T) {
	svc := newService(t)
	spec := runspec.Resolve(newSpec(t), models.ImageConfig{})

	first, err := svc.Build(spec)
	if err != nil {
		t.Fatalf("first Build: %v", err)
	}
	before := readFile(t, filepath.Join(first.Dir, "config.json"))

	if _, err := svc.Build(spec); err != nil {
		t.Fatalf("second Build: %v", err)
	}

	if after := readFile(t, filepath.Join(first.Dir, "config.json")); after != before {
		t.Error("a second Build changed config.json")
	}
}

func build(t *testing.T, spec models.SandboxSpec, cfg models.ImageConfig) (bundle.Bundle, specs.Spec) {
	t.Helper()

	base := newSpec(t)
	if spec.ID == "" {
		spec.ID = base.ID
	}
	if spec.StateDir == "" {
		spec.StateDir = base.StateDir
	}
	if spec.RootFS == "" {
		spec.RootFS = base.RootFS
	}

	b, err := newService(t).Build(runspec.Resolve(spec, cfg))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	var got specs.Spec
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(b.Dir, "config.json"))), &got); err != nil {
		t.Fatalf("the bundle config.json does not parse as a runtime spec: %v", err)
	}

	return b, got
}

func newService(t *testing.T) *bundle.Service {
	t.Helper()

	svc, err := bundle.New(supervisorPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return svc
}

// newSpec gives a state directory and an image rootfs whose passwd and group name one user.
func newSpec(t *testing.T) models.SandboxSpec {
	t.Helper()

	rootfs := filepath.Join(t.TempDir(), "rootfs")
	if err := os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755); err != nil {
		t.Fatalf("create the image rootfs: %v", err)
	}

	write(t, filepath.Join(rootfs, "etc/passwd"), "root:x:0:0:root:/root:/bin/sh\napp:x:1000:2000::/home/app:/bin/sh\n")
	write(t, filepath.Join(rootfs, "etc/group"), "root:x:0:\nstaff:x:50:app\nwheel:x:10:app\n")

	return models.SandboxSpec{ID: "s-test", StateDir: t.TempDir(), RootFS: rootfs}
}

func write(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(content)
}

func mountAt(t *testing.T, spec specs.Spec, destination string) specs.Mount {
	t.Helper()

	i := indexOfMount(spec, destination)
	if i < 0 {
		t.Fatalf("the bundle has no mount at %s", destination)
	}

	return spec.Mounts[i]
}

func indexOfMount(spec specs.Spec, destination string) int {
	return slices.IndexFunc(spec.Mounts, func(m specs.Mount) bool { return m.Destination == destination })
}

// The guest resolver reads these two files, and neither netstack nor a microVM resolves a name.
func TestBuildWritesTheResolverConfigIntoTheWritableLayer(t *testing.T) {
	spec := models.SandboxSpec{Name: "amber-otter", Network: models.NetworkSpec{
		Address:     netip.MustParsePrefix("10.87.0.2/16"),
		Nameservers: []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")},
	}}

	b, _ := build(t, spec, models.ImageConfig{})

	if got := readFile(t, filepath.Join(b.Upper, "etc/resolv.conf")); got != "nameserver 1.1.1.1\nnameserver 8.8.8.8\n" {
		t.Errorf("got resolv.conf %q", got)
	}

	hosts := readFile(t, filepath.Join(b.Upper, "etc/hosts"))
	for _, want := range []string{"127.0.0.1\tlocalhost", "10.87.0.2\tamber-otter"} {
		if !strings.Contains(hosts, want) {
			t.Errorf("the hosts file has no %q:\n%s", want, hosts)
		}
	}
}

// SHARD-764: setup's unit runs the daemon under umask 0077, and a 0700 /etc broke every non-root reader and apt.
func TestBuildMakesTheLayerFilesWorldReadablePastTheDaemonUmask(t *testing.T) {
	spec := newSpec(t)
	if err := os.MkdirAll(filepath.Join(spec.RootFS, "etc/ssl/certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(spec.RootFS, "etc/ssl/certs/ca-certificates.crt"), imageRoots)
	spec.ProxyCA = []byte(proxyCA)
	spec.Network = models.NetworkSpec{
		Address:     netip.MustParsePrefix("10.87.0.2/16"),
		Nameservers: []netip.Addr{netip.MustParseAddr("1.1.1.1")},
	}
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })

	b, _ := build(t, spec, models.ImageConfig{})

	modes := map[string]os.FileMode{
		"etc":                               0o755,
		"etc/ssl":                           0o755,
		"etc/ssl/certs":                     0o755,
		"etc/resolv.conf":                   0o644,
		"etc/hosts":                         0o644,
		"etc/ssl/certs/ca-certificates.crt": 0o644,
	}
	for name, want := range modes {
		info, err := os.Stat(filepath.Join(b.Upper, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %#o, want %#o", name, got, want)
		}
	}
}

// A sandbox with no network keeps whatever the image shipped, rather than an empty resolv.conf.
func TestBuildLeavesTheImageResolverConfigAloneWithoutANetwork(t *testing.T) {
	b, _ := build(t, models.SandboxSpec{}, models.ImageConfig{})

	if _, err := os.Stat(filepath.Join(b.Upper, "etc/resolv.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %v, want no resolv.conf in the writable layer", err)
	}
}

// TestTheCgroupSitsUnderOneShardParent pins SHARD-98: nothing of shard's lands at the cgroup root.
func TestTheCgroupSitsUnderOneShardParent(t *testing.T) {
	_, spec := build(t, models.SandboxSpec{ID: "amber-otter-1a2b"}, models.ImageConfig{})

	if got, want := spec.Linux.CgroupsPath, "/shard/amber-otter-1a2b"; got != want {
		t.Errorf("cgroupsPath is %q, want %q", got, want)
	}
}

// TestRuntimeReadsTheRestartSpecBack pins what a start after a stop needs from config.json alone.
func TestRuntimeReadsTheRestartSpecBack(t *testing.T) {
	rootfs := t.TempDir()
	b, _ := build(t, models.SandboxSpec{
		RootFS:    rootfs,
		Resources: models.Resources{MemoryMiB: 256, VCPUs: 2},
	}, models.ImageConfig{})

	rt, err := b.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}

	if rt.RootFS != rootfs {
		t.Errorf("RootFS is %q", rt.RootFS)
	}
	// Every sandbox carries a disk bound, so a restart reads back the default the spec never named.
	if want := (models.Resources{MemoryMiB: 256, VCPUs: 2, DiskMiB: bundle.DefaultDiskMiB}); rt.Resources != want {
		t.Errorf("Resources are %+v, want %+v", rt.Resources, want)
	}
}

// The gVisor bundle must not change by a byte: no user namespace and no id mapping unless the spec asks.
func TestBuildJoinsNoUserNamespaceUnlessAsked(t *testing.T) {
	spec := models.SandboxSpec{Network: models.NetworkSpec{NetnsPath: "/var/run/netns/shard-1"}}
	_, got := build(t, spec, models.ImageConfig{})

	if slices.ContainsFunc(got.Linux.Namespaces, func(n specs.LinuxNamespace) bool { return n.Type == specs.UserNamespace }) {
		t.Error("the bundle joins a user namespace nothing asked for")
	}
	if got.Linux.UIDMappings != nil || got.Linux.GIDMappings != nil {
		t.Errorf("the bundle maps ids %v %v, want none", got.Linux.UIDMappings, got.Linux.GIDMappings)
	}
}

func TestBuildJoinsTheUserNamespaceThatOwnsTheNetns(t *testing.T) {
	spec := models.SandboxSpec{Network: models.NetworkSpec{
		NetnsPath: "/var/run/netns/shard-1",
		Userns:    models.UserNamespace{Path: "/var/run/shard/userns/shard-1", HostID: 165536, Size: 65536},
	}}
	_, got := build(t, spec, models.ImageConfig{})

	i := slices.IndexFunc(got.Linux.Namespaces, func(n specs.LinuxNamespace) bool { return n.Type == specs.UserNamespace })
	if i < 0 {
		t.Fatal("the bundle joins no user namespace")
	}
	if got.Linux.Namespaces[i].Path != "/var/run/shard/userns/shard-1" {
		t.Errorf("userns path %q, want /var/run/shard/userns/shard-1", got.Linux.Namespaces[i].Path)
	}

	want := []specs.LinuxIDMapping{{ContainerID: 0, HostID: 165536, Size: 65536}}
	if !slices.Equal(got.Linux.UIDMappings, want) || !slices.Equal(got.Linux.GIDMappings, want) {
		t.Errorf("mappings %v %v, want %v for both", got.Linux.UIDMappings, got.Linux.GIDMappings, want)
	}
}

// An image removed after the pull leaves nothing to stack over, and the refusal carries the sentinel a route answers (SHARD-585).
func TestBuildRefusesAnImageGoneFromTheHost(t *testing.T) {
	spec := newSpec(t)
	if err := os.RemoveAll(spec.RootFS); err != nil {
		t.Fatal(err)
	}

	_, err := newService(t).Build(spec)
	if !errors.Is(err, models.ErrImageGone) || !strings.Contains(err.Error(), spec.ID) {
		t.Errorf("Build over a gone rootfs = %v, want the sandbox named and models.ErrImageGone", err)
	}
}
