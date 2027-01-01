package network

import (
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/netns"
	"github.com/presmihaylov/shard/pkg/netstack"
)

var defaultSubnet = netip.MustParsePrefix(DefaultSubnet)

func TestParseOpenedTakesPrivateRangesAlone(t *testing.T) {
	got, err := ParseOpened([]string{"10.20.1.0/24", "100.64.0.0/10", " 10.20.0.0/16", "192.168.5.7", "10.20.0.0/16", "100.64.3.4"}, defaultSubnet)
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.168.5.7/32")}
	if !slices.Equal(got, want) {
		t.Errorf("ParseOpened = %v, want %v", got, want)
	}

	if got, err := ParseOpened(nil, defaultSubnet); err != nil || len(got) != 0 {
		t.Errorf("no ranges = %v, %v, want none", got, err)
	}
}

// Loopback, cloud metadata and the sandbox subnet never open, even when the operator lists them.
func TestParseOpenedRefusesWhatTheFloorNeverOpens(t *testing.T) {
	for _, tc := range []struct {
		cidr string
		want string
	}{
		{"127.0.0.0/8", "127.0.0.0/8, which the floor never opens"},
		{"127.0.0.1", "which the floor never opens"},
		{"169.254.169.254", "169.254.0.0/16, which the floor never opens"},
		{"169.254.0.0/16", "which the floor never opens"},
		{"0.0.0.0/0", "which the floor never opens"},
		{"10.0.0.0/8", "the sandbox subnet 10.87.0.0/16"},
		{"10.87.4.0/24", "the sandbox subnet 10.87.0.0/16"},
		{"8.8.8.8/32", "not inside the private ranges"},
		{"172.0.0.0/8", "not inside the private ranges"},
		{"fd00::/8", "not IPv4"},
		{"10.20.0.1/16", "host bits set; use 10.20.0.0/16"},
		{"nairi.internal", "not an IPv4 address or prefix"},
	} {
		_, err := ParseOpened([]string{"10.20.0.0/16", tc.cidr}, defaultSubnet)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--egress-allow-private "+tc.cidr) {
			t.Errorf("ParseOpened(%s) = %v, want an error naming the flag and %q", tc.cidr, err, tc.want)
		}
	}
}

func TestTheFloorOpensOnlyWhatTheHostListed(t *testing.T) {
	var none Floor
	open := Floor{Opened: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}

	for _, tc := range []struct {
		addr          string
		blocks, opens bool
	}{
		{"10.20.0.5", true, false},
		{"10.21.0.5", true, false},
		{"127.0.0.1", true, false},
		{"169.254.169.254", true, false},
		{"93.184.216.34", false, false},
	} {
		addr := netip.MustParseAddr(tc.addr)
		if none.Blocks(addr) != tc.blocks || none.Opens(addr) != tc.opens {
			t.Errorf("the default floor on %s: blocks %v opens %v", addr, none.Blocks(addr), none.Opens(addr))
		}
	}

	if open.Blocks(netip.MustParseAddr("10.20.0.5")) || !open.Opens(netip.MustParseAddr("10.20.0.5")) {
		t.Error("the opened floor still blocks 10.20.0.5")
	}
	for _, addr := range []string{"10.21.0.5", "127.0.0.1", "169.254.169.254"} {
		if !open.Blocks(netip.MustParseAddr(addr)) {
			t.Errorf("the opened floor lets %s through", addr)
		}
	}
}

func TestNamesPrivateIsAPrefixInsideTheFloor(t *testing.T) {
	for cidr, want := range map[string]bool{
		"10.20.0.0/16":     true,
		"10.20.0.5/32":     true,
		"10.0.0.0/8":       true,
		"100.64.0.0/10":    true,
		"0.0.0.0/0":        false,
		"0.0.0.0/1":        false,
		"8.0.0.0/7":        false,
		"93.184.216.34/32": false,
	} {
		if got := NamesPrivate(netip.MustParsePrefix(cidr)); got != want {
			t.Errorf("NamesPrivate(%s) = %v, want %v", cidr, got, want)
		}
	}
}

func TestParseNameservers(t *testing.T) {
	got, err := ParseNameservers([]string{"10.20.0.2", " 1.1.1.1", "10.20.0.2", "127.0.0.53"})
	want := []netip.Addr{netip.MustParseAddr("10.20.0.2"), netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("127.0.0.53")}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("ParseNameservers = %v, %v, want %v", got, err, want)
	}

	for _, text := range []string{"2606:4700:4700::1111", "0.0.0.0", "224.0.0.251", "255.255.255.255", "dns.internal"} {
		if _, err := ParseNameservers([]string{text}); err == nil || !strings.Contains(err.Error(), "--nameserver "+text) {
			t.Errorf("ParseNameservers(%s) = %v, want an error naming the flag", text, err)
		}
	}
}

// A private nameserver is behind the floor, so the guest asks the gateway and the daemon's resolver forwards from the host.
func TestAGuestResolvesThroughTheGatewayWhenANameserverIsPrivate(t *testing.T) {
	address := netip.MustParseAddr("10.87.0.2")

	public := newService(t, Config{Nameservers: []netip.Addr{netip.MustParseAddr("9.9.9.9")}})
	if got := public.spec("amber-otter", address, netns.IDMapping{}).Nameservers; !slices.Equal(got, []netip.Addr{netip.MustParseAddr("9.9.9.9")}) {
		t.Errorf("a public nameserver: the guest names %v, want 9.9.9.9", got)
	}

	if got := newService(t, Config{}).spec("amber-otter", address, netns.IDMapping{}).Nameservers; !slices.Equal(got, DefaultNameservers) {
		t.Errorf("the default: the guest names %v, want %v", got, DefaultNameservers)
	}

	private := newService(t, Config{Nameservers: []netip.Addr{netip.MustParseAddr("10.20.0.2"), netip.MustParseAddr("1.1.1.1")}})
	if got := private.spec("amber-otter", address, netns.IDMapping{}).Nameservers; !slices.Equal(got, []netip.Addr{netip.MustParseAddr("10.87.0.1")}) {
		t.Errorf("a private nameserver: the guest names %v, want the gateway alone", got)
	}
}

// The default floor renders the ruleset it always did, so an empty setting changes nothing on the host.
func TestAnEmptyFloorRendersTheSameRuleset(t *testing.T) {
	chains := []Chain{{Address: netip.MustParseAddr("10.87.0.2"), Policy: true, Rules: []Compiled{
		{ID: "1", Action: models.ActionAllow, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
	}}, {Address: netip.MustParseAddr("10.87.0.3")}}
	leases := []netip.Addr{netip.MustParseAddr("10.87.0.2"), netip.MustParseAddr("10.87.0.3")}

	root := t.TempDir()
	before := newService(t, Config{Root: root}).ruleset(chains, leases, nil, epoch)
	after := newService(t, Config{Root: root, Floor: Floor{Opened: []netip.Prefix{}}}).ruleset(chains, leases, nil, epoch)
	if before != after {
		t.Errorf("an empty floor changed the ruleset:\n%s\n---\n%s", before, after)
	}
	if strings.Contains(before, "private_") {
		t.Errorf("the default ruleset has a private chain:\n%s", before)
	}
}

// An opened range jumps a policy sandbox to its private chain before the floor drop; a sandbox with no policy falls to the drop.
func TestAnOpenedRangeReachesOnlyARuleThatNamesIt(t *testing.T) {
	s := newService(t, Config{Floor: Floor{Opened: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("100.64.0.0/10")}}})

	got := s.ruleset([]Chain{{
		Address: netip.MustParseAddr("10.87.0.2"),
		Policy:  true,
		Rules: []Compiled{
			{ID: "1", Sum: "aaaaaaaaaaaa", Action: models.ActionDeny, Protocol: "tcp", Ports: []int{22}, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
			{ID: "2", Sum: "bbbbbbbbbbbb", Action: models.ActionAllow, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
			{ID: "3", Sum: "cccccccccccc", Action: models.ActionAllow, Protocol: "tcp", Ports: []int{8080}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("93.184.216.34/32")}},
		},
	}, {
		Address: netip.MustParseAddr("10.87.0.3"),
	}}, []netip.Addr{netip.MustParseAddr("10.87.0.2"), netip.MustParseAddr("10.87.0.3")}, nil, epoch)

	for _, want := range []string{
		"ip saddr 10.87.0.2 ip daddr { 10.20.0.0/16, 100.64.0.0/10 } jump private_shardv2\n" +
			"\t\tip saddr 10.87.0.2 ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 127.0.0.0/8, 100.64.0.0/10 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=private \"\n" +
			"\t\tip saddr 10.87.0.3 ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 127.0.0.0/8, 100.64.0.0/10 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=private \"\n" +
			"\t\tip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 127.0.0.0/8, 100.64.0.0/10 } drop\n" +
			"\t\tip saddr 10.87.0.2 jump egress_shardv2",
		"chain private_shardv2 {\n" +
			"\t\tip daddr { 0.0.0.0/0 } meta l4proto tcp tcp dport { 22 } limit rate 2/second burst 10 packets log prefix \"shard-egress rule=1 sum=aaaaaaaaaaaa \"\n" +
			"\t\tip daddr { 0.0.0.0/0 } meta l4proto tcp tcp dport { 22 } drop\n" +
			"\t\t# no address\n" +
			"\t\tip daddr { 10.20.0.0/16 } meta l4proto tcp tcp dport { 8080 } accept\n" +
			"\t\tlimit rate 2/second burst 10 packets log prefix \"shard-egress rule=private \"\n" +
			"\t\tdrop\n\t}",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the ruleset has no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ip saddr 10.87.0.3 ip daddr { 10.20.0.0/16") || strings.Contains(got, "private_shardv3") {
		t.Errorf("the sandbox with no policy reaches the opened range:\n%s", got)
	}
}

func TestNewRefusesAnOpenedRangeInsideItsSubnet(t *testing.T) {
	_, err := New(Config{Root: t.TempDir(), Subnet: netip.MustParsePrefix("10.20.0.0/16"), Floor: Floor{Opened: []netip.Prefix{netip.MustParsePrefix("10.20.5.0/24")}}}, &netns.Manager{})
	if err == nil || !strings.Contains(err.Error(), "the sandbox subnet 10.20.0.0/16") {
		t.Errorf("New = %v, want the subnet refused", err)
	}
}

// The judge applies the same carve-out as the private chain: any never opens a range, a rule that names it does, and the closed ranges stay shut.
func TestTheJudgeOpensARangeOnlyToARuleThatNamesIt(t *testing.T) {
	j := Judge{Floor: Floor{Opened: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}}
	j.Local.Addresses = func() ([]netip.Addr, error) { return nil, nil }
	j.Apply([]Chain{{Address: judgedGuest, Policy: true, Rules: []Compiled{
		{ID: "no-ssh", Action: models.ActionDeny, Protocol: "tcp", Ports: []int{22}, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
		{ID: "any", Action: models.ActionAllow, Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
		{ID: "backend", Action: models.ActionAllow, Protocol: "tcp", Ports: []int{8080}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}},
	}}, {Address: otherGuest}})

	for _, tc := range []struct {
		name string
		flow netstack.Flow
		want netstack.Verdict
	}{
		{"a rule that names the range", flow(judgedGuest, "tcp", "10.20.0.5:8080"), netstack.Verdict{Allow: true, Rule: "backend"}},
		{"a deny before it still denies", flow(judgedGuest, "tcp", "10.20.0.5:22"), netstack.Verdict{Rule: "no-ssh"}},
		{"any never opens it", flow(judgedGuest, "tcp", "10.20.0.5:5432"), netstack.Verdict{Rule: RulePrivate}},
		{"a range the host did not open", flow(judgedGuest, "tcp", "10.21.0.5:8080"), netstack.Verdict{Rule: RulePrivate}},
		{"loopback", flow(judgedGuest, "tcp", "127.0.0.1:8080"), netstack.Verdict{Rule: RulePrivate}},
		{"cloud metadata", flow(judgedGuest, "tcp", "169.254.169.254:80"), netstack.Verdict{Rule: RulePrivate}},
		{"public still takes any", flow(judgedGuest, "tcp", "93.184.216.34:5432"), netstack.Verdict{Allow: true, Rule: "any"}},
		{"a guest with no policy", flow(otherGuest, "tcp", "10.20.0.5:8080"), netstack.Verdict{Rule: RulePrivate}},
		{"a guest with no chain", flow(netip.MustParseAddr("10.200.0.4"), "tcp", "10.20.0.5:8080"), netstack.Verdict{Rule: RulePrivate}},
	} {
		if got := j.Judge(tc.flow); got != tc.want {
			t.Errorf("%s: %+v got %+v, want %+v", tc.name, tc.flow, got, tc.want)
		}
	}

	// The host's own address in an opened range stays local.
	j.Local.Addresses = func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.20.0.9")}, nil }
	j.Local.read = time.Time{}
	if got := j.Judge(flow(judgedGuest, "tcp", "10.20.0.9:8080")); got != (netstack.Verdict{Rule: RuleLocal}) {
		t.Errorf("the host's own address in the opened range: %+v", got)
	}
}

// foldEach is the plain way to fold: each prefix against every wider one kept.
func foldEach(prefixes []netip.Prefix) []netip.Prefix {
	prefixes = slices.Clone(prefixes)
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int { return a.Bits() - b.Bits() })
	var folded []netip.Prefix
	for _, prefix := range prefixes {
		if !slices.ContainsFunc(folded, func(wider netip.Prefix) bool { return wider.Overlaps(prefix) }) {
			folded = append(folded, prefix)
		}
	}
	slices.SortFunc(folded, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })

	return folded
}

func TestFoldKeepsWhatComparingEachWithAllKeeps(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	dropped := 0
	for range 20000 {
		prefixes := make([]netip.Prefix, random.IntN(40))
		for i := range prefixes {
			// Few distinct bytes, so that many hold one another.
			four := [4]byte{10, byte(random.IntN(3)), byte(random.IntN(4) * 64), byte(random.IntN(256))}
			prefixes[i] = netip.PrefixFrom(netip.AddrFrom4(four), random.IntN(33)).Masked()
			if random.IntN(2) == 0 {
				sixteen := [16]byte{0: 0xfd, 1: byte(random.IntN(3)), 7: byte(random.IntN(4) * 64), 15: byte(random.IntN(256))}
				prefixes[i] = netip.PrefixFrom(netip.AddrFrom16(sixteen), random.IntN(129)).Masked()
			}
		}
		given := slices.Clone(prefixes)
		got, want := Fold(prefixes), foldEach(prefixes)
		if !slices.Equal(got, want) {
			t.Fatalf("Fold(%v) is %v, want %v", prefixes, got, want)
		}
		if !slices.Equal(prefixes, given) {
			t.Fatal("Fold changed the list it was given")
		}
		dropped += len(prefixes) - len(got)
	}
	if dropped == 0 {
		t.Error("no list had a prefix inside another")
	}
}

func BenchmarkFoldAThousandRoutes(b *testing.B) {
	prefixes := make([]netip.Prefix, 1000)
	for i := range prefixes {
		prefixes[i] = netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 7), byte(i << 1), 0}), 24)
	}
	b.Run("sorted", func(b *testing.B) {
		for b.Loop() {
			Fold(prefixes)
		}
	})
	b.Run("each", func(b *testing.B) {
		for b.Loop() {
			foldEach(prefixes)
		}
	})
}
