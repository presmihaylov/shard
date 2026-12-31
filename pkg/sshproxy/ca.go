package sshproxy

import (
	"crypto/ed25519"
	"crypto/rand"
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

// CA vouches for the proxy to a guest: one line in the guest's known_hosts covers every server granted later, and no other server is affected.
type CA struct{ signer ssh.Signer }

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
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse the ssh proxy CA %s: %w", path, err)
	}

	return &CA{signer: signer}, nil
}

func createCA(dir, path string) (*CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	private, signer, err := Generate(caMark)
	if err != nil {
		return nil, fmt.Errorf("generate the ssh proxy CA: %w", err)
	}
	if err := store.WriteFile(path, private, 0o600); err != nil {
		return nil, fmt.Errorf("write the ssh proxy CA: %w", err)
	}

	return &CA{signer: signer}, nil
}

// KnownHosts is a guest's known_hosts with the CA's line in it and any line of another shard's CA gone; every other line stays.
func (ca *CA) KnownHosts(held string) string {
	var b strings.Builder
	for line := range strings.Lines(held) {
		if strings.HasSuffix(strings.TrimSpace(line), " "+caMark) {
			continue
		}
		b.WriteString(line)
	}
	if b.Len() != 0 && !strings.HasSuffix(b.String(), "\n") {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "@cert-authority * %s %s\n", AuthorizedKey(ca.signer.PublicKey()), caMark)

	return b.String()
}

// hostCertificate presents host as every name the guest may have dialed, and as nothing else.
func (ca *CA) hostCertificate(host ssh.Signer, principals []string) (ssh.Signer, error) {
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
