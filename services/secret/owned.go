package secret

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/presmihaylov/shard/pkg/store"
)

// MaxSandboxSecrets bounds the secrets one sandbox owns, so its file stays one small read per proxied request.
const MaxSandboxSecrets = 256

// Owning is one secret a sandbox owns, as a set names it. Variable "" puts the placeholder in no variable.
type Owning struct {
	Name         string
	Value        string
	Destinations []string
	Placeholder  string
	Variable     string
}

// SandboxSecret is what a read says about a secret one sandbox owns. It never carries the value.
type SandboxSecret struct {
	Name         string    `json:"name"`
	Destinations []string  `json:"destinations"`
	Placeholder  string    `json:"placeholder"`
	Variable     string    `json:"variable,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Redeemed is one owned secret with its value, which only the proxy and the redaction read.
type Redeemed struct {
	Name         string
	Value        string
	Destinations []string
	Placeholder  string
}

// owned is one entry of a sandbox's file, the only place its value is written.
type owned struct {
	Value        string    `json:"value"`
	Destinations []string  `json:"destinations"`
	Placeholder  string    `json:"placeholder"`
	Variable     string    `json:"variable,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Owned keeps the secrets each sandbox owns: one file per sandbox, mode 0600, outside the sandbox tree a snapshot copies.
type Owned struct {
	dir string
	// mu makes each read, check and write of a file one step, so two sets on one sandbox never lose an update.
	mu sync.Mutex
}

// NewOwned prepares the directory, which is <root>/sandbox-secrets on the box.
func NewOwned(dir string) (*Owned, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the sandbox secret store needs an absolute path, got %q", dir)
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	// MkdirAll leaves an existing directory's mode alone, and the mode is the whole protection.
	if err := os.Chmod(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", dir, err)
	}

	return &Owned{dir: dir}, nil
}

// Put sets or rotates one secret; before runs after the checks and before the write, so a guest change and a refused set never part.
// Before changes the guest for a secret Put is about to write, and answers how to put the guest back if the write fails.
type Before func(SandboxSecret) (undo func() error, err error)

func (o *Owned) Put(id string, in Owning, before Before) (SandboxSecret, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	entries, err := o.read(id)
	if err != nil {
		return SandboxSecret{}, err
	}

	entry, err := shapedOwning(in)
	if err != nil {
		return SandboxSecret{}, &InvalidError{Err: err}
	}
	if err := fitsBeside(entries, in.Name, entry); err != nil {
		return SandboxSecret{}, &InvalidError{Err: err}
	}
	var undo func() error
	if before != nil {
		if undo, err = before(entry.public(in.Name)); err != nil {
			return SandboxSecret{}, err
		}
	}

	entries[in.Name] = entry
	if err := o.write(id, entries); err != nil {
		return SandboxSecret{}, o.unwind(id, in.Name, entry, err, undo)
	}

	return entry.public(in.Name), nil
}

// unwind puts the guest back after a failed write, unless the write got past its rename and the file already holds the entry.
func (o *Owned) unwind(id, name string, entry owned, err error, undo func() error) error {
	if undo == nil {
		return err
	}

	entries, readErr := o.read(id)
	landed, ok := entries[name]
	if readErr == nil && ok && landed.Value == entry.Value && landed.Placeholder == entry.Placeholder && landed.Variable == entry.Variable && landed.UpdatedAt.Equal(entry.UpdatedAt) {
		return err
	}

	return errors.Join(err, undo())
}

// CheckOwning checks one secret as Put would, alone, and answers it settled, for a create that has no sandbox to put it in yet.
func CheckOwning(in Owning) (SandboxSecret, error) {
	entry, err := shapedOwning(in)
	if err != nil {
		return SandboxSecret{}, &InvalidError{Err: err}
	}

	return entry.public(in.Name), nil
}

// ownedPlaceholder checks a placeholder against its secret's name and value, at a set and again at each read of the file.
func ownedPlaceholder(name, value, placeholder string) error {
	if placeholder != DefaultPlaceholder(name) {
		if err := shapedPlaceholder(name, placeholder); err != nil {
			return err
		}
	}
	// A guest that held the value would need no proxy.
	if strings.Contains(value, placeholder) {
		return fmt.Errorf("the placeholder of secret %s is inside its value, and a sandbox must never see the value; choose another placeholder", name)
	}
	if strings.Contains(placeholder, value) {
		return fmt.Errorf("the value of secret %s is inside its placeholder, and the sandbox sees the placeholder; choose another placeholder", name)
	}

	return nil
}

// shapedOwning checks one secret as a host secret is checked, and settles its placeholder and destinations.
func shapedOwning(in Owning) (owned, error) {
	if err := ValidName(in.Name); err != nil {
		return owned{}, err
	}
	if in.Value == "" {
		return owned{}, fmt.Errorf("secret %s has an empty value", in.Name)
	}
	if strings.ContainsRune(in.Value, 0) {
		return owned{}, fmt.Errorf("secret %s holds a NUL byte, which no request header carries", in.Name)
	}
	if in.Variable != "" {
		if err := ValidVariable(in.Variable); err != nil {
			return owned{}, fmt.Errorf("the variable of secret %s: %w", in.Name, err)
		}
	}

	placeholder := in.Placeholder
	if placeholder == "" {
		placeholder = DefaultPlaceholder(in.Name)
	}
	if err := ownedPlaceholder(in.Name, in.Value, placeholder); err != nil {
		return owned{}, err
	}

	destinations, err := boundDestinations(in.Name, in.Destinations)
	if err != nil {
		return owned{}, err
	}

	return owned{Value: in.Value, Destinations: destinations, Placeholder: placeholder, Variable: in.Variable, UpdatedAt: time.Now().UTC()}, nil
}

// boundDestinations canonicalizes the hosts a value may go to, and refuses none, a bad one, or * beside another.
func boundDestinations(name string, destinations []string) ([]string, error) {
	if len(destinations) == 0 {
		return nil, fmt.Errorf("secret %s has no destination: a secret is granted to a host, never to a sandbox alone", name)
	}

	bound := make([]string, 0, len(destinations))
	for i, dest := range destinations {
		// The refusal names the position and never the value, so a list of destinations still says which one.
		canonical, err := validSecretDestination(ordinal(i+1)+" destination", dest)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(bound, canonical) {
			bound = append(bound, canonical)
		}
	}
	if len(bound) > 1 && slices.Contains(bound, everyHost) {
		return nil, fmt.Errorf("secret %s names * and another destination: * sends the value to every host, so it must be the only destination", name)
	}

	return bound, nil
}

// fitsBeside refuses a secret that shares a placeholder or a variable with another of the sandbox, or one past the cap.
func fitsBeside(entries map[string]owned, name string, entry owned) error {
	if _, rotation := entries[name]; !rotation && len(entries) >= MaxSandboxSecrets {
		return fmt.Errorf("the sandbox already owns %d secrets, the most one sandbox may own; remove one first", MaxSandboxSecrets)
	}

	for other, e := range entries {
		if other == name {
			continue
		}
		if e.Placeholder == entry.Placeholder {
			return fmt.Errorf("secret %s has the placeholder of secret %s, and the proxy could not tell the two apart; choose another placeholder", name, other)
		}
		if entry.Variable != "" && e.Variable == entry.Variable {
			return fmt.Errorf("secret %s goes in $%s, where secret %s already goes; give each its own variable", name, entry.Variable, other)
		}
	}

	return nil
}

// Remove deletes one secret of the sandbox; a name it does not own is no error, and the last one takes the file with it.
func (o *Owned) Remove(id, name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	entries, err := o.read(id)
	if err != nil {
		return err
	}
	if _, found := entries[name]; !found {
		return nil
	}

	delete(entries, name)
	if len(entries) == 0 {
		return o.drop(id)
	}

	return o.write(id, entries)
}

// Drop deletes every secret of the sandbox, for its remove; a sandbox that owned none is no error.
func (o *Owned) Drop(id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.drop(id)
}

func (o *Owned) drop(id string) error {
	if err := validOwner(id); err != nil {
		return err
	}
	if err := os.Remove(o.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the secrets of sandbox %s: %w", id, err)
	}

	return store.SyncDir(o.dir)
}

// Copy gives a fork a file of its own with the source's secrets, so a later rotation of either never reaches the other.
func (o *Owned) Copy(from, to string) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	entries, err := o.read(from)
	if err != nil {
		return err
	}
	if err := validOwner(to); err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	return o.write(to, entries)
}

// List answers the sandbox's secrets by name, never a value.
func (o *Owned) List(id string) ([]SandboxSecret, error) {
	entries, err := o.read(id)
	if err != nil {
		return nil, err
	}

	listed := make([]SandboxSecret, 0, len(entries))
	for _, name := range sortedNames(entries) {
		listed = append(listed, entries[name].public(name))
	}

	return listed, nil
}

// Redeem answers the sandbox's secrets with their values, read at each call so a rotation lands on the next request.
func (o *Owned) Redeem(id string) ([]Redeemed, error) {
	entries, err := o.read(id)
	if err != nil {
		return nil, err
	}

	redeemed := make([]Redeemed, 0, len(entries))
	for _, name := range sortedNames(entries) {
		e := entries[name]
		redeemed = append(redeemed, Redeemed{Name: name, Value: e.Value, Destinations: slices.Clone(e.Destinations), Placeholder: e.Placeholder})
	}

	return redeemed, nil
}

// Values answers every value of every sandbox, for the redaction of a log or a failed reason.
func (o *Owned) Values() ([]Redeemed, error) {
	files, err := os.ReadDir(o.dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", o.dir, err)
	}

	var values []Redeemed
	for _, file := range files {
		// A dot file is a write in flight, which the rename that ends it makes a sandbox's file.
		if file.IsDir() || validOwner(file.Name()) != nil {
			continue
		}
		redeemed, err := o.Redeem(file.Name())
		if err != nil {
			return nil, err
		}
		values = append(values, redeemed...)
	}

	return values, nil
}

// Redact puts the name in place of every value a sandbox owns, read at each call so a set since the start is covered.
func (o *Owned) Redact(text string) (string, error) {
	values, err := o.Values()
	if err != nil {
		return "", err
	}

	return RedactAll(text, values), nil
}

func (o *Owned) read(id string) (map[string]owned, error) {
	if err := validOwner(id); err != nil {
		return nil, err
	}

	blob, err := os.ReadFile(o.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]owned{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the secrets of sandbox %s: %w", id, err)
	}

	// The decoder's error quotes a byte of the file, which may be a byte of a value, so it stays out.
	entries := map[string]owned{}
	if err := json.Unmarshal(blob, &entries); err != nil {
		return nil, fmt.Errorf("decode the secrets of sandbox %s: the file is not valid JSON", id)
	}
	if entries == nil {
		return nil, fmt.Errorf("decode the secrets of sandbox %s: the file holds no object", id)
	}

	// Fail closed on read, as the host store does: a destination no set would take binds to nothing.
	for name, e := range entries {
		// An empty placeholder would match every request, so a broken entry refuses the file, quoting nothing of it.
		if ValidName(name) != nil || e.Value == "" || ownedPlaceholder(name, e.Value, e.Placeholder) != nil || (e.Variable != "" && ValidVariable(e.Variable) != nil) {
			return nil, fmt.Errorf("decode the secrets of sandbox %s: the file holds a malformed entry", id)
		}
		e.Destinations = slices.DeleteFunc(e.Destinations, func(dest string) bool {
			_, err := validSecretDestination("destination", dest)
			return err != nil
		})
		entries[name] = e
	}

	return entries, nil
}

func (o *Owned) write(id string, entries map[string]owned) error {
	if err := validOwner(id); err != nil {
		return err
	}

	blob, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encode the secrets of sandbox %s: %w", id, err)
	}
	if err := store.WriteFile(o.path(id), blob, filePerm); err != nil {
		return fmt.Errorf("write the secrets of sandbox %s: %w", id, err)
	}

	return nil
}

func (o *Owned) path(id string) string { return filepath.Join(o.dir, id) }

func (e owned) public(name string) SandboxSecret {
	return SandboxSecret{Name: name, Destinations: slices.Clone(e.Destinations), Placeholder: e.Placeholder, Variable: e.Variable, UpdatedAt: e.UpdatedAt}
}

func sortedNames(entries map[string]owned) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)

	return names
}

// validOwner refuses an id that is not one plain file name, and a dot name, which is a write in flight.
func validOwner(id string) error {
	if id == "" || strings.HasPrefix(id, ".") || strings.ContainsAny(id, "/\\\x00") || filepath.Base(id) != id {
		return errors.New("the sandbox id is not one plain name")
	}

	return nil
}

// variableShape is a POSIX environment variable name, which every substrate carries as it is.
var variableShape = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidVariable refuses a variable no environment could hold; like a secret name, it may be a mistyped value, so it is never echoed.
func ValidVariable(variable string) error {
	if len(variable) > maxChars || !variableShape.MatchString(variable) {
		return errors.New("the variable is not an environment variable name: letters, digits and _, not starting with a digit")
	}

	return nil
}
