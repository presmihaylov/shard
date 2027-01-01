package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/network"
)

// fakeTunnel is a company network that keeps the names it was asked.
type fakeTunnel struct {
	routes []netip.Prefix
	down   bool
	// opens is when it comes up, and zero for a tunnel that is up already.
	opens time.Time
	// limit is a tunnel that is down as its network is too large.
	limit *tunnel.LimitError
	// silent never answers a lookup.
	silent bool
	owner  string
	mu     sync.Mutex
	asked  []string
}

func (f *fakeTunnel) Dial(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not dialled here")
}
func (f *fakeTunnel) Routes() []netip.Prefix { return f.routes }
func (f *fakeTunnel) Domains() []string      { return []string{"corp.internal"} }
func (f *fakeTunnel) Search() string         { return "corp.internal" }

func (f *fakeTunnel) Exchange(ctx context.Context, _, name string, msg []byte) ([]byte, error) {
	if f.silent {
		<-ctx.Done()

		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, name)

	return msg, nil
}

func (f *fakeTunnel) Status() tunnel.Status {
	if f.down {
		return tunnel.Status{State: tunnel.Failed, Reason: "no answer", Limit: f.limit}
	}

	if time.Now().Before(f.opens) {
		return tunnel.Status{State: tunnel.Connecting, Reason: "waiting", Opening: true}
	}

	return tunnel.Status{State: tunnel.Connected}
}
func (f *fakeTunnel) Identity() tunnel.Identity { return tunnel.Identity{} }
func (f *fakeTunnel) Close() error              { return nil }

type fakeTunnels map[string]*fakeTunnel

func (f fakeTunnels) Tunnel(name string) tunnel.Tunnel {
	// A nil *fakeTunnel in the interface would not be nil.
	if t := f[name]; t != nil {
		return t
	}

	return nil
}

// Routes and Domains of a VPN without a tunnel are what the store keeps for it.
func (f fakeTunnels) Routes(name string) []netip.Prefix {
	if t := f[name]; t != nil {
		return t.routes
	}

	return network.Private
}

func (f fakeTunnels) Domains(string) []string { return []string{"corp.internal"} }

func (f fakeTunnels) Owner(name string) string {
	if t := f[name]; t != nil {
		return t.owner
	}

	return ""
}

var (
	sourceB = netip.MustParseAddr("10.87.0.77")
	web     = netip.MustParseAddrPort("10.50.0.1:443")
)

// twoCompanies is one host with two customers, whose networks have the same range and the same names.
func twoCompanies(t *testing.T, a, b models.Sandbox, rules ...string) (*Broker, *VPN, fakeTunnels, *fakeLog) {
	t.Helper()

	policy := models.Policy{Name: "p"}
	for _, text := range rules {
		rule, err := egress.ParseRule(models.ActionAllow, text)
		if err != nil {
			t.Fatal(err)
		}
		policy.Rules = append(policy.Rules, rule)
	}
	a.ID, a.Policy, a.State, a.Address = "a", "p", models.StateRunning, netip.PrefixFrom(source, 16)
	b.ID, b.Policy, b.State, b.Address = "b", "p", models.StateRunning, netip.PrefixFrom(sourceB, 16)
	tunnels := fakeTunnels{}
	for _, name := range []string{"one", "two"} {
		tunnels[name] = &fakeTunnel{routes: []netip.Prefix{netip.MustParsePrefix("10.50.0.0/24")}}
	}
	broker, log := newBrokerLog(t, fakeRecords{sandboxes: []models.Sandbox{a, b}}, fakeSecrets{}, policy)
	vpns := NewVPNs(tunnels)
	broker.vpns = vpns

	return broker, NewVPN(broker, vpns), tunnels, log
}

func TestEachSandboxGoesToItsOwnVPNThoughBothHaveTheAddress(t *testing.T) {
	// One policy allows both, so the grants alone keep the customers apart.
	_, vpn, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{VPNs: []string{"two"}}, "vpn:one", "vpn:two")
	for from, want := range map[netip.Addr]string{source: "one", sourceB: "two"} {
		route, err := vpn.Route(t.Context(), from, web)
		if err != nil || route.VPN != want || route.Tunnel != tunnel.Tunnel(tunnels[want]) {
			t.Errorf("%s went to vpn %q, %v; want %s", from, route.VPN, err, want)
		}
	}
}

func TestNothingLeavesWithoutAGrantARuleAndATunnelThatIsUp(t *testing.T) {
	for name, tc := range map[string]struct {
		vpns  []string
		rules []string
		down  bool
		to    string
	}{
		"no grant":                          {nil, []string{"vpn:one", "vpn:two"}, false, "10.50.0.1:443"},
		"a grant alone":                     {[]string{"one"}, []string{"any"}, false, "10.50.0.1:443"},
		"a rule for the other vpn":          {[]string{"one"}, []string{"vpn:two"}, false, "10.50.0.1:443"},
		"down, while the other vpn is up":   {[]string{"one"}, []string{"vpn:one", "vpn:two"}, true, "10.50.0.1:443"},
		"an address no route carries":       {[]string{"one"}, []string{"vpn:one"}, false, "10.99.0.1:443"},
		"the metadata address of a cloud":   {[]string{"one"}, []string{"vpn:one"}, false, "100.100.100.200:80"},
		"an address of the host's own":      {[]string{"one"}, []string{"vpn:one"}, false, "127.0.0.1:80"},
		"a name of the rule, not looked up": {[]string{"one"}, []string{"vpn:one web.corp.internal"}, false, "10.50.0.1:443"},
	} {
		_, vpn, tunnels, log := twoCompanies(t, models.Sandbox{VPNs: tc.vpns}, models.Sandbox{VPNs: []string{"two"}}, tc.rules...)
		tunnels["one"].down = tc.down
		// The network offers every address, which must not open one that is never behind a VPN.
		if !strings.Contains(name, "no route") {
			tunnels["one"].routes = []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}
		}
		var refused *tunnel.Refusal
		if route, err := vpn.Route(t.Context(), source, netip.MustParseAddrPort(tc.to)); !errors.As(err, &refused) {
			t.Errorf("%s: went to vpn %q, %v", name, route.VPN, err)
		}
		if len(log.records) != 1 || log.records[0].Verdict != string(models.ActionDeny) {
			t.Errorf("%s: logged %+v, want one deny", name, log.records)
		}
	}
}

func TestAnUngrantOrAReplacedTunnelEndsAnOpenConnection(t *testing.T) {
	_, vpn, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{}, "vpn:one")
	route, err := vpn.Route(t.Context(), source, web)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := vpn.Allowed(t.Context(), route); err != nil || !ok {
		t.Fatalf("an unchanged connection was ended: %v", err)
	}
	tunnels["one"] = &fakeTunnel{routes: tunnels["one"].routes}
	if ok, err := vpn.Allowed(t.Context(), route); err != nil || ok {
		t.Errorf("a connection through a replaced tunnel stays open, %v", err)
	}
	_, ungranted, _, _ := twoCompanies(t, models.Sandbox{}, models.Sandbox{}, "vpn:one")
	if ok, err := ungranted.Allowed(t.Context(), route); err != nil || ok {
		t.Errorf("a connection of an ungranted sandbox stays open, %v", err)
	}
}

func question(t *testing.T, name string) []byte {
	t.Helper()

	to, err := dnsmessage.NewName(name + ".")
	if err != nil {
		t.Fatal(err)
	}
	msg := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: to, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	packed, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}

	return packed
}

// ask runs one lookup as the resolver does, and says whether it may go to the public nameservers.
func ask(t *testing.T, b *Broker, from netip.Addr, name string) (public bool) {
	t.Helper()

	ruling, err := b.Resolve(t.Context(), dns.Question{Source: from, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if !ruling.Allowed {
		return false
	}
	if ruling.Upstream == nil {
		return true
	}
	if _, err := ruling.Upstream.Exchange(t.Context(), "udp", question(t, name)); err != nil {
		t.Logf("%s: %v", name, err)
	}

	return false
}

func TestAVPNsNameserverSeesOnlyTheNamesOfSandboxesThatHoldIt(t *testing.T) {
	b, _, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{}, "any", "vpn:one", "vpn:two", "vpn:one secret.example.com")
	if ask(t, b, source, "web.corp.internal") {
		t.Error("a name of the VPN went to the public nameservers")
	}
	ask(t, b, source, "api.example.com")
	// The sandbox without the grant has the same rules.
	ask(t, b, sourceB, "b.corp.internal")
	if ask(t, b, sourceB, "secret.example.com") {
		t.Error("a name a vpn rule spells went to the public nameservers")
	}
	if !slices.Equal(tunnels["one"].asked, []string{"web.corp.internal"}) || len(tunnels["two"].asked) != 0 {
		t.Errorf("vpn one was asked %v and vpn two %v", tunnels["one"].asked, tunnels["two"].asked)
	}
	tunnels["one"] = nil
	if ask(t, b, source, "secret.example.com") {
		t.Error("with its VPN gone, a spelled name went to the public nameservers")
	}
	if ask(t, b, source, "web.corp.internal") {
		t.Error("with its VPN gone, a name of the VPN went to the public nameservers")
	}
	if !ask(t, b, source, "api.example.com") {
		t.Error("with its VPN gone, the sandbox resolves nothing else")
	}
}

func TestANameOpensOnlyAPrivateAddressBehindItsOwnVPN(t *testing.T) {
	b, vpn, _, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{VPNs: []string{"two"}}, "vpn:one web.corp.internal", "vpn:two web.corp.internal")
	q := dns.Question{Source: source, Name: "web.corp.internal"}
	ruling, err := b.Resolve(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	var answers []dns.Answer
	for _, addr := range []string{"10.50.0.1", "10.99.0.1", "169.254.169.254", "127.0.0.1"} {
		answers = append(answers, dns.Answer{Addr: netip.MustParseAddr(addr)})
	}
	b.names = refusesNames{t}
	if err := b.Answered(t.Context(), ruling, q, answers); err != nil {
		t.Fatal(err)
	}
	for _, answer := range answers {
		_, err := vpn.Route(t.Context(), source, netip.AddrPortFrom(answer.Addr, 443))
		if opened := err == nil; opened != (answer.Addr == web.Addr()) {
			t.Errorf("%s: opened %v, %v", answer.Addr, opened, err)
		}
	}
	// What one customer's nameserver said opens nothing for the other.
	if _, err := vpn.Route(t.Context(), sourceB, web); err == nil {
		t.Error("a lookup of one sandbox opened the address for another")
	}
}

// refusesNames fails the test when a VPN's answer reaches the rules of the host's own network.
type refusesNames struct{ t *testing.T }

func (r refusesNames) Resolved(context.Context, string, string, []dns.Answer) error {
	r.t.Error("the answer of a VPN's nameserver opened the host's own network")

	return nil
}

func TestAVPNThatIsGoneReachesNothingAndStopsNoOther(t *testing.T) {
	_, vpn, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one", "two"}}, models.Sandbox{}, "vpn:one", "vpn:two")
	tunnels["one"] = nil
	if route, err := vpn.Route(t.Context(), source, web); err != nil || route.VPN != "two" {
		t.Errorf("the live vpn's address went to %q, %v", route.VPN, err)
	}
	var refused *tunnel.Refusal
	if route, err := vpn.Route(t.Context(), source, netip.MustParseAddrPort("10.99.0.1:443")); !errors.As(err, &refused) {
		t.Errorf("an address only the gone vpn may have went to %q, %v", route.VPN, err)
	}
}

// A tool that looks a name up right after a grant or a daemon start would else get a failure for a VPN that works a moment later.
func TestALookupWaitsOnlyForATunnelThatJustOpenedAndOnlyWhileItIsAllowed(t *testing.T) {
	for name, tc := range map[string]struct {
		opens   time.Duration
		ungrant bool
		asked   bool
		most    time.Duration
	}{
		"up after a second":     {opens: time.Second, asked: true, most: 1100 * time.Millisecond},
		"not up in time":        {opens: time.Hour, asked: true, most: lookupWait},
		"ungranted as it waits": {opens: time.Second, ungrant: true, most: 0},
	} {
		t.Run(name, func(t *testing.T) {
			broker, _, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{}, "vpn:one")
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				tunnels["one"].opens = began.Add(tc.opens)
				ruling, err := broker.Resolve(t.Context(), dns.Question{Source: source, Name: "web.corp.internal"})
				if err != nil || ruling.Upstream == nil {
					t.Fatalf("the name is not asked behind the VPN: %+v, %v", ruling, err)
				}
				if tc.ungrant {
					broker.vpns.tunnels = fakeTunnels{}
				}
				_, err = ruling.Upstream.Exchange(t.Context(), "udp", question(t, "web.corp.internal"))
				if asked := len(tunnels["one"].asked) == 1; asked != tc.asked || (err == nil) != tc.asked {
					t.Errorf("asked %v, %v", tunnels["one"].asked, err)
				}
				if waited := time.Since(began); waited > tc.most {
					t.Errorf("it waited %s", waited)
				}
			})
		})
	}
}

// The DNS server answers a bounded number of one sandbox's questions at once, and its internet names share that bound.
func TestLookupsThatWaitLeaveRoomForTheOthers(t *testing.T) {
	broker, _, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{}, "vpn:one")
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		tunnels["one"].opens = began.Add(time.Hour)
		var waiting, refused atomic.Int32
		for range maxSourceWaits + 12 {
			go func() {
				ruling, err := broker.Resolve(t.Context(), dns.Question{Source: source, Name: "web.corp.internal"})
				if err != nil || ruling.Upstream == nil {
					t.Errorf("the name is not asked behind the VPN: %+v, %v", ruling, err)

					return
				}
				waiting.Add(1)
				if _, err := ruling.Upstream.Exchange(t.Context(), "udp", question(t, "web.corp.internal")); err != nil {
					refused.Add(1)
					waiting.Add(-1)
				}
			}()
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if waiting.Load() != maxSourceWaits || refused.Load() != 12 {
			t.Errorf("%d lookups wait and %d were refused at once", waiting.Load(), refused.Load())
		}
		time.Sleep(lookupWait)
		synctest.Wait()
		if broker.vpns.waits.all != 0 || broker.vpns.lookups.all != 0 {
			t.Errorf("%d lookups still count as waiting", broker.vpns.waits.all)
		}
	})
}

func TestAStoppedSandboxKeepsNoConnection(t *testing.T) {
	broker, vpn, _, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{}, "vpn:one")
	route, err := vpn.Route(t.Context(), source, web)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := broker.sandbox(source)
	if err != nil {
		t.Fatal(err)
	}
	for state, want := range map[models.State]bool{models.StateRunning: true, models.StatePaused: true, models.StateStopped: false} {
		sb.State = state
		broker.byAddr[source] = sb
		if allowed, err := vpn.Allowed(t.Context(), route); err != nil || allowed != want {
			t.Errorf("%s: allowed %v, %v", state, allowed, err)
		}
	}
}

// A customer's nameserver that never answers may hold neither a guest nor the host's other lookups.
func TestLookupsBehindASilentNameserverEndAndAreBounded(t *testing.T) {
	broker, _, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{}, "vpn:one")
	tunnels["one"].silent = true
	ruling, err := broker.Resolve(t.Context(), dns.Question{Source: source, Name: "web.corp.internal"})
	if err != nil {
		t.Fatal(err)
	}
	msg := question(t, "web.corp.internal")
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		var ended atomic.Int32
		for range tunnel.MaxSourceLookups + 1 {
			go func() {
				if _, err := ruling.Upstream.Exchange(t.Context(), "udp", msg); err == nil {
					t.Error("it answered")
				}
				ended.Add(1)
			}()
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if ended.Load() != 1 {
			t.Errorf("%d were refused at once, want the one past the bound", ended.Load())
		}
		for ended.Load() <= tunnel.MaxSourceLookups {
			time.Sleep(100 * time.Millisecond)
		}
		if took := time.Since(began); took > tunnel.LookupTimeout+time.Second {
			t.Errorf("a lookup took %s", took)
		}
	})
	all := &share{most: 2, each: 1, of: map[string]int{}}
	if !all.take("a") || all.take("a") || !all.take("b") || all.take("c") {
		t.Error("a share is not bounded by sandbox and by all")
	}
	all.give("a")
	if !all.take("c") {
		t.Error("a share given back is not free")
	}
}

func TestOneVPNsLookupsLeaveTheOtherVPNsTheirs(t *testing.T) {
	broker, _, _, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one"}}, models.Sandbox{VPNs: []string{"two"}}, "vpn:one", "vpn:two")
	for range tunnel.MaxVPNLookups {
		if !broker.vpns.behind.take("one") {
			t.Fatal("the vpn is full too early")
		}
	}
	ask := func(from netip.Addr) error {
		ruling, err := broker.Resolve(t.Context(), dns.Question{Source: from, Name: "web.corp.internal"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ruling.Upstream.Exchange(t.Context(), "udp", question(t, "web.corp.internal"))

		return err
	}
	if err := ask(source); err == nil {
		t.Error("a full vpn took one more lookup")
	}
	if err := ask(sourceB); err != nil {
		t.Errorf("the other vpn: %v", err)
	}
	broker.vpns.behind.give("one")
	if err := ask(source); err != nil {
		t.Errorf("after one ended: %v", err)
	}
	if broker.vpns.lookups.all != 0 || broker.vpns.behind.all != tunnel.MaxVPNLookups-1 {
		t.Errorf("%d and %d lookups are still counted", broker.vpns.lookups.all, broker.vpns.behind.all)
	}
}

// One customer's four dead VPNs, asked by more sandboxes than it takes to fill the host, leave another customer every lookup.
func TestOneOwnersSilentVPNsLeaveAnotherOwnerItsLookups(t *testing.T) {
	policy := models.Policy{Name: "p"}
	tunnels := fakeTunnels{}
	var boxes []models.Sandbox
	add := func(vpn, owner string, silent bool) {
		rule, err := egress.ParseRule(models.ActionAllow, "vpn:"+vpn)
		if err != nil {
			t.Fatal(err)
		}
		policy.Rules = append(policy.Rules, rule)
		tunnels[vpn] = &fakeTunnel{silent: silent, owner: owner, routes: []netip.Prefix{netip.MustParsePrefix("10.50.0.0/24")}}
		for range 4 {
			n := len(boxes) + 1
			address := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 87, 1, byte(n)}), 16)
			boxes = append(boxes, models.Sandbox{ID: fmt.Sprintf("s%d", n), Policy: "p", State: models.StateRunning, Address: address, VPNs: []string{vpn}})
		}
	}
	for _, vpn := range []string{"dead-1", "dead-2", "dead-3", "dead-4"} {
		add(vpn, "acme", true)
	}
	add("office", "globex", false)
	broker := newBroker(t, fakeRecords{sandboxes: boxes}, nil, policy)
	broker.WithVPNs(NewVPNs(tunnels))
	msg := question(t, "web.corp.internal")
	upstream := func(sb models.Sandbox) dns.Upstream {
		ruling, err := broker.Resolve(t.Context(), dns.Question{Source: sb.Address.Addr(), Name: "web.corp.internal"})
		if err != nil || ruling.Upstream == nil {
			t.Fatalf("%s: %+v, %v", sb.ID, ruling, err)
		}

		return ruling.Upstream
	}
	var silent, healthy []dns.Upstream
	for _, sb := range boxes {
		if sb.VPNs[0] == "office" {
			healthy = append(healthy, upstream(sb))

			continue
		}
		silent = append(silent, upstream(sb))
	}
	synctest.Test(t, func(t *testing.T) {
		for _, up := range silent {
			for range tunnel.MaxSourceLookups {
				go func() {
					if _, err := up.Exchange(t.Context(), "udp", msg); err == nil {
						t.Error("a silent nameserver answered")
					}
				}()
			}
		}
		synctest.Wait()
		if held := broker.vpns.lookups.all; held != tunnel.MaxOwnerLookups {
			t.Errorf("the owner of the silent vpns holds %d lookups, want %d", held, tunnel.MaxOwnerLookups)
		}
		for range tunnel.MaxSourceLookups {
			for _, up := range healthy {
				if _, err := up.Exchange(t.Context(), "udp", msg); err != nil {
					t.Errorf("the other owner: %v", err)
				}
			}
		}
		// An owner that changes while lookups run must not leave them counted.
		tunnels["dead-1"].owner = "globex"
		time.Sleep(tunnel.LookupTimeout + time.Second)
		synctest.Wait()
		if v := broker.vpns; v.lookups.all != 0 || v.behind.all != 0 || v.owned.all != 0 || len(v.owned.of) != 0 {
			t.Errorf("%d, %d and %d lookups are still counted", v.lookups.all, v.behind.all, v.owned.all)
		}
	})
}

// A tailnet that grew past a limit is closed whole, which is no reason to cut the sandbox's other VPN.
func TestAVPNPastALimitTakesNothingFromAHealthyOne(t *testing.T) {
	_, vpn, tunnels, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one", "two"}}, models.Sandbox{}, "vpn:one", "vpn:two")
	tunnels["two"].routes = []netip.Prefix{netip.MustParsePrefix("10.60.0.0/24")}
	open, err := vpn.Route(t.Context(), source, web)
	if err != nil {
		t.Fatal(err)
	}
	tunnels["two"].routes, tunnels["two"].down, tunnels["two"].limit = network.Private, true, tunnel.TooMany("routes", tunnel.MaxRoutes)
	if stays, err := vpn.Allowed(t.Context(), open); err != nil || !stays {
		t.Errorf("the open connection of the healthy VPN is cut: %v", err)
	}
	if route, err := vpn.Route(t.Context(), source, web); err != nil || route.VPN != "one" {
		t.Errorf("a new connection goes to %q, %v", route.VPN, err)
	}
	_, restarted, again, _ := twoCompanies(t, models.Sandbox{VPNs: []string{"one", "two"}}, models.Sandbox{}, "vpn:one", "vpn:two")
	again["two"] = tunnels["two"]
	if route, err := restarted.Route(t.Context(), source, web); err != nil || route.VPN != "one" {
		t.Errorf("the first connection after a restart goes to %q, %v", route.VPN, err)
	}
	if route, err := vpn.Route(t.Context(), source, netip.MustParseAddrPort("10.60.0.1:443")); err == nil {
		t.Errorf("what no live VPN carries went to %q", route.VPN)
	}
}
