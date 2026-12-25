package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sandboxstate"
)

// refusingProvider fails every create with err, which a test sets to what the bundle meets after the pull.
type refusingProvider struct {
	models.Provider

	err error
}

func (refusingProvider) Name() string                                       { return "gvisor" }
func (refusingProvider) CheckResources(models.Resources) error              { return nil }
func (refusingProvider) Capabilities() models.Capabilities                  { return models.Capabilities{} }
func (p refusingProvider) Create(context.Context, models.SandboxSpec) error { return p.err }
func (refusingProvider) Remove(context.Context, string) error               { return nil }

// pulledImages answers every pull at once with one event, so the create reaches the substrate with no registry and a streamed one writes a line.
type pulledImages struct{}

func (pulledImages) Pull(ctx context.Context, ref string) (image.Image, error) {
	image.ProgressFrom(ctx).Add(image.Event{Status: image.StatusCached, Reference: ref})

	return image.Image{RootFS: "/rootfs"}, nil
}

func (pulledImages) Lookup(string) (image.Image, bool, error) { return image.Image{}, false, nil }

// hostlessNetwork hands out and frees an address without touching the host.
type hostlessNetwork struct{}

func (hostlessNetwork) Allocate(context.Context, string) (models.NetworkSpec, error) {
	return models.NetworkSpec{}, nil
}

func (hostlessNetwork) Release(context.Context, string) error { return nil }
func (hostlessNetwork) Reapply(context.Context, string) error { return nil }
func (hostlessNetwork) ReapplyAll(context.Context) error      { return nil }

// An uncached image goes to the background, where the user is read only after the pull: a waited create still answers the refusal.
func TestAWaitedCreateOffAnUncachedImageRefusesAnUnknownUser(t *testing.T) {
	root := t.TempDir()
	repo, err := sandboxstate.New(root)
	if err != nil {
		t.Fatal(err)
	}
	images, err := image.New(filepath.Join(root, "images"))
	if err != nil {
		t.Fatal(err)
	}

	unknown := &bundle.UnknownUserError{Err: errors.New(`resolve the user "nobody2": no such entry in the image`)}
	d := &deps{cfg: Config{Root: root}, repoSvc: repo, imageSvc: images}
	l := &lifecycle{deps: d, base: t.Context(), svc: sandbox.New(sandbox.Config{
		Repo:     repo,
		Images:   pulledImages{},
		Network:  hostlessNetwork{},
		Provider: refusingProvider{err: fmt.Errorf("build the bundle under %s: %w", root, unknown)},
	})}
	t.Cleanup(l.wait)
	req := sandbox.CreateRequest{Image: "alpine:3.20", User: "nobody2"}

	_, err = l.CreateAndWait(t.Context(), req)
	refused, ok := errors.AsType[*sandbox.RequestError](err)
	if !ok || refused.Public() != unknown.Error() {
		t.Fatalf("the waited create answered %v, want the request refused with %q", err, unknown.Error())
	}

	sb, err := l.Create(t.Context(), req)
	if err != nil || sb.State != models.StatePending {
		t.Fatalf("the plain create answered %+v, %v, want the pending record", sb, err)
	}
	l.wait()

	failed, err := repo.Get(sb.ID)
	if err != nil || failed.State != models.StateFailed || failed.FailedPublic != unknown.Error() {
		t.Errorf("the record is %+v, %v, want failed with the user named", failed, err)
	}
}

// guardSeen tells each pull behind a create whether it ran guarded.
type guardSeen struct {
	pulledImages

	guarded chan bool
}

func (g guardSeen) Pull(ctx context.Context, ref string) (image.Image, error) {
	g.guarded <- registry.Guarded(ctx)

	return g.pulledImages.Pull(ctx, ref)
}

// allowListed builds a lifecycle whose daemon allows only docker.io to remote creates, and whose pulls report their guard.
func allowListed(t *testing.T) (*lifecycle, *sandboxstate.Repository, chan bool) {
	t.Helper()

	root := t.TempDir()
	repo, err := sandboxstate.New(root)
	if err != nil {
		t.Fatal(err)
	}
	images, err := image.New(filepath.Join(root, "images"), image.WithAllowedRegistries("docker.io"))
	if err != nil {
		t.Fatal(err)
	}

	pulls := make(chan bool, 1)
	d := &deps{cfg: Config{Root: root}, repoSvc: repo, imageSvc: images}
	l := &lifecycle{deps: d, base: t.Context(), svc: sandbox.New(sandbox.Config{
		Repo:     repo,
		Images:   guardSeen{guarded: pulls},
		Network:  hostlessNetwork{},
		Provider: refusingProvider{err: errors.New("no substrate in a unit test")},
	})}
	t.Cleanup(l.wait)

	return l, repo, pulls
}

func TestARemoteCreateOffARegistryOutsideTheAllowListIsRefusedAndLeavesNoRecord(t *testing.T) {
	l, repo, _ := allowListed(t)

	_, err := l.Create(registry.WithGuard(t.Context()), sandbox.CreateRequest{Image: "ghcr.io/org/app:1"})
	if _, refused := errors.AsType[*image.RegistryNotAllowedError](err); !refused {
		t.Fatalf("the remote create answered %v, want the registry refused", err)
	}

	records, err := repo.List()
	if err != nil || len(records) != 0 {
		t.Errorf("the refused create left %v, %v, want no record", records, err)
	}
}

func TestALocalCreateIgnoresTheAllowList(t *testing.T) {
	l, _, pulls := allowListed(t)

	sb, err := l.Create(t.Context(), sandbox.CreateRequest{Image: "ghcr.io/org/app:1"})
	if err != nil || sb.State != models.StatePending {
		t.Fatalf("the local create answered %+v, %v, want the pending record", sb, err)
	}
	l.wait()

	if <-pulls {
		t.Error("the local create's pull ran guarded")
	}
}

// The pull runs after the request has answered, so the guard must ride the daemon's own context to reach it.
func TestARemoteCreateCarriesTheGuardToTheBackgroundPull(t *testing.T) {
	l, _, pulls := allowListed(t)

	sb, err := l.Create(registry.WithGuard(t.Context()), sandbox.CreateRequest{Image: "alpine:3.20"})
	if err != nil || sb.State != models.StatePending {
		t.Fatalf("the remote create answered %+v, %v, want the pending record", sb, err)
	}
	l.wait()

	if !<-pulls {
		t.Error("the remote create's pull ran unguarded")
	}
}
