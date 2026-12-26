package broker

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
)

// A recheck follows the sandbox's policy through attach, detach and tighten, against the address the stream reached, and logs a refusal alone.
// A sandbox beside it whose policy never changes keeps every stream through all of it, with nothing logged, even with its secret removed.
func TestARecheckJudgesAnOpenStreamUnderEachPolicyChangeAndLogsTheRefusalsAlone(t *testing.T) {
	domain := func(host string) models.Rule {
		return models.Rule{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationDomain, Value: host}, Protocol: "tcp", Ports: []int{80, 443}}
	}
	wide := models.Policy{Name: "wide", Rules: []models.Rule{domain("api.example.com"), domain("other.example.com")}}
	narrow := models.Policy{Name: "narrow", Rules: []models.Rule{domain("other.example.com")}}
	holding := func(policy string) []models.Sandbox {
		return []models.Sandbox{
			{ID: "sb", Policy: policy, Address: netip.MustParsePrefix("10.87.0.2/16")},
			// steady's secret was removed from the store, which no verdict reads.
			{ID: "steady", Policy: "wide", Secrets: []string{"GONE"}, Address: netip.MustParsePrefix("10.87.0.3/16")},
		}
	}
	records := &countingRecords{sandboxes: holding("")}
	b, log := newBrokerLog(t, records, fakeSecrets{}, wide, narrow)

	stream := proxy.Request{Source: source, Host: "api.example.com", Port: 443, TLS: true}
	reached := netip.AddrPortFrom(upstream, 443)
	kept := proxy.Request{Source: source, Host: "other.example.com", Port: 443, TLS: true}
	steady := proxy.Request{Source: netip.MustParseAddr("10.87.0.3"), Host: "api.example.com", Port: 443, TLS: true}

	for _, step := range []struct {
		name   string
		policy string
		allow  bool
	}{
		{"attach narrow", "narrow", false},
		{"detach", "", true},
		{"attach wide", "wide", true},
		{"tighten to narrow", "narrow", false},
	} {
		records.bump(holding(step.policy))
		before := len(log.records)

		got, err := b.Recheck(t.Context(), stream, reached)
		if err != nil {
			t.Fatalf("%s: Recheck: %v", step.name, err)
		}
		if got.Allowed != step.allow {
			t.Errorf("%s: the stream to api.example.com got %+v, want allowed %v", step.name, got, step.allow)
		}
		still, err := b.Recheck(t.Context(), kept, reached)
		if err != nil || !still.Allowed {
			t.Errorf("%s: the stream to other.example.com got %+v, %v, want it kept", step.name, still, err)
		}
		other, err := b.Recheck(t.Context(), steady, reached)
		if err != nil || !other.Allowed {
			t.Errorf("%s: the stream of the sandbox whose policy never changed got %+v, %v, want it kept", step.name, other, err)
		}

		logged := log.records[before:]
		switch {
		case step.allow && len(logged) != 0:
			t.Errorf("%s: a recheck that cut nothing logged %+v", step.name, logged)
		case !step.allow && (len(logged) != 1 || logged[0].Verdict != string(models.ActionDeny) || logged[0].Host != "api.example.com" || logged[0].Address != upstream.String()):
			t.Errorf("%s: the recheck logged %+v, want one deny for api.example.com at %s", step.name, logged, upstream)
		}
	}
}

// A refusal the log cannot take still comes back as a refusal, marked unlogged, so the proxy cuts on it.
func TestARecheckTheLogRefusesStillAnswersTheRefusal(t *testing.T) {
	narrow := models.Policy{Name: "narrow", Rules: []models.Rule{{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationDomain, Value: "other.example.com"}, Protocol: "tcp", Ports: []int{80, 443}}}}
	records := fakeRecords{sandboxes: []models.Sandbox{{ID: "sb", Policy: "narrow", Address: netip.MustParsePrefix("10.87.0.2/16")}}}
	b, log := newBrokerLog(t, records, fakeSecrets{}, narrow)
	log.err = errors.New("the disk is full")

	got, err := b.Recheck(t.Context(), proxy.Request{Source: source, Host: "api.example.com", Port: 443, TLS: true}, netip.AddrPortFrom(upstream, 443))
	if got.Allowed || !errors.Is(err, proxy.ErrUnlogged) || !errors.Is(err, log.err) {
		t.Errorf("Recheck = %+v, %v; want the refusal with an unlogged error that wraps the log's", got, err)
	}
}

// Records that do not read back give no decision at all, never a refusal, so the proxy keeps the stream.
func TestARecheckOverUnreadableRecordsAnswersNoDecision(t *testing.T) {
	b, log := newBrokerLog(t, fakeRecords{err: errors.New("the record of sb does not read back")}, fakeSecrets{})

	got, err := b.Recheck(t.Context(), proxy.Request{Source: source, Host: "api.example.com", Port: 443, TLS: true}, netip.AddrPortFrom(upstream, 443))
	if err == nil || errors.Is(err, proxy.ErrUnlogged) || got.Rule != "" {
		t.Errorf("Recheck = %+v, %v; want no decision and a fault that is not an unlogged refusal", got, err)
	}
	if len(log.records) != 0 {
		t.Errorf("a recheck with no decision logged %+v", log.records)
	}
}
