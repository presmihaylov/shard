package sandbox

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/runspec"
	"github.com/presmihaylov/shard/services/secret"
)

// GrantRequest is the body of a grant. With neither field, the placeholder goes in a variable of the secret's name.
type GrantRequest struct {
	Env   string `json:"env,omitempty" doc:"The variable the placeholder goes in, when it is not the secret's name."`
	NoEnv bool   `json:"no_env,omitempty" doc:"Set no variable, so the sandbox reads the placeholder from secret list. Only this grant takes a running or paused sandbox, and only one that a policy or a secret already puts behind the proxy."`
}

// variableShape is a POSIX environment variable name, which every substrate carries as it is.
var variableShape = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidVariable refuses a variable no environment could hold; like a secret name, it may be a mistyped value, so it is never echoed.
func ValidVariable(variable string) error {
	if len(variable) > 128 || !variableShape.MatchString(variable) {
		return errors.New("the variable is not an environment variable name: letters, digits and _, not starting with a digit")
	}

	return nil
}

// variable is where the grant puts the placeholder, "" for none.
func (r GrantRequest) variable(name string) (string, error) {
	if r.NoEnv && r.Env != "" {
		return "", &RequestError{Err: fmt.Errorf("the grant of secret %s names a variable and no variable: pass one of them", name)}
	}
	if r.NoEnv {
		return "", nil
	}
	if r.Env == "" {
		return name, nil
	}
	if err := ValidVariable(r.Env); err != nil {
		return "", &RequestError{Err: err}
	}

	return r.Env, nil
}

// SecretVariable is the variable a granted secret's placeholder is in, by a record's SecretEnv, "" for a grant that set none.
func SecretVariable(secretEnv map[string]string, name string) string {
	if variable, ok := secretEnv[name]; ok {
		return variable
	}

	return name
}

// SecretHolders names the sandboxes whose record grants the secret. Every guard that asks who still
// sees a placeholder asks this one, so a rotation, an rm and an ungrant can never disagree.
func SecretHolders(repo Reader, name string) ([]string, error) {
	sandboxes, unreadable := repo.List()

	var holders []string
	for _, sb := range sandboxes {
		if slices.Contains(sb.Secrets, name) {
			holders = append(holders, nameOf(sb.ID, sb))
		}
	}

	// A record that does not read back may name the secret, so nothing can say it is free; the readable holders still go back for a refusal to name (SHARD-584).
	if unreadable != nil {
		return holders, &CauseError{Text: "cannot tell which sandboxes hold the secret", Err: unreadable}
	}

	return holders, nil
}

// GrantSecret hands a sandbox the placeholder of a stored secret, the way a create with --secret does.
// The value stays on the host: the proxy substitutes it on a request bound for a granted host.
func (s *Service) GrantSecret(ctx context.Context, ref, name string, req GrantRequest) (models.Sandbox, error) {
	if err := secret.ValidName(name); err != nil {
		return models.Sandbox{}, &RequestError{Err: err}
	}
	variable, err := req.variable(name)
	if err != nil {
		return models.Sandbox{}, err
	}

	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()

	if err := envMayChange(id, sb, "grant", variable); err != nil {
		return models.Sandbox{}, err
	}

	// The record is the source of truth, so a grant it already names is the outcome asked for.
	if slices.Contains(sb.Secrets, name) {
		if SecretVariable(sb.SecretEnv, name) == variable {
			return sb, nil
		}

		return models.Sandbox{}, &RequestError{Err: fmt.Errorf("sandbox %s holds secret %s already, in another variable: ungrant it first", nameOf(id, sb), name)}
	}

	// Until the record names the grant, nothing stops a set from moving the placeholder the check just passed.
	if err := s.cfg.Secrets.Freeze(func() error { return s.commitGrant(id, sb, name, variable) }); err != nil {
		return models.Sandbox{}, err
	}

	// Only a grant that fronts the sandbox changes a host rule; one already fronted, as every live one is, has taken effect.
	if !egress.Fronted(sb) {
		if err := s.cfg.Network.Reapply(ctx, id); err != nil {
			return models.Sandbox{}, err
		}
	}

	return s.record(id)
}

// commitGrant checks the secret's placeholder and variable against the sandbox's other grants, and writes the grant.
func (s *Service) commitGrant(id string, sb models.Sandbox, name, variable string) error {
	sec, err := s.cfg.Secrets.Get(name)
	if errors.Is(err, secret.ErrNotFound) {
		return &RequestError{Err: fmt.Errorf("secret %s does not exist: run shard secret set --destination <host> %s first", name, name)}
	}
	if err != nil {
		return err
	}

	if err := s.placeholderFree(sb.Secrets, name, sec.Placeholder); err != nil {
		return err
	}
	for _, held := range sb.Secrets {
		if variable != "" && SecretVariable(sb.SecretEnv, held) == variable {
			return &RequestError{Err: fmt.Errorf("sandbox %s holds secret %s in $%s already: grant %s under another variable", nameOf(id, sb), held, variable, name)}
		}
	}

	// A live guest already trusts the proxy and its environment is fixed, so the record is the whole grant.
	if settled(sb.State) {
		if err := s.plant(id, sb, name, variable, sec.Placeholder); err != nil {
			return err
		}
	}

	return s.cfg.Repo.Update(id, func(sb *models.Sandbox) error {
		if !slices.Contains(sb.Secrets, name) {
			sb.Secrets = append(sb.Secrets, name)
		}
		if variable != name {
			if sb.SecretEnv == nil {
				sb.SecretEnv = map[string]string{}
			}
			sb.SecretEnv[name] = variable
		}

		return nil
	})
}

// UngrantSecret takes the placeholder back. The proxy CA stays: it is the image roots plus one
// certificate, and a sandbox that trusts it reaches no host the policy does not allow.
func (s *Service) UngrantSecret(ctx context.Context, ref, name string) (models.Sandbox, error) {
	if err := secret.ValidName(name); err != nil {
		return models.Sandbox{}, &RequestError{Err: err}
	}

	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()

	variable := SecretVariable(sb.SecretEnv, name)
	if err := envMayChange(id, sb, "ungrant", variable); err != nil {
		return models.Sandbox{}, err
	}

	// A name the record never granted may still be the image's own variable, which is not the grant's to take.
	if !slices.Contains(sb.Secrets, name) {
		return sb, nil
	}

	// The environment goes first and the record second, so a run that stops between the two is finished by the next.
	if variable != "" {
		b, err := s.environment(id)
		if err != nil {
			return models.Sandbox{}, err
		}
		if err := b.RemoveEnv(variable); err != nil {
			return models.Sandbox{}, err
		}
	}

	err = s.cfg.Repo.Update(id, func(sb *models.Sandbox) error {
		sb.Secrets = slices.DeleteFunc(sb.Secrets, func(held string) bool { return held == name })
		delete(sb.SecretEnv, name)
		if len(sb.SecretEnv) == 0 {
			sb.SecretEnv = nil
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
	// Only a sandbox the ungrant leaves unfronted has a DNAT rule to take off; one still fronted has no rule to change.
	if egress.Fronted(after) {
		return after, nil
	}
	if err := s.cfg.Network.Reapply(ctx, id); err != nil {
		return models.Sandbox{}, err
	}

	return after, nil
}

// plant writes what a grant puts in a sandbox that is not running: the proxy CA, and the placeholder unless the grant sets no variable.
func (s *Service) plant(id string, sb models.Sandbox, name, variable, placeholder string) error {
	proxyCA, err := s.proxyCA()
	if err != nil {
		return err
	}

	b, err := s.environment(id)
	if err != nil {
		return err
	}

	// Before any write: a refused grant must leave the guest environment byte for byte as it found it.
	if variable != "" {
		if slices.Contains(bundle.TrustEnv, variable) {
			return &RequestError{Err: fmt.Errorf("secret %s cannot be granted as $%s: the proxy sets $%s to its trust store; grant it under another variable", name, variable, variable)}
		}
		if err := b.CanSetEnv(variable); err != nil {
			return grantRefused(nameOf(id, sb), name, err)
		}
	}

	if err := b.TrustProxy(proxyCA); err != nil {
		return noCABundle(sb.Image, err)
	}

	if variable == "" {
		return nil
	}

	return b.SetEnv(variable, placeholder)
}

// placeholderFree refuses a second secret under one placeholder in one sandbox, which the proxy could not tell apart; other sandboxes may share it.
func (s *Service) placeholderFree(held []string, name, placeholder string) error {
	for _, other := range held {
		if other == name {
			continue
		}

		sec, err := s.cfg.Secrets.Get(other)
		// A secret removed with --force leaves its placeholder, custom or not, in the guest, and nothing records which it was.
		if errors.Is(err, secret.ErrNotFound) {
			return &RequestError{Err: fmt.Errorf("secret %s was removed while granted, and the sandbox may still send its placeholder: ungrant %s before granting %s", other, other, name)}
		}
		if err != nil {
			return err
		}

		if sec.Placeholder == placeholder {
			return &RequestError{Err: fmt.Errorf("secrets %s and %s share a placeholder, and the proxy finds a secret by its placeholder: grant one sandbox only one of them, or set another placeholder", other, name)}
		}
	}

	return nil
}

// settled is a state whose guest environment a verb may still rewrite, because no process and no checkpoint holds it.
func settled(state models.State) bool {
	return state == models.StateCreated || state == models.StateStopped
}

// envMayChange refuses a grant or an ungrant the sandbox's state cannot take: only one that sets no variable reaches a live or paused guest, and only behind the proxy.
func envMayChange(id string, sb models.Sandbox, verb, variable string) error {
	if settled(sb.State) {
		return nil
	}

	live := sb.State.Live() || sb.State == models.StatePaused
	if variable != "" || !live {
		return &StateError{Sandbox: nameOf(id, sb), State: sb.State, Fix: "secret " + verb + " takes a created or stopped sandbox: stop it first, or grant with no variable", Code: models.CodeSandboxLive}
	}
	// Fronting a live guest would hand it a proxy certificate it never learned to trust.
	if !egress.Fronted(sb) {
		return &StateError{Sandbox: nameOf(id, sb), State: sb.State, Fix: "a grant with no variable takes a live sandbox only once a policy or a secret puts it behind the proxy: stop it first", Code: models.CodeSandboxLive}
	}

	return nil
}

// holdIn locks the sandbox and refuses every state but states, which a verb that rewrites the guest environment takes.
func (s *Service) holdIn(ctx context.Context, ref, fix string, states ...models.State) (string, models.Sandbox, func(), error) {
	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return "", models.Sandbox{}, nil, err
	}

	if !slices.Contains(states, sb.State) {
		unlock()

		return "", models.Sandbox{}, nil, &StateError{Sandbox: nameOf(id, sb), State: sb.State, Fix: fix, Code: models.CodeSandboxLive}
	}

	return id, sb, unlock, nil
}

// hold locks the sandbox and reads its record, and refuses a failed one, which no verb but rm takes.
func (s *Service) hold(ctx context.Context, ref string) (string, models.Sandbox, func(), error) {
	id, err := s.cfg.Repo.Resolve(ref)
	if err != nil {
		return "", models.Sandbox{}, nil, err
	}

	unlock, err := s.lock(ctx, id)
	if err != nil {
		return "", models.Sandbox{}, nil, err
	}

	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		unlock()

		return "", models.Sandbox{}, nil, err
	}

	if err := FailedGuard(id, sb); err != nil {
		unlock()

		return "", models.Sandbox{}, nil, err
	}

	return id, sb, unlock, nil
}

// secretEnv is what a create records of its variables: only those that are not the secret's own name.
func secretEnv(req CreateRequest) map[string]string {
	out := map[string]string{}
	for name, variable := range req.SecretEnv {
		if variable != name {
			out[name] = variable
		}
	}
	if len(out) == 0 {
		return nil
	}

	return out
}

// environment opens the guest environment of a sandbox that is already built, wherever its provider keeps it.
func (s *Service) environment(id string) (models.Environment, error) {
	return s.cfg.Environments.Environment(id)
}

// grantRefused makes the request's fault only a variable the guest environment refuses; an environment it could not read broke the grant.
func grantRefused(sandbox, name string, err error) error {
	wrapped := fmt.Errorf("sandbox %s cannot be granted secret %s: %w", sandbox, name, err)
	if _, ok := errors.AsType[*runspec.UnsettableError](err); ok {
		return &RequestError{Err: wrapped}
	}

	return wrapped
}
