package broker

import (
	"net/http"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/services/secret"
)

// fakeOwned answers each sandbox's own secrets by id, and counts the reads.
type fakeOwned struct {
	mu      sync.Mutex
	secrets map[string][]secret.Redeemed
	reads   int
}

func (f *fakeOwned) Redeem(id string) ([]secret.Redeemed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.reads++

	return f.secrets[id], nil
}

// Tenants own one name under one placeholder: each gets its own value, a rotation lands on the next request, and nobody else gets one.
func TestTheProxyGivesEachSandboxTheSecretItOwnsAndReadsARotationLive(t *testing.T) {
	sandboxes := []models.Sandbox{
		{ID: "tenant-a", SandboxSecrets: []string{"AGENT_KEY"}, Policy: "open", Address: netip.MustParsePrefix("10.87.0.2/16")},
		{ID: "tenant-b", SandboxSecrets: []string{"AGENT_KEY"}, Policy: "open", Address: netip.MustParsePrefix("10.87.0.3/16")},
		{ID: "tenant-c", Policy: "open", Address: netip.MustParsePrefix("10.87.0.4/16")},
	}
	s := newStack(t, sandboxes, open)

	put := func(id, value string) {
		t.Helper()
		if _, err := s.owned.Put(id, secret.Owning{Name: "AGENT_KEY", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "sys_shardph_agent_key"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	put("tenant-a", "tenant-a-value-0001")
	put("tenant-b", "tenant-b-value-0002")

	const sends = "Bearer sys_shardph_agent_key"
	check := func(from, url, want string) {
		t.Helper()
		if status, sent := s.send(t, from, url, sends); status != http.StatusBadGateway || sent != want {
			t.Errorf("%s to %s: the guest got %d and the broker let out %q, want %q", from, url, status, sent, want)
		}
	}

	check("tenant-a", "https://api.example.com/v1", "Bearer tenant-a-value-0001")
	check("tenant-b", "https://api.example.com/v1", "Bearer tenant-b-value-0002")
	check("tenant-c", "https://api.example.com/v1", sends)
	check("tenant-a", "https://other.example.com/v1", sends)
	check("tenant-a", "http://api.example.com/v1", sends)

	put("tenant-a", "tenant-a-value-0003")
	check("tenant-a", "https://api.example.com/v1", "Bearer tenant-a-value-0003")
	check("tenant-b", "https://api.example.com/v1", "Bearer tenant-b-value-0002")

	if err := s.owned.Remove("tenant-a", "AGENT_KEY"); err != nil {
		t.Fatal(err)
	}
	check("tenant-a", "https://api.example.com/v1", sends)
}

// A sandbox that owns no secret costs the proxy no read of the store, on every request it sends.
func TestRewriteReadsNoOwnedSecretsForASandboxThatOwnsNone(t *testing.T) {
	records := fakeRecords{sandboxes: []models.Sandbox{{ID: "sb", Secrets: []string{"TOKEN"}, Address: netip.MustParsePrefix("10.87.0.2/16")}}}
	secrets := fakeSecrets{"TOKEN": {Name: "TOKEN", Placeholder: "mock-TOKEN", Destinations: []string{"api.example.com"}}}
	owned := &fakeOwned{}
	b, _ := newOwnedBrokerLog(t, records, secrets, owned)

	out := request(t, http.MethodGet, "https://api.example.com/v1")
	out.Header.Set("Authorization", "Bearer mock-TOKEN")
	if _, err := b.Rewrite(t.Context(), proxy.Request{Source: source, Host: "api.example.com", Port: 443, TLS: true}, out, nil, unlimited); err != nil {
		t.Fatalf("Rewrite: %v", err)
	}

	if owned.reads != 0 {
		t.Errorf("the broker read the owned store %d times for a sandbox that owns nothing", owned.reads)
	}
	if out.Header.Get("Authorization") != "Bearer real-TOKEN" {
		t.Errorf("the grant was not swapped: %v", out.Header)
	}
}

func newOwnedStore(t *testing.T, root string) *secret.Owned {
	t.Helper()

	owned, err := secret.NewOwned(filepath.Join(root, "sandbox-secrets"))
	if err != nil {
		t.Fatal(err)
	}

	return owned
}
