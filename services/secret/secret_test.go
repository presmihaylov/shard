package secret

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "secrets")

	s, err := New(dir, func(string) ([]string, error) { return nil, nil })
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return s, dir
}

func TestSetWritesOneFileNobodyElseCanRead(t *testing.T) {
	s, dir := newStore(t)

	sec, err := s.Set("API_KEY", "sk-live-1234567890", []string{"API.Example.com.", "api.example.com"}, "")
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	if got, want := sec.Destinations, []string{"api.example.com"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("destinations %v, want the one canonical host %v", got, want)
	}
	if sec.Placeholder != "mock-API_KEY" {
		t.Errorf("placeholder %q, want mock-API_KEY", sec.Placeholder)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat the store: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("the store directory is %o, want 0700", got)
	}

	info, err = os.Stat(filepath.Join(dir, "API_KEY"))
	if err != nil {
		t.Fatalf("stat the secret: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("the secret file is %o, want 0600", got)
	}

	_, value, err := s.Redeem("API_KEY")
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	if value != "sk-live-1234567890" {
		t.Errorf("Value read back %q", value)
	}
}

func TestNewTightensAnExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := New(dir, nil); err != nil {
		t.Fatalf("New: %v", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("an existing store directory was left at %o, want 0700", got)
	}
}

func TestGetAndListNeverCarryTheValue(t *testing.T) {
	s, _ := newStore(t)

	const value = "hunter2-hunter2-hunter2"
	if _, err := s.Set("TOKEN", value, []string{"example.com"}, ""); err != nil {
		t.Fatalf("Set: %v", err)
	}

	sec, err := s.Get("TOKEN")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if strings.Contains(sec.Name+strings.Join(sec.Destinations, "")+sec.Placeholder, value) {
		t.Errorf("Get carried the value: %+v", sec)
	}

	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Name != "TOKEN" {
		t.Fatalf("List = %+v, want the one secret", list)
	}
}

func TestSetReplacesAndRemoveIsIdempotent(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"a.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("TOKEN", "second-value-2", []string{"b.example.com"}, ""); err != nil {
		t.Fatal(err)
	}

	sec, err := s.Get("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(sec.Destinations, ",") != "b.example.com" {
		t.Errorf("the second set did not replace the first: %+v", sec)
	}

	_, value, err := s.Redeem("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if value != "second-value-2" {
		t.Errorf("Value after the rotation %q", value)
	}

	if err := s.Remove("TOKEN"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := s.Remove("TOKEN"); err != nil {
		t.Errorf("a second Remove failed: %v", err)
	}
	if _, err := s.Get("TOKEN"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get after Remove = %v, want ErrNotFound", err)
	}
}

func TestSetWithOnlyAValueRotatesAndKeepsTheRest(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"a.example.com"}, "sk_test_shaped01"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("TOKEN", "second-value-2", nil, ""); err != nil {
		t.Fatalf("a rotation with no grant: %v", err)
	}

	sec, err := s.Get("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(sec.Destinations, ",") != "a.example.com" {
		t.Errorf("the rotation changed the grant: %+v", sec)
	}
	if sec.Placeholder != "sk_test_shaped01" {
		t.Errorf("the rotation moved the placeholder to %q", sec.Placeholder)
	}

	_, value, err := s.Redeem("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if value != "second-value-2" {
		t.Errorf("Value after the rotation %q", value)
	}
}

func TestSetRefusesToMoveAPlaceholderASandboxHolds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")

	free, err := New(dir, func(string) ([]string, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := free.Set("TOKEN", "old-value-1", []string{"a.example.com"}, "sk_test_first001"); err != nil {
		t.Fatal(err)
	}

	held, err := New(dir, func(string) ([]string, error) { return []string{"sandbox1"}, nil })
	if err != nil {
		t.Fatal(err)
	}

	_, err = held.Set("TOKEN", "new-value-2", nil, "sk_test_second02")
	if err == nil || !strings.Contains(err.Error(), "sandbox1") || !strings.Contains(err.Error(), "ungrant") {
		t.Errorf("a change of a held placeholder = %v, want a refusal naming sandbox1", err)
	}
	var holders *HeldError
	if !errors.As(err, &holders) || !slices.Equal(holders.Holders, []string{"sandbox1"}) {
		t.Errorf("the refusal is %T, want a HeldError naming sandbox1", err)
	}

	_, value, err := held.Redeem("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if value != "old-value-1" {
		t.Error("the refused change wrote the value")
	}

	// The value alone still rotates while a sandbox holds it: only the placeholder is what the guest holds.
	if _, err := held.Set("TOKEN", "new-value-2", nil, ""); err != nil {
		t.Errorf("a rotation that keeps the placeholder: %v", err)
	}

	// With the holders gone the change lands.
	if _, err := free.Set("TOKEN", "new-value-3", nil, "sk_test_second02"); err != nil {
		t.Fatalf("a change once ungranted: %v", err)
	}
	sec, err := free.Get("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if sec.Placeholder != "sk_test_second02" {
		t.Errorf("the placeholder after the change is %q", sec.Placeholder)
	}
}

func TestSetRefusesASecretRemovedWhileASandboxHeldIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")

	free, err := New(dir, func(string) ([]string, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	held, err := New(dir, func(string) ([]string, error) { return []string{"sandbox1"}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := free.Set("TOKEN", "old-value-1", []string{"a.example.com"}, "sk_test_first001"); err != nil {
		t.Fatal(err)
	}
	if err := held.Remove("TOKEN"); err != nil {
		t.Fatal(err)
	}

	// The guest still holds sk_test_first001, and no record says so, so even that placeholder is refused.
	for _, placeholder := range []string{"sk_test_second02", "sk_test_first001", ""} {
		_, err := held.Set("TOKEN", "new-value-2", []string{"a.example.com"}, placeholder)
		var holders *HeldError
		if !errors.As(err, &holders) || !holders.Removed || !slices.Equal(holders.Holders, []string{"sandbox1"}) {
			t.Fatalf("a set with %q after a forced remove = %v, want a HeldError for a removed secret naming sandbox1", placeholder, err)
		}
		if !strings.Contains(err.Error(), "was removed while sandbox sandbox1 held it") {
			t.Errorf("the refusal reads %q", err.Error())
		}
	}
	if _, err := held.Get("TOKEN"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a refused set wrote a record: %v", err)
	}

	// With the holders ungranted the set lands.
	if _, err := free.Set("TOKEN", "new-value-2", []string{"a.example.com"}, "sk_test_second02"); err != nil {
		t.Fatalf("a set once ungranted: %v", err)
	}

	// A store with no holders callback cannot tell a first set from one after a forced remove.
	blind, err := New(filepath.Join(t.TempDir(), "secrets"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blind.Set("TOKEN", "first-value-1", []string{"a.example.com"}, ""); err != nil {
		t.Errorf("a first set on a blind store: %v", err)
	}
}

func TestSetRefusesToMoveAPlaceholderItCannotAccountFor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")

	seed, err := New(dir, func(string) ([]string, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Set("TOKEN", "old-value-1", []string{"a.example.com"}, "sk_test_first001"); err != nil {
		t.Fatal(err)
	}

	blind, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blind.Set("TOKEN", "new-value-2", nil, "sk_test_second02"); err == nil || !strings.Contains(err.Error(), "ungrant") {
		t.Errorf("a change with no holders callback = %v, want a refusal", err)
	}

	broken, err := New(dir, func(string) ([]string, error) { return nil, os.ErrPermission })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broken.Set("TOKEN", "new-value-2", nil, "sk_test_second02"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("a change with unreadable holders = %v, want the read error", err)
	}
	if _, err := broken.Set("FRESH", "new-value-3", nil, ""); !errors.Is(err, os.ErrPermission) {
		t.Errorf("a first set with unreadable holders = %v, want the read error", err)
	}
}

func TestSetRefusesAPlaceholderAnotherSecretOwns(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"a.example.com"}, "sk_test_taken001"); err != nil {
		t.Fatal(err)
	}

	for _, chosen := range []string{"sk_test_taken001", "mock-TOKEN"} {
		_, err := s.Set("OTHER", "second-value-2", []string{"b.example.com"}, chosen)
		if err == nil || !strings.Contains(err.Error(), "TOKEN") {
			t.Errorf("Set with the placeholder %q = %v, want a refusal naming TOKEN", chosen, err)
		}
	}

	// Its own placeholder is not another secret's, so a rotation that names it again lands.
	if _, err := s.Set("TOKEN", "third-value-3", nil, "sk_test_taken001"); err != nil {
		t.Errorf("a rotation that names the placeholder it already has: %v", err)
	}
}

func TestSetRefusesAPlaceholderItCannotTellApart(t *testing.T) {
	s, dir := newStore(t)

	if err := os.WriteFile(filepath.Join(dir, "BROKEN"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The default is not exempt: another secret may already have chosen it, and a broken file cannot say.
	for _, chosen := range []string{"sk_test_shaped01", ""} {
		_, err := s.Set("TOKEN", "some-value-123", []string{"a.example.com"}, chosen)
		if err == nil || !strings.Contains(err.Error(), "BROKEN") {
			t.Errorf("Set with the placeholder %q over an unreadable store = %v, want a refusal naming BROKEN", chosen, err)
		}
	}
}

// A default is a placeholder like any other: two secrets that share one substitute by list order.
func TestSetRefusesADefaultPlaceholderAnotherSecretChose(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("FOO", "first-value-1", []string{"a.example.com"}, "mock-BAR"); err != nil {
		t.Fatalf("a placeholder no stored secret owns: %v", err)
	}

	_, err := s.Set("BAR", "second-value-2", []string{"b.example.com"}, "")
	if err == nil || !strings.Contains(err.Error(), "FOO") {
		t.Errorf("Set with the default mock-BAR = %v, want a refusal naming FOO", err)
	}
}

func TestTheDefaultPlaceholderIsExemptFromTheLengthRule(t *testing.T) {
	s, _ := newStore(t)

	sec, err := s.Set("K", "some-value-123", []string{"a.example.com"}, "")
	if err != nil {
		t.Fatalf("Set of a one-letter name: %v", err)
	}
	if sec.Placeholder != "mock-K" || len(sec.Placeholder) >= minPlaceholder {
		t.Errorf("the default placeholder is %q, want a short one the rule does not reach", sec.Placeholder)
	}
}

func TestListReturnsTheReadableSecretsWithTheError(t *testing.T) {
	s, dir := newStore(t)

	if _, err := s.Set("TOKEN", "some-value-123", []string{"example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "BROKEN"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	list, err := s.List()
	if err == nil || !strings.Contains(err.Error(), "BROKEN") {
		t.Errorf("List with a broken file = %v, want an error naming BROKEN", err)
	}
	if len(list) != 1 || list[0].Name != "TOKEN" {
		t.Errorf("List = %+v, want TOKEN", list)
	}
	if err := s.Remove("BROKEN"); err != nil {
		t.Errorf("Remove of the broken file: %v", err)
	}
}

func TestListSkipsWhatIsNotASecret(t *testing.T) {
	s, dir := newStore(t)

	if _, err := s.Set("TOKEN", "some-value-123", []string{"example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	// What an interrupted atomic write leaves behind, and a stray file an operator dropped in.
	for _, name := range []string{".TOKEN.tmp123", "lowercase", "README.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("List = %+v, want only TOKEN", list)
	}
}

func TestSetRefusals(t *testing.T) {
	s, _ := newStore(t)

	cases := []struct {
		name        string
		key         string
		value       string
		to          []string
		placeholder string
		want        string
	}{
		{"lowercase name", "api_key", "v-1234567", []string{"example.com"}, "", "environment variable name"},
		{"digit first", "1KEY", "v-1234567", []string{"example.com"}, "", "environment variable name"},
		{"empty value", "KEY", "", []string{"example.com"}, "", "empty value"},
		{"no destination", "KEY", "v-1234567", nil, "", "no destination"},
		{"scheme in destination", "KEY", "v-1234567", []string{"https://example.com"}, "", "no scheme"},
		{"port in destination", "KEY", "v-1234567", []string{"example.com:443"}, "", "no scheme"},
		{"address destination", "KEY", "v-1234567", []string{"10.0.0.1"}, "", "is an address"},
		{"bare label", "KEY", "v-1234567", []string{"localhost"}, "", "has no dot"},
		{"every host beside a host", "KEY", "v-1234567", []string{"*", "example.com"}, "", "only destination"},
		{"a host beside every host", "KEY", "v-1234567", []string{"example.com", "*"}, "", "only destination"},
		{"every host with a trailing dot", "KEY", "v-1234567", []string{"*."}, "", "has no dot"},
		{"every host with two trailing dots", "KEY", "v-1234567", []string{"*.."}, "", "not a host name"},
		{"every host padded with spaces", "KEY", "v-1234567", []string{" * "}, "", "has no dot"},
		{"wildcard both labels", "KEY", "v-1234567", []string{"*.*"}, "", "past the leftmost label"},
		{"wildcard apex only", "KEY", "v-1234567", []string{"*.com"}, "", "public suffix"},
		{"wildcard over a public suffix", "KEY", "v-1234567", []string{"*.co.uk"}, "", "public suffix"},
		{"wildcard over a private suffix", "KEY", "v-1234567", []string{"*.github.io"}, "", "public suffix"},
		{"wildcard rightmost label", "KEY", "v-1234567", []string{"api.openai.*"}, "", "past the leftmost label"},
		{"wildcard over the last label", "KEY", "v-1234567", []string{"api.*"}, "", "past the leftmost label"},
		{"wildcard inside a label", "KEY", "v-1234567", []string{"a*.example.com"}, "", "inside a label"},
		{"bad label", "KEY", "v-1234567", []string{"exa_mple.com"}, "", "not a host name"},
		{"default placeholder inside the value", "KEY", "abc-mock-KEY-1", []string{"example.com"}, "", "inside its value"},
		{"chosen placeholder inside the value", "KEY", "abc-sk_test_shaped01-1", []string{"example.com"}, "sk_test_shaped01", "inside its value"},
		{"value inside the default placeholder", "KEY", "mock", []string{"example.com"}, "", "inside its placeholder"},
		{"value inside the chosen placeholder", "KEY", "shaped01", []string{"example.com"}, "sk_test_shaped01", "inside its placeholder"},
		{"placeholder too short", "KEY", "v-1234567", []string{"example.com"}, "sk_test", "shorter than"},
		{"whitespace in the placeholder", "KEY", "v-1234567", []string{"example.com"}, "sk test shaped", "outside letters, digits"},
		{"control character in the placeholder", "KEY", "v-1234567", []string{"example.com"}, "sk_test\x01shaped", "outside letters, digits"},
		{"a plus in the placeholder", "KEY", "v-1234567", []string{"example.com"}, "sk_test+shaped", "outside letters, digits"},
		{"a slash in the placeholder", "KEY", "v-1234567", []string{"example.com"}, "sk_test/shaped", "outside letters, digits"},
		{"a quote in the placeholder", "KEY", "v-1234567", []string{"example.com"}, `sk_test"shaped`, "outside letters, digits"},
		{"an equals in the placeholder", "KEY", "v-1234567", []string{"example.com"}, "sk_test=shaped", "outside letters, digits"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Set(tc.key, tc.value, tc.to, tc.placeholder)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Set = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}

	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("a refused Set still wrote: %+v", list)
	}
}

func TestReadRefusesANameThatEscapesTheStore(t *testing.T) {
	s, _ := newStore(t)

	for _, name := range []string{"../etc/passwd", "a/b", ".", ""} {
		if _, err := s.Get(name); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Get(%q) = %v, want a name refusal", name, err)
		}
		if err := s.Remove(name); err == nil {
			t.Errorf("Remove(%q) succeeded", name)
		}
	}
}

// A placeholder outside the set is rewritten by the client's encoder, so the proxy would never find it.
func TestSetTakesAPlaceholderNoEncoderAlters(t *testing.T) {
	s, _ := newStore(t)

	sec, err := s.Set("KEY", "v-1234567", []string{"example.com"}, "sk_test.e2e-01")
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if sec.Placeholder != "sk_test.e2e-01" {
		t.Errorf("the store kept %q", sec.Placeholder)
	}
}

// A rotation keeps the stored placeholder, so a new value inside it is refused too, and the refusal names neither (SHARD-550).
func TestARotationRefusesAValueInsideTheRetainedPlaceholder(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"a.example.com"}, "sk_test_shaped01"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Set("TOKEN", "test_shaped", nil, "")
	if err == nil || !strings.Contains(err.Error(), "inside its placeholder") {
		t.Fatalf("a rotation to a value inside the retained placeholder = %v, want the refusal", err)
	}
	if strings.Contains(err.Error(), "test_shaped") {
		t.Errorf("the refusal echoes the value or the placeholder: %v", err)
	}

	_, value, err := s.Redeem("TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if value != "first-value-1" {
		t.Errorf("the refused rotation stored %q", value)
	}
}

// A mistyped --placeholder hands the value as the placeholder, so no refusal may put it on a screen.
func TestARefusedPlaceholderNeverEchoesIt(t *testing.T) {
	s, _ := newStore(t)

	for _, chosen := range []string{"sk+live+abcdef123456", "sk/live/abcdef123456", `sk"live"abcdef123456`, "sk=live=abcdef123456", "sk live abcdef123456"} {
		_, err := s.Set("KEY", "v-1234567", []string{"example.com"}, chosen)
		if err == nil {
			t.Fatalf("Set took the placeholder %q", chosen)
		}
		if strings.Contains(err.Error(), chosen) {
			t.Errorf("the refusal echoes the placeholder it refused: %v", err)
		}
	}
}

// The default is exempt from the shape rules, and a name that could fail the set cannot exist anyway.
func TestTheDefaultPlaceholderAlwaysFitsTheSet(t *testing.T) {
	if !placeholderCharset.MatchString(DefaultPlaceholder("A")) {
		t.Errorf("the default placeholder of the shortest legal name is outside the set")
	}
}

// A record written before the charset rule holds a placeholder the rule refuses. Rotation is what an
// operator reaches for when a key leaks, so it must not be blocked by the placeholder it carries forward.
func TestRotationCarriesForwardAPlaceholderTheRuleWouldRefuse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")

	s, err := New(dir, func(string) ([]string, error) { return []string{"sb1"}, nil })
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	legacy := record{Value: "sk-live-old", Destinations: []string{"api.example.com"}, Placeholder: "sk+test+legacy"}
	blob, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path("API_KEY"), blob, filePerm); err != nil {
		t.Fatal(err)
	}

	sec, err := s.Set("API_KEY", "sk-live-new", nil, "")
	if err != nil {
		t.Fatalf("a rotation that names no placeholder: %v", err)
	}
	if sec.Placeholder != "sk+test+legacy" {
		t.Errorf("the rotation moved the placeholder to %q", sec.Placeholder)
	}

	if _, err := s.Set("API_KEY", "sk-live-newer", nil, "sk+test+worse"); err == nil {
		t.Error("a newly named placeholder outside the set was taken")
	}
}

func TestValidNameNeverEchoesTheNameItRefused(t *testing.T) {
	s, _ := newStore(t)

	// A mistyped set hands the value as the name, so the refusal must not put it on a screen or in a log.
	for _, name := range []string{"sk-live-abcdef123456", strings.Repeat("A", maxChars+1)} {
		err := ValidName(name)
		if err == nil {
			t.Fatalf("ValidName(%d characters) took the name", len(name))
		}
		if strings.Contains(err.Error(), name) {
			t.Errorf("the refusal echoes the name it refused")
		}

		_, err = s.Set(name, "some-value-123", []string{"api.example.com"}, "")
		if err == nil {
			t.Fatal("Set took the name")
		}
		if strings.Contains(err.Error(), name) {
			t.Errorf("the Set refusal echoes the name it refused")
		}
	}
}

func TestValidDestinationNeverEchoesTheDestinationItRefused(t *testing.T) {
	s, _ := newStore(t)

	// A mistyped --destination hands the value as the destination, and every refusal keeps it off the screen.
	for _, dest := range []string{"sk-live-abcdef123456", "https://sk-live-abcdef123456/v1", "10.0.0.1", "nodot", "api*.example.com", "sk_live_underscore.example.com", strings.Repeat("a", 254) + ".example.com"} {
		_, err := ValidDestination(dest)
		if err == nil {
			t.Fatalf("ValidDestination(%d characters) took the destination", len(dest))
		}
		if strings.Contains(err.Error(), dest) {
			t.Errorf("the refusal echoes the destination it refused: %v", err)
		}

		_, err = s.Set("TOKEN", "some-value-123", []string{dest}, "")
		if err == nil {
			t.Fatal("Set took the destination")
		}
		if strings.Contains(err.Error(), dest) {
			t.Errorf("the Set refusal echoes the destination it refused: %v", err)
		}
	}
}

func TestASecretDestinationTakesOnlyALeftmostWildcard(t *testing.T) {
	// A wildcard binds only under a registrable domain, so a leftmost * over an owned apex passes and a
	// whole-wildcard or public-suffix destination does not.
	for _, dest := range []string{"api.openai.com", "openai.com", "github.com", "*.openai.com", "*.github.com", "*.api.openai.com"} {
		if _, err := validSecretDestination("destination", dest); err != nil {
			t.Errorf("validSecretDestination(%q) = %v, want it taken", dest, err)
		}
	}
	for _, dest := range []string{"*.*", "*.com", "api.openai.*", "*.*.*.*", "www.*.com", "*.co.uk", "*.com.au", "*.github.io"} {
		_, err := validSecretDestination("destination", dest)
		if err == nil {
			t.Errorf("validSecretDestination(%q) took an over-broad wildcard", dest)

			continue
		}
		if strings.Contains(err.Error(), dest) {
			t.Errorf("the refusal echoes the destination it refused: %v", err)
		}
	}
}

// A destination stored before the wildcard rule binds to nothing on read, so the broker never matches it
// and the value is never substituted for a host the owner does not control (SHARD-302 P1a).
func TestReadDropsAnUnsafeStoredDestination(t *testing.T) {
	s, _ := newStore(t)

	writeRecord := func(name string, dests []string) {
		t.Helper()
		blob, err := json.Marshal(record{Value: "sk-live-legacy", Destinations: dests, Placeholder: "mock-" + name})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.path(name), blob, filePerm); err != nil {
			t.Fatal(err)
		}
	}

	// A pre-fix store held destinations Set refuses today, one beside a still-valid host.
	writeRecord("MIXED", []string{"*.*", "*.com", "api.openai.*", "*.co.uk", "api.example.com"})
	writeRecord("BROAD", []string{"*.com"})

	sec, err := s.Get("MIXED")
	if err != nil {
		t.Fatalf("Get MIXED: %v", err)
	}
	if got, want := sec.Destinations, []string{"api.example.com"}; !slices.Equal(got, want) {
		t.Errorf("Get MIXED = %v, want only the still-valid host %v", got, want)
	}

	sec, err = s.Get("BROAD")
	if err != nil {
		t.Fatalf("Get BROAD: %v", err)
	}
	if len(sec.Destinations) != 0 {
		t.Errorf("Get BROAD = %v, want no destination so nothing substitutes", sec.Destinations)
	}
}

func TestSetNamesThePositionOfTheDestinationItRefused(t *testing.T) {
	s, _ := newStore(t)

	_, err := s.Set("TOKEN", "some-value-123", []string{"api.example.com", "cdn.example.com", "bad_host", "ok.example.com"}, "")
	if err == nil {
		t.Fatal("Set took a bad destination")
	}
	if !strings.Contains(err.Error(), "3rd destination") {
		t.Errorf("Set = %v, want the position of the destination it refused", err)
	}
	if strings.Contains(err.Error(), "bad_host") {
		t.Errorf("the refusal echoes the destination it refused: %v", err)
	}
}

func TestRedactCoversASecretSetAfterTheStoreOpened(t *testing.T) {
	s, _ := newStore(t)
	line := "runsc start: env API_KEY=sk_live_synthetic_0001"

	if got, err := s.Redact(line); err != nil || got != line {
		t.Fatalf("redact over an empty store = %q, %v, want the line as it was", got, err)
	}

	if _, err := s.Set("API_KEY", "sk_live_synthetic_0001", []string{"api.example.com"}, ""); err != nil {
		t.Fatal(err)
	}

	got, err := s.Redact(line)
	if err != nil || got != "runsc start: env API_KEY=<secret API_KEY>" {
		t.Errorf("redact after a set = %q, %v, want the name in place of the value", got, err)
	}
}

func TestRedactCoversARotation(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"a.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("TOKEN", "second-value-2", nil, ""); err != nil {
		t.Fatal(err)
	}

	got, err := s.Redact("exec failed: TOKEN=second-value-2")
	if err != nil || got != "exec failed: TOKEN=<secret TOKEN>" {
		t.Errorf("redact after a rotation = %q, %v, want the name in place of the new value", got, err)
	}
}

func TestRedactReplacesTheLongerValueFirst(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("SHORT", "abc-value-123", []string{"a.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("LONG", "abc-value-123-and-more", []string{"b.example.com"}, ""); err != nil {
		t.Fatal(err)
	}

	got, err := s.Redact("value abc-value-123-and-more")
	if err != nil || got != "value <secret LONG>" {
		t.Errorf("redact = %q, %v, want the longer secret's name and no tail of its value", got, err)
	}
}

func TestRedactFailsOnARecordItCannotRead(t *testing.T) {
	s, dir := newStore(t)

	if err := os.WriteFile(filepath.Join(dir, "BROKEN"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := s.Redact("a line"); err == nil {
		t.Errorf("redact over an unreadable record = %q, want an error, since that record may hold a value in the line", got)
	}
}

// * alone is every host: it reads back from disk, a rotation keeps it, a set that names hosts replaces it, and * beside
// a host is refused without echoing either.
func TestABareStarIsEveryHostAndStandsAlone(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"*"}, ""); err != nil {
		t.Fatalf("Set *: %v", err)
	}
	if sec, err := s.Get("TOKEN"); err != nil || !slices.Equal(sec.Destinations, []string{"*"}) {
		t.Errorf("the stored secret is %+v, %v, want * alone", sec, err)
	}

	if _, err := s.Set("TOKEN", "second-value-2", nil, ""); err != nil {
		t.Fatalf("a rotation: %v", err)
	}
	if sec, err := s.Get("TOKEN"); err != nil || !slices.Equal(sec.Destinations, []string{"*"}) {
		t.Errorf("the rotation left %+v, %v, want * kept", sec, err)
	}

	if _, err := s.Set("TOKEN", "third-value-3", []string{"api.example.com"}, ""); err != nil {
		t.Fatalf("a set with a host: %v", err)
	}
	if sec, err := s.Get("TOKEN"); err != nil || !slices.Equal(sec.Destinations, []string{"api.example.com"}) {
		t.Errorf("a set with a host left %+v, %v, want that host alone", sec, err)
	}

	_, err := s.Set("OTHER", "some-value-123", []string{"api.example.com", "*"}, "")
	if _, ok := errors.AsType[*InvalidError](err); !ok {
		t.Fatalf("* beside a host = %v, want a refusal", err)
	}
	if strings.Contains(err.Error(), "api.example.com") || strings.Contains(err.Error(), "some-value-123") {
		t.Errorf("the refusal echoes a destination or the value: %v", err)
	}
	if _, err := s.Get("OTHER"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a refused * beside a host stored the secret: %v", err)
	}
}

// The guest still sees only the placeholder, so its rules hold for an every-host secret too.
func TestABareStarKeepsThePlaceholderRules(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "x-mock-TOKEN-x", []string{"*"}, ""); err == nil {
		t.Error("an every-host secret took a value that holds its placeholder")
	}
	if _, err := s.Set("TOKEN", "some-value-123", []string{"*"}, "short"); err == nil {
		t.Error("an every-host secret took a placeholder shorter than the rule")
	}
}

// Only the exact string * is every host: a spelling that normalizes to it is refused, and the secret stays as it was.
func TestOnlyAnExactStarIsEveryHost(t *testing.T) {
	s, _ := newStore(t)

	if _, err := s.Set("TOKEN", "first-value-1", []string{"api.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{"*.", "*..", " * ", "*\t"} {
		if _, err := s.Set("TOKEN", "second-value-2", []string{dest}, ""); err == nil {
			t.Errorf("Set(%q) took a spelling of every host", dest)
		}
	}

	sec, value, err := s.Redeem("TOKEN")
	if err != nil || value != "first-value-1" || !slices.Equal(sec.Destinations, []string{"api.example.com"}) {
		t.Errorf("the refused sets left %+v, %q, %v, want the first value and host", sec, value, err)
	}
}

// A value-only rotation that overlaps a narrowing set never writes * back: each set reads, checks and writes as one
// step, so the narrowing lands before or after the rotation, and whichever lands last is what a serial order leaves.
func TestARotationNeverWritesBackAStarANarrowingSetReplaced(t *testing.T) {
	var s *Store
	var during func()
	s, err := New(filepath.Join(t.TempDir(), "secrets"), func(string) ([]string, error) {
		if during != nil {
			during()
		}

		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("TOKEN", "wide-value-1", []string{"*"}, ""); err != nil {
		t.Fatal(err)
	}

	// The rotation moves its placeholder too, so the holder lookup runs between its read and its write.
	narrowed := make(chan error, 1)
	early := false
	during = func() {
		during = nil
		go func() {
			_, err := s.Set("TOKEN", "narrow-value-3", []string{"api.example.com"}, "")
			narrowed <- err
		}()
		select {
		case err := <-narrowed:
			early = true
			narrowed <- err
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := s.Set("TOKEN", "rotated-value-2", nil, "sk_test_rotated01"); err != nil {
		t.Fatalf("the rotation: %v", err)
	}
	if err := <-narrowed; err != nil {
		t.Fatalf("the narrowing set: %v", err)
	}
	if early {
		t.Error("the narrowing set landed between the rotation's read and its write")
	}

	sec, value, err := s.Redeem("TOKEN")
	if err != nil || value != "narrow-value-3" || !slices.Equal(sec.Destinations, []string{"api.example.com"}) {
		t.Errorf("the overlapping sets left %+v, %q, %v, want the narrowing set's value and host", sec, value, err)
	}
}
