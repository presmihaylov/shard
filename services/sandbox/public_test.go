package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/hostfw"
	"github.com/presmihaylov/shard/pkg/netns"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/secret"
)

// hostCause carries what no public text may: a host path under the root and a pid.
const hostCause = "runsc start: open /var/lib/shard/sandboxes/sb1/config.json: pid 4242: permission denied"

type auditedError struct{}

func (auditedError) Error() string {
	return "the image ref is not valid: read /var/lib/shard/images/index.json"
}

func (auditedError) Public() string { return "the image ref is not valid" }

func TestPublicTextIsTheFirstOptInUnderAWrapper(t *testing.T) {
	err := fmt.Errorf("create sb1 under /var/lib/shard: %w", auditedError{})

	public, ok := sandbox.PublicText(err)
	if !ok || public != "the image ref is not valid" {
		t.Errorf("public text = %q, %v, want the opt-in's own words", public, ok)
	}
}

func TestPublicTextFindsAnOptInJoinedWithARawCause(t *testing.T) {
	err := errors.Join(errors.New(hostCause), fmt.Errorf("pid 4242: %w", auditedError{}))

	public, ok := sandbox.PublicText(err)
	if !ok || public != "the image ref is not valid" {
		t.Errorf("public text = %q, %v, want the opt-in's own words", public, ok)
	}
}

func TestPublicTextOfARawCauseIsAbsent(t *testing.T) {
	if public, ok := sandbox.PublicText(fmt.Errorf("start sb1: %w", errors.New(hostCause))); ok {
		t.Errorf("public text = %q, want none for a cause that does not opt in", public)
	}
}

func TestCauseErrorKeepsTheCauseOutOfItsPublicText(t *testing.T) {
	raw := &sandbox.CauseError{Text: "cannot tell which sandboxes hold the secret", Err: errors.New(hostCause)}
	if got := raw.Public(); got != "cannot tell which sandboxes hold the secret; the daemon log has the cause" {
		t.Errorf("public text = %q, want the refusal and a pointer to the log", got)
	}
	if !strings.Contains(raw.Error(), hostCause) {
		t.Errorf("text = %q, want the whole cause for the log", raw.Error())
	}

	audited := &sandbox.CauseError{Text: "cannot tell which sandboxes hold the secret", Err: fmt.Errorf("wrap: %w", auditedError{})}
	if got := audited.Public(); got != "cannot tell which sandboxes hold the secret: the image ref is not valid" {
		t.Errorf("public text = %q, want the refusal and its cause's public words", got)
	}
}

// oldFailed is a record written before failed_public existed: its only reason is the raw cause.
func oldFailed() models.Sandbox {
	return models.Sandbox{ID: "sb1", State: models.StateFailed, FailedReason: hostCause}
}

func TestPublicReasonOfAnOldRecordIsTheGenericText(t *testing.T) {
	if got := sandbox.PublicReason(oldFailed()); got != sandbox.FailedGeneric {
		t.Errorf("public reason = %q, want the generic text", got)
	}

	current := oldFailed()
	current.FailedPublic = "the image ref is not valid"
	if got := sandbox.PublicReason(current); got != current.FailedPublic {
		t.Errorf("public reason = %q, want the record's public text", got)
	}

	if got := sandbox.PublicReason(models.Sandbox{ID: "sb1", State: models.StateRunning}); got != "" {
		t.Errorf("public reason of a sandbox that never failed = %q, want none", got)
	}
}

func TestFailedGuardOfAnOldRecordAnswersTheGenericText(t *testing.T) {
	err := sandbox.FailedGuard("sb1", oldFailed())

	var refused *sandbox.StateError
	if !errors.As(err, &refused) || refused.Code != models.CodeSandboxFailed {
		t.Fatalf("guard = %v, want a sandbox_failed refusal", err)
	}
	if public := refused.Public(); !strings.Contains(public, sandbox.FailedGeneric) || strings.Contains(public, "/var/lib/shard") || strings.Contains(public, "4242") {
		t.Errorf("public text = %q, want the generic text and no host detail", public)
	}
	if !strings.Contains(refused.Error(), hostCause) {
		t.Errorf("text = %q, want the raw cause for a local route and the log", refused.Error())
	}
}

// startProvider fails every start with err, to put a chosen cause on a failed record.
type startProvider struct {
	models.Provider

	err error
}

func (p *startProvider) Start(context.Context, string) error { return p.err }

func failStart(err error) func(*sandbox.Config) {
	return func(c *sandbox.Config) { c.Provider = &startProvider{Provider: c.Provider, err: err} }
}

const syntheticValue = "sk_live_synthetic_0001"

func redactSynthetic(c *sandbox.Config) {
	c.Redact = func(text string) string { return strings.ReplaceAll(text, syntheticValue, "<secret API_KEY>") }
}

func TestAFailedCreateKeepsTheCauseLocalAndNoSecretValue(t *testing.T) {
	cause := fmt.Errorf("%s: env API_KEY=%s", hostCause, syntheticValue)
	svc, l := newService(t, &recorder{}, models.Sandbox{}, failStart(cause), redactSynthetic)

	if _, err := svc.Create(t.Context(), alpine()); err == nil {
		t.Fatal("a failed start returned no error")
	}

	sb := l.repo.sb
	if sb.State != models.StateFailed || sb.FailedPublic != sandbox.FailedGeneric {
		t.Fatalf("the record is %s with public reason %q, want failed with the generic text", sb.State, sb.FailedPublic)
	}
	if !strings.Contains(sb.FailedReason, "/var/lib/shard") || !strings.Contains(sb.FailedReason, "<secret API_KEY>") {
		t.Errorf("failed_reason = %q, want the raw cause with the secret's name", sb.FailedReason)
	}
	if strings.Contains(sb.FailedReason, syntheticValue) || strings.Contains(sb.FailedPublic, syntheticValue) {
		t.Errorf("the record holds the secret value: %q, %q", sb.FailedReason, sb.FailedPublic)
	}
}

func TestAFailedCreateHidesTheValuesItBroughtAfterItsFileIsGone(t *testing.T) {
	const hostValue = "sk_live_synthetic_0004"
	cases := map[string]struct {
		owned  string
		cause  error
		hidden string
		want   string
		public string
	}{
		"in the cause": {
			owned: syntheticValue, hidden: syntheticValue, want: "<secret AGENT_KEY>", public: (&sandbox.SubstrateTimeoutError{ID: "sb1", Op: "start", Budget: time.Second}).Public(),
			cause: fmt.Errorf("%s: env EKSEC_API_KEY=%s: %w", hostCause, syntheticValue, &sandbox.SubstrateTimeoutError{ID: "sb1", Op: "start", Budget: time.Second}),
		},
		"in the public text": {
			owned: syntheticValue, hidden: syntheticValue, want: "<secret AGENT_KEY>", public: `resolve the user "<secret AGENT_KEY>": no such entry in the image`,
			cause: fmt.Errorf("build the bundle: %w", &bundle.UnknownUserError{Err: fmt.Errorf("resolve the user %q: no such entry in the image", syntheticValue)}),
		},
		"a host value the owned one starts": {
			owned: "sk_live", hidden: "_synthetic_0004", want: "<secret HOST_KEY>", public: sandbox.FailedGeneric,
			cause: fmt.Errorf("%s: env HOST_KEY=%s", hostCause, hostValue),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var l layers
			svc, l := newService(t, &recorder{}, models.Sandbox{}, failStart(tc.cause), func(c *sandbox.Config) {
				c.Redact = func(text string) string {
					hosts, err := l.secrets.Values()
					if err != nil {
						return "withheld"
					}
					owned, err := l.owned.Values()
					if err != nil {
						return "withheld"
					}

					return secret.RedactAll(text, append(hosts, owned...))
				}
			})
			if _, err := l.secrets.Set("HOST_KEY", hostValue, []string{"api.example.com"}, ""); err != nil {
				t.Fatal(err)
			}

			req := alpine()
			req.SandboxSecrets = []sandbox.SandboxSecretSpec{{Name: "AGENT_KEY", SandboxSecretRequest: agentKey(tc.owned)}}
			_, err := svc.Create(t.Context(), req)
			if err == nil {
				t.Fatal("a failed start returned no error")
			}

			if strings.Contains(err.Error(), tc.hidden) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error the daemon logs is %q, want %s and no %q", err, tc.want, tc.hidden)
			}
			if !errors.Is(err, tc.cause) {
				t.Errorf("the error %q lost its cause", err)
			}
			sb := l.repo.sb
			if strings.Contains(sb.FailedReason, tc.hidden) || !strings.Contains(sb.FailedReason, tc.want) {
				t.Errorf("failed_reason = %q, want %s and no %q", sb.FailedReason, tc.want, tc.hidden)
			}
			if sb.FailedPublic != tc.public {
				t.Errorf("failed_public = %q, want %q", sb.FailedPublic, tc.public)
			}
			values, err := l.owned.Values()
			if err != nil {
				t.Fatal(err)
			}
			if len(values) != 0 {
				t.Errorf("the failed create left %d values in the store", len(values))
			}
		})
	}
}

func TestAFailedCreateAnswersTheCausesPublicText(t *testing.T) {
	timeout := &sandbox.SubstrateTimeoutError{ID: "sb1", Op: "start", Budget: time.Second}
	svc, l := newService(t, &recorder{}, models.Sandbox{}, failStart(fmt.Errorf("start under /var/lib/shard pid 4242: %w", timeout)))

	if _, err := svc.Create(t.Context(), alpine()); err == nil {
		t.Fatal("a failed start returned no error")
	}

	if got := l.repo.sb.FailedPublic; got != timeout.Public() {
		t.Errorf("failed_public = %q, want the timeout's public text %q", got, timeout.Public())
	}
}

// createProvider fails every create with err, the way a substrate refuses a user the image does not list.
type createProvider struct {
	models.Provider

	err error
}

func (p *createProvider) Create(context.Context, models.SandboxSpec) error { return p.err }

func TestACreateRefusesAUserTheImageDoesNotList(t *testing.T) {
	unknown := &bundle.UnknownUserError{Err: errors.New(`resolve the user "nobody2": no such entry in the image`)}
	cause := fmt.Errorf("build the bundle of sandbox1 under /var/lib/shard/sandboxes/sandbox1: %w", unknown)
	svc, l := newService(t, &recorder{}, models.Sandbox{}, func(c *sandbox.Config) {
		c.Provider = &createProvider{Provider: c.Provider, err: cause}
	})

	_, err := svc.Create(t.Context(), alpine())

	refused, ok := errors.AsType[*sandbox.RequestError](err)
	if !ok || refused.Public() != unknown.Error() {
		t.Fatalf("create = %v, want a request error that names only the user", err)
	}
	if sb := l.repo.sb; sb.State != models.StateFailed || sb.FailedPublic != unknown.Error() {
		t.Errorf("the record is %s with public reason %q, want failed with the user named", sb.State, sb.FailedPublic)
	}
}

// SHARD-766: a fronted create on an image with no CA bundle names the image and the fix, never the rootfs path.
func TestACreateRefusesAnImageWithNoCABundle(t *testing.T) {
	cause := fmt.Errorf("sandbox sandbox1: the image rootfs /var/lib/shard/rootfs/sha256-0a1b has %w to add the proxy CA to", bundle.ErrNoCABundle)
	svc, l := newService(t, &recorder{}, models.Sandbox{}, func(c *sandbox.Config) {
		c.Provider = &createProvider{Provider: c.Provider, err: cause}
	})

	_, err := svc.Create(t.Context(), alpine())

	if public, ok := sandbox.PublicText(err); !ok || public != noRootsText {
		t.Fatalf("create = %v, want the public text %q", err, noRootsText)
	}
	if sb := l.repo.sb; sb.State != models.StateFailed || sb.FailedPublic != noRootsText || !strings.Contains(sb.FailedReason, "/var/lib/shard/rootfs") {
		t.Errorf("the record is %s with public reason %q and reason %q, want failed with the image named and the path kept for the daemon", sb.State, sb.FailedPublic, sb.FailedReason)
	}
}

// A network the host refused names the binary and its reason, and a full pool names the verbs that free an address.
func TestAFailedNetworkSetUpNamesItsCause(t *testing.T) {
	cases := map[string]struct {
		cause error
		want  string
	}{
		"a host binary": {
			cause: &netns.CommandError{Command: "nft -f -", Stderr: "/dev/stdin:3:1-20: Error: Could not process rule: No such file or directory", Err: errors.New("exit status 1")},
			want:  "set up the sandbox network on the host: nft failed: No such file or directory",
		},
		"a host binary with an unknown reason": {
			cause: &netns.CommandError{Command: "ip netns add synthetic", Stderr: `Cannot open "/var/run/netns/synthetic": Read-only file system`, Err: errors.New("exit status 1")},
			want:  "set up the sandbox network on the host: ip failed; the daemon log has the cause",
		},
		"a foreign firewalld zone": {
			cause: fmt.Errorf("open the host firewall for shard0: %w", &hostfw.ForeignError{Kind: "zone", Name: "shard", Marker: network.FirewallMarker}),
			want:  `set up the sandbox network on the host: firewalld has a zone shard without the description "managed-by-shard", so it is the host's own: rename it, or remove it if nothing uses it`,
		},
		"a full pool": {
			cause: fmt.Errorf("%w in 10.87.0.0/16", network.ErrNoFreeAddress),
			want:  "no free address left: every sandbox holds one until it is removed, run shard list --all and remove the ones you no longer need",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			svc, l := newService(t, &recorder{}, models.Sandbox{})
			l.net.allocateErr = c.cause

			if _, err := svc.Create(t.Context(), alpine()); err == nil {
				t.Fatal("a failed network set up returned no error")
			}
			if got := l.repo.sb.FailedPublic; got != c.want {
				t.Errorf("the public reason is %q, want %q", got, c.want)
			}
		})
	}
}
