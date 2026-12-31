package broker

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/sshkey"
)

type fakeSSHKeys map[string][]models.SSHServer

func (f fakeSSHKeys) Signer(name string) (models.SSHKey, ssh.Signer, error) {
	servers, ok := f[name]
	if !ok {
		return models.SSHKey{}, nil, sshkey.ErrNotFound
	}

	return models.SSHKey{Name: name, Servers: servers}, nil, nil
}

type fakeResolved map[netip.Addr][]string

func (f fakeResolved) Names(_ string, addr netip.Addr) []string { return slices.Clone(f[addr]) }

func hostKey(t *testing.T) string {
	t.Helper()

	_, signer, err := sshproxy.Generate("host")
	if err != nil {
		t.Fatal(err)
	}

	return sshproxy.AuthorizedKey(signer.PublicKey())
}

func TestAuthorizePicksTheKeyOfTheServerTheGuestDialed(t *testing.T) {
	one, two := hostKey(t), hostKey(t)
	server := func(user, host string, port int, key string) models.SSHServer {
		return models.SSHServer{User: user, Host: host, Port: port, HostKey: key}
	}
	names := fakeResolved{upstream: {"api.example.com", "alias.example.com"}}
	denyName := []models.Rule{
		{Action: models.ActionDeny, Protocol: "tcp", Ports: []int{22}, Destination: models.Destination{Kind: models.DestinationDomain, Value: "alias.example.com"}},
		{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationCIDR, Value: "0.0.0.0/0"}},
	}

	for name, tc := range map[string]struct {
		keys    fakeSSHKeys
		user    string
		port    uint16
		policy  []models.Rule
		want    string
		refusal string
	}{
		"by name":                      {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one)}}, "deploy", 22, nil, "web", ""},
		"by address":                   {fakeSSHKeys{"web": {server("deploy", upstream.String(), 22, one)}}, "deploy", 22, nil, "web", ""},
		"by user":                      {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one)}, "db": {server("root", "api.example.com", 22, one)}}, "root", 22, nil, "db", ""},
		"wrong user":                   {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one)}}, "root", 22, nil, "", "only for deploy"},
		"wrong port":                   {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one)}}, "deploy", 2222, nil, "", "no ssh key for this server"},
		"wrong name":                   {fakeSSHKeys{"web": {server("deploy", "other.example.com", 22, one)}}, "deploy", 22, nil, "", "no ssh key for this server"},
		"removed key":                  {fakeSSHKeys{}, "deploy", 22, nil, "", "no ssh key for this server"},
		"two host keys":                {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one), server("deploy", upstream.String(), 22, two)}}, "deploy", 22, nil, "", "one address with different ssh keys"},
		"policy denies its other name": {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one), server("deploy", "alias.example.com", 22, one)}}, "deploy", 22, denyName, "", "network policy refuses"},
		"policy denies":                {fakeSSHKeys{"web": {server("deploy", "api.example.com", 22, one)}}, "deploy", 22, []models.Rule{{Action: models.ActionDeny, Destination: models.Destination{Kind: models.DestinationCIDR, Value: "0.0.0.0/0"}}}, "", "network policy refuses"},
	} {
		t.Run(name, func(t *testing.T) {
			sb := models.Sandbox{ID: "sb", State: models.StateRunning, Address: netip.PrefixFrom(source, 16), SSHKeys: []string{"web", "db"}}
			var policies []models.Policy
			if tc.policy != nil {
				sb.Policy = "p"
				policies = append(policies, models.Policy{Name: "p", Rules: tc.policy})
			}
			b, log := newBrokerLog(t, fakeRecords{sandboxes: []models.Sandbox{sb}}, fakeSecrets{}, policies...)
			director := NewSSH(b, tc.keys, names)

			login, err := director.Authorize(t.Context(), sshproxy.Request{Source: source, Destination: netip.AddrPortFrom(upstream, tc.port), User: tc.user})
			if tc.refusal != "" {
				refusal, ok := errors.AsType[*sshproxy.Refusal](err)
				if !ok || !strings.Contains(refusal.Reason, tc.refusal) {
					t.Fatalf("Authorize = %v, want a refusal with %q", err, tc.refusal)
				}
				if len(log.records) != 1 || log.records[0].Verdict != string(models.ActionDeny) {
					t.Errorf("the refusal logged %+v, want one deny", log.records)
				}

				return
			}
			if err != nil || login.Key != tc.want {
				t.Fatalf("Authorize = %q, %v, want %q", login.Key, err, tc.want)
			}
			if len(log.records) != 1 || log.records[0].Source != egress.SourceSSH {
				t.Errorf("the login logged %+v, want one ssh record", log.records)
			}
			if stays, err := director.Allowed(t.Context(), source, login); err != nil || !stays {
				t.Errorf("Allowed right after the login = %v, %v, want true", stays, err)
			}
		})
	}
}

func TestAConnectionEndsOnceItsGrantItsServerOrItsHostKeyIsGone(t *testing.T) {
	key := hostKey(t)
	held := models.SSHServer{User: "deploy", Host: "api.example.com", Port: 22, HostKey: key}
	host, err := sshkey.ParseHostKey(key)
	if err != nil {
		t.Fatal(err)
	}
	login := sshproxy.Login{Key: "web", Host: held.Host, User: held.User, Address: netip.AddrPortFrom(upstream, 22), HostKey: host}
	rekeyed := held
	rekeyed.HostKey = hostKey(t)

	for name, tc := range map[string]struct {
		granted []string
		servers []models.SSHServer
		want    bool
	}{
		"held":       {[]string{"web"}, []models.SSHServer{held}, true},
		"ungranted":  {nil, []models.SSHServer{held}, false},
		"disallowed": {[]string{"web"}, nil, false},
		"other host": {[]string{"web"}, []models.SSHServer{rekeyed}, false},
	} {
		sb := models.Sandbox{ID: "sb", State: models.StateRunning, Address: netip.PrefixFrom(source, 16), SSHKeys: tc.granted}
		b := newBroker(t, fakeRecords{sandboxes: []models.Sandbox{sb}}, fakeSecrets{})
		// No names: what the guest resolved has run out by the time a session is judged again.
		got, err := NewSSH(b, fakeSSHKeys{"web": tc.servers}, fakeResolved{}).Allowed(t.Context(), source, login)
		if err != nil || got != tc.want {
			t.Errorf("%s: Allowed = %v, %v, want %v", name, got, err, tc.want)
		}
	}
}
