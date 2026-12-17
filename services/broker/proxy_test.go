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

	ca, err := proxy.LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	server, err := proxy.New(proxy.Config{Address: netip.MustParseAddr("127.0.0.1"), CA: ca, Director: newBroker(t, records, secrets), Log: log.New(&logged, "", 0)})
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

	records := fakeRecords{sandboxes: sandboxes}
	b, _ := newBrokerLog(t, records, secrets, policies...)

	ca, err := proxy.LoadCA(filepath.Join(root, "proxy"))
	if err != nil {
		t.Fatal(err)
	}

	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upstream := netip.MustParseAddrPort(refused.Addr().String())
	if err := refused.Close(); err != nil {
		t.Fatal(err)
	}

	s := &stack{secrets: secrets, ca: ca, fronts: map[string]*front{}}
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

	server, err := proxy.New(proxy.Config{Address: netip.MustParseAddr("127.0.0.1"), CA: ca, Director: director, Log: log.New(io.Discard, "", 0)})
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

// The every-host opt-in through the proxy itself: the value goes into any HTTPS host the policy lets the sandbox reach,
// and a deny rule, the floor and plain HTTP all still keep it out.
func TestTheProxyPutsAnAnyDestinationValueInWhereThePolicyAllows(t *testing.T) {
	sandboxes := []models.Sandbox{{ID: "fenced", Policy: "fence", Secrets: []string{"TOKEN"}, Address: netip.MustParsePrefix("10.87.0.2/16")}}
	fence := models.Policy{Name: "fence", Rules: []models.Rule{
		{Action: models.ActionDeny, Destination: models.Destination{Kind: models.DestinationDomain, Value: "evil.example.net"}, Protocol: "tcp", Ports: []int{80, 443}},
		{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationGroup, Value: "any"}},
	}}
	s := newStack(t, sandboxes, fence)

	if _, err := s.secrets.SetAnyDestination("TOKEN", "sk_live_synthetic_0001", ""); err != nil {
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
