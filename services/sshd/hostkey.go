package sshd

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/pkg/store"
)

// HostKeyFile and MLDSAHostKeyFile are the daemon's two ssh host keys under its root, which every sandbox presents.
const (
	HostKeyFile      = "ssh_host_ed25519_key"
	MLDSAHostKeyFile = "ssh_host_mldsa44_ed25519_key"
)

// HostKeys are the Ed25519 key every client knows, and the ML-DSA one beside it, which an older ssh passes over.
type HostKeys struct {
	Ed25519 ssh.Signer
	MLDSA   ssh.Signer
}

// LoadHostKeys reads the host keys under root, and makes each on the first start without it, so a client pins them once per daemon.
func LoadHostKeys(root string) (HostKeys, error) {
	ed, err := loadHostKey(filepath.Join(root, HostKeyFile), func() (crypto.PrivateKey, error) {
		_, key, err := ed25519.GenerateKey(rand.Reader)

		return key, err
	})
	if err != nil {
		return HostKeys{}, err
	}
	mldsa, err := loadHostKey(filepath.Join(root, MLDSAHostKeyFile), func() (crypto.PrivateKey, error) {
		return ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	})
	if err != nil {
		return HostKeys{}, err
	}

	return HostKeys{Ed25519: ed, MLDSA: mldsa}, nil
}

func loadHostKey(path string, generate func() (crypto.PrivateKey, error)) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createHostKey(path, generate)
	}
	if err != nil {
		return nil, fmt.Errorf("read the ssh host key: %w", err)
	}

	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse the ssh host key %s: %w; remove it and the daemon makes another, which every client pins again", path, err)
	}

	return signer, nil
}

func createHostKey(path string, generate func() (crypto.PrivateKey, error)) (ssh.Signer, error) {
	key, err := generate()
	if err != nil {
		return nil, fmt.Errorf("generate the ssh host key: %w", err)
	}

	block, err := ssh.MarshalPrivateKey(key, "shard")
	if err != nil {
		return nil, fmt.Errorf("encode the ssh host key: %w", err)
	}
	if err := store.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, fmt.Errorf("write the ssh host key: %w", err)
	}

	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, fmt.Errorf("load the ssh host key: %w", err)
	}

	return signer, nil
}
