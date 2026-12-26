package sandbox_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/secret"
)

const agentPlaceholder = "sys_shardph_agent_key"

func agentKey(value string) sandbox.SandboxSecretRequest {
	return sandbox.SandboxSecretRequest{Value: value, Destinations: []string{"api.example.com"}, Placeholder: agentPlaceholder, Env: "EKSEC_API_KEY"}
}

func vaultKey(value string) sandbox.SandboxSecretRequest {
	return sandbox.SandboxSecretRequest{Value: value, Destinations: []string{"*.example.com"}, Placeholder: "CCASECRET_VAULT_KEY", NoEnv: true}
}

func ownedValues(t *testing.T, l layers, id string) map[string]string {
	t.Helper()

	redeemed, err := l.owned.Redeem(id)
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	values := map[string]string{}
	for _, r := range redeemed {
		values[r.Name] = r.Value
	}

	return values
}

func TestACreateWithSandboxSecretsPutsThePlaceholderInTheGuestAndTheValueInTheStore(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, models.Sandbox{})

	req := alpine()
	req.SandboxSecrets = []sandbox.SandboxSecretSpec{
		{Name: "AGENT_KEY", SandboxSecretRequest: agentKey("agent-value-1")},
		{Name: "VAULT_KEY", SandboxSecretRequest: vaultKey("vault-value-1")},
	}

	sb, err := svc.Create(t.Context(), req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if !slices.Equal(sb.SandboxSecrets, []string{"AGENT_KEY", "VAULT_KEY"}) {
		t.Errorf("the record names %v, want both secrets the sandbox owns", sb.SandboxSecrets)
	}
	if !slices.Contains(l.provider.spec.Env, "EKSEC_API_KEY="+agentPlaceholder) {
		t.Errorf("the guest env is %v, want the placeholder in $EKSEC_API_KEY", l.provider.spec.Env)
	}
	for _, entry := range l.provider.spec.Env {
		if strings.Contains(entry, "value-1") || strings.Contains(entry, "CCASECRET_VAULT_KEY") {
			t.Errorf("the guest env carries %q: a value, or the placeholder of a secret with no variable", entry)
		}
	}
	if l.provider.spec.ProxyCA == nil || !slices.Contains(r.calls, "net.Reapply") {
		t.Error("a sandbox that owns a secret was not put behind the proxy")
	}
	if values := ownedValues(t, l, sb.ID); values["AGENT_KEY"] != "agent-value-1" || values["VAULT_KEY"] != "vault-value-1" {
		t.Errorf("the store holds %v, want both values", values)
	}
}

func TestACreateRefusesBadSandboxSecretsBeforeThePull(t *testing.T) {
	cases := map[string]func(*sandbox.CreateRequest){
		"one name twice": func(req *sandbox.CreateRequest) {
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "KEY", SandboxSecretRequest: agentKey("value-one-xx")}, {Name: "KEY", SandboxSecretRequest: vaultKey("value-two-xx")}}
		},
		"a name the create also grants": func(req *sandbox.CreateRequest) {
			req.Secrets = []string{"KEY"}
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "KEY", SandboxSecretRequest: vaultKey("value-one-xx")}}
		},
		"env and no_env": func(req *sandbox.CreateRequest) {
			both := vaultKey("value-one-xx")
			both.Env = "KEY"
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "KEY", SandboxSecretRequest: both}}
		},
		"one placeholder twice": func(req *sandbox.CreateRequest) {
			other := vaultKey("value-two-xx")
			other.Placeholder = agentPlaceholder
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: agentKey("value-one-xx")}, {Name: "TWO", SandboxSecretRequest: other}}
		},
		"one variable twice": func(req *sandbox.CreateRequest) {
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: agentKey("value-one-xx")}, {Name: "TWO", SandboxSecretRequest: sandbox.SandboxSecretRequest{Value: "value-two-xx", Destinations: []string{"api.example.com"}, Placeholder: "other-placeholder", Env: "EKSEC_API_KEY"}}}
		},
		"a variable the env sets": func(req *sandbox.CreateRequest) {
			req.Env = []string{"EKSEC_API_KEY=mine"}
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: agentKey("value-one-xx")}}
		},
		"a trust variable": func(req *sandbox.CreateRequest) {
			trust := agentKey("value-one-xx")
			trust.Env = "SSL_CERT_FILE"
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: trust}}
		},
		"no destination": func(req *sandbox.CreateRequest) {
			bare := agentKey("value-one-xx")
			bare.Destinations = nil
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: bare}}
		},
		"a public-suffix wildcard": func(req *sandbox.CreateRequest) {
			wide := agentKey("value-one-xx")
			wide.Destinations = []string{"*.co.uk"}
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: wide}}
		},
		"a placeholder inside the value": func(req *sandbox.CreateRequest) {
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "ONE", SandboxSecretRequest: agentKey("xx" + agentPlaceholder + "xx")}}
		},
	}

	for what, change := range cases {
		t.Run(what, func(t *testing.T) {
			r := &recorder{}
			svc, l := newService(t, r, models.Sandbox{})
			req := alpine()
			change(&req)

			_, err := svc.Create(t.Context(), req)

			if _, ok := errors.AsType[*sandbox.RequestError](err); !ok {
				t.Fatalf("create = %v, want a request error", err)
			}
			if slices.Contains(r.calls, "images.Pull") || slices.Contains(r.calls, "repo.Create") {
				t.Errorf("a refused create still cost %v", r.calls)
			}
			if values := ownedValues(t, l, "sandbox1"); len(values) != 0 {
				t.Errorf("a refused create stored %v", values)
			}
		})
	}
}

func TestSetSandboxSecretOnAStoppedSandboxPlantsThePlaceholderAndFrontsIt(t *testing.T) {
	r := &recorder{}
	svc, l, b := granted(t, r, stopped())

	set, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1"))
	if err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}

	if set.Placeholder != agentPlaceholder || set.Env != "EKSEC_API_KEY" || strings.Join(set.Destinations, ",") != "api.example.com" {
		t.Errorf("the set answered %+v", set)
	}
	if value, _ := guestEnv(t, b, "EKSEC_API_KEY"); value != agentPlaceholder {
		t.Errorf("$EKSEC_API_KEY = %q, want the placeholder", value)
	}
	if !slices.Contains(l.repo.sb.SandboxSecrets, "AGENT_KEY") {
		t.Errorf("the record names %v", l.repo.sb.SandboxSecrets)
	}
	if !slices.Contains(r.calls, "net.Reapply") {
		t.Errorf("the first secret did not front the sandbox: %v", r.calls)
	}
	if values := ownedValues(t, l, "sandbox1"); values["AGENT_KEY"] != "agent-value-1" {
		t.Errorf("the store holds %v", values)
	}
}

func TestARotationReachesALiveSandboxAndChangesNothingElse(t *testing.T) {
	for name, state := range map[string]models.State{"running": models.StateRunning, "paused": models.StatePaused, "stopped": models.StateStopped} {
		t.Run(name, func(t *testing.T) {
			r := &recorder{}
			svc, l, b := granted(t, r, stopped())
			if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
				t.Fatalf("SetSandboxSecret: %v", err)
			}
			before := config(t, b)
			l.repo.sb.State = state
			r.calls = nil

			// A redeploy sends the value alone; destinations, placeholder and variable carry forward.
			set, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", sandbox.SandboxSecretRequest{Value: "agent-value-2"})
			if err != nil {
				t.Fatalf("rotate: %v", err)
			}

			if set.Placeholder != agentPlaceholder || set.Env != "EKSEC_API_KEY" || strings.Join(set.Destinations, ",") != "api.example.com" {
				t.Errorf("the rotation answered %+v, want what the secret had", set)
			}
			if values := ownedValues(t, l, "sandbox1"); values["AGENT_KEY"] != "agent-value-2" {
				t.Errorf("the store holds %v, want the new value", values)
			}
			if config(t, b) != before {
				t.Error("a rotation rewrote the guest environment")
			}
			if slices.Contains(r.calls, "net.Reapply") {
				t.Errorf("a rotation reapplied the rules: %v", r.calls)
			}
		})
	}
}

func TestANoEnvSecretGoesInAndOutOfALiveSandboxBehindTheProxy(t *testing.T) {
	for name, sb := range map[string]models.Sandbox{"running": running(), "paused": pausedSandbox()} {
		t.Run(name, func(t *testing.T) {
			sb.SandboxSecrets = []string{"AGENT_KEY"}
			r := &recorder{fail: []string{"net.Reapply"}}
			svc, l, _ := granted(t, r, sb)
			if _, err := l.owned.Put("sandbox1", secret.Owning{Name: "AGENT_KEY", Value: "agent-value-1", Destinations: []string{"api.example.com"}, Placeholder: agentPlaceholder, Variable: "EKSEC_API_KEY"}, nil); err != nil {
				t.Fatalf("Put: %v", err)
			}

			if _, err := svc.SetSandboxSecret(t.Context(), "sandbox1", "VAULT_KEY", vaultKey("vault-value-1")); err != nil {
				t.Fatalf("set a no_env secret live: %v", err)
			}
			if !slices.Contains(l.repo.sb.SandboxSecrets, "VAULT_KEY") || ownedValues(t, l, "sandbox1")["VAULT_KEY"] != "vault-value-1" {
				t.Errorf("the record names %v and the store holds %v", l.repo.sb.SandboxSecrets, ownedValues(t, l, "sandbox1"))
			}

			got, err := svc.UngrantSecret(t.Context(), "sandbox1", "VAULT_KEY")
			if err != nil {
				t.Fatalf("remove a no_env secret live: %v", err)
			}
			if slices.Contains(got.SandboxSecrets, "VAULT_KEY") {
				t.Errorf("the record names %v after the remove", got.SandboxSecrets)
			}
			if values := ownedValues(t, l, "sandbox1"); len(values) != 1 || values["AGENT_KEY"] == "" {
				t.Errorf("the store holds %v after the remove, want the agent key alone", values)
			}
		})
	}
}

func TestALiveSandboxRefusesWhatWouldChangeItsGuestEnvironment(t *testing.T) {
	r := &recorder{}
	svc, l, _ := granted(t, r, stopped())
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}
	l.repo.sb.State = models.StateRunning

	moved := agentKey("agent-value-2")
	moved.Placeholder = "another-placeholder"
	renamed := agentKey("agent-value-2")
	renamed.Env = "OTHER_VAR"
	unset := agentKey("agent-value-2")
	unset.Env, unset.NoEnv = "", true
	refusals := map[string]func() error{
		"a new env secret": func() error {
			_, err := svc.SetSandboxSecret(t.Context(), "web", "NEW_KEY", sandbox.SandboxSecretRequest{Value: "new-value-1", Destinations: []string{"api.example.com"}, Placeholder: "new-placeholder"})
			return err
		},
		"a placeholder move": func() error { _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", moved); return err },
		"a variable move":    func() error { _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", renamed); return err },
		"a variable dropped": func() error { _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", unset); return err },
		"an env secret's remove": func() error {
			_, err := svc.UngrantSecret(t.Context(), "web", "AGENT_KEY")
			return err
		},
	}

	for what, verb := range refusals {
		t.Run(what, func(t *testing.T) {
			err := verb()
			if refused, ok := errors.AsType[*sandbox.StateError](err); !ok || refused.Code != models.CodeSandboxLive {
				t.Fatalf("%s on a running sandbox = %v, want sandbox_live", what, err)
			}
			if values := ownedValues(t, l, "sandbox1"); values["AGENT_KEY"] != "agent-value-1" || len(values) != 1 {
				t.Errorf("a refused verb changed the store to %v", values)
			}
		})
	}
}

func TestANoEnvSecretRefusesALiveSandboxNoProxyFronts(t *testing.T) {
	svc, l, _ := granted(t, &recorder{}, running())

	_, err := svc.SetSandboxSecret(t.Context(), "sandbox1", "VAULT_KEY", vaultKey("vault-value-1"))

	if refused, ok := errors.AsType[*sandbox.StateError](err); !ok || refused.Code != models.CodeSandboxLive {
		t.Fatalf("set = %v, want sandbox_live", err)
	}
	if values := ownedValues(t, l, "sandbox1"); len(values) != 0 {
		t.Errorf("a refused set stored %v", values)
	}
}

func TestASandboxSecretAndAHostGrantNeverShareANameAPlaceholderOrAVariable(t *testing.T) {
	svc, l, _ := granted(t, &recorder{}, stopped())
	if _, err := svc.GrantSecret(t.Context(), "web", "TOKEN", sandbox.GrantRequest{}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}

	shared := map[string]sandbox.SandboxSecretRequest{
		"TOKEN":   vaultKey("own-value-1"),
		"OWN_ONE": {Value: "own-value-1", Destinations: []string{"api.example.com"}, Placeholder: secret.DefaultPlaceholder("TOKEN"), NoEnv: true},
		"OWN_TWO": {Value: "own-value-1", Destinations: []string{"api.example.com"}, Placeholder: "own-placeholder", Env: "TOKEN"},
	}
	for name, req := range shared {
		if _, err := svc.SetSandboxSecret(t.Context(), "web", name, req); !isRequestError(err) {
			t.Errorf("set %s beside the grant = %v, want a request error", name, err)
		}
	}

	if _, err := svc.SetSandboxSecret(t.Context(), "web", "OWN_KEY", agentKey("own-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}
	if _, err := l.secrets.Set("OWN_KEY", "host-value-1", []string{"api.example.com"}, ""); err != nil {
		t.Fatalf("secrets.Set: %v", err)
	}
	if _, err := l.secrets.Set("SAME_PH", "host-value-2", []string{"api.example.com"}, agentPlaceholder); err != nil {
		t.Fatalf("secrets.Set: %v", err)
	}
	for name, req := range map[string]sandbox.GrantRequest{"OWN_KEY": {NoEnv: true}, "SAME_PH": {NoEnv: true}} {
		if _, err := svc.GrantSecret(t.Context(), "web", name, req); !isRequestError(err) {
			t.Errorf("grant %s beside the sandbox's own secret = %v, want a request error", name, err)
		}
	}
	if _, err := svc.GrantSecret(t.Context(), "web", "OWN_KEY", sandbox.GrantRequest{Env: "EKSEC_API_KEY"}); !isRequestError(err) {
		t.Errorf("a grant into the variable a sandbox secret holds = %v, want a request error", err)
	}
}

func TestRemoveOfASecretTheSandboxDoesNotHoldIsDone(t *testing.T) {
	for name, sb := range map[string]models.Sandbox{"stopped": stopped(), "running": running()} {
		t.Run(name, func(t *testing.T) {
			svc, _, _ := granted(t, &recorder{}, sb)

			if _, err := svc.UngrantSecret(t.Context(), "sandbox1", "NEVER_SET"); err != nil {
				t.Errorf("remove of a name the sandbox never held = %v, want nil", err)
			}
		})
	}
}

func TestSandboxSecretsListsBothKindsAndNoValue(t *testing.T) {
	svc, _, _ := granted(t, &recorder{}, stopped())
	if _, err := svc.GrantSecret(t.Context(), "web", "TOKEN", sandbox.GrantRequest{Env: "GITHUB_TOKEN"}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "VAULT_KEY", vaultKey("vault-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}

	listed, err := svc.SandboxSecrets(t.Context(), "web")
	if err != nil {
		t.Fatalf("SandboxSecrets: %v", err)
	}

	got := make([]string, 0, len(listed))
	for _, s := range listed {
		got = append(got, fmt.Sprintf("%s %s %s env=%q no_env=%t %s", s.Name, s.Owner, s.Placeholder, s.Env, s.NoEnv, strings.Join(s.Destinations, ",")))
	}
	want := []string{
		`AGENT_KEY sandbox sys_shardph_agent_key env="EKSEC_API_KEY" no_env=false api.example.com`,
		`TOKEN host mock-TOKEN env="GITHUB_TOKEN" no_env=false api.example.com`,
		`VAULT_KEY sandbox CCASECRET_VAULT_KEY env="" no_env=true *.example.com`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("listed\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if text := fmt.Sprintf("%+v", listed); strings.Contains(text, "value-1") || strings.Contains(text, "s3cr3t") {
		t.Errorf("the list carries a value: %s", text)
	}
}

func TestRemoveTakesTheSandboxSecretsWithIt(t *testing.T) {
	sb := stopped()
	sb.SandboxSecrets = []string{"AGENT_KEY"}
	svc, l := newService(t, &recorder{}, sb)
	if _, err := l.owned.Put("sandbox1", secret.Owning{Name: "AGENT_KEY", Value: "agent-value-1", Destinations: []string{"api.example.com"}, Placeholder: agentPlaceholder}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	if err := svc.Remove(t.Context(), "sandbox1", false); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if values := ownedValues(t, l, "sandbox1"); len(values) != 0 {
		t.Errorf("the store still holds %v for a removed sandbox", values)
	}
}

func TestAForkGetsACopyOfTheSandboxSecretsItsGuestHoldsPlaceholdersFor(t *testing.T) {
	source := forkSource()
	source.SandboxSecrets = []string{"AGENT_KEY"}
	svc, l := newService(t, &recorder{}, source)
	if _, err := l.owned.Put("sandbox1", secret.Owning{Name: "AGENT_KEY", Value: "agent-value-1", Destinations: []string{"api.example.com"}, Placeholder: agentPlaceholder}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	sb, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}

	if !slices.Equal(sb.SandboxSecrets, []string{"AGENT_KEY"}) || ownedValues(t, l, "sandbox2")["AGENT_KEY"] != "agent-value-1" {
		t.Errorf("the fork names %v and redeems %v, want the source's secret", sb.SandboxSecrets, ownedValues(t, l, "sandbox2"))
	}
}

func TestAForkTheSubstrateRefusesLeavesNoSecretsBehind(t *testing.T) {
	source := forkSource()
	source.SandboxSecrets = []string{"AGENT_KEY"}
	svc, l := newService(t, &recorder{}, source)
	l.provider.forkErr = errors.New("the substrate refused the fork")
	if _, err := l.owned.Put("sandbox1", secret.Owning{Name: "AGENT_KEY", Value: "agent-value-1", Destinations: []string{"api.example.com"}, Placeholder: agentPlaceholder}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	if _, err := svc.Fork(t.Context(), "web", sandbox.CopyRequest{Name: "web-2"}); err == nil {
		t.Fatal("fork = nil, want the substrate's refusal")
	}

	if values := ownedValues(t, l, "sandbox2"); len(values) != 0 {
		t.Errorf("a failed fork left %v behind", values)
	}
	if values := ownedValues(t, l, "sandbox1"); values["AGENT_KEY"] != "agent-value-1" {
		t.Errorf("a failed fork took the source's secrets: %v", values)
	}
}

func TestASetOrRemoveRetriedAfterAFailedRecordWriteFinishesTheRecord(t *testing.T) {
	r := &recorder{}
	svc, l, _ := granted(t, r, stopped())

	r.fail = []string{"repo.Update"}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err == nil {
		t.Fatal("a set whose record write failed returned no error")
	}
	if ownedValues(t, l, "sandbox1")["AGENT_KEY"] == "" || slices.Contains(l.repo.sb.SandboxSecrets, "AGENT_KEY") {
		t.Fatalf("the failed set left store %v and record %v, want the value stored and the record without it", ownedValues(t, l, "sandbox1"), l.repo.sb.SandboxSecrets)
	}
	r.fail, r.calls = nil, nil
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("retry the set: %v", err)
	}
	if !slices.Contains(l.repo.sb.SandboxSecrets, "AGENT_KEY") || !slices.Contains(r.calls, "net.Reapply") {
		t.Errorf("the retried set left record %v and calls %v, want the name recorded and the sandbox fronted", l.repo.sb.SandboxSecrets, r.calls)
	}

	r.fail = []string{"repo.Update"}
	if _, err := svc.UngrantSecret(t.Context(), "web", "AGENT_KEY"); err == nil {
		t.Fatal("a remove whose record write failed returned no error")
	}
	if len(ownedValues(t, l, "sandbox1")) != 0 || !slices.Contains(l.repo.sb.SandboxSecrets, "AGENT_KEY") {
		t.Fatalf("the failed remove left store %v and record %v, want the value gone and the record still naming it", ownedValues(t, l, "sandbox1"), l.repo.sb.SandboxSecrets)
	}
	r.fail, r.calls = nil, nil
	if _, err := svc.UngrantSecret(t.Context(), "web", "AGENT_KEY"); err != nil {
		t.Fatalf("retry the remove: %v", err)
	}
	if len(l.repo.sb.SandboxSecrets) != 0 || !slices.Contains(r.calls, "net.Reapply") {
		t.Errorf("the retried remove left record %v and calls %v, want no name and the rules reapplied", l.repo.sb.SandboxSecrets, r.calls)
	}
}

func TestANewPlaceholderOnAStoppedSandboxMovesTheSecretsOwnVariable(t *testing.T) {
	svc, _, b := granted(t, &recorder{}, stopped(), "UNRELATED=keep")
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}

	set, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", sandbox.SandboxSecretRequest{Value: "agent-value-2", Placeholder: "sys_shardph_moved"})
	if err != nil {
		t.Fatalf("a new placeholder with the env left out: %v", err)
	}

	if set.Placeholder != "sys_shardph_moved" || set.Env != "EKSEC_API_KEY" {
		t.Errorf("the set answered %+v, want the new placeholder in the old variable", set)
	}
	if value, _ := guestEnv(t, b, "EKSEC_API_KEY"); value != "sys_shardph_moved" {
		t.Errorf("$EKSEC_API_KEY = %q, want the new placeholder", value)
	}
	if value, _ := guestEnv(t, b, "UNRELATED"); value != "keep" {
		t.Errorf("$UNRELATED = %q, want it untouched", value)
	}
	if n := strings.Count(config(t, b), "EKSEC_API_KEY="); n != 1 {
		t.Errorf("the guest environment holds EKSEC_API_KEY %d times, want once", n)
	}
}

func TestAGrantRemovedWithForceBlocksANewBindingButNotARotation(t *testing.T) {
	svc, l, _ := granted(t, &recorder{}, stopped())
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}
	if _, err := l.secrets.Set("STALE", "host-value-9", []string{"api.example.com"}, "custom_stale_ph"); err != nil {
		t.Fatalf("secrets.Set: %v", err)
	}
	if _, err := svc.GrantSecret(t.Context(), "web", "STALE", sandbox.GrantRequest{NoEnv: true}); err != nil {
		t.Fatalf("GrantSecret: %v", err)
	}
	if err := l.secrets.Remove("STALE", func() error { return nil }); err != nil {
		t.Fatalf("remove the granted secret: %v", err)
	}

	reuse := sandbox.SandboxSecretRequest{Value: "own-value-1", Destinations: []string{"api.example.com"}, Placeholder: "custom_stale_ph", NoEnv: true}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "NEW_KEY", reuse); !isRequestError(err) {
		t.Errorf("a new secret beside a grant removed with --force = %v, want a request error", err)
	}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", sandbox.SandboxSecretRequest{Value: "agent-value-2"}); err != nil {
		t.Errorf("a rotation beside a grant removed with --force = %v, want it through", err)
	}
}

func TestASetWhoseStoreWriteFailsTakesItsVariableBackAndARetryLands(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := filepath.Join(t.TempDir(), "sandbox-secrets")
	owned, err := secret.NewOwned(dir)
	if err != nil {
		t.Fatalf("secret.NewOwned: %v", err)
	}
	svc, _, b := grantedWith(t, &recorder{}, stopped(), []func(*sandbox.Config){func(c *sandbox.Config) { c.Owned = owned }})

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err == nil {
		t.Fatal("a set whose store write failed returned no error")
	}
	if value, held := guestEnv(t, b, "EKSEC_API_KEY"); held {
		t.Fatalf("the failed set left $EKSEC_API_KEY=%q in the guest", value)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("retry the set: %v", err)
	}
	if value, _ := guestEnv(t, b, "EKSEC_API_KEY"); value != agentPlaceholder {
		t.Errorf("$EKSEC_API_KEY = %q after the retry, want the placeholder", value)
	}
}

func TestARemoveWhoseStoreWriteFailsKeepsTheGuestBinding(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := filepath.Join(t.TempDir(), "sandbox-secrets")
	owned, err := secret.NewOwned(dir)
	if err != nil {
		t.Fatalf("secret.NewOwned: %v", err)
	}
	svc, _, b := grantedWith(t, &recorder{}, stopped(), []func(*sandbox.Config){func(c *sandbox.Config) { c.Owned = owned }})
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("SetSandboxSecret: %v", err)
	}

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := svc.UngrantSecret(t.Context(), "web", "AGENT_KEY"); err == nil {
		t.Fatal("a remove whose store write failed returned no error")
	}
	if value, _ := guestEnv(t, b, "EKSEC_API_KEY"); value != agentPlaceholder {
		t.Fatalf("$EKSEC_API_KEY = %q after the failed remove, want the placeholder back", value)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", sandbox.SandboxSecretRequest{Value: "agent-value-2"}); err != nil {
		t.Fatalf("rotate after the failed remove: %v", err)
	}
	if value, _ := guestEnv(t, b, "EKSEC_API_KEY"); value != agentPlaceholder {
		t.Errorf("$EKSEC_API_KEY = %q after the rotation, want the placeholder", value)
	}
}

// syncFailing is an environment whose next SetEnv writes the variable and then fails, as a write that lands and misses its sync.
type syncFailing struct {
	models.Environment
	fail *bool
}

func (e syncFailing) SetEnv(name, value string) error {
	if err := e.Environment.SetEnv(name, value); err != nil {
		return err
	}
	if *e.fail {
		*e.fail = false
		return errors.New("sync the bundle directory: input/output error")
	}

	return nil
}

type syncFailingOpener struct {
	sandbox.Environments
	fail *bool
}

func (o syncFailingOpener) Environment(id string) (models.Environment, error) {
	env, err := o.Environments.Environment(id)
	if err != nil {
		return nil, err
	}

	return syncFailing{Environment: env, fail: o.fail}, nil
}

func TestASetWhoseVariableWriteLandsAndFailsTakesItBackAndARetryLands(t *testing.T) {
	fail := true
	svc, l, b := grantedWith(t, &recorder{}, stopped(), []func(*sandbox.Config){func(c *sandbox.Config) {
		c.Environments = syncFailingOpener{Environments: c.Environments, fail: &fail}
	}})

	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err == nil {
		t.Fatal("a set whose variable write failed returned no error")
	}
	if value, held := guestEnv(t, b, "EKSEC_API_KEY"); held {
		t.Fatalf("the failed set left $EKSEC_API_KEY=%q in the guest", value)
	}
	if values := ownedValues(t, l, "sandbox1"); len(values) != 0 {
		t.Fatalf("the failed set stored %v", values)
	}

	if _, err := svc.SetSandboxSecret(t.Context(), "web", "AGENT_KEY", agentKey("agent-value-1")); err != nil {
		t.Fatalf("retry the set: %v", err)
	}
	if value, _ := guestEnv(t, b, "EKSEC_API_KEY"); value != agentPlaceholder {
		t.Errorf("$EKSEC_API_KEY = %q after the retry, want the placeholder", value)
	}
}

func TestARemoveBeforeTheCreateCompletesIsRefusedAndTheCreateKeepsItsSecrets(t *testing.T) {
	r := &recorder{}
	svc, l := newService(t, r, models.Sandbox{})

	req := alpine()
	req.SandboxSecrets = []sandbox.SandboxSecretSpec{
		{Name: "AGENT_KEY", SandboxSecretRequest: agentKey("agent-value-1")},
		{Name: "VAULT_KEY", SandboxSecretRequest: vaultKey("vault-value-1")},
	}
	sb, err := svc.Prepare(t.Context(), req)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	for _, name := range []string{"AGENT_KEY", "VAULT_KEY"} {
		_, err := svc.UngrantSecret(t.Context(), sb.ID, name)
		var state *sandbox.StateError
		if !errors.As(err, &state) || state.Code != models.CodeSandboxLive {
			t.Fatalf("remove %s on a pending sandbox: %v, want a sandbox_live refusal", name, err)
		}
	}

	if err := svc.Complete(t.Context(), sb.ID, req); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if !slices.Equal(l.repo.sb.SandboxSecrets, []string{"AGENT_KEY", "VAULT_KEY"}) {
		t.Errorf("the record names %v after the create, want both secrets", l.repo.sb.SandboxSecrets)
	}
	if values := ownedValues(t, l, sb.ID); values["AGENT_KEY"] != "agent-value-1" || values["VAULT_KEY"] != "vault-value-1" {
		t.Errorf("the store holds %v, want both values the record names", values)
	}
}
