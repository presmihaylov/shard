package sandboxtoken

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
)

var start = time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)

// clock is the time a store of these tests reads.
type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

func open(t *testing.T, root string, c *clock) *Store {
	t.Helper()

	// A store reads its records as of the real clock on open, so the records of these tests expire well past it.
	s, err := Open(root, func(msg string) { t.Errorf("open reported %q", msg) })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.now = c.now

	return s
}

func fresh(t *testing.T) (*Store, *clock, string) {
	t.Helper()

	root, c := t.TempDir(), &clock{at: time.Now()}

	return open(t, root, c), c, root
}

func asked(c *clock) Token {
	return Token{Parent: "parent-1", Scopes: []string{models.ScopeSSH}, Sandboxes: []Sandbox{{ID: "calm-otter-0a1b", CreatedAt: start}}, ExpiresAt: c.at.Add(time.Hour)}
}

func mint(t *testing.T, s *Store, token Token) (Token, string) {
	t.Helper()

	made, value, err := s.Mint(token)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	return made, value
}

func refused(t *testing.T, s *Store, value, why string) {
	t.Helper()

	if _, err := s.Use(Hash(value)); !errors.Is(err, ErrNotFound) {
		t.Errorf("%s: Use returned %v, want ErrNotFound", why, err)
	}
}

func admitted(t *testing.T, s *Store, value string) {
	t.Helper()

	if _, err := s.Use(Hash(value)); err != nil {
		t.Fatalf("Use: %v", err)
	}
}

func records(t *testing.T, root string) []os.DirEntry {
	t.Helper()

	files, err := os.ReadDir(filepath.Join(root, DirName))
	if err != nil {
		t.Fatalf("read the records: %v", err)
	}

	return files
}

func TestOnlyTheHashIsOnDiskAndTheTokenOutlivesTheDaemon(t *testing.T) {
	s, c, root := fresh(t)
	if _, err := os.Stat(filepath.Join(root, DirName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a daemon with no sandbox token made their directory: %v", err)
	}
	_, value := mint(t, s, asked(c))
	if !strings.HasPrefix(value, Prefix) {
		t.Errorf("the value lacks the prefix %s", Prefix)
	}

	for _, file := range records(t, root) {
		path := filepath.Join(root, DirName, file.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read the record: %v", err)
		}
		if strings.Contains(string(data), strings.TrimPrefix(value, Prefix)) {
			t.Error("the record holds the value of the token")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat the record: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("the record has mode %v, want 0600", info.Mode().Perm())
		}
	}

	admitted(t, open(t, root, c), value)
}

func TestASingleUseTokenIsSpentOnceAndStaysSpent(t *testing.T) {
	s, c, root := fresh(t)
	token := asked(c)
	token.SingleUse = true
	made, value := mint(t, s, token)

	admitted(t, s, value)
	refused(t, s, value, "a second use")
	if live := s.Live([]string{made.ID}); len(live) != 1 {
		t.Error("the connection a single-use token opened does not hold")
	}
	refused(t, open(t, root, c), value, "after a daemon restart")
}

func TestTheConnectDeadlineEndsNewConnectionsOnly(t *testing.T) {
	s, c, _ := fresh(t)
	token := asked(c)
	before := c.at.Add(time.Minute)
	token.ConnectBefore = &before
	made, value := mint(t, s, token)
	admitted(t, s, value)

	c.at = before
	refused(t, s, value, "at the connect deadline")
	if live := s.Live([]string{made.ID}); len(live) != 1 {
		t.Error("the connect deadline ended an open connection")
	}

	c.at = token.ExpiresAt
	if live := s.Live([]string{made.ID}); len(live) != 0 {
		t.Error("an open connection holds past the token's expiry")
	}
	if _, err := s.Get(made.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get past the expiry returned %v, want ErrNotFound", err)
	}
}

func TestAConnectionKeepsItsTokenThroughAPrune(t *testing.T) {
	s, c, _ := fresh(t)
	token := asked(c)
	token.SingleUse = true
	made, value := mint(t, s, token)
	admitted(t, s, value)

	c.at = c.at.Add(unseenFor - time.Second)
	mint(t, s, asked(c))
	if live := s.Live([]string{made.ID}); len(live) != 1 {
		t.Fatal("a prune dropped a token with an open connection")
	}

	c.at = c.at.Add(unseenFor)
	mint(t, s, asked(c))
	if live := s.Live([]string{made.ID}); len(live) != 0 {
		t.Error("a spent token with no connection stayed past a prune")
	}
}

func TestATokenIsRevokedByItsParentOnly(t *testing.T) {
	s, c, root := fresh(t)
	made, value := mint(t, s, asked(c))

	foreign, unknown := s.Revoke("parent-2", made.ID), s.Revoke("parent-2", "no-such-id")
	if !errors.Is(foreign, ErrNotFound) || !errors.Is(unknown, ErrNotFound) || foreign.Error() != unknown.Error() {
		t.Errorf("another parent's revoke returned %v and an unknown id %v, want one ErrNotFound", foreign, unknown)
	}
	admitted(t, s, value)

	if err := s.Revoke("parent-1", made.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	refused(t, s, value, "after a revoke")
	refused(t, open(t, root, c), value, "after a revoke and a daemon restart")
	if live := s.Live([]string{made.ID}); len(live) != 0 {
		t.Error("a revoked token's connection holds")
	}
}

func TestRevokeAnyTakesEveryParentsToken(t *testing.T) {
	s, c, _ := fresh(t)
	made, value := mint(t, s, asked(c))
	if err := s.RevokeAny(made.ID); err != nil {
		t.Fatalf("RevokeAny: %v", err)
	}
	refused(t, s, value, "after a revoke")
	if err := s.RevokeAny(made.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second revoke returned %v, want ErrNotFound", err)
	}
}

func TestOneParentIsBoundedAndNoOther(t *testing.T) {
	s, c, root := fresh(t)

	var limit *LimitError
	for range MintBurst {
		mint(t, s, asked(c))
	}
	if _, _, err := s.Mint(asked(c)); !errors.As(err, &limit) || !limit.Rate {
		t.Fatalf("a mint past the burst returned %v, want the rate limit", err)
	}
	other := asked(c)
	other.Parent = "parent-2"
	mint(t, s, other)

	for n := MintBurst; n < MaxPerParent; n++ {
		c.at = c.at.Add(time.Second / MintsPerSecond)
		mint(t, s, asked(c))
	}
	c.at = c.at.Add(time.Second)
	if _, _, err := s.Mint(asked(c)); !errors.As(err, &limit) || limit.Rate {
		t.Fatalf("a mint past the live tokens returned %v, want the live limit", err)
	}

	c.at = c.at.Add(2 * time.Hour)
	mint(t, s, asked(c))
	if n := len(records(t, root)); n != 1 {
		t.Errorf("%d records stay after the rest expired, want 1", n)
	}
}

func TestARecordThatLacksALimitIsRefused(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"a.json": `{"id":"a","hash":"h","parent":"p","scopes":[],"sandboxes":[{"id":"x"}],"expires_at":"2999-01-01T00:00:00Z"}`,
		"b.json": `{"id":"b","hash":"h","parent":"p","scopes":["exec"],"expires_at":"2999-01-01T00:00:00Z"}`,
		"c.json": `{"id":"other","hash":"h","parent":"p","scopes":["exec"],"sandboxes":[{"id":"x"}],"expires_at":"2999-01-01T00:00:00Z"}`,
		"d.json": `{`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	reported := 0
	s, err := Open(root, func(string) { reported++ })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if reported != 4 {
		t.Errorf("open reported %d bad records, want 4", reported)
	}
	if _, err := s.Use("h"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a bad record admits a connection: %v", err)
	}
	if _, _, err := s.Mint(Token{Parent: "p", ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
		t.Error("a token with no scope and no sandbox was made")
	}
}

func TestATokenReachesTheSandboxItNamedAndNoLaterOneWithItsID(t *testing.T) {
	token := asked(&clock{at: start})
	for name, tc := range map[string]struct {
		sb   models.Sandbox
		want bool
	}{
		"the sandbox":               {models.Sandbox{ID: "calm-otter-0a1b", CreatedAt: start}, true},
		"stopped and started again": {models.Sandbox{ID: "calm-otter-0a1b", CreatedAt: start, State: models.StateStopped, StartedAt: start.Add(time.Hour)}, true},
		"another sandbox":           {models.Sandbox{ID: "calm-otter-ffff", CreatedAt: start}, false},
		"a later one that drew it":  {models.Sandbox{ID: "calm-otter-0a1b", CreatedAt: start.Add(time.Nanosecond)}, false},
		"a fork of the sandbox":     {models.Sandbox{ID: "warm-heron-2c3d", CreatedAt: start.Add(time.Hour), ForkedFrom: "calm-otter-0a1b"}, false},
	} {
		if got := token.Reaches(tc.sb); got != tc.want {
			t.Errorf("%s: Reaches is %v, want %v", name, got, tc.want)
		}
	}
}
