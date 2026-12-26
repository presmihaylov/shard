//go:build integration

package network_test

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/netns"
	"github.com/presmihaylov/shard/services/network"
)

// The test bridge and subnet are its own, so a run here never disturbs the sandboxes on shard0.
const (
	testBridge = "shardt0"
	testSubnet = "10.213.0.0/24"
)

func TestEnsureBuildsTheBridgeTheForwardingAndTheTable(t *testing.T) {
	s, m := newService(t)

	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	exists, err := m.LinkExists(t.Context(), testBridge)
	if err != nil {
		t.Fatalf("LinkExists: %v", err)
	}
	if !exists {
		t.Errorf("Ensure did not create the bridge %s", testBridge)
	}

	if got := readFile(t, "/proc/sys/net/ipv4/ip_forward"); strings.TrimSpace(got) != "1" {
		t.Errorf("ip_forward is %q, and nothing leaves the bridge without it", strings.TrimSpace(got))
	}

	table, err := m.TableExists(t.Context(), "inet", "shard")
	if err != nil {
		t.Fatalf("TableExists: %v", err)
	}
	if !table {
		t.Error("Ensure did not apply the inet shard table")
	}
}

// A reload of the host's nftables takes shard's tables; the upkeep loads them again, and while a load fails
// the bridge carries nothing, so no sandbox packet crosses it unjudged.
func TestKeepTablesLoadsTheTablesAReloadTookAndHoldsTheBridgeWhileItCannot(t *testing.T) {
	requireNetworkTools(t)
	dir := t.TempDir()
	refuse := dir + "/refuse"
	nft := dir + "/nft"
	script := "#!/bin/sh\nif [ -e " + refuse + " ] && [ \"$1\" = -f ]; then echo 'Error: Operation not permitted' >&2; exit 1; fi\nexec nft \"$@\"\n"
	if err := os.WriteFile(nft, []byte(script), 0o755); err != nil {
		t.Fatalf("write the nft wrapper: %v", err)
	}
	m, err := netns.New(netns.WithNFT(nft))
	if err != nil {
		t.Fatalf("open the netns manager: %v", err)
	}
	s := newServiceOver(t, network.Config{}, m)

	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !adminUp(t, testBridge) {
		t.Fatal("Ensure left the bridge down")
	}

	for _, family := range []string{"inet", "bridge"} {
		run(t, "nft", "delete", "table", family, "shard")
	}
	lost, err := s.KeepTables(t.Context())
	if err != nil {
		t.Fatalf("KeepTables: %v", err)
	}
	if want := []string{"the nft table inet shard was gone", "the nft table bridge shard was gone"}; !slices.Equal(lost, want) {
		t.Errorf("lost %q, want %q", lost, want)
	}
	requireTables(t, m)

	run(t, "nft", "delete", "table", "inet", "shard")
	if err := os.WriteFile(refuse, nil, 0o644); err != nil {
		t.Fatalf("refuse loads: %v", err)
	}
	if _, err := s.KeepTables(t.Context()); err == nil {
		t.Fatal("KeepTables hid a load that failed")
	}
	if adminUp(t, testBridge) {
		t.Fatal("the bridge is up without its inet table")
	}

	if err := os.Remove(refuse); err != nil {
		t.Fatalf("allow loads: %v", err)
	}
	if _, err := s.KeepTables(t.Context()); err != nil {
		t.Fatalf("KeepTables once loads work: %v", err)
	}
	requireTables(t, m)
	if !adminUp(t, testBridge) {
		t.Error("the bridge stayed down after its tables loaded")
	}
}

func requireTables(t *testing.T, m *netns.Manager) {
	t.Helper()

	for _, family := range []string{"inet", "bridge"} {
		if _, found, err := m.ListTable(t.Context(), family, "shard"); err != nil || !found {
			t.Errorf("the %s shard table: found %v, %v", family, found, err)
		}
	}
}

// adminUp is whether the link is set up, which a bridge with no port is even while it has no carrier.
func adminUp(t *testing.T, link string) bool {
	t.Helper()

	flags, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(readFile(t, "/sys/class/net/"+link+"/flags")), "0x"), 16, 32)
	if err != nil {
		t.Fatalf("read the flags of %s: %v", link, err)
	}

	return flags&1 == 1
}

// Every Allocate calls Ensure, so a second one must not fail on what the first built.
func TestEnsureIsIdempotent(t *testing.T) {
	s, _ := newService(t)

	for _, when := range []string{"first", "second"} {
		if err := s.Ensure(t.Context()); err != nil {
			t.Fatalf("the %s Ensure: %v", when, err)
		}
	}
}

// A host that already routes the range would lose it to the bridge, whose prefix is the longer one.
func TestEnsureRefusesASubnetTheHostAlreadyRoutes(t *testing.T) {
	first, m := newService(t)

	if err := first.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	// A supernet of the bridge's own route, so only a real overlap check refuses it.
	second, err := network.New(network.Config{
		Root:   t.TempDir(),
		Bridge: "shardt1",
		Subnet: netip.MustParsePrefix("10.213.0.0/16"),
	}, m)
	if err != nil {
		t.Fatalf("open the second network service: %v", err)
	}
	t.Cleanup(func() {
		if err := m.DeleteLink(context.Background(), "shardt1"); err != nil {
			t.Logf("remove the second test bridge: %v", err)
		}
	})

	err = second.Ensure(t.Context())
	if err == nil {
		t.Fatal("Ensure built a bridge over a range the host already routes")
	}
	if !strings.Contains(err.Error(), testSubnet) {
		t.Errorf("the error is %q, and it must name the host route %s", err, testSubnet)
	}

	exists, err := m.LinkExists(t.Context(), "shardt1")
	if err != nil {
		t.Fatalf("LinkExists: %v", err)
	}
	if exists {
		t.Error("Ensure left the bridge shardt1 behind after it refused")
	}
}

func TestAllocateBuildsTheNamespaceAndItsRoute(t *testing.T) {
	s, m := newService(t)
	spec := allocate(t, s, "amber-otter")

	if _, err := os.Stat(spec.NetnsPath); err != nil {
		t.Fatalf("the namespace at %s: %v", spec.NetnsPath, err)
	}

	addresses, err := m.AddressesIn(t.Context(), "amber-otter", "eth0")
	if err != nil {
		t.Fatalf("AddressesIn: %v", err)
	}
	if !slices.Contains(addresses, spec.Address) {
		t.Errorf("eth0 carries %v, want %s", addresses, spec.Address)
	}

	route := run(t, "ip", "-netns", "amber-otter", "route", "show", "default")
	if !strings.Contains(route, spec.Gateway.String()) {
		t.Errorf("the default route is %q, want it via %s", strings.TrimSpace(route), spec.Gateway)
	}

	// -details is the only way to read the flag back, and it is what keeps two sandboxes apart.
	link := run(t, "ip", "-details", "link", "show", spec.HostInterface)
	if !strings.Contains(link, "isolated on") {
		t.Errorf("%s is not an isolated bridge port: %q", spec.HostInterface, strings.TrimSpace(link))
	}
	if !strings.Contains(link, "master "+testBridge) {
		t.Errorf("%s is not a port of %s: %q", spec.HostInterface, testBridge, strings.TrimSpace(link))
	}
}

// The first lease is pinned by the Allocate that takes it, so a guest whose create never reapplies the rules cannot send as another.
func TestTheFirstAllocatePinsItsOwnPort(t *testing.T) {
	for name, open := range map[string]func(*testing.T) (*network.Service, *netns.Manager){"veth": newService, "tap": newTapService} {
		t.Run(name, func(t *testing.T) {
			s, _ := open(t)
			spec := allocate(t, s, "amber-otter")

			table := run(t, "nft", "list", "table", "bridge", "shard")
			// nft lists the rule without the `ether type ip` the script writes, since `ip saddr` implies it.
			pin := fmt.Sprintf("iifname %q ip saddr != %s drop", spec.HostInterface, spec.Address.Addr())
			if !strings.Contains(table, pin) {
				t.Errorf("the bridge table does not pin %s to %s after the first Allocate:\n%s", spec.HostInterface, spec.Address.Addr(), table)
			}
		})
	}
}

// A VLAN-tagged ARP must not poison the host's neighbour entry for another sandbox's address.
func TestATaggedFrameCannotClaimAnotherSandboxsAddress(t *testing.T) {
	s, _ := newService(t)
	victim := allocate(t, s, "amber-otter")
	allocate(t, s, "brisk-heron")

	address := victim.Address.Addr().String()
	attackerMAC := guestMAC(t, "brisk-heron")
	run(t, "ip", "neigh", "replace", address, "lladdr", guestMAC(t, "amber-otter"), "dev", testBridge, "nud", "reachable")

	// The control proves the host accepts an update to the seeded entry.
	const sentinel = "02:00:00:00:00:99"
	announce(t, "amber-otter", "none", sentinel, address)
	waitNeigh(t, address, sentinel)

	announce(t, "brisk-heron", "0", attackerMAC, address)
	time.Sleep(500 * time.Millisecond)

	got := neighMAC(t, address)
	if got == attackerMAC {
		t.Fatalf("a VID 0 tagged ARP from brisk-heron moved the host entry for %s to its MAC %s", address, attackerMAC)
	}
	if got != sentinel {
		t.Fatalf("the host entry for %s is %q, want the control's %s (it vanished or moved another way)", address, got, sentinel)
	}
}

func announce(t *testing.T, ns, tag, mac, address string) {
	t.Helper()

	const dev = "spoof0"
	if tag == "none" {
		run(t, "ip", "-netns", ns, "link", "add", dev, "link", "eth0", "type", "macvlan")
	} else {
		run(t, "ip", "-netns", ns, "link", "add", dev, "link", "eth0", "type", "vlan", "id", tag)
	}
	run(t, "ip", "-netns", ns, "link", "set", dev, "address", mac)
	run(t, "ip", "-netns", ns, "addr", "add", address+"/32", "dev", dev)
	run(t, "ip", "netns", "exec", ns, "sysctl", "-qw", "net.ipv4.conf."+dev+".arp_notify=1")
	run(t, "ip", "-netns", ns, "link", "set", dev, "up")
}

func waitNeigh(t *testing.T, address, mac string) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if neighMAC(t, address) == mac {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the host entry for %s never became %s; the control cannot prove the host takes these updates", address, mac)
}

func neighMAC(t *testing.T, address string) string {
	t.Helper()

	fields := strings.Fields(run(t, "ip", "neigh", "show", address, "dev", testBridge))
	at := slices.Index(fields, "lladdr")
	if at < 0 || at+1 >= len(fields) {
		return ""
	}

	return fields[at+1]
}

func guestMAC(t *testing.T, id string) string {
	t.Helper()

	fields := strings.Fields(run(t, "ip", "-netns", id, "-o", "link", "show", "eth0"))
	at := slices.Index(fields, "link/ether")
	if at < 0 || at+1 >= len(fields) {
		t.Fatalf("eth0 in %s has no MAC: %v", id, fields)
	}

	return fields[at+1]
}

func TestTwoSandboxesGetTheirOwnAddressAndInterface(t *testing.T) {
	s, _ := newService(t)

	first := allocate(t, s, "amber-otter")
	second := allocate(t, s, "brisk-heron")

	if first.Address == second.Address {
		t.Errorf("both sandboxes got %s", first.Address)
	}
	if first.HostInterface == second.HostInterface {
		t.Errorf("both sandboxes got the host interface %s", first.HostInterface)
	}
	if first.NetnsPath == second.NetnsPath {
		t.Errorf("both sandboxes got the namespace %s", first.NetnsPath)
	}
}

// A sandbox that stops and starts again must come back on the address its record already names.
func TestASecondAllocateReturnsTheSameNetwork(t *testing.T) {
	s, _ := newService(t)

	first := allocate(t, s, "amber-otter")
	second := allocate(t, s, "amber-otter")

	if !reflect.DeepEqual(first, second) {
		t.Errorf("got %+v then %+v, want the same network twice", first, second)
	}
}

// A host reboot keeps the lease under /var/lib/shard and drops /var/run/netns, so Allocate must
// rebuild the namespace at the address the lease still names.
func TestAllocateRebuildsANamespaceThatIsGone(t *testing.T) {
	s, m := newService(t)
	first := allocate(t, s, "amber-otter")

	if err := m.DeleteNamespace(t.Context(), "amber-otter"); err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}

	second := allocate(t, s, "amber-otter")
	if second.Address != first.Address {
		t.Errorf("the rebuild moved the sandbox from %s to %s", first.Address, second.Address)
	}
	if _, err := os.Stat(second.NetnsPath); err != nil {
		t.Fatalf("Allocate did not rebuild the namespace: %v", err)
	}
}

func TestReleaseDropsTheNamespaceTheLinkAndTheLease(t *testing.T) {
	s, m := newService(t)
	spec := allocate(t, s, "amber-otter")

	if err := s.Release(t.Context(), "amber-otter"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if _, err := os.Stat(spec.NetnsPath); !os.IsNotExist(err) {
		t.Errorf("the namespace at %s survived the release: %v", spec.NetnsPath, err)
	}

	exists, err := m.LinkExists(t.Context(), spec.HostInterface)
	if err != nil {
		t.Fatalf("LinkExists: %v", err)
	}
	if exists {
		t.Errorf("the host interface %s survived the release", spec.HostInterface)
	}

	// The lease is what the next sandbox needs back, and only the address it gets can prove it is free.
	next := allocate(t, s, "brisk-heron")
	if next.Address != spec.Address {
		t.Errorf("the next sandbox got %s, want the released %s", next.Address, spec.Address)
	}
}

// Release is what a stop calls, so it must answer the same way on a sandbox that never allocated one.
func TestReleaseIsIdempotent(t *testing.T) {
	s, _ := newService(t)

	if err := s.Release(t.Context(), "never-allocated"); err != nil {
		t.Fatalf("Release without a lease: %v", err)
	}

	allocate(t, s, "amber-otter")
	for _, when := range []string{"first", "second"} {
		if err := s.Release(t.Context(), "amber-otter"); err != nil {
			t.Fatalf("the %s Release: %v", when, err)
		}
	}
}

// A start that fails must keep the address its stopped record names, or the next create takes it (SHARD-386).
func TestAFailedAllocateKeepsTheLeaseItHeld(t *testing.T) {
	for _, tap := range []bool{false, true} {
		t.Run(fmt.Sprintf("tap=%t", tap), func(t *testing.T) {
			egress := &lapsing{}
			s, _ := newServiceWith(t, network.Config{Tap: tap, Egress: egress})
			held := allocate(t, s, "amber-otter")

			egress.broken = true
			if _, err := s.Allocate(t.Context(), "amber-otter"); err == nil {
				t.Fatal("Allocate succeeded over a compile that fails")
			}
			egress.broken = false

			next := allocate(t, s, "brisk-heron")
			if next.Address == held.Address {
				t.Errorf("the next sandbox got %s, which the failed one still holds", held.Address)
			}

			again := allocate(t, s, "amber-otter")
			if again.Address != held.Address {
				t.Errorf("the sandbox came back on %s, want %s", again.Address, held.Address)
			}
		})
	}
}

// lapsing fails its compile while broken is set, which is what a policy name that stops resolving does.
type lapsing struct{ broken bool }

func (l *lapsing) Chains(context.Context) ([]network.Chain, error) {
	if l.broken {
		return nil, errors.New("resolve a lapsed name: no such host")
	}

	return nil, nil
}

// fixed hands Ensure the chains a test set, as the policy store would after a compile.
type fixed struct{ chains []network.Chain }

func (f *fixed) Chains(context.Context) ([]network.Chain, error) { return f.chains, nil }

// A name rule on a raw port loads an empty set, and a lookup the sandbox made puts its answer in that set alone.
func TestALookupFillsTheSetOfANameRule(t *testing.T) {
	egress := &fixed{}
	s, _ := newServiceWith(t, network.Config{Egress: egress})
	spec := allocate(t, s, "quiet-wren")

	egress.chains = []network.Chain{{ID: "quiet-wren", Address: spec.Address.Addr(), Policy: true, Rules: []network.Compiled{
		{ID: "1", Sum: "0", Action: models.ActionAllow, Protocol: "tcp", Ports: []int{443, 5432}, Host: "supabase.co", Suffix: true},
	}}}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	set := "names_" + spec.HostInterface + "_1"
	if got := run(t, "nft", "list", "set", "inet", "shard", set); strings.Contains(got, "203.0.113.7") {
		t.Fatalf("the set holds an address before any lookup:\n%s", got)
	}
	shared := "shared_" + spec.HostInterface + "_1"
	if got := run(t, "nft", "list", "chain", "inet", "shard", "egress_"+spec.HostInterface); !strings.Contains(got, "ip daddr @"+set) || !strings.Contains(got, "ip daddr != @"+shared) || !strings.Contains(got, "dport 5432") {
		t.Errorf("the policy chain does not match the set on 5432:\n%s", got)
	}

	answers := []dns.Answer{{Addr: netip.MustParseAddr("203.0.113.7"), TTL: 5 * time.Minute}}
	if err := s.Resolved(t.Context(), "quiet-wren", "db.supabase.co", answers); err != nil {
		t.Fatalf("Resolved: %v", err)
	}
	if err := s.Resolved(t.Context(), "quiet-wren", "example.org", []dns.Answer{{Addr: netip.MustParseAddr("198.51.100.9"), TTL: time.Minute}}); err != nil {
		t.Fatalf("Resolved: %v", err)
	}
	got := run(t, "nft", "list", "set", "inet", "shard", set)
	if !strings.Contains(got, "203.0.113.7") || strings.Contains(got, "198.51.100.9") {
		t.Errorf("the set holds the wrong addresses after the lookups:\n%s", got)
	}

	// A name the allow does not match on the same address closes it through the shared set.
	if err := s.Resolved(t.Context(), "quiet-wren", "evil.example", answers); err != nil {
		t.Fatalf("Resolved: %v", err)
	}
	if got := run(t, "nft", "list", "set", "inet", "shard", shared); !strings.Contains(got, "203.0.113.7") {
		t.Errorf("the shared set does not hold the address a second name holds:\n%s", got)
	}

	// A second Ensure rewrites the table, and the set keeps what the sandbox resolved.
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := run(t, "nft", "list", "set", "inet", "shard", set); !strings.Contains(got, "203.0.113.7") {
		t.Errorf("the set lost its lookup to a second Ensure:\n%s", got)
	}
}

// The mapping Sysbox CE hands every container; the test only needs one that is not the host's.
var testOwner = netns.IDMapping{HostID: 165536, Size: 65536}

// A guest that joins the user namespace shard pinned owns the netns: it may add a link there, which
// the same guest in the host's user namespace may not.
func TestAnOwnedNamespaceGivesTheGuestNetAdminOverIt(t *testing.T) {
	s, _ := newServiceOwnedBy(t, testOwner)
	spec := allocate(t, s, "owned-otter")

	if spec.Userns.Path != netns.UsernsPath("owned-otter") {
		t.Fatalf("the spec names the userns %q, want the pinned one", spec.Userns.Path)
	}
	if _, err := os.Stat(spec.Userns.Path); err != nil {
		t.Fatalf("the user namespace at %s: %v", spec.Userns.Path, err)
	}

	uidMap := run(t, "nsenter", "--user="+spec.Userns.Path, "-S", "0", "-G", "0", "cat", "/proc/self/uid_map")
	if fields := strings.Fields(uidMap); !slices.Equal(fields, []string{"0", "165536", "65536"}) {
		t.Errorf("uid_map is %q, want 0 165536 65536", strings.TrimSpace(uidMap))
	}

	run(t, "nsenter", "--user="+spec.Userns.Path, "--net="+spec.NetnsPath, "-S", "0", "-G", "0",
		"ip", "link", "add", "d0", "type", "dummy")

	// The shape Sysbox has without the owner: in the netns first, then in a user namespace of its own.
	out, err := exec.Command("nsenter", "--net="+spec.NetnsPath, "unshare", "--user", "--map-root-user",
		"ip", "link", "add", "d1", "type", "dummy").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "not permitted") {
		t.Errorf("a guest in a user namespace that is not the owner added a link: %v: %s", err, out)
	}
}

func TestReleaseUnpinsTheUserNamespace(t *testing.T) {
	s, _ := newServiceOwnedBy(t, testOwner)
	spec := allocate(t, s, "owned-otter")

	if err := s.Release(t.Context(), "owned-otter"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Stat(spec.Userns.Path); !os.IsNotExist(err) {
		t.Errorf("the user namespace pin at %s is still there: %v", spec.Userns.Path, err)
	}
	if _, err := os.Stat(spec.NetnsPath); !os.IsNotExist(err) {
		t.Errorf("the netns at %s is still there: %v", spec.NetnsPath, err)
	}
}

// A microVM's port is a veth isolated on the bridge, and its tap sits in the namespace, bridged to the guest end.
func TestAllocateWithATapPutsTheTapInTheNamespace(t *testing.T) {
	s, _ := newTapService(t)
	spec := allocate(t, s, "amber-otter")

	if spec.NetnsPath != netns.NamespacePath("amber-otter") || spec.Userns.Set() {
		t.Errorf("the spec of a tap names the netns %q and the userns %+v", spec.NetnsPath, spec.Userns)
	}
	if _, err := os.Stat(spec.NetnsPath); err != nil {
		t.Fatalf("the namespace at %s: %v", spec.NetnsPath, err)
	}

	host := run(t, "ip", "-details", "link", "show", spec.HostInterface)
	for _, want := range []string{"veth", "isolated on", "master " + testBridge} {
		if !strings.Contains(host, want) {
			t.Errorf("the host link %s is not %q: %q", spec.HostInterface, want, strings.TrimSpace(host))
		}
	}
	if strings.Contains(host, "tun type tap") {
		t.Errorf("the host link %s is a tap: %q", spec.HostInterface, strings.TrimSpace(host))
	}

	tap := run(t, "ip", "-netns", "amber-otter", "-details", "link", "show", spec.HostInterface)
	for _, want := range []string{"tun type tap", "master br0"} {
		if !strings.Contains(tap, want) {
			t.Errorf("the tap %s in the namespace is not %q: %q", spec.HostInterface, want, strings.TrimSpace(tap))
		}
	}
	guest := run(t, "ip", "-netns", "amber-otter", "-details", "link", "show", "eth0")
	if !strings.Contains(guest, "master br0") {
		t.Errorf("eth0 is not a port of br0: %q", strings.TrimSpace(guest))
	}

	// The vmm talks to the guest itself, so the namespace holds no address to answer for it.
	addresses := run(t, "ip", "-netns", "amber-otter", "-4", "address", "show")
	if strings.Contains(addresses, "inet ") {
		t.Errorf("the namespace of a tap holds an address: %q", strings.TrimSpace(addresses))
	}
}

// A vmm from before the namespace left its tap on the host under the port's name, and the next start replaces it.
func TestAllocateReplacesATapAnOlderVmmLeftOnTheHost(t *testing.T) {
	s, m := newTapService(t)
	spec := allocate(t, s, "amber-otter")

	if err := m.DeleteNamespace(t.Context(), "amber-otter"); err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}
	if err := m.DeleteLink(t.Context(), spec.HostInterface); err != nil {
		t.Fatalf("DeleteLink: %v", err)
	}
	run(t, "ip", "tuntap", "add", "dev", spec.HostInterface, "mode", "tap")

	allocate(t, s, "amber-otter")

	host := run(t, "ip", "-details", "link", "show", spec.HostInterface)
	if !strings.Contains(host, "veth") || strings.Contains(host, "tun type tap") {
		t.Errorf("the host link %s is still the old tap: %q", spec.HostInterface, strings.TrimSpace(host))
	}
}

// A start after a stop must hand the same tap back, on the same address, over a link built again.
func TestASecondAllocateWithATapReturnsTheSameNetwork(t *testing.T) {
	s, _ := newTapService(t)

	first := allocate(t, s, "amber-otter")
	second := allocate(t, s, "amber-otter")

	if !reflect.DeepEqual(first, second) {
		t.Errorf("got %+v then %+v, want the same network twice", first, second)
	}
}

func TestReleaseDropsTheTapNamespaceAndTheLease(t *testing.T) {
	s, m := newTapService(t)
	spec := allocate(t, s, "amber-otter")

	if err := s.Release(t.Context(), "amber-otter"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	exists, err := m.LinkExists(t.Context(), spec.HostInterface)
	if err != nil {
		t.Fatalf("LinkExists: %v", err)
	}
	if exists {
		t.Errorf("the host link %s survived the release", spec.HostInterface)
	}
	if _, err := os.Stat(spec.NetnsPath); !os.IsNotExist(err) {
		t.Errorf("the namespace at %s survived the release: %v", spec.NetnsPath, err)
	}

	next := allocate(t, s, "brisk-heron")
	if next.Address != spec.Address {
		t.Errorf("the next sandbox got %s, want the released %s", next.Address, spec.Address)
	}
}

func newService(t *testing.T) (*network.Service, *netns.Manager) {
	t.Helper()

	return newServiceOwnedBy(t, netns.IDMapping{})
}

// newServiceOwnedBy is newService with every namespace owned by a user namespace with the mapping.
func newServiceOwnedBy(t *testing.T, owner netns.IDMapping) (*network.Service, *netns.Manager) {
	t.Helper()

	return newServiceWith(t, network.Config{Userns: func() (netns.IDMapping, error) { return owner, nil }})
}

// newTapService is newService with a tap beside each veth, which is what a microVM gets.
func newTapService(t *testing.T) (*network.Service, *netns.Manager) {
	t.Helper()

	return newServiceWith(t, network.Config{Tap: true})
}

// newServiceWith opens the service on the test bridge and subnet, and takes both host tables down after.
func newServiceWith(t *testing.T, cfg network.Config) (*network.Service, *netns.Manager) {
	t.Helper()
	requireNetworkTools(t)

	m, err := netns.New()
	if err != nil {
		t.Fatalf("open the netns manager: %v", err)
	}

	return newServiceOver(t, cfg, m), m
}

// newServiceOver is newServiceWith over a manager the test built.
func newServiceOver(t *testing.T, cfg network.Config, m *netns.Manager) *network.Service {
	t.Helper()

	cfg.Root = t.TempDir()
	cfg.Bridge = testBridge
	cfg.Subnet = netip.MustParsePrefix(testSubnet)
	s, err := network.New(cfg, m)
	if err != nil {
		t.Fatalf("open the network service: %v", err)
	}

	t.Cleanup(func() {
		ctx := context.Background()
		// Best effort: the bridge and the table are the host state a failed test would otherwise leave.
		if err := m.DeleteLink(ctx, testBridge); err != nil {
			t.Logf("remove the test bridge: %v", err)
		}
		for _, family := range []string{"inet", "bridge"} {
			if err := m.DeleteTable(ctx, family, "shard"); err != nil {
				t.Logf("remove the test %s table: %v", family, err)
			}
		}
	})

	return s
}

func allocate(t *testing.T, s *network.Service, id string) models.NetworkSpec {
	t.Helper()

	spec, err := s.Allocate(t.Context(), id)
	if err != nil {
		t.Fatalf("Allocate %s: %v", id, err)
	}
	t.Cleanup(func() {
		if err := s.Release(context.Background(), id); err != nil {
			t.Logf("release %s: %v", id, err)
		}
	})

	return spec
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()

	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}

	return string(out)
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(blob)
}

func requireNetworkTools(t *testing.T) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("the network service needs root")
	}
	for _, binary := range []string{"ip", "nft"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("no %s on this host", binary)
		}
	}
}
