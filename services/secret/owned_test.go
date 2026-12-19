package secret

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newOwned(t *testing.T) (*Owned, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "sandbox-secrets")

	o, err := NewOwned(dir)
	if err != nil {
		t.Fatalf("NewOwned: %v", err)
	}

	return o, dir
}

func owning(name, value string) Owning {
	return Owning{Name: name, Value: value, Destinations: []string{"api.example.com"}, Placeholder: "ph_" + strings.ToLower(name), Variable: name}
}

func TestPutWritesOneFilePerSandboxNobodyElseCanRead(t *testing.T) {
	o, dir := newOwned(t)

	got, err := o.Put("calm-sea-0001", Owning{Name: "AGENT_KEY", Value: "sk-live-1234567890", Destinations: []string{"API.Example.com.", "api.example.com"}, Placeholder: "sys_shardph_agent_key", Variable: "EKSEC_API_KEY"}, nil)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if strings.Join(got.Destinations, ",") != "api.example.com" {
		t.Errorf("destinations %v, want the one canonical host", got.Destinations)
	}
	if got.Variable != "EKSEC_API_KEY" || got.Placeholder != "sys_shardph_agent_key" || got.UpdatedAt.IsZero() {
		t.Errorf("Put answered %+v, want the variable, the placeholder and a time", got)
	}

	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "calm-sea-0001"): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s is %o, want %o", path, info.Mode().Perm(), want)
		}
	}

	redeemed, err := o.Redeem("calm-sea-0001")
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	if len(redeemed) != 1 || redeemed[0].Value != "sk-live-1234567890" {
		t.Fatalf("Redeem answered %+v, want the one value", redeemed)
	}

	listed, err := o.List("calm-sea-0001")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if fmt.Sprintf("%+v", listed) == "" || strings.Contains(fmt.Sprintf("%+v", listed), "sk-live") {
		t.Errorf("List carries the value: %+v", listed)
	}
}

func TestTwoSandboxesShareANameAndAPlaceholderAndKeepTheirOwnValues(t *testing.T) {
	o, _ := newOwned(t)

	for id, value := range map[string]string{"calm-sea-0001": "value-of-the-first", "dark-oak-0002": "value-of-the-second"} {
		if _, err := o.Put(id, owning("AGENT_KEY", value), nil); err != nil {
			t.Fatalf("Put %s: %v", id, err)
		}
	}

	for id, want := range map[string]string{"calm-sea-0001": "value-of-the-first", "dark-oak-0002": "value-of-the-second"} {
		redeemed, err := o.Redeem(id)
		if err != nil {
			t.Fatalf("Redeem %s: %v", id, err)
		}
		if len(redeemed) != 1 || redeemed[0].Value != want {
			t.Errorf("sandbox %s redeems %+v, want only its own value", id, redeemed)
		}
	}
}

func TestAPutRotatesOneSecretAndKeepsTheRest(t *testing.T) {
	o, _ := newOwned(t)
	id := "calm-sea-0001"

	for _, in := range []Owning{owning("AGENT_KEY", "first-value"), owning("MCP_KEY", "mcp-value")} {
		if _, err := o.Put(id, in, nil); err != nil {
			t.Fatalf("Put %s: %v", in.Name, err)
		}
	}
	if _, err := o.Put(id, owning("AGENT_KEY", "rotated-value"), nil); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	values := redeemedValues(t, o, id)
	if values["AGENT_KEY"] != "rotated-value" || values["MCP_KEY"] != "mcp-value" {
		t.Errorf("after a rotation the sandbox redeems %v, want the new agent key and the old mcp key", values)
	}
}

func TestConcurrentPutsOfDifferentNamesAllLand(t *testing.T) {
	o, _ := newOwned(t)
	id := "calm-sea-0001"

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			if _, err := o.Put(id, owning(fmt.Sprintf("VAULT_K%02d", i), fmt.Sprintf("value-%02d-xyz", i)), nil); err != nil {
				t.Errorf("Put %d: %v", i, err)
			}
		})
	}
	wg.Wait()

	if got := len(redeemedValues(t, o, id)); got != 32 {
		t.Errorf("%d secrets after 32 concurrent puts, want 32: an update was lost", got)
	}
}

func TestPutRefusesWhatAHostSecretRefusesAndNeverEchoesTheValue(t *testing.T) {
	const value = "sk-live-0123456789abcdef"

	cases := map[string]Owning{
		"empty value":             {Name: "KEY", Value: "", Destinations: []string{"api.example.com"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"NUL in the value":        {Name: "KEY", Value: "a\x00b-long-value", Destinations: []string{"api.example.com"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"no destination":          {Name: "KEY", Value: value, Placeholder: "placeholder-ok", Variable: "KEY"},
		"an address":              {Name: "KEY", Value: value, Destinations: []string{"10.0.0.1"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"* beside a host":         {Name: "KEY", Value: value, Destinations: []string{"*", "api.example.com"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"a public-suffix *":       {Name: "KEY", Value: value, Destinations: []string{"*.com"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"a short placeholder":     {Name: "KEY", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "short", Variable: "KEY"},
		"a placeholder charset":   {Name: "KEY", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "has space!", Variable: "KEY"},
		"placeholder in value":    {Name: "KEY", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "0123456789", Variable: "KEY"},
		"value in placeholder":    {Name: "KEY", Value: "abcdefgh", Destinations: []string{"api.example.com"}, Placeholder: "xx-abcdefgh-xx", Variable: "KEY"},
		"a lowercase name":        {Name: "key", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"a name led by a digit":   {Name: "1KEY", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "placeholder-ok", Variable: "KEY"},
		"a variable that is none": {Name: "KEY", Value: value, Destinations: []string{"api.example.com"}, Placeholder: "placeholder-ok", Variable: "NOT-A-VAR"},
	}

	for what, in := range cases {
		t.Run(what, func(t *testing.T) {
			o, _ := newOwned(t)

			_, err := o.Put("calm-sea-0001", in, nil)
			var invalid *InvalidError
			if !errors.As(err, &invalid) {
				t.Fatalf("Put answered %v, want an InvalidError", err)
			}
			if in.Value != "" && strings.Contains(err.Error(), in.Value) {
				t.Errorf("the refusal %q echoes the value", err)
			}
			if values := redeemedValues(t, o, "calm-sea-0001"); len(values) != 0 {
				t.Errorf("a refused put stored %v", values)
			}
		})
	}
}

func TestPutRefusesASecondSecretOfOnePlaceholderOrOneVariable(t *testing.T) {
	o, _ := newOwned(t)
	id := "calm-sea-0001"

	if _, err := o.Put(id, Owning{Name: "FIRST", Value: "first-value-1", Destinations: []string{"api.example.com"}, Placeholder: "shared-placeholder", Variable: "SHARED"}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	for what, in := range map[string]Owning{
		"placeholder": {Name: "SECOND", Value: "second-value", Destinations: []string{"api.example.com"}, Placeholder: "shared-placeholder", Variable: "OTHER"},
		"variable":    {Name: "SECOND", Value: "second-value", Destinations: []string{"api.example.com"}, Placeholder: "other-placeholder", Variable: "SHARED"},
	} {
		_, err := o.Put(id, in, nil)
		var invalid *InvalidError
		if !errors.As(err, &invalid) {
			t.Errorf("a second secret of one %s: %v, want an InvalidError", what, err)
		}
	}

	// Two secrets with no variable share none.
	for _, name := range []string{"NO_ENV_A", "NO_ENV_B"} {
		in := Owning{Name: name, Value: "value-of-" + name, Destinations: []string{"api.example.com"}, Placeholder: "ph-" + strings.ToLower(name)}
		if _, err := o.Put(id, in, nil); err != nil {
			t.Errorf("Put %s with no variable: %v", name, err)
		}
	}
}

func TestPutRefusesASecretPastTheCapButRotatesOneAtIt(t *testing.T) {
	o, _ := newOwned(t)
	id := "calm-sea-0001"

	for i := range MaxSandboxSecrets {
		in := Owning{Name: fmt.Sprintf("K%03d", i), Value: fmt.Sprintf("value-%03d-xyz", i), Destinations: []string{"api.example.com"}, Placeholder: fmt.Sprintf("ph-%03d-xyz", i)}
		if _, err := o.Put(id, in, nil); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}

	_, err := o.Put(id, Owning{Name: "ONE_MORE", Value: "one-more-value", Destinations: []string{"api.example.com"}, Placeholder: "one-more-ph"}, nil)
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Errorf("secret %d: %v, want an InvalidError", MaxSandboxSecrets+1, err)
	}

	if _, err := o.Put(id, Owning{Name: "K000", Value: "rotated-at-the-cap", Destinations: []string{"api.example.com"}, Placeholder: "ph-000-xyz"}, nil); err != nil {
		t.Errorf("a rotation at the cap: %v", err)
	}
}

func TestRemoveAndDropLeaveNothingBehind(t *testing.T) {
	o, dir := newOwned(t)
	id := "calm-sea-0001"

	for _, in := range []Owning{owning("AGENT_KEY", "agent-value"), owning("MCP_KEY", "mcp-value")} {
		if _, err := o.Put(id, in, nil); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}

	if err := o.Remove(id, "MCP_KEY"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := o.Remove(id, "NEVER_SET"); err != nil {
		t.Errorf("Remove of a name never set: %v, want nil", err)
	}
	if values := redeemedValues(t, o, id); len(values) != 1 || values["AGENT_KEY"] != "agent-value" {
		t.Errorf("after a remove the sandbox redeems %v, want the agent key alone", values)
	}

	if err := o.Remove(id, "AGENT_KEY"); err != nil {
		t.Fatalf("Remove the last: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of a sandbox with no secret left: %v, want it gone", err)
	}

	if _, err := o.Put(id, owning("AGENT_KEY", "agent-value"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	for range 2 {
		if err := o.Drop(id); err != nil {
			t.Fatalf("Drop: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file after a drop: %v, want it gone", err)
	}
}

func TestCopyGivesTheForkFileOfItsOwn(t *testing.T) {
	o, _ := newOwned(t)

	if _, err := o.Put("calm-sea-0001", owning("AGENT_KEY", "source-value"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := o.Copy("calm-sea-0001", "dark-oak-0002"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if err := o.Copy("never-had-one", "pale-sky-0003"); err != nil {
		t.Errorf("Copy of a sandbox with no file: %v, want nil", err)
	}

	if _, err := o.Put("dark-oak-0002", owning("AGENT_KEY", "fork-rotated"), nil); err != nil {
		t.Fatalf("rotate the fork: %v", err)
	}
	if err := o.Drop("calm-sea-0001"); err != nil {
		t.Fatalf("Drop the source: %v", err)
	}

	if values := redeemedValues(t, o, "dark-oak-0002"); values["AGENT_KEY"] != "fork-rotated" {
		t.Errorf("the fork redeems %v after its own rotation and the source's drop, want its own value", values)
	}
	if values := redeemedValues(t, o, "pale-sky-0003"); len(values) != 0 {
		t.Errorf("a copy of nothing redeems %v, want nothing", values)
	}
}

func TestValuesNamesEveryValueOfEverySandbox(t *testing.T) {
	o, _ := newOwned(t)

	for id, value := range map[string]string{"calm-sea-0001": "first-sandbox-value", "dark-oak-0002": "second-sandbox-value"} {
		if _, err := o.Put(id, owning("AGENT_KEY", value), nil); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}

	values, err := o.Values()
	if err != nil {
		t.Fatalf("Values: %v", err)
	}
	found := map[string]string{}
	for _, v := range values {
		found[v.Value] = v.Name
	}
	for _, want := range []string{"first-sandbox-value", "second-sandbox-value"} {
		if found[want] != "AGENT_KEY" {
			t.Errorf("Values answered %v, want %s under AGENT_KEY", values, want)
		}
	}
}

func TestAnIdThatIsNotOneEntryIsRefused(t *testing.T) {
	o, _ := newOwned(t)

	for _, id := range []string{"", ".", "..", "../escape", "a/b", "a\x00b"} {
		if _, err := o.Put(id, owning("AGENT_KEY", "agent-value"), nil); err == nil {
			t.Errorf("Put under the id %q: nil, want a refusal", id)
		}
		if _, err := o.Redeem(id); err == nil {
			t.Errorf("Redeem under the id %q: nil, want a refusal", id)
		}
	}
}

func TestABrokenFileIsRefusedWithoutQuotingIt(t *testing.T) {
	o, dir := newOwned(t)

	if err := os.WriteFile(filepath.Join(dir, "calm-sea-0001"), []byte(`{"AGENT_KEY":{"value":"sk-live-secret`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := o.Redeem("calm-sea-0001")
	if err == nil || strings.Contains(err.Error(), "sk-live") {
		t.Errorf("Redeem of a broken file: %v, want an error that quotes nothing", err)
	}
}

func TestAFileOfNullOrAMalformedEntryReachesNoCallbackAndNoBroker(t *testing.T) {
	for name, content := range map[string]string{
		"null":                 `null`,
		"no placeholder":       `{"AGENT_KEY":{"value":"sk-live-secret","destinations":["api.example.com"]}}`,
		"no value":             `{"AGENT_KEY":{"destinations":["api.example.com"],"placeholder":"ph_agent_key"}}`,
		"bad name":             `{"agent key":{"value":"sk-live-secret","destinations":["api.example.com"],"placeholder":"ph_agent_key"}}`,
		"value as placeholder": `{"AGENT_KEY":{"value":"sk-live-1234","destinations":["api.example.com"],"placeholder":"sk-live-1234"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			o, dir := newOwned(t)
			if err := os.WriteFile(filepath.Join(dir, "calm-sea-0001"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			called := false
			_, err := o.Put("calm-sea-0001", owning("OTHER_KEY", "v-other-1"), func(SandboxSecret) (func() error, error) {
				called = true
				return nil, nil
			})
			if err == nil || called {
				t.Errorf("Put over the file: err %v, callback run %v, want a refusal before the callback", err, called)
			}
			if _, err := o.Redeem("calm-sea-0001"); err == nil || strings.Contains(err.Error(), "sk-live") {
				t.Errorf("Redeem of the file: %v, want a refusal that quotes nothing", err)
			}
			if listed, err := o.List("calm-sea-0001"); err == nil || strings.Contains(err.Error(), "sk-live") {
				t.Errorf("List of the file: %v %+v, want a refusal that quotes nothing", err, listed)
			}
		})
	}
}

func redeemedValues(t *testing.T, o *Owned, id string) map[string]string {
	t.Helper()

	redeemed, err := o.Redeem(id)
	if err != nil {
		t.Fatalf("Redeem %s: %v", id, err)
	}
	values := map[string]string{}
	for _, r := range redeemed {
		values[r.Name] = r.Value
	}

	return values
}

func TestARefusalBeforeTheWriteLeavesTheOldValue(t *testing.T) {
	o, _ := newOwned(t)
	id := "calm-sea-0001"

	if _, err := o.Put(id, owning("AGENT_KEY", "kept-value"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	refused := errors.New("the guest refused the variable")
	var seen SandboxSecret
	_, err := o.Put(id, owning("AGENT_KEY", "never-written"), func(settled SandboxSecret) (func() error, error) {
		seen = settled
		return nil, refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("Put answered %v, want the refusal of before", err)
	}
	if seen.Placeholder != "ph_agent_key" || seen.Variable != "AGENT_KEY" {
		t.Errorf("before saw %+v, want the settled placeholder and variable", seen)
	}
	if values := redeemedValues(t, o, id); values["AGENT_KEY"] != "kept-value" {
		t.Errorf("after a refused rotation the sandbox redeems %v, want the old value", values)
	}
}
