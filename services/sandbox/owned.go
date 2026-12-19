package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/secret"
)

// OwnedSecrets is the store of the secrets each sandbox owns, kept on the host outside every sandbox's tree.
type OwnedSecrets interface {
	Put(id string, in secret.Owning, before secret.Before) (secret.SandboxSecret, error)
	Remove(id, name string) error
	Drop(id string) error
	Copy(from, to string) error
	List(id string) ([]secret.SandboxSecret, error)
}

// heldSandboxSecrets is the owned secrets' line in a teardown, so a failed create or fork leaves no value behind.
const heldSandboxSecrets = "sandbox secrets"

// Who holds a secret a sandbox lists: the sandbox itself, or the host store through a grant.
const (
	OwnerSandbox = "sandbox"
	OwnerHost    = "host"
)

// SandboxSecretRequest is the body of a set of one secret the sandbox owns. On a secret it owns already, an omitted destinations, placeholder or variable keeps what it had.
type SandboxSecretRequest struct {
	Value        string   `json:"value" minLength:"1" doc:"The value. The sandbox never sees it: the proxy puts it in place of the placeholder in a TLS request to a destination."`
	Destinations []string `json:"destinations,omitempty" doc:"The hosts the value may go to: exact names, a *.domain wildcard over a registrable domain, or * alone for every host. A new secret needs at least one."`
	Placeholder  string   `json:"placeholder,omitempty" doc:"What the guest holds in place of the value: at least 8 letters, digits, _, - or ., never inside the value. Absent on a new secret, mock-NAME."`
	Env          string   `json:"env,omitempty" doc:"The variable the placeholder goes in. Absent on a new secret, the secret's name."`
	NoEnv        bool     `json:"no_env,omitempty" doc:"Set no variable; the sandbox's secret list still names the placeholder. Only such a secret goes in or out of a running or paused sandbox, and only one the proxy already fronts."`
}

// SandboxSecretSpec is one secret a create gives the sandbox it makes, which the sandbox then owns.
type SandboxSecretSpec struct {
	Name string `json:"name" doc:"The secret's name: uppercase letters, digits and _, not starting with a digit, and unique in the sandbox across its grants too."`
	SandboxSecretRequest
}

// SecretInfo is one secret a sandbox holds, as its list answers it: never a value.
type SecretInfo struct {
	Name         string    `json:"name"`
	Owner        string    `json:"owner" enum:"sandbox,host" doc:"sandbox: the sandbox owns the secret, whose value was set on it and goes with it. host: a grant of a secret of the host store."`
	Placeholder  string    `json:"placeholder"`
	Destinations []string  `json:"destinations"`
	Env          string    `json:"env,omitempty" doc:"The variable the placeholder is in; absent with no_env."`
	NoEnv        bool      `json:"no_env,omitempty" doc:"The secret puts its placeholder in no variable."`
	UpdatedAt    time.Time `json:"updated_at"`
}

// check refuses what no sandbox could take, before any lock.
func (r SandboxSecretRequest) check(name string) error {
	if r.NoEnv && r.Env != "" {
		return &RequestError{Err: fmt.Errorf("secret %s names a variable and no variable: pass one of env and no_env", name)}
	}
	if r.Env != "" {
		if err := ValidVariable(r.Env); err != nil {
			return &RequestError{Err: fmt.Errorf("the env of secret %s: %w", name, err)}
		}
	}

	return nil
}

// owning settles the request over the secret the sandbox owns already, if found.
func (r SandboxSecretRequest) owning(name string, current secret.SandboxSecret, found bool) secret.Owning {
	variable := name
	switch {
	case r.NoEnv:
		variable = ""
	case r.Env != "":
		variable = r.Env
	case found:
		variable = current.Variable
	}

	destinations := r.Destinations
	if len(destinations) == 0 && found {
		destinations = current.Destinations
	}

	placeholder := r.Placeholder
	if placeholder == "" && found {
		placeholder = current.Placeholder
	}
	if placeholder == "" {
		placeholder = secret.DefaultPlaceholder(name)
	}

	return secret.Owning{Name: name, Value: r.Value, Destinations: destinations, Placeholder: placeholder, Variable: variable}
}

// SetSandboxSecret sets one secret the sandbox owns, or rotates it; a new value or destinations reach a running or paused sandbox on its next request.
func (s *Service) SetSandboxSecret(ctx context.Context, ref, name string, req SandboxSecretRequest) (SecretInfo, error) {
	if err := secret.ValidName(name); err != nil {
		return SecretInfo{}, &RequestError{Err: err}
	}
	if err := req.check(name); err != nil {
		return SecretInfo{}, err
	}

	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return SecretInfo{}, err
	}
	defer unlock()

	if slices.Contains(sb.Secrets, name) {
		return SecretInfo{}, &RequestError{Err: fmt.Errorf("sandbox %s holds the host secret %s by a grant: ungrant it first, or give the sandbox's own secret another name", nameOf(id, sb), name)}
	}

	current, found, err := s.ownedSecret(id, name)
	if err != nil {
		return SecretInfo{}, err
	}
	in := req.owning(name, current, found)
	if err := ownedMayChange(id, sb, current, found, in); err != nil {
		return SecretInfo{}, err
	}
	// A rotation binds nothing new, so a grant beside it has nothing to collide with.
	if !found || current.Placeholder != in.Placeholder || current.Variable != in.Variable {
		if err := s.besideGrants(id, sb, name, in.Placeholder, in.Variable); err != nil {
			return SecretInfo{}, err
		}
	}

	set, err := s.cfg.Owned.Put(id, in, func(settled secret.SandboxSecret) (func() error, error) {
		return s.plantOwned(id, sb, current, found, settled)
	})
	if err != nil {
		return SecretInfo{}, ownedRefused(err)
	}
	// A retry after a set whose record write failed finds the secret stored, and still names it on the record.
	if slices.Contains(sb.SandboxSecrets, name) {
		return ownedInfo(set), nil
	}

	err = s.cfg.Repo.Update(id, func(sb *models.Sandbox) error {
		if !slices.Contains(sb.SandboxSecrets, name) {
			sb.SandboxSecrets = append(sb.SandboxSecrets, name)
			slices.Sort(sb.SandboxSecrets)
		}

		return nil
	})
	if err != nil {
		return SecretInfo{}, err
	}

	// Only the secret that fronts the sandbox changes a host rule; a live one was fronted already.
	if !egress.Fronted(sb) {
		if err := s.cfg.Network.Reapply(ctx, id); err != nil {
			return SecretInfo{}, err
		}
	}

	return ownedInfo(set), nil
}

// ownedInfo is a secret the sandbox owns as a list answers it.
func ownedInfo(o secret.SandboxSecret) SecretInfo {
	return SecretInfo{Name: o.Name, Owner: OwnerSandbox, Placeholder: o.Placeholder, Destinations: o.Destinations, Env: o.Variable, NoEnv: o.Variable == "", UpdatedAt: o.UpdatedAt}
}

// ownedMayChange lets a rotation of the value and destinations through in any state, and holds the rest to the rule of a grant.
func ownedMayChange(id string, sb models.Sandbox, current secret.SandboxSecret, found bool, in secret.Owning) error {
	if found && current.Placeholder == in.Placeholder && current.Variable == in.Variable {
		return nil
	}
	if found && !settled(sb.State) {
		return &StateError{Sandbox: nameOf(id, sb), State: sb.State, Fix: "a new placeholder or variable takes a created or stopped sandbox, since the guest holds the old one: stop it first, or rotate the value alone", Code: models.CodeSandboxLive}
	}

	return envMayChange(id, sb, "set", in.Variable)
}

// plantOwned writes what a set changes in the guest of a created or stopped sandbox, and answers how to put the old binding back; a live one takes only what changes no guest.
func (s *Service) plantOwned(id string, sb models.Sandbox, current secret.SandboxSecret, found bool, settledSecret secret.SandboxSecret) (func() error, error) {
	if !settled(sb.State) {
		return nil, nil
	}
	if found && current.Placeholder == settledSecret.Placeholder && current.Variable == settledSecret.Variable {
		return nil, nil
	}

	undo := func() error { return s.unplantOwned(id, current, found, settledSecret.Variable) }
	if found && current.Variable != "" && current.Variable == settledSecret.Variable {
		return undo, s.replantOwned(id, current, settledSecret.Placeholder)
	}

	b, err := s.environment(id)
	if err != nil {
		return nil, err
	}
	// A write can land and then fail its sync, and only a variable that was free can be one this set wrote.
	free := settledSecret.Variable != "" && b.CanSetEnv(settledSecret.Variable) == nil
	if err := s.plant(id, sb, settledSecret.Name, settledSecret.Variable, settledSecret.Placeholder); err != nil {
		if free {
			return nil, errors.Join(err, b.RemoveEnv(settledSecret.Variable))
		}

		return nil, err
	}
	if !found || current.Variable == "" || current.Variable == settledSecret.Variable {
		return undo, nil
	}
	if err := b.RemoveEnv(current.Variable); err != nil {
		return nil, errors.Join(err, undo())
	}

	return undo, nil
}

// unplantOwned takes the variable a set planted out of the guest, and puts back the binding the secret had before.
func (s *Service) unplantOwned(id string, current secret.SandboxSecret, found bool, planted string) error {
	b, err := s.environment(id)
	if err != nil {
		return err
	}
	if planted != "" {
		if err := b.RemoveEnv(planted); err != nil {
			return err
		}
	}
	if !found || current.Variable == "" {
		return nil
	}

	return rebind(b, current.Variable, current.Placeholder)
}

// rebind sets variable to placeholder whether or not the guest holds it, so a restore after a write that half landed still lands.
func rebind(b models.Environment, variable, placeholder string) error {
	if err := b.RemoveEnv(variable); err != nil {
		return err
	}

	return b.SetEnv(variable, placeholder)
}

// replantOwned moves the variable the secret already holds to its new placeholder, and puts the old one back if that fails.
func (s *Service) replantOwned(id string, current secret.SandboxSecret, placeholder string) error {
	b, err := s.environment(id)
	if err != nil {
		return err
	}
	if err := rebind(b, current.Variable, placeholder); err != nil {
		return errors.Join(err, rebind(b, current.Variable, current.Placeholder))
	}

	return nil
}

// besideGrants refuses a sandbox secret whose placeholder or variable a host grant of the sandbox already holds.
func (s *Service) besideGrants(id string, sb models.Sandbox, name, placeholder, variable string) error {
	// The trust merge writes over a variable of this name, so the placeholder would never reach the guest.
	if slices.Contains(bundle.TrustEnv, variable) {
		return &RequestError{Err: fmt.Errorf("secret %s cannot go in $%s: the proxy sets $%s to its trust store; use another variable", name, variable, variable)}
	}

	for _, held := range sb.Secrets {
		if variable != "" && SecretVariable(sb.SecretEnv, held) == variable {
			return &RequestError{Err: fmt.Errorf("sandbox %s holds secret %s in $%s already: put %s in another variable", nameOf(id, sb), held, variable, name)}
		}

		sec, err := s.cfg.Secrets.Get(held)
		// A secret removed with --force leaves its placeholder, custom or not, in the guest, and nothing records which it was.
		if errors.Is(err, secret.ErrNotFound) {
			return &RequestError{Err: fmt.Errorf("secret %s was removed while granted, and the sandbox may still send its placeholder: ungrant %s before setting %s", held, held, name)}
		}
		if err != nil {
			return err
		}
		if sec.Placeholder == placeholder {
			return &RequestError{Err: fmt.Errorf("secret %s has the placeholder of secret %s, which sandbox %s holds, and the proxy finds a secret by its placeholder: choose another placeholder", name, held, nameOf(id, sb))}
		}
	}

	return nil
}

// ownedBeside refuses a host grant whose name, placeholder or variable a secret the sandbox owns already holds.
func (s *Service) ownedBeside(id string, sb models.Sandbox, name, placeholder, variable string) error {
	owned, err := s.cfg.Owned.List(id)
	if err != nil {
		return err
	}

	for _, o := range owned {
		switch {
		case o.Name == name:
			return &RequestError{Err: fmt.Errorf("sandbox %s owns a secret named %s: remove it first, or grant another secret", nameOf(id, sb), name)}
		case o.Placeholder == placeholder:
			return &RequestError{Err: fmt.Errorf("secret %s has the placeholder of secret %s, which sandbox %s owns, and the proxy finds a secret by its placeholder: grant another secret, or set another placeholder", name, o.Name, nameOf(id, sb))}
		case variable != "" && o.Variable == variable:
			return &RequestError{Err: fmt.Errorf("sandbox %s holds secret %s in $%s already: grant %s under another variable", nameOf(id, sb), o.Name, variable, name)}
		}
	}

	return nil
}

// removeOwned takes one secret the sandbox owns off it, with its value; a name it does not own is the outcome asked for.
func (s *Service) removeOwned(ctx context.Context, id string, sb models.Sandbox, name string) (models.Sandbox, error) {
	current, found, err := s.ownedSecret(id, name)
	if err != nil {
		return models.Sandbox{}, err
	}
	// A retry after a remove whose record write failed finds no secret, and still takes the name off the record.
	if !found && !slices.Contains(sb.SandboxSecrets, name) {
		return sb, nil
	}
	// The create stores its secrets once it holds the sandbox, so a remove before that would be undone by it.
	if sb.State == models.StatePending {
		return models.Sandbox{}, &StateError{Sandbox: nameOf(id, sb), State: sb.State, Fix: "the create has not stored the sandbox's secrets yet: remove it once the sandbox is running", Code: models.CodeSandboxLive}
	}
	if found {
		if err := s.dropOwned(id, sb, current); err != nil {
			return models.Sandbox{}, err
		}
	}

	err = s.cfg.Repo.Update(id, func(sb *models.Sandbox) error {
		sb.SandboxSecrets = slices.DeleteFunc(sb.SandboxSecrets, func(owned string) bool { return owned == name })
		if len(sb.SandboxSecrets) == 0 {
			sb.SandboxSecrets = nil
		}

		return nil
	})
	if err != nil {
		return models.Sandbox{}, err
	}

	after, err := s.record(id)
	if err != nil {
		return models.Sandbox{}, err
	}
	if egress.Fronted(after) {
		return after, nil
	}
	if err := s.cfg.Network.Reapply(ctx, id); err != nil {
		return models.Sandbox{}, err
	}

	return after, nil
}

// dropOwned takes the secret's variable out of the guest, then its value out of the store, so a run that stops between them is finished by the next.
func (s *Service) dropOwned(id string, sb models.Sandbox, current secret.SandboxSecret) error {
	if err := envMayChange(id, sb, "remove", current.Variable); err != nil {
		return err
	}
	if current.Variable == "" {
		return s.cfg.Owned.Remove(id, current.Name)
	}

	b, err := s.environment(id)
	if err != nil {
		return err
	}
	if err := b.RemoveEnv(current.Variable); err != nil {
		return errors.Join(err, s.rebindHeld(b, id, current))
	}
	if err := s.cfg.Owned.Remove(id, current.Name); err != nil {
		return errors.Join(err, s.rebindHeld(b, id, current))
	}

	return nil
}

// rebindHeld puts the secret's binding back in the guest after a failed remove, while the file still holds the secret.
func (s *Service) rebindHeld(b models.Environment, id string, current secret.SandboxSecret) error {
	_, held, err := s.ownedSecret(id, current.Name)
	if err != nil || !held {
		return err
	}

	return rebind(b, current.Variable, current.Placeholder)
}

// SandboxSecrets lists every secret the sandbox holds, its own and its grants, by name and never with a value.
func (s *Service) SandboxSecrets(_ context.Context, ref string) ([]SecretInfo, error) {
	id, err := s.cfg.Repo.Resolve(ref)
	if err != nil {
		return nil, err
	}
	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return nil, err
	}
	owned, err := s.cfg.Owned.List(id)
	if err != nil {
		return nil, err
	}

	infos := make([]SecretInfo, 0, len(owned)+len(sb.Secrets))
	for _, o := range owned {
		infos = append(infos, ownedInfo(o))
	}
	for _, name := range sb.Secrets {
		variable := SecretVariable(sb.SecretEnv, name)
		info := SecretInfo{Name: name, Owner: OwnerHost, Placeholder: secret.DefaultPlaceholder(name), Destinations: []string{}, Env: variable, NoEnv: variable == ""}

		// A secret removed with --force leaves the grant, which still names the default placeholder the guest may hold.
		sec, err := s.cfg.Secrets.Get(name)
		if err != nil && !errors.Is(err, secret.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			info.Placeholder, info.Destinations, info.UpdatedAt = sec.Placeholder, sec.Destinations, sec.UpdatedAt
		}
		infos = append(infos, info)
	}
	slices.SortFunc(infos, func(a, b SecretInfo) int { return cmp.Compare(a.Name, b.Name) })

	return infos, nil
}

// ownSecrets writes the secrets a create gives the sandbox, and pushes their removal for a create that fails after.
func (s *Service) ownSecrets(td *Teardown, id string, specs []SandboxSecretSpec) error {
	if len(specs) == 0 {
		return nil
	}

	td.Push(heldSandboxSecrets, func(context.Context) error { return s.cfg.Owned.Drop(id) })
	for _, spec := range specs {
		if _, err := s.cfg.Owned.Put(id, spec.owning(spec.Name, secret.SandboxSecret{}, false), nil); err != nil {
			return ownedRefused(err)
		}
	}

	return nil
}

// redactedError is a create's error with the values it brought taken out of its text, and the cause kept for errors.Is and errors.As.
type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }

func (e *redactedError) Unwrap() error { return e.err }

// redactedPublicError is a redactedError whose cause opted in to a public text, which is redacted the same way.
type redactedPublicError struct {
	redactedError
	public string
}

func (e *redactedPublicError) Public() string { return e.public }

// redactOwned takes the values out of err's text while the sandbox's file still holds them, for the record and the log that read it once the file is gone.
func (s *Service) redactOwned(err error, specs []SandboxSecretSpec) error {
	if err == nil || len(specs) == 0 {
		return err
	}

	values := make([]secret.Redeemed, 0, len(specs))
	for _, spec := range specs {
		values = append(values, secret.Redeemed{Name: spec.Name, Value: spec.Value})
	}
	// The stores go first, in one pass with this file, so a short value never cuts a longer one; the request catches what the file never got.
	hide := func(text string) string { return secret.RedactAll(s.redact(text), values) }

	redacted := redactedError{err: err, text: hide(err.Error())}
	// A cause that opted out keeps opting out, so the record falls back to the generic text.
	public, ok := PublicText(err)
	if !ok {
		return &redacted
	}

	return &redactedPublicError{redactedError: redacted, public: hide(public)}
}

// ownedSecret is the secret of that name the sandbox owns, if any.
func (s *Service) ownedSecret(id, name string) (secret.SandboxSecret, bool, error) {
	owned, err := s.cfg.Owned.List(id)
	if err != nil {
		return secret.SandboxSecret{}, false, err
	}

	i := slices.IndexFunc(owned, func(o secret.SandboxSecret) bool { return o.Name == name })
	if i < 0 {
		return secret.SandboxSecret{}, false, nil
	}

	return owned[i], true, nil
}

// ownedRefused makes the request's fault only what the store refused for what was sent; a store it could not read broke the verb.
func ownedRefused(err error) error {
	if invalid, ok := errors.AsType[*secret.InvalidError](err); ok {
		return &RequestError{Err: invalid}
	}

	return err
}

// ownedVariables checks the sandbox secrets of a create alone, and answers the variable of each that sets one.
func ownedVariables(req CreateRequest) ([]string, error) {
	if len(req.SandboxSecrets) > secret.MaxSandboxSecrets {
		return nil, &RequestError{Err: fmt.Errorf("sandbox_secrets names %d secrets, and a sandbox owns at most %d", len(req.SandboxSecrets), secret.MaxSandboxSecrets)}
	}

	var variables []string
	for i, spec := range req.SandboxSecrets {
		if err := secret.ValidName(spec.Name); err != nil {
			return nil, &RequestError{Err: err}
		}
		if slices.ContainsFunc(req.SandboxSecrets[:i], func(other SandboxSecretSpec) bool { return other.Name == spec.Name }) {
			return nil, &RequestError{Err: fmt.Errorf("the secret %s is in sandbox_secrets twice; list it once", spec.Name)}
		}
		if slices.Contains(req.Secrets, spec.Name) {
			return nil, &RequestError{Err: fmt.Errorf("secret %s is in both secrets and sandbox_secrets: a sandbox holds one secret of a name", spec.Name)}
		}
		if err := spec.check(spec.Name); err != nil {
			return nil, err
		}

		in := spec.owning(spec.Name, secret.SandboxSecret{}, false)
		if _, err := secret.CheckOwning(in); err != nil {
			return nil, ownedRefused(err)
		}
		if in.Variable != "" {
			variables = append(variables, in.Variable)
		}
	}

	return variables, nil
}
