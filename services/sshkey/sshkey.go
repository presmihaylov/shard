// Package sshkey keeps the ssh keys a sandbox may log in with, on the host and never in a sandbox. A key is
// allowed on named servers, never on every one: the ssh proxy signs for those logins only.
package sshkey

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/pkg/store"
)

var (
	// ErrNotFound is what a read of a key the store does not hold returns. Match it with errors.Is.
	ErrNotFound = errors.New("ssh key not found")
	// ErrExists is a create of a name the store holds already.
	ErrExists = errors.New("ssh key exists")
)

const (
	dirPerm  = 0o700
	filePerm = 0o600
	maxChars = 64
	// maxServers bounds one key, since each server is a host rule for every sandbox that holds it.
	maxServers = 64
	// DefaultPort is the port of a server named without one.
	DefaultPort = 22
)

// InvalidError is a request refused for what the caller sent, never for a store that could not be read or written.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }

func (e *InvalidError) Unwrap() error { return e.Err }

// UnreadableError is one key whose file List could not read, so the rest still come back.
type UnreadableError struct {
	Name string
	Err  error
}

func (e *UnreadableError) Error() string { return e.Err.Error() }

func (e *UnreadableError) Unwrap() error { return e.Err }

func (e *UnreadableError) Public() string {
	return fmt.Sprintf("ssh key %s cannot be read; ask the server administrator to check the daemon log", e.Name)
}

// record is the file on disk. It is the only place the private half is written.
type record struct {
	PrivateKey string             `json:"private_key"`
	Servers    []models.SSHServer `json:"servers"`
	UpdatedAt  time.Time          `json:"updated_at"`
}

// Store is the ssh key repository: one file per key, mode 0600, under a directory nobody else may list.
type Store struct {
	dir string
	mu  sync.Mutex
}

// New prepares the store directory, which is <root>/ssh-keys on the box.
func New(dir string) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the ssh key store needs an absolute path, got %q", dir)
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	// MkdirAll leaves an existing directory's mode alone, and the mode is the whole protection.
	if err := os.Chmod(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", dir, err)
	}

	return &Store{dir: dir}, nil
}

// Freeze runs fn while no write can land, so a check of a key's servers and the grant it allows see one store.
func (s *Store) Freeze(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return fn()
}

// Create makes a new key under a free name; check runs under the store's lock before the write.
func (s *Store) Create(name string, check func() error) (models.SSHKey, error) {
	private, _, err := sshproxy.Generate("shard-" + name)
	if err != nil {
		return models.SSHKey{}, fmt.Errorf("generate ssh key %s: %w", name, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch _, err := s.read(name); {
	case err == nil:
		return models.SSHKey{}, fmt.Errorf("ssh key %s exists already: pick another name, or remove it first: %w", name, ErrExists)
	case !errors.Is(err, ErrNotFound):
		return models.SSHKey{}, err
	}
	if err := check(); err != nil {
		return models.SSHKey{}, err
	}

	return s.write(name, record{PrivateKey: string(private)})
}

// Set stores a key the caller holds, or replaces the private half of the one of that name and keeps its servers.
// check runs under the store's lock, before the write, with the servers the new key was not tried on.
func (s *Store) Set(name, private string, check func(held bool, servers []models.SSHServer) error) (models.SSHKey, error) {
	if _, err := Parse(private); err != nil {
		return models.SSHKey{}, &InvalidError{Err: err}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.read(name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return models.SSHKey{}, err
	}
	if err := check(err == nil, rec.Servers); err != nil {
		return models.SSHKey{}, err
	}
	rec.PrivateKey = private

	return s.write(name, rec)
}

// Allow adds a server, or replaces the host key of one the key has; check runs under the store's lock.
func (s *Store) Allow(name string, server models.SSHServer, check func() error) (models.SSHKey, error) {
	return s.change(name, func(rec *record) error {
		if err := check(); err != nil {
			return err
		}
		if i := slices.IndexFunc(rec.Servers, server.Same); i >= 0 {
			rec.Servers[i] = server

			return nil
		}
		if len(rec.Servers) >= maxServers {
			return &InvalidError{Err: fmt.Errorf("ssh key %s is allowed on %d servers, and that is the most one key may have", name, maxServers)}
		}
		rec.Servers = append(rec.Servers, server)

		return nil
	})
}

// Disallow takes a server off; one the key is not allowed on is the outcome asked for.
func (s *Store) Disallow(name string, server models.SSHServer) (models.SSHKey, error) {
	return s.change(name, func(rec *record) error {
		rec.Servers = slices.DeleteFunc(rec.Servers, server.Same)

		return nil
	})
}

func (s *Store) change(name string, change func(*record) error) (models.SSHKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.read(name)
	if err != nil {
		return models.SSHKey{}, err
	}
	if err := change(&rec); err != nil {
		return models.SSHKey{}, err
	}

	return s.write(name, rec)
}

// Get reads what the store says about a key, and never the private half.
func (s *Store) Get(name string) (models.SSHKey, error) {
	key, _, err := s.Signer(name)

	return key, err
}

// Signer reads a key with what signs for it, from one record. Only the proxy and the check of a login call it.
func (s *Store) Signer(name string) (models.SSHKey, ssh.Signer, error) {
	rec, err := s.read(name)
	if err != nil {
		return models.SSHKey{}, nil, err
	}
	signer, err := Parse(rec.PrivateKey)
	if err != nil {
		return models.SSHKey{}, nil, fmt.Errorf("read ssh key %s: %w", name, err)
	}

	return rec.public(name, signer), signer, nil
}

// List is every key, sorted by name; the readable ones come back beside the error of the rest.
func (s *Store) List() ([]models.SSHKey, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.dir, err)
	}
	var errs error
	keys := make([]models.SSHKey, 0, len(entries))
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		// The atomic write leaves a temp file behind on a crash, and a name it could not have is not a key.
		if !ok || entry.IsDir() || ValidName(name) != nil {
			continue
		}
		key, err := s.Get(name)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			errs = errors.Join(errs, &UnreadableError{Name: name, Err: err})

			continue
		}
		keys = append(keys, key)
	}

	return keys, errs
}

// Remove deletes the key once check, run under the lock a grant commits under, allows it.
func (s *Store) Remove(name string, check func() error) error {
	if err := ValidName(name); err != nil {
		return &InvalidError{Err: err}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A file that does not decode is still one to remove, so only a missing one stops here.
	if _, err := s.read(name); errors.Is(err, ErrNotFound) {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := os.Remove(s.path(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove ssh key %s: %w", name, err)
	}

	return store.SyncDir(s.dir)
}

func (s *Store) read(name string) (record, error) {
	if err := ValidName(name); err != nil {
		return record{}, &InvalidError{Err: err}
	}
	blob, err := os.ReadFile(s.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, models.NotFound(ErrNotFound, fmt.Sprintf("ssh key %s not found", name))
	}
	if err != nil {
		return record{}, fmt.Errorf("read ssh key %s: %w", name, err)
	}
	// The decoder's error quotes a byte of the file, which may be a byte of the key, so it stays out.
	var rec record
	if err := json.Unmarshal(blob, &rec); err != nil {
		return record{}, fmt.Errorf("decode ssh key %s: the file is not valid JSON", name)
	}

	return rec, nil
}

func (s *Store) write(name string, rec record) (models.SSHKey, error) {
	signer, err := Parse(rec.PrivateKey)
	if err != nil {
		return models.SSHKey{}, fmt.Errorf("read ssh key %s: %w", name, err)
	}
	rec.UpdatedAt = time.Now().UTC()
	blob, err := json.Marshal(rec) //nolint:gosec // G117: this file, mode 0600, is where the private half is kept
	if err != nil {
		return models.SSHKey{}, fmt.Errorf("encode ssh key %s: %w", name, err)
	}
	if err := store.WriteFile(s.path(name), blob, filePerm); err != nil {
		return models.SSHKey{}, fmt.Errorf("write ssh key %s: %w", name, err)
	}

	return rec.public(name, signer), nil
}

func (s *Store) path(name string) string { return filepath.Join(s.dir, name+".json") }

func (r record) public(name string, signer ssh.Signer) models.SSHKey {
	return models.SSHKey{
		Name:        name,
		PublicKey:   sshproxy.AuthorizedKey(signer.PublicKey()) + " shard-" + name,
		Fingerprint: ssh.FingerprintSHA256(signer.PublicKey()),
		Servers:     slices.Clone(r.Servers),
		UpdatedAt:   r.UpdatedAt,
	}
}

// Parse reads a private key; its errors never quote what it was given.
func Parse(private string) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey([]byte(private))
	if _, locked := errors.AsType[*ssh.PassphraseMissingError](err); locked {
		return nil, errors.New("the private key has a passphrase, which nobody is there to type when a sandbox logs in: remove it with ssh-keygen -p, or use a key made for this")
	}
	if err != nil {
		return nil, errors.New("this is not a private key ssh can use: give the whole file, from its BEGIN line to its END line")
	}

	return signer, nil
}

var nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidName refuses a key name that is not one plain lowercase word, and echoes nothing, since a mistyped set can hand over the key as the name.
func ValidName(name string) error {
	if name == "" {
		return errors.New("the ssh key name is empty")
	}
	if len(name) > maxChars {
		return fmt.Errorf("the ssh key name is longer than %d characters", maxChars)
	}
	if !nameShape.MatchString(name) {
		return errors.New("the ssh key name is not lowercase letters, digits and -, starting with a letter or a digit")
	}

	return nil
}

// ParseServer reads user@host or user@host:port, the way the command line takes a server.
func ParseServer(text string) (models.SSHServer, error) {
	at := strings.LastIndex(text, "@")
	if at < 0 {
		return models.SSHServer{}, fmt.Errorf("the server %q names no user: write it as user@host or user@host:port", text)
	}
	server := models.SSHServer{User: text[:at], Host: text[at+1:], Port: DefaultPort}
	if host, port, err := net.SplitHostPort(server.Host); err == nil {
		number, err := strconv.Atoi(port)
		if err != nil {
			return models.SSHServer{}, fmt.Errorf("the server %q has the port %q, which is not a number", text, port)
		}
		server.Host, server.Port = host, number
	}

	return Canonical(server)
}

var labelShape = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?$`)

// Canonical is a server in the one spelling the proxy compares; its host key is not looked at.
func Canonical(server models.SSHServer) (models.SSHServer, error) {
	if server.Port == 0 {
		server.Port = DefaultPort
	}
	server.Host = strings.ToLower(strings.TrimSuffix(server.Host, "."))
	if server.User == "" || len(server.User) > 255 || strings.HasPrefix(server.User, "-") || strings.ContainsFunc(server.User, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) {
		return models.SSHServer{}, fmt.Errorf("%q is not a user name to log in as", server.User)
	}
	if server.Port < 1 || server.Port > 65535 {
		return models.SSHServer{}, fmt.Errorf("the port %d is not between 1 and 65535", server.Port)
	}
	if server.Port == 80 || server.Port == 443 {
		return models.SSHServer{}, fmt.Errorf("the port %d is for web traffic, which the web proxy takes: use another port for ssh", server.Port)
	}
	if addr, err := netip.ParseAddr(server.Host); err == nil {
		if !addr.Is4() {
			return models.SSHServer{}, fmt.Errorf("%s is an IPv6 address, and a sandbox has IPv4 only", server.Host)
		}

		return server, nil
	}
	if server.Host == "" || len(server.Host) > 253 {
		return models.SSHServer{}, fmt.Errorf("%q is not a host name or an IPv4 address", server.Host)
	}
	for label := range strings.SplitSeq(server.Host, ".") {
		if !labelShape.MatchString(label) {
			return models.SSHServer{}, fmt.Errorf("%q is not a host name or an IPv4 address; a key is allowed on one server at a time, so * is not taken", server.Host)
		}
	}

	return server, nil
}

// ParseHostKey reads a server's public key as authorized_keys, known_hosts or ssh-keyscan spells it, less the host in front.
func ParseHostKey(text string) (ssh.PublicKey, error) {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(text))
	if err != nil || len(options) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, errors.New(`the host key is not one public key: write it as "ssh-ed25519 AAAA...", or as its fingerprint, "SHA256:..."`)
	}
	if !slices.Contains(sshproxy.Kinds(), key.Type()) {
		return nil, fmt.Errorf("a host key of the kind %s is not supported: use one of %s", key.Type(), strings.Join(sshproxy.Kinds(), ", "))
	}

	return key, nil
}
