package broker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/services/secret"
)

// SHARD-299: a guest that put its placeholder in Upgrade read the granted value back from the proxy's 502.
func TestAGuestNeverReadsASecretBackFromA502(t *testing.T) {
	records := fakeRecords{sandboxes: []models.Sandbox{{ID: "sb", Secrets: []string{"TOKEN"}, Address: netip.MustParsePrefix("127.0.0.1/8")}}}
	secrets := fakeSecrets{"TOKEN": {Name: "TOKEN", Placeholder: "mock-TOKEN", Destinations: []string{"api.example.com"}}}

	ca := currentCA(t, t.TempDir())
	var logged bytes.Buffer
	server, err := proxy.New(proxy.Config{Address: netip.MustParseAddr("127.0.0.1"), CA: func(netip.Addr) (*proxy.CA, error) { return ca, nil }, Director: newBroker(t, records, secrets), Log: log.New(&logged, "", 0)})
	if err != nil {
		t.Fatal(err)
	}

	listeners := make([]net.Listener, 2)
	for i := range listeners {
		if listeners[i], err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, listeners[0], listeners[1]) }()

	// A tab is a valid header byte but no protocol name, so the reverse proxy refuses the upgrade before it dials.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listeners[0].Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "api.example.com"
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "x\tmock-TOKEN")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	// The proxy logs after it answers, so the log is read once the proxy has stopped.
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}

	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "real-TOKEN") {
		t.Errorf("the guest got %d %s, want a 502 without the value of TOKEN", resp.StatusCode, body)
	}
	if strings.Contains(logged.String(), "real-TOKEN") {
		t.Errorf("the proxy log holds the value of TOKEN:\n%s", logged.String())
	}
}

// pinned stands in for the bridge, which names the sandbox behind a connection: every request it serves comes from one
// sandbox's address. It keeps the headers the broker let out, and dials an upstream that refuses, so nothing leaves the host.
type pinned struct {
	*Broker
	source   netip.Addr
	upstream netip.AddrPort

	mu   sync.Mutex
	sent []http.Header
}

func (p *pinned) Decide(ctx context.Context, req proxy.Request) (proxy.Decision, error) {
	req.Source = p.source
	decision, err := p.Broker.Decide(ctx, req)
	if decision.Allowed {
		decision.Upstream = p.upstream
	}

	return decision, err
}

func (p *pinned) Rewrite(ctx context.Context, req proxy.Request, out *http.Request, body []byte, reserve proxy.Reserve) ([]byte, error) {
	req.Source = p.source
	body, err := p.Broker.Rewrite(ctx, req, out, body, reserve)

	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, out.Header.Clone())

	return body, err
}

func (p *pinned) Untrusted(ctx context.Context, req proxy.Request, upstream netip.AddrPort, reason string) error {
	req.Source = p.source

	return p.Broker.Untrusted(ctx, req, upstream, reason)
}

func (p *pinned) Recheck(ctx context.Context, req proxy.Request, upstream netip.AddrPort) (proxy.Decision, error) {
	req.Source = p.source

	return p.Broker.Recheck(ctx, req, upstream)
}

// last is the Authorization header of the last request the broker let out, and false when none reached it.
func (p *pinned) last() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.sent) == 0 {
		return "", false
	}
	header := p.sent[len(p.sent)-1].Get("Authorization")
	p.sent = nil

	return header, true
}

// stack is the proxy in front of the broker, over the real secret and policy stores, as the daemon wires them.
type stack struct {
	secrets *secret.Store
	owned   *secret.Owned
	records *countingRecords
	ca      *proxy.CA
	fronts  map[string]*front
}

// front is one sandbox's way into the proxy: its listeners, and what the broker let out for it.
type front struct {
	director *pinned
	plain    net.Listener
	secure   net.Listener
}

func newStack(t *testing.T, sandboxes []models.Sandbox, policies ...models.Policy) *stack {
	t.Helper()

	// The records grant before any set, so no holder is named: a set then reads as the first of its name.
	root := t.TempDir()
	secrets, err := secret.New(filepath.Join(root, "secrets"), func(string) ([]string, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}

	records := &countingRecords{sandboxes: sandboxes}
	owned := newOwnedStore(t, root)
	b, _ := newOwnedBrokerLog(t, records, secrets, owned, policies...)

	ca := currentCA(t, filepath.Join(root, "proxy"))

	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upstream := netip.MustParseAddrPort(refused.Addr().String())
	if err := refused.Close(); err != nil {
		t.Fatal(err)
	}

	s := &stack{secrets: secrets, owned: owned, records: records, ca: ca, fronts: map[string]*front{}}
	for _, sb := range sandboxes {
		s.fronts[sb.ID] = newFront(t, ca, &pinned{Broker: b, source: sb.Address.Addr(), upstream: upstream})
	}

	return s
}

// newFront serves the proxy for one sandbox on two listeners of its own, until the test ends.
func newFront(t *testing.T, ca *proxy.CA, director *pinned) *front {
	t.Helper()

	plain, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	secure, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	server, err := proxy.New(proxy.Config{Address: netip.MustParseAddr("127.0.0.1"), CA: func(netip.Addr) (*proxy.CA, error) { return ca, nil }, Director: director, Log: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, plain, secure) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})

	return &front{director: director, plain: plain, secure: secure}
}

// send makes one request from the sandbox as a guest that trusts the proxy CA would, and answers the status the guest got
// and the Authorization header the broker let out, empty when the request never reached it.
func (s *stack) send(t *testing.T, id, url, authorization string) (int, string) {
	t.Helper()

	f := s.fronts[id]
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(s.ca.CertPEM())
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", f.plain.Addr().String())
		},
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			dialer := &tls.Dialer{Config: &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12}}

			return dialer.DialContext(ctx, "tcp", f.secure.Addr().String())
		},
	}}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", authorization)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", id, url, err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}

	sent, _ := f.director.last()

	return resp.StatusCode, sent
}

// A * secret through the proxy itself: the value goes into any HTTPS host the policy lets the sandbox reach, and a deny
// rule, the floor and plain HTTP all still keep it out.
func TestTheProxyPutsAStarValueInWhereThePolicyAllows(t *testing.T) {
	sandboxes := []models.Sandbox{{ID: "fenced", Policy: "fence", Secrets: []string{"TOKEN"}, Address: netip.MustParsePrefix("10.87.0.2/16")}}
	fence := models.Policy{Name: "fence", Rules: []models.Rule{
		{Action: models.ActionDeny, Destination: models.Destination{Kind: models.DestinationDomain, Value: "evil.example.net"}, Protocol: "tcp", Ports: []int{80, 443}},
		{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationGroup, Value: "any"}},
	}}
	s := newStack(t, sandboxes, fence)

	if _, err := s.secrets.Set("TOKEN", "sk_live_synthetic_0001", []string{"*"}, ""); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		url        string
		wantStatus int
		wantSent   string
	}{
		{"https://api.example.com/v1", http.StatusBadGateway, "Bearer sk_live_synthetic_0001"},
		{"https://other.example.com/v1", http.StatusBadGateway, "Bearer sk_live_synthetic_0001"},
		{"http://api.example.com/v1", http.StatusBadGateway, "Bearer mock-TOKEN"},
		{"https://evil.example.net/v1", http.StatusForbidden, ""},
		{"https://private.example.net/v1", http.StatusForbidden, ""},
	} {
		status, sent := s.send(t, "fenced", tc.url, "Bearer mock-TOKEN")
		if status != tc.wantStatus || sent != tc.wantSent {
			t.Errorf("%s: the guest got %d and the broker let out %q, want %d and %q", tc.url, status, sent, tc.wantStatus, tc.wantSent)
		}
	}
}

// open lets a sandbox reach every public host, so only the grants decide what the proxy puts in.
var open = models.Policy{Name: "open", Rules: []models.Rule{
	{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationGroup, Value: "any"}},
}}

// Many tenants on one host: each sandbox holds its own secret in the same variable under the same placeholder, and the
// proxy puts in the value of the sandbox that sent the request. No placeholder, shared or not, redeems another's secret,
// and a * secret, whose placeholder would carry it to any host, holds to that too.
func TestTheProxyGivesEachSandboxItsOwnSecretUnderOnePlaceholder(t *testing.T) {
	for _, grant := range []struct{ dest, url string }{
		{"api.example.com", "https://api.example.com/v1"},
		{"*", "https://other.example.com/v1"},
	} {
		t.Run(grant.dest, func(t *testing.T) {
			eachSandboxItsOwnSecret(t, grant.dest, grant.url)
		})
	}
}

func eachSandboxItsOwnSecret(t *testing.T, dest, url string) {
	t.Helper()

	s := newStack(t, []models.Sandbox{
		{ID: "tenant-a", Secrets: []string{"TENANT_A_GITHUB", "TENANT_A_ONLY"}, SecretEnv: map[string]string{"TENANT_A_GITHUB": "GITHUB_TOKEN"}, Address: netip.MustParsePrefix("10.87.0.2/16")},
		{ID: "tenant-b", Secrets: []string{"TENANT_B_GITHUB"}, SecretEnv: map[string]string{"TENANT_B_GITHUB": "GITHUB_TOKEN"}, Address: netip.MustParsePrefix("10.87.0.3/16")},
		{ID: "tenant-c", Policy: "open", Address: netip.MustParsePrefix("10.87.0.4/16")},
	}, open)

	for _, sec := range []struct{ name, value, placeholder string }{
		{"TENANT_A_GITHUB", "tenant-a-value-0001", "ghp_placeholder01"},
		{"TENANT_B_GITHUB", "tenant-b-value-0002", "ghp_placeholder01"},
		{"TENANT_A_ONLY", "tenant-a-only-0003", ""},
	} {
		if _, err := s.secrets.Set(sec.name, sec.value, []string{dest}, sec.placeholder); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct{ from, sends, want string }{
		{"tenant-a", "Bearer ghp_placeholder01", "Bearer tenant-a-value-0001"},
		{"tenant-b", "Bearer ghp_placeholder01", "Bearer tenant-b-value-0002"},
		{"tenant-a", "Bearer mock-TENANT_A_ONLY", "Bearer tenant-a-only-0003"},
		{"tenant-b", "Bearer mock-TENANT_A_ONLY", "Bearer mock-TENANT_A_ONLY"},
		{"tenant-c", "Bearer ghp_placeholder01", "Bearer ghp_placeholder01"},
		{"tenant-c", "Bearer mock-TENANT_A_ONLY", "Bearer mock-TENANT_A_ONLY"},
	} {
		status, sent := s.send(t, tc.from, url, tc.sends)
		if status != http.StatusBadGateway || sent != tc.want {
			t.Errorf("%s sent %q to %s: the guest got %d and the broker let out %q, want %q", tc.from, tc.sends, url, status, sent, tc.want)
		}
	}
}

// A grant with no variable on a running sandbox is a record change: the proxy honours it from the next request, and
// stops at the ungrant, with no restart in between.
func TestTheProxyHonoursALiveGrantFromTheNextRequest(t *testing.T) {
	live := models.Sandbox{ID: "live", State: models.StateRunning, Policy: "open", Address: netip.MustParsePrefix("10.87.0.2/16")}
	s := newStack(t, []models.Sandbox{live}, open)
	if _, err := s.secrets.Set("TOKEN", "token-value-0001", []string{"api.example.com"}, ""); err != nil {
		t.Fatal(err)
	}

	granted := live
	granted.Secrets = []string{"TOKEN"}
	granted.SecretEnv = map[string]string{"TOKEN": ""}

	for _, step := range []struct {
		record models.Sandbox
		want   string
	}{
		{live, "Bearer mock-TOKEN"},
		{granted, "Bearer token-value-0001"},
		{live, "Bearer mock-TOKEN"},
	} {
		s.records.bump([]models.Sandbox{step.record})
		if _, sent := s.send(t, "live", "https://api.example.com/v1", "Bearer mock-TOKEN"); sent != step.want {
			t.Errorf("with secrets %v the broker let out %q, want %q", step.record.Secrets, sent, step.want)
		}
	}
}

// currentCA is the CA a new sandbox of the root at dir trusts.
func currentCA(t *testing.T, dir string) *proxy.CA {
	t.Helper()

	cas, err := proxy.LoadCAs(dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := cas.Named(proxy.CurrentCA)
	if err != nil {
		t.Fatal(err)
	}

	return ca
}

// The proxy signs with the CA of the sandbox a connection comes from, so a sandbox from before the upgrade and a new one work side by side.
func TestProxyCAIsTheOneTheSandboxAtTheSourceTrusts(t *testing.T) {
	records := fakeRecords{sandboxes: []models.Sandbox{
		{ID: "old", Address: netip.MustParsePrefix("10.87.0.2/16")},
		{ID: "new", Address: netip.MustParsePrefix("10.87.0.3/16"), ProxyCA: proxy.CurrentCA},
	}}
	b := newBroker(t, records, fakeSecrets{})

	for source, want := range map[string]string{"10.87.0.2": "", "10.87.0.3": proxy.CurrentCA} {
		if got, err := b.ProxyCA(netip.MustParseAddr(source)); err != nil || got != want {
			t.Errorf("the sandbox at %s trusts %q, %v; want %q", source, got, err, want)
		}
	}
	if _, err := b.ProxyCA(netip.MustParseAddr("10.87.0.9")); err == nil {
		t.Error("an address no sandbox holds got a CA")
	}
}
