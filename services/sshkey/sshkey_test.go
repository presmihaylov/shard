package sshkey_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/sshkey"
)

func newStore(t *testing.T) (*sshkey.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ssh-keys")
	s, err := sshkey.New(dir)
	if err != nil {
		t.Fatal(err)
	}

	return s, dir
}

func free() error { return nil }

func anyServers(bool, []models.SSHServer) error { return nil }

func TestCreateTakesAFreeNameOnly(t *testing.T) {
	s, dir := newStore(t)
	key, err := s.Create("web", free)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key.PublicKey, "ssh-ed25519 ") || !strings.HasSuffix(key.PublicKey, " shard-web") {
		t.Errorf("PublicKey = %q", key.PublicKey)
	}
	if _, err := s.Create("web", free); !errors.Is(err, sshkey.ErrExists) {
		t.Errorf("a second Create = %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "web.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the key file has mode %v", info.Mode())
	}
}

func TestSetReplacesTheKeyAndKeepsItsServers(t *testing.T) {
	s, _ := newStore(t)
	first, err := s.Create("web", free)
	if err != nil {
		t.Fatal(err)
	}
	server := models.SSHServer{User: "deploy", Host: "web.test", Port: 22, HostKey: "ssh-ed25519 AAAA"}
	if _, err := s.Allow("web", server, free); err != nil {
		t.Fatal(err)
	}
	private, signer, err := sshproxy.Generate("")
	if err != nil {
		t.Fatal(err)
	}

	refused := errors.New("web.test does not take it")
	_, err = s.Set("web", string(private), func(held bool, servers []models.SSHServer) error {
		if !held || len(servers) != 1 || servers[0] != server {
			t.Errorf("check got %v, %v", held, servers)
		}

		return refused
	})
	if !errors.Is(err, refused) {
		t.Errorf("Set = %v", err)
	}
	if key, err := s.Get("web"); err != nil || key.Fingerprint != first.Fingerprint {
		t.Errorf("a refused Set changed the key: %v, %v", key, err)
	}

	key, err := s.Set("web", string(private), anyServers)
	if err != nil {
		t.Fatal(err)
	}
	if key.Fingerprint != ssh.FingerprintSHA256(signer.PublicKey()) || len(key.Servers) != 1 {
		t.Errorf("Set = %+v", key)
	}
}

func TestAllowReplacesAHostKeyAndDisallowTakesOneServer(t *testing.T) {
	s, _ := newStore(t)
	if _, err := s.Create("web", free); err != nil {
		t.Fatal(err)
	}
	a := models.SSHServer{User: "deploy", Host: "web.test", Port: 22, HostKey: "one"}
	b := models.SSHServer{User: "deploy", Host: "web.test", Port: 2222, HostKey: "one"}
	for _, server := range []models.SSHServer{a, b} {
		if _, err := s.Allow("web", server, free); err != nil {
			t.Fatal(err)
		}
	}
	a.HostKey = "two"
	key, err := s.Allow("web", a, free)
	if err != nil || len(key.Servers) != 2 || key.Servers[0].HostKey != "two" {
		t.Errorf("Allow again = %+v, %v", key.Servers, err)
	}
	key, err = s.Disallow("web", b)
	if err != nil || len(key.Servers) != 1 || !key.Servers[0].Same(a) {
		t.Errorf("Disallow = %+v, %v", key.Servers, err)
	}
}

func TestAPrivateKeyNeverLeavesInAnError(t *testing.T) {
	s, dir := newStore(t)
	const mistyped = "-----BEGIN SECRET STUFF-----"
	for _, err := range []error{
		func() error { _, err := s.Set("web", mistyped, anyServers); return err }(),
		func() error { _, err := s.Get(mistyped); return err }(),
	} {
		if err == nil || strings.Contains(err.Error(), "STUFF") {
			t.Errorf("error = %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(mistyped), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := s.List()
	var unreadable *sshkey.UnreadableError
	if len(keys) != 0 || !errors.As(err, &unreadable) || strings.Contains(err.Error(), "STUFF") {
		t.Errorf("List = %v, %v", keys, err)
	}
}

func TestSetRefusesAKeyWithAPassphrase(t *testing.T) {
	s, _ := newStore(t)
	_, err := s.Set("web", lockedKey(t), anyServers)
	if err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Errorf("Set = %v", err)
	}
}

func lockedKey(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(block))
}

func TestParseServer(t *testing.T) {
	good := map[string]models.SSHServer{
		"deploy@web-1.acme.dev":       {User: "deploy", Host: "web-1.acme.dev", Port: 22},
		"deploy@WEB-1.acme.dev.:2222": {User: "deploy", Host: "web-1.acme.dev", Port: 2222},
		"me@corp.test@10.0.0.4":       {User: "me@corp.test", Host: "10.0.0.4", Port: 22},
	}
	for text, want := range good {
		if got, err := sshkey.ParseServer(text); err != nil || got != want {
			t.Errorf("ParseServer(%q) = %+v, %v", text, got, err)
		}
	}
	for _, text := range []string{"web-1", "@web-1", "deploy@", "deploy@*.acme.dev", "deploy@web:443", "deploy@web:80", "deploy@web:ssh", "deploy@web:70000", "de ploy@web", "-oProxy@web", "deploy@[::1]:22", "deploy@::1", "deploy@web/x"} {
		if got, err := sshkey.ParseServer(text); err == nil {
			t.Errorf("ParseServer(%q) = %+v, want an error", text, got)
		}
	}
}
