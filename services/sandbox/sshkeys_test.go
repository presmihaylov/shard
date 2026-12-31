package sandbox_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/sshkey"
	"github.com/presmihaylov/shard/services/supervisor"
)

// sshServer is a server on 127.0.0.1 that takes the logins accepts answers true for.
func sshServer(t *testing.T, accepts func(user string, key ssh.PublicKey) bool) (port int, hostKey string) {
	t.Helper()

	_, host, err := sshproxy.Generate("host")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if !accepts(c.User(), key) {
			return nil, errors.New("not this key")
		}

		return &ssh.Permissions{}, nil
	}}
	cfg.AddHostKey(host)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() }) //nolint:errcheck // the test is over
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				server, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				go func() {
					for ch := range chans {
						_ = ch.Reject(ssh.Prohibited, "") //nolint:errcheck // the client is leaving
					}
				}()
				_ = server.Wait() //nolint:errcheck // it ends as the client leaves
			}()
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, sshproxy.AuthorizedKey(host.PublicKey())
}

type loopback struct{}

func (loopback) Reach(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
}

func newSSHStores(t *testing.T, records ...models.Sandbox) (*sandbox.Stores, *sshkey.Store) {
	t.Helper()

	keys, err := sshkey.New(filepath.Join(t.TempDir(), "ssh-keys"))
	if err != nil {
		t.Fatal(err)
	}

	return sandbox.NewStores(sandbox.StoresConfig{
		Repo: &fakeRepo{r: &recorder{}, left: records}, SSHKeys: keys, Reach: loopback{},
		Network: func() (sandbox.Reapplier, error) { return reapplying{}, nil },
	}), keys
}

func loginTo(port int) sandbox.SSHLogin {
	return sandbox.SSHLogin{User: "deploy", Host: "web.example.com", Port: port}
}

func TestAServerIsStoredOnlyOnceTheKeyLoggedInToIt(t *testing.T) {
	stores, keys := newSSHStores(t)
	key, err := stores.CreateSSHKey("web")
	if err != nil {
		t.Fatal(err)
	}
	accept := false
	port, hostKey := sshServer(t, func(user string, k ssh.PublicKey) bool {
		return accept && user == "deploy" && strings.HasPrefix(key.PublicKey, sshproxy.AuthorizedKey(k))
	})

	_, err = stores.AllowSSHServer(t.Context(), "web", sandbox.SSHServerRequest{SSHLogin: loginTo(port), HostKey: hostKey})
	if _, refused := errors.AsType[*sshproxy.RefusedError](err); !refused {
		t.Fatalf("allow of a server that refuses the key = %v, want a RefusedError", err)
	}
	if held, err := keys.Get("web"); err != nil || len(held.Servers) != 0 {
		t.Fatalf("a refused login left %+v, %v", held.Servers, err)
	}

	accept = true
	scanned, err := stores.ScanSSHHost(t.Context(), sandbox.SSHHostRequest{Host: "web.example.com", Port: port})
	if err != nil || scanned.HostKey != hostKey {
		t.Fatalf("scan = %+v, %v, want %s", scanned, err, hostKey)
	}
	_, err = stores.AllowSSHServer(t.Context(), "web", sandbox.SSHServerRequest{SSHLogin: loginTo(port), HostKey: "SHA256:wrong"})
	if _, mismatch := errors.AsType[*sshproxy.HostKeyError](err); !mismatch {
		t.Fatalf("allow with another fingerprint = %v, want a HostKeyError", err)
	}
	view, err := stores.AllowSSHServer(t.Context(), "web", sandbox.SSHServerRequest{SSHLogin: loginTo(port), HostKey: scanned.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Servers) != 1 || view.Servers[0].HostKey != hostKey {
		t.Errorf("the fingerprint stored %+v, want the whole key %s", view.Servers, hostKey)
	}
}

func TestAKeyIsReplacedOnlyWhenEveryServerTakesTheNewOne(t *testing.T) {
	stores, _ := newSSHStores(t)
	old, err := stores.CreateSSHKey("web")
	if err != nil {
		t.Fatal(err)
	}
	port, hostKey := sshServer(t, func(_ string, k ssh.PublicKey) bool {
		return strings.HasPrefix(old.PublicKey, sshproxy.AuthorizedKey(k))
	})
	if _, err := stores.AllowSSHServer(t.Context(), "web", sandbox.SSHServerRequest{SSHLogin: loginTo(port), HostKey: hostKey}); err != nil {
		t.Fatal(err)
	}
	private, signer, err := sshproxy.Generate("new")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := stores.SetSSHKey(t.Context(), "web", sandbox.SSHKeyRequest{PrivateKey: string(private)}); err == nil {
		t.Fatal("a key its server refuses replaced the old one")
	}
	if held, err := stores.SSHKey("web"); err != nil || held.Fingerprint != old.Fingerprint {
		t.Fatalf("the refused replace left %s, %v, want the old key", held.Fingerprint, err)
	}
	view, err := stores.SetSSHKey(t.Context(), "web", sandbox.SSHKeyRequest{PrivateKey: string(private), Force: true})
	if err != nil || view.Fingerprint != ssh.FingerprintSHA256(signer.PublicKey()) || len(view.Servers) != 1 {
		t.Errorf("a forced replace = %+v, %v, want the new key on the same server", view, err)
	}
}

func TestAKeyInUseStaysAndItsNameIsNotReused(t *testing.T) {
	stores, _ := newSSHStores(t, models.Sandbox{ID: "sb-1", Name: "agent", SSHKeys: []string{"web"}})
	if _, err := stores.CreateSSHKey("web"); err == nil {
		t.Fatal("a create reused the name of a removed key a sandbox still holds, which hands the sandbox the new key")
	}

	stores, keys := newSSHStores(t, models.Sandbox{ID: "sb-1", Name: "agent", SSHKeys: []string{"web"}})
	if _, err := keys.Create("web", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	err := stores.RemoveSSHKey(t.Context(), "web", false)
	if held, ok := errors.AsType[*sandbox.HeldError](err); !ok || !slices.Contains(held.Users, "agent") {
		t.Fatalf("remove of a held key = %v, want a HeldError that names agent", err)
	}
	if err := stores.RemoveSSHKey(t.Context(), "web", true); err != nil {
		t.Fatal(err)
	}
}

func grantService(t *testing.T, sb models.Sandbox) (*sandbox.Service, layers, *sshkey.Store) {
	t.Helper()

	keys, err := sshkey.New(filepath.Join(t.TempDir(), "ssh-keys"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	svc, l := newService(t, &recorder{}, sb, func(cfg *sandbox.Config) {
		cfg.SSHKeys = keys
		cfg.SSHCA = func() (*sshproxy.CA, error) { return sshproxy.LoadCA(dir) }
	})

	return svc, l, keys
}

func TestAGrantIsOnTheRecordBeforeTheHostRules(t *testing.T) {
	sb := running()
	sb.State = models.StateStopped
	svc, l, keys := grantService(t, sb)
	if _, err := svc.GrantSSHKey(t.Context(), sb.ID, "web"); err == nil {
		t.Fatal("a grant of a key that does not exist passed")
	}
	for _, name := range []string{"web", "db"} {
		if _, err := keys.Create(name, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		server := models.SSHServer{User: "deploy", Host: "web.example.com", Port: 22, HostKey: "ssh-ed25519 AAAA"}
		if _, err := keys.Allow(name, server, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}

	got, err := svc.GrantSSHKey(t.Context(), sb.ID, "web")
	if err != nil || !slices.Equal(got.SSHKeys, []string{"web"}) {
		t.Fatalf("grant = %v, %v", got.SSHKeys, err)
	}
	if !slices.Contains(l.repo.r.calls, "net.Reapply") {
		t.Errorf("the grant did not reach the host rules: %v", l.repo.r.calls)
	}
	if _, err := svc.GrantSSHKey(t.Context(), sb.ID, "db"); err == nil || !strings.Contains(err.Error(), "two ssh keys") {
		t.Errorf("a second key for the same user and server = %v, want a refusal", err)
	}
	got, err = svc.UngrantSSHKey(t.Context(), sb.ID, "web")
	if err != nil || got.SSHKeys != nil {
		t.Errorf("ungrant = %v, %v, want no key", got.SSHKeys, err)
	}
}

func TestAServerIsNotStoredForAKeyReplacedDuringItsLogin(t *testing.T) {
	stores, keys := newSSHStores(t)
	if _, err := stores.CreateSSHKey("web"); err != nil {
		t.Fatal(err)
	}
	private, _, err := sshproxy.Generate("new")
	if err != nil {
		t.Fatal(err)
	}
	port, hostKey := sshServer(t, func(string, ssh.PublicKey) bool {
		_, err := stores.SetSSHKey(context.Background(), "web", sandbox.SSHKeyRequest{PrivateKey: string(private)})

		return err == nil
	})

	_, err = stores.AllowSSHServer(t.Context(), "web", sandbox.SSHServerRequest{SSHLogin: loginTo(port), HostKey: hostKey})
	if err == nil || !strings.Contains(err.Error(), "was replaced") {
		t.Fatalf("allow with a key replaced during its login = %v, want a refusal", err)
	}
	if held, err := keys.Get("web"); err != nil || len(held.Servers) != 0 {
		t.Errorf("the new key has the servers %+v, %v, and none of them took it", held.Servers, err)
	}
}

func TestAGrantTriesTheGuestAgainAfterItFailed(t *testing.T) {
	broken := errors.New("no CA")
	keys, err := sshkey.New(filepath.Join(t.TempDir(), "ssh-keys"))
	if err != nil {
		t.Fatal(err)
	}
	sb := running()
	svc, _ := newService(t, &recorder{}, sb, func(cfg *sandbox.Config) {
		cfg.SSHKeys = keys
		cfg.SSHCA = func() (*sshproxy.CA, error) { return nil, broken }
	})
	if _, err := keys.Create("web", func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	for _, attempt := range []string{"first", "second"} {
		if _, err := svc.GrantSSHKey(t.Context(), sb.ID, "web"); !errors.Is(err, broken) {
			t.Errorf("the %s grant = %v, want the guest's failure", attempt, err)
		}
	}
}

func TestAnUngrantTriesTheHostRulesAgainAfterTheyFailed(t *testing.T) {
	sb := running()
	sb.SSHKeys = []string{"web"}
	svc, l, _ := grantService(t, sb)
	l.repo.r.fail = []string{"net.Reapply"}
	for _, attempt := range []string{"first", "second"} {
		if _, err := svc.UngrantSSHKey(t.Context(), sb.ID, "web"); err == nil {
			t.Errorf("the %s ungrant passed while the host kept its rules", attempt)
		}
	}
	l.repo.r.fail = nil
	if got, err := svc.UngrantSSHKey(t.Context(), sb.ID, "web"); err != nil || got.SSHKeys != nil {
		t.Errorf("ungrant = %v, %v, want no key", got.SSHKeys, err)
	}
}

// countingReapplier counts the times the host rules and the open sessions were judged again.
type countingReapplier struct{ calls *int }

func (c countingReapplier) ReapplyAll(context.Context) error {
	*c.calls++

	return nil
}

func TestADisallowEndsSessionsThoughARecordCannotBeRead(t *testing.T) {
	keys, err := sshkey.New(filepath.Join(t.TempDir(), "ssh-keys"))
	if err != nil {
		t.Fatal(err)
	}
	server := models.SSHServer{User: "deploy", Host: "web.example.com", Port: 22, HostKey: "ssh-ed25519 AAAA"}
	if _, err := keys.Create("web", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Allow("web", server, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	calls := 0
	stores := sandbox.NewStores(sandbox.StoresConfig{
		Repo:    &fakeRepo{r: &recorder{}, listErr: &sandboxstate.UnreadableError{ID: "broken", Err: errors.New("bad JSON")}},
		SSHKeys: keys, Reach: loopback{},
		Network: func() (sandbox.Reapplier, error) { return countingReapplier{&calls}, nil },
	})

	if _, err := stores.DisallowSSHServer(t.Context(), "web", loginTo(22)); err == nil {
		t.Error("the disallow hid that a sandbox's record could not be read")
	}
	if calls != 1 {
		t.Errorf("the open sessions were judged %d times, want once", calls)
	}
}

// knownHostsGuest is a guest that holds one file, and gives it back as it was last written.
func knownHostsGuest(t *testing.T, held *string) func(models.ExecSpec) (models.ExitStatus, error) {
	return func(spec models.ExecSpec) (models.ExitStatus, error) {
		in := bufio.NewReader(spec.Stdin)
		line, err := in.ReadBytes('\n')
		if err != nil {
			return models.ExitStatus{}, err
		}
		var header supervisor.FileHeader
		if err := json.Unmarshal(line, &header); err != nil {
			return models.ExitStatus{}, err
		}
		if header.Op == supervisor.OpPut {
			content := make([]byte, header.Size)
			if _, err := io.ReadFull(in, content); err != nil {
				return models.ExitStatus{}, err
			}
			*held = string(content)
		}
		stat := supervisor.FileReply{Stat: &models.FileStat{Type: models.FileRegular, Size: int64(len(*held))}}
		if err := supervisor.WriteMessage(spec.Stdout, stat); err != nil {
			return models.ExitStatus{}, err
		}
		if header.Op == supervisor.OpGet {
			if _, err := io.WriteString(spec.Stdout, *held); err != nil {
				t.Errorf("answer the file: %v", err)
			}
		}

		return models.ExitStatus{}, nil
	}
}

func TestAForkTrustsTheProxyByACAOfItsOwn(t *testing.T) {
	source := forkSource()
	source.SSHKeys = []string{"web"}
	root, err := sshproxy.LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	of := func(id string) string {
		ca, err := root.Sandbox(id)
		if err != nil {
			t.Fatal(err)
		}

		return ca.KnownHosts("mine ssh-ed25519 AAAA\n")
	}
	svc, l := newService(t, &recorder{}, source, func(cfg *sandbox.Config) {
		cfg.SSHCA = func() (*sshproxy.CA, error) { return root, nil }
	})
	held := of(source.ID)
	l.provider.serve = knownHostsGuest(t, &held)

	fork, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatal(err)
	}
	if held != of(fork.ID) || held == of(source.ID) {
		t.Errorf("the fork's known_hosts is %q, want its own CA in place of the source's", held)
	}
}

func TestACopyWithNoKeyStopsTrustingTheSourcesCA(t *testing.T) {
	root, err := sshproxy.LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := forkSource()
	ca, err := root.Sandbox(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	svc, l := newService(t, &recorder{}, source)
	held := ca.KnownHosts("mine ssh-ed25519 AAAA\n")
	l.provider.serve = knownHostsGuest(t, &held)

	if _, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"}); err != nil {
		t.Fatal(err)
	}
	if held != "mine ssh-ed25519 AAAA\n" {
		t.Errorf("the fork's known_hosts is %q, want the source's CA gone", held)
	}
}
