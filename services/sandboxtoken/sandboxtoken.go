// Package sandboxtoken keeps the tokens a ledger token made over the API, each limited to the sandboxes it names.
package sandboxtoken

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/store"
)

// Prefix marks a sandbox token; it is no JWT, so a shard from before these tokens answers it 401.
const Prefix = "shard_sbx_"

const (
	// DirName holds one record per token under the state root.
	DirName = "sandbox-tokens"
	// MaxPerParent bounds the tokens of one parent that can still open a connection.
	MaxPerParent = 1024
	// MintsPerSecond and MintBurst bound how fast one parent makes tokens.
	MintsPerSecond = 10
	MintBurst      = 100
	// unseenFor is how long a token that opens no more connections stays after the front last named it.
	unseenFor = time.Minute
	idBytes   = 16
	keyBytes  = 32
)

// Sandbox is one sandbox a token reaches; the creation time tells it from a later one that drew the same id.
type Sandbox struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

// Token is the record of one token, which holds the hash of its value and never the value.
type Token struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
	// Parent is the front's sealed name of the ledger token that made this one.
	Parent    string    `json:"parent"`
	Scopes    []string  `json:"scopes"`
	Sandboxes []Sandbox `json:"sandboxes"`
	ExpiresAt time.Time `json:"expires_at"`
	// ConnectBefore ends new connections and leaves the open ones; nil is until ExpiresAt.
	ConnectBefore *time.Time `json:"connect_before,omitempty"`
	SingleUse     bool       `json:"single_use,omitempty"`
}

// connectable says a new connection may still open at now, for a token that no connection spent.
func (t Token) connectable(now time.Time) bool {
	return now.Before(t.ExpiresAt) && (t.ConnectBefore == nil || now.Before(*t.ConnectBefore))
}

// valid refuses a record that lacks what limits it, since no scope reads as every scope further on.
func (t Token) valid() bool {
	return t.ID != "" && t.Hash != "" && t.Parent != "" && len(t.Scopes) > 0 && len(t.Sandboxes) > 0 && !t.ExpiresAt.IsZero()
}

// LimitError is a mint past the live tokens, or the rate, one parent has.
type LimitError struct {
	Rate bool
}

func (e *LimitError) Error() string {
	if e.Rate {
		return fmt.Sprintf("the token makes more than %d tokens a second: try again in a moment", MintsPerSecond)
	}

	return fmt.Sprintf("the token has %d tokens that can still connect, the most it has at once: revoke one or let one expire", MaxPerParent)
}

func (e *LimitError) Public() string { return e.Error() }

type entry struct {
	Token
	spent bool
	// seen is when a connection of the token was last known.
	seen time.Time
}

func (e *entry) connectable(now time.Time) bool { return !e.spent && e.Token.connectable(now) }

// Store is the daemon's sandbox tokens, in memory and on disk.
type Store struct {
	dir string
	now func() time.Time

	mu     sync.Mutex
	byID   map[string]*entry
	byHash map[string]*entry
	rates  map[string]*rate.Limiter
}

// Open loads the tokens under root that can still connect and removes the rest, whose connections ended with the last daemon.
func Open(root string, report func(string)) (*Store, error) {
	s := &Store{dir: filepath.Join(root, DirName), now: time.Now, byID: map[string]*entry{}, byHash: map[string]*entry{}, rates: map[string]*rate.Limiter{}}
	files, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the sandbox tokens: %w", err)
	}
	for _, file := range files {
		if err := s.load(file.Name()); err != nil {
			report(fmt.Sprintf("a sandbox token is refused, as its record does not load: %v", err))
		}
	}

	return s, nil
}

func (s *Store) load(name string) error {
	id, ok := strings.CutSuffix(name, ".json")
	if !ok {
		return nil
	}

	data, err := os.ReadFile(s.path(id))
	if err != nil {
		return fmt.Errorf("read the record %s: %w", id, err)
	}
	var token Token
	if err := json.Unmarshal(data, &token); err != nil {
		return fmt.Errorf("parse the record %s: %w", id, err)
	}
	if token.ID != id || !token.valid() {
		return fmt.Errorf("the record %s is incomplete", id)
	}
	if !token.connectable(s.now()) {
		return s.unlink(id)
	}
	s.keep(&entry{Token: token})

	return nil
}

func (s *Store) keep(e *entry) {
	s.byID[e.ID] = e
	s.byHash[e.Hash] = e
}

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".json") }

// unlink makes a record's removal durable, so a crash never brings a spent or revoked token back.
func (s *Store) unlink(id string) error {
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the sandbox token %s: %w", id, err)
	}
	if err := store.SyncDir(s.dir); err != nil {
		return fmt.Errorf("sync the sandbox tokens: %w", err)
	}

	return nil
}

// drop forgets the token once its record is gone; a spent one's went when it was used.
func (s *Store) drop(e *entry) error {
	if !e.spent {
		if err := s.unlink(e.ID); err != nil {
			return err
		}
	}
	delete(s.byID, e.ID)
	delete(s.byHash, e.Hash)

	return nil
}

// prune drops every token that opens no more connections and holds none the front named lately.
func (s *Store) prune(now time.Time) error {
	var errs []error
	for _, e := range s.byID {
		if e.connectable(now) || (now.Before(e.ExpiresAt) && now.Sub(e.seen) < unseenFor) {
			continue
		}
		errs = append(errs, s.drop(e))
	}

	return errors.Join(errs...)
}

// Mint records token under a new id, and answers it with the value that no one can read again.
func (s *Store) Mint(token Token) (Token, string, error) {
	id, err := random(idBytes)
	if err != nil {
		return Token{}, "", err
	}
	key, err := random(keyBytes)
	if err != nil {
		return Token{}, "", err
	}
	value := Prefix + base64.RawURLEncoding.EncodeToString(key)
	token.ID, token.Hash = hex.EncodeToString(id), Hash(value)
	if !token.valid() {
		return Token{}, "", errors.New("a sandbox token needs a parent, a scope, a sandbox and an expiry")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if !s.rate(token.Parent).AllowN(now, 1) {
		return Token{}, "", &LimitError{Rate: true}
	}
	if err := s.prune(now); err != nil {
		return Token{}, "", err
	}
	if s.connectableOf(token.Parent, now) >= MaxPerParent {
		return Token{}, "", &LimitError{}
	}

	data, err := json.Marshal(token)
	if err != nil {
		return Token{}, "", fmt.Errorf("encode the sandbox token: %w", err)
	}
	if err := store.MkdirAllDurable(s.dir, 0o700); err != nil {
		return Token{}, "", fmt.Errorf("make the sandbox token directory: %w", err)
	}
	if err := store.WriteFile(s.path(token.ID), data, 0o600); err != nil {
		return Token{}, "", fmt.Errorf("write the sandbox token: %w", err)
	}
	s.keep(&entry{Token: token})

	return token, value, nil
}

func (s *Store) rate(parent string) *rate.Limiter {
	limiter, ok := s.rates[parent]
	if !ok {
		limiter = rate.NewLimiter(MintsPerSecond, MintBurst)
		s.rates[parent] = limiter
	}

	return limiter
}

func (s *Store) connectableOf(parent string, now time.Time) int {
	n := 0
	for _, e := range s.byID {
		if e.Parent == parent && e.connectable(now) {
			n++
		}
	}

	return n
}

// Use admits one new connection of the token with hash, and spends a single-use one before it answers.
func (s *Store) Use(hash string) (Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	e, ok := s.byHash[hash]
	if !ok || !e.connectable(now) {
		return Token{}, notFound()
	}
	if e.SingleUse {
		if err := s.unlink(e.ID); err != nil {
			return Token{}, err
		}
		e.spent = true
	}
	e.seen = now

	return e.Token, nil
}

// Get answers the token with id until it expires or is revoked, though it may open no more connections.
func (s *Store) Get(id string) (Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.byID[id]
	if !ok || !s.now().Before(e.ExpiresAt) {
		return Token{}, notFound()
	}

	return e.Token, nil
}

// Live answers which of ids still hold; the front asks for the tokens that have a connection open.
func (s *Store) Live(ids []string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	live := make([]string, 0, len(ids))
	for _, id := range ids {
		e, ok := s.byID[id]
		if !ok || !now.Before(e.ExpiresAt) {
			continue
		}
		e.seen = now
		live = append(live, id)
	}

	return live
}

// Revoke drops the token with id if parent made it; another parent's reads as absent.
func (s *Store) Revoke(parent, id string) error {
	return s.revoke(id, func(t Token) bool { return t.Parent == parent })
}

// RevokeAny drops the token with id, whoever made it.
func (s *Store) RevokeAny(id string) error {
	return s.revoke(id, func(Token) bool { return true })
}

func (s *Store) revoke(id string, may func(Token) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.byID[id]
	if !ok || !may(e.Token) {
		return notFound()
	}

	return s.drop(e)
}

// Reaches says the token names the sandbox sb, and not an earlier one that had its id.
func (t Token) Reaches(sb models.Sandbox) bool {
	return slices.ContainsFunc(t.Sandboxes, func(named Sandbox) bool {
		return named.ID == sb.ID && named.CreatedAt.Equal(sb.CreatedAt)
	})
}

// ErrNotFound is a token that never was, expired, was spent or was revoked.
var ErrNotFound = errors.New("no such sandbox token")

func notFound() error {
	return models.NotFound(ErrNotFound, "no such token: it expired, was revoked, or is not one this token made")
}

// Hash is what the store keeps of a token; the value is 256 random bits, so a plain hash cannot be guessed back.
func Hash(value string) string {
	sum := sha256.Sum256([]byte(value))

	return hex.EncodeToString(sum[:])
}

func random(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("read random bytes for a sandbox token: %w", err)
	}

	return b, nil
}
