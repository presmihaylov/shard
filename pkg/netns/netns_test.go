package netns

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fake stands in for ip: it records the argv it was called with, then prints what a test asked for.
func fake(t *testing.T, stdout, stderr string, exitCode int) (*Manager, string) {
	t.Helper()

	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv")
	binary := filepath.Join(dir, "ip")

	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argvFile + "\n" +
		"printf '%s' '" + stdout + "'\n" +
		"printf '%s' '" + stderr + "' >&2\n" +
		"exit " + strconv.Itoa(exitCode) + "\n"

	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatalf("write the fake ip: %v", err)
	}

	return &Manager{ipPath: binary, nftPath: binary}, argvFile
}

// fakeFailing stands in for ip when only some of a verb's calls must fail: it fails the ones whose
// argv contains needle, and succeeds for the rest.
func fakeFailing(t *testing.T, needle, stderr string, exitCode int) *Manager {
	t.Helper()

	binary := filepath.Join(t.TempDir(), "ip")

	script := "#!/bin/sh\ncase \" $* \" in\n  *' " + needle + " '*)\n    printf '%s' '" + stderr +
		"' >&2\n    exit " + strconv.Itoa(exitCode) + "\n    ;;\nesac\nexit 0\n"

	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatalf("write the fake ip: %v", err)
	}

	return &Manager{ipPath: binary, nftPath: binary}
}

// fakeBridge stands in for the kernel's view of a bridge that follows its ports.
func fakeBridge(t *testing.T, name string) string {
	t.Helper()

	classNet := t.TempDir()
	if err := os.Mkdir(filepath.Join(classNet, name), 0o755); err != nil {
		t.Fatalf("make the fake bridge: %v", err)
	}
	for attribute, value := range map[string]string{"address": "7a:00:00:00:00:01", "addr_assign_type": "1"} {
		if err := os.WriteFile(filepath.Join(classNet, name, attribute), []byte(value+"\n"), 0o644); err != nil {
			t.Fatalf("write the fake %s: %v", attribute, err)
		}
	}

	return classNet
}

func argv(t *testing.T, path string) []string {
	t.Helper()

	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the fake ip recorded no argv: %v", err)
	}

	return strings.Split(strings.TrimSuffix(string(blob), "\n"), "\n")
}

func TestNewRefusesAHostThatIsNotLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("this host is Linux, so New is expected to succeed")
	}

	_, err := New()
	if !errors.Is(err, ErrNotLinux) {
		t.Fatalf("got %v, want ErrNotLinux off Linux", err)
	}
}

func TestNamespacePathIsWhereIproute2BindsIt(t *testing.T) {
	if got := NamespacePath("amber-otter-1a2b"); got != "/var/run/netns/amber-otter-1a2b" {
		t.Errorf("got %q, want the path under %s", got, RunDir)
	}
}

// The driver refuses an object that is already there rather than adopting it: only the caller holding
// the lease knows whether what a crashed run left behind is its own.
func TestAddNamespaceReportsOneThatExists(t *testing.T) {
	m, _ := fake(t, "", "Cannot create namespace file \"/var/run/netns/x\": File exists", 1)

	if err := m.AddNamespace(t.Context(), "x"); !errors.Is(err, ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
}

func TestDeleteNamespaceAcceptsOneThatIsGone(t *testing.T) {
	m, _ := fake(t, "", "Cannot remove namespace file \"/var/run/netns/x\": No such file or directory", 1)

	if err := m.DeleteNamespace(t.Context(), "x"); err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}
}

// iproute2 has two phrasings for a link that is gone, and a start after a stop races into the second.
func TestDeleteLinkAcceptsOneThatIsGone(t *testing.T) {
	for _, message := range []string{`Cannot find device "shardv2"`, "RTNETLINK answers: No such device"} {
		m, _ := fake(t, "", message, 1)

		if err := m.DeleteLink(t.Context(), "shardv2"); err != nil {
			t.Fatalf("DeleteLink on %q: %v", message, err)
		}
	}
}

func TestAddVethReportsAPairThatExists(t *testing.T) {
	m, _ := fake(t, "", "RTNETLINK answers: File exists", 2)

	if err := m.AddVeth(t.Context(), "shardv2", "eth0", "x"); !errors.Is(err, ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
}

// The bridge is shared by every sandbox, so the second shard process to start must not fail on it.
func TestEnsureBridgeAcceptsABridgeThatExists(t *testing.T) {
	m := fakeFailing(t, "add", "RTNETLINK answers: File exists", 2)
	m.classNet = fakeBridge(t, "shard0")

	if err := m.EnsureBridge(t.Context(), "shard0", netip.MustParsePrefix("10.87.0.1/16")); err != nil {
		t.Fatalf("EnsureBridge: %v", err)
	}
}

// The bridge waits for its caller to bring it up, so it carries nothing before the rules that judge it are in.
func TestEnsureBridgeLeavesTheBridgeDown(t *testing.T) {
	m, argvFile := fake(t, "", "", 0)
	m.classNet = fakeBridge(t, "shard0")

	if err := m.EnsureBridge(t.Context(), "shard0", netip.MustParsePrefix("10.87.0.1/16")); err != nil {
		t.Fatalf("EnsureBridge: %v", err)
	}
	if got := strings.Join(argv(t, argvFile), " "); got != "addr add 10.87.0.1/16 dev shard0" {
		t.Errorf("the last call was %q, want the address and no link set up", got)
	}
}

func TestEnsureBridgePinsTheMACTheBridgeHas(t *testing.T) {
	m := fakeFailing(t, "7a:00:00:00:00:01", "RTNETLINK answers: Operation not permitted", 2)
	m.classNet = fakeBridge(t, "shard0")

	err := m.EnsureBridge(t.Context(), "shard0", netip.MustParsePrefix("10.87.0.1/16"))
	if err == nil {
		t.Fatal("EnsureBridge never set the MAC the bridge has, so the kernel still moves it with the ports")
	}
}

func TestSetDownTakesTheLinkDown(t *testing.T) {
	m, argvFile := fake(t, "", "", 0)

	if err := m.SetDown(t.Context(), "shard0"); err != nil {
		t.Fatalf("SetDown: %v", err)
	}
	if got := strings.Join(argv(t, argvFile), " "); got != "link set shard0 down" {
		t.Errorf("argv = %q", got)
	}
}

// The listing leaves out set elements, whose timeouts count down, so two listings of an untouched table match.
func TestListTableReadsTheTableWithoutSetElements(t *testing.T) {
	m, argvFile := fake(t, "table inet shard {\n}", "", 0)

	listed, found, err := m.ListTable(t.Context(), "inet", "shard")
	if err != nil || !found {
		t.Fatalf("ListTable = %v, %v", found, err)
	}
	if listed != "table inet shard {\n}" {
		t.Errorf("listed %q", listed)
	}
	if got := strings.Join(argv(t, argvFile), " "); got != "--terse list table inet shard" {
		t.Errorf("argv = %q", got)
	}
}

func TestListTableReportsATableThatIsGone(t *testing.T) {
	m, _ := fake(t, "", "Error: No such file or directory; did you mean table 'filter' in family inet?", 1)

	_, found, err := m.ListTable(t.Context(), "inet", "shard")
	if err != nil || found {
		t.Fatalf("ListTable = %v, %v, want a table that is gone and no error", found, err)
	}
}

// A listing that failed says nothing about the table, so the caller sees the failure rather than a table that is gone.
func TestListTableReturnsAFailure(t *testing.T) {
	m, _ := fake(t, "", "Error: Operation not permitted", 1)

	if _, found, err := m.ListTable(t.Context(), "inet", "shard"); err == nil || found {
		t.Fatalf("ListTable = %v, %v, want the failure", found, err)
	}
}

// Everything else must still surface, or a broken host would look like an idempotent call.
func TestAFailureThatIsNeitherReachesTheCaller(t *testing.T) {
	m, _ := fake(t, "", "RTNETLINK answers: Operation not permitted", 2)

	err := m.SetUp(t.Context(), "shardv2")
	if err == nil {
		t.Fatal("SetUp hid a failure")
	}
	if errors.Is(err, ErrExists) || errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want neither ErrExists nor ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "Operation not permitted") {
		t.Errorf("got %v, want the message ip printed", err)
	}
}

// The public text keeps the binary and a known errno, and leaves every other reason, which may hold a host path or address, to the daemon log.
func TestAFailureNamesTheBinaryAndOnlyAKnownReasonInPublic(t *testing.T) {
	cases := map[string]struct{ stderr, want string }{
		"ip":             {"RTNETLINK answers: Operation not permitted", "ip failed: Operation not permitted"},
		"nft":            {"/dev/stdin:3:1-20: Error: Could not process rule: No such file or directory\nadd rule inet shard forward ip saddr 10.87.0.2 accept\n^^^^", "ip failed: No such file or directory"},
		"a host path":    {`Cannot create namespace file "/var/run/netns/synthetic": Permission denied`, "ip failed: Permission denied"},
		"unknown reason": {`Error: any valid prefix is expected rather than "10.87.0.300/16".`, "ip failed; the daemon log has the cause"},
		"no stderr":      {"", "ip failed; the daemon log has the cause"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m, _ := fake(t, "", c.stderr, 2)

			failed, ok := errors.AsType[*CommandError](m.SetUp(t.Context(), "shardv2"))
			if !ok {
				t.Fatal("SetUp failed with no CommandError")
			}
			if got := failed.Public(); got != c.want {
				t.Errorf("Public() = %q, want %q", got, c.want)
			}
		})
	}
}

// An ip that cannot run prints no stderr, and its exec error names the host path, so only the daemon log sees it.
func TestABinaryThatCannotRunKeepsItsPathOutOfPublic(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "ip")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("write the fake ip: %v", err)
	}
	m := &Manager{ipPath: binary, nftPath: binary}

	failed, ok := errors.AsType[*CommandError](m.SetUp(t.Context(), "shardv2"))
	if !ok {
		t.Fatal("SetUp failed with no CommandError")
	}
	if got, want := failed.Public(), "ip failed; the daemon log has the cause"; got != want {
		t.Errorf("Public() = %q, want %q", got, want)
	}
	if !strings.Contains(failed.Error(), binary) {
		t.Errorf("Error() = %q, want the path for the daemon log", failed.Error())
	}
}

func TestLinkExistsReportsAMissingLink(t *testing.T) {
	m, _ := fake(t, "", "Device \"shardv2\" does not exist.", 1)

	exists, err := m.LinkExists(t.Context(), "shardv2")
	if err != nil {
		t.Fatalf("LinkExists: %v", err)
	}
	if exists {
		t.Error("LinkExists reported a link ip cannot find")
	}
}

// ip addr has its own word for a duplicate, and EnsureBridge is only idempotent because it is matched.
func TestAnAddressThatIsAlreadyAssignedIsReportedAsExisting(t *testing.T) {
	m, _ := fake(t, "", "Error: ipv4: Address already assigned.", 2)

	err := m.AddAddressIn(t.Context(), "amber-otter", "eth0", netip.MustParsePrefix("10.87.0.2/16"))
	if !errors.Is(err, ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
}

// The isolated flag is what keeps two sandboxes on one bridge apart, so the argv must carry it.
func TestIsolatePortAsksForTheBridgeSlaveFlag(t *testing.T) {
	m, argvFile := fake(t, "", "", 0)

	if err := m.IsolatePort(t.Context(), "shardv2"); err != nil {
		t.Fatalf("IsolatePort: %v", err)
	}

	want := []string{"link", "set", "dev", "shardv2", "type", "bridge_slave", "isolated", "on"}
	if got := argv(t, argvFile); !slices.Equal(got, want) {
		t.Errorf("got argv %v, want %v", got, want)
	}
}

func TestAddDefaultRouteInRunsInsideTheNamespace(t *testing.T) {
	m, argvFile := fake(t, "", "", 0)

	if err := m.AddDefaultRouteIn(t.Context(), "amber-otter", "eth0", netip.MustParseAddr("10.87.0.1")); err != nil {
		t.Fatalf("AddDefaultRouteIn: %v", err)
	}

	want := []string{"-netns", "amber-otter", "route", "add", "default", "via", "10.87.0.1", "dev", "eth0"}
	if got := argv(t, argvFile); !slices.Equal(got, want) {
		t.Errorf("got argv %v, want %v", got, want)
	}
}

func TestAddressesInReadsTheBriefForm(t *testing.T) {
	m, _ := fake(t, "eth0             UP             10.87.0.2/16 fe80::1/64 ", "", 0)

	got, err := m.AddressesIn(t.Context(), "amber-otter", "eth0")
	if err != nil {
		t.Fatalf("AddressesIn: %v", err)
	}

	want := []netip.Prefix{netip.MustParsePrefix("10.87.0.2/16"), netip.MustParsePrefix("fe80::1/64")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %v, want %v", got, want)
	}
}

// The route table is what tells a caller a subnet is already taken, so every form of dst must read.
func TestParseRoutesReadsEveryDestinationForm(t *testing.T) {
	const table = `[{"dst":"default","gateway":"10.0.0.1","dev":"eth0"},` +
		`{"dst":"10.0.0.0/8","dev":"eth0","protocol":"kernel"},` +
		`{"dst":"10.87.0.5","dev":"eth0","scope":"link"}]`

	routes, err := parseRoutes([]byte(table))
	if err != nil {
		t.Fatalf("parseRoutes: %v", err)
	}

	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.87.0.5/32")}
	if !slices.Equal(routes, want) {
		t.Errorf("got %v, want %v", routes, want)
	}
}

func TestParseRoutesRefusesADestinationItCannotRead(t *testing.T) {
	if _, err := parseRoutes([]byte(`[{"dst":"not-an-address"}]`)); err == nil {
		t.Fatal("parseRoutes accepted a destination that is not an address")
	}
}

func TestParseRoutesRefusesOutputThatIsNotJSON(t *testing.T) {
	if _, err := parseRoutes([]byte("10.0.0.0/8 dev eth0\n")); err == nil {
		t.Fatal("parseRoutes accepted output that is not JSON")
	}
}

func TestRoutesAsksIpForJSON(t *testing.T) {
	m, argvFile := fake(t, `[{"dst":"10.0.0.0/8","dev":"eth0"}]`, "", 0)

	routes, err := m.Routes(t.Context())
	if err != nil {
		t.Fatalf("Routes: %v", err)
	}

	if want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}; !slices.Equal(routes, want) {
		t.Errorf("got %v, want %v", routes, want)
	}

	if got := argv(t, argvFile); !slices.Equal(got, []string{"-json", "route", "show"}) {
		t.Errorf("ip was called with %v", got)
	}
}

func TestDeleteNamespaceStillAsksIproute2First(t *testing.T) {
	m, argvFile := fake(t, "", "", 0)

	if err := m.DeleteNamespace(t.Context(), "x"); err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}
	if got := argv(t, argvFile); !slices.Equal(got, []string{"netns", "delete", "x"}) {
		t.Errorf("ip ran %v, want netns delete x", got)
	}
}

func TestAddOwnedNamespaceRefusesAnEmptyMapping(t *testing.T) {
	m, _ := fake(t, "", "", 0)

	err := m.AddOwnedNamespace(t.Context(), "x", IDMapping{})
	if err == nil || !strings.Contains(err.Error(), "mapping") {
		t.Fatalf("AddOwnedNamespace took an empty mapping: %v", err)
	}
}

func TestUsernsPathIsUnderShardsOwnRunDir(t *testing.T) {
	if got := UsernsPath("x"); got != "/var/run/shard/userns/x" {
		t.Errorf("got %q, want /var/run/shard/userns/x", got)
	}
}
