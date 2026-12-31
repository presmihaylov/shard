package sshproxy

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/pkg/store"
)

// caFile holds the CA's private key, under the daemon's root and never in a guest.
const caFile = "ca_ed25519_key"

// caMark ends the CA's known_hosts line, so a later write finds the line an earlier one left, another host's included.
const caMark = "shard-ssh-proxy"

// CA makes each sandbox the authority that vouches for the proxy to it, and to no other sandbox.
type CA struct{ secret []byte }

// SandboxCA vouches for the proxy to one guest: one line in its known_hosts covers every server granted later.
type SandboxCA struct{ signer ssh.Signer }

// LoadCA reads the CA under dir, and makes it on the first ask.
func LoadCA(dir string) (*CA, error) {
	path := filepath.Join(dir, caFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createCA(dir, path)
	}
	if err != nil {
		return nil, fmt.Errorf("read the ssh proxy CA: %w", err)
	}
	key, err := ssh.ParseRawPrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse the ssh proxy CA %s: %w", path, err)
	}
	private, ok := key.(*ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the ssh proxy CA %s is not an ed25519 key", path)
	}

	return &CA{secret: private.Seed()}, nil
}

func createCA(dir, path string) (*CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	private, _, err := Generate(caMark)
	if err != nil {
		return nil, fmt.Errorf("generate the ssh proxy CA: %w", err)
	}
	if err := store.WriteFile(path, private, 0o600); err != nil {
		return nil, fmt.Errorf("write the ssh proxy CA: %w", err)
	}

	return LoadCA(dir)
}

// Sandbox is the authority of one sandbox. A certificate it signs means nothing to another sandbox, so no sandbox can
// pass its own proxied connection on as some server that another one dials.
func (ca *CA) Sandbox(id string) (*SandboxCA, error) {
	seed, err := hkdf.Key(sha256.New, ca.secret, nil, "shard ssh proxy, sandbox "+id, ed25519.SeedSize)
	if err != nil {
		return nil, fmt.Errorf("derive the ssh proxy CA of sandbox %s: %w", id, err)
	}
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return nil, fmt.Errorf("derive the ssh proxy CA of sandbox %s: %w", id, err)
	}

	return &SandboxCA{signer: signer}, nil
}

// KnownHosts is a guest's known_hosts with the CA's line in it and the line of any other sandbox's or shard's CA gone; every other line stays.
func (ca *SandboxCA) KnownHosts(held string) string {
	held = WithoutCA(held)
	if held != "" && !strings.HasSuffix(held, "\n") {
		held += "\n"
	}

	return held + fmt.Sprintf("@cert-authority * %s %s\n", AuthorizedKey(ca.signer.PublicKey()), caMark)
}

// WithoutCA is a guest's known_hosts with no ssh proxy's CA in it.
func WithoutCA(held string) string {
	var b strings.Builder
	for line := range strings.Lines(held) {
		if !strings.HasSuffix(strings.TrimSpace(line), " "+caMark) {
			b.WriteString(line)
		}
	}

	return b.String()
}

// hostCertificate presents host as every name the guest may have dialed, and as nothing else.
func (ca *SandboxCA) hostCertificate(host ssh.Signer, principals []string) (ssh.Signer, error) {
	cert := &ssh.Certificate{
		Key:             host.PublicKey(),
		CertType:        ssh.HostCert,
		KeyId:           caMark,
		ValidPrincipals: principals,
		// A guest's clock can be anywhere after a resume, so the certificate never runs out; its key lives as long as the daemon.
		ValidBefore: ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, ca.signer); err != nil {
		return nil, fmt.Errorf("sign the ssh proxy's host key: %w", err)
	}

	return ssh.NewCertSigner(cert, host)
}

// Generate makes an ed25519 key and its private half in OpenSSH's own format.
func Generate(comment string) ([]byte, ssh.Signer, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	block, err := ssh.MarshalPrivateKey(key, comment)
	if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, nil, err
	}

	return pem.EncodeToMemory(block), signer, nil
}

func newSigner() (ssh.Signer, error) {
	_, signer, err := Generate("")

	return signer, err
}

// AuthorizedKey is a public key as one line of authorized_keys, with no newline.
func AuthorizedKey(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}
