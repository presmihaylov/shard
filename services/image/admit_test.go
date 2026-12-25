package image_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/services/image"
)

func TestAdmitKeepsARemoteCreateToTheAllowedRegistries(t *testing.T) {
	svc, err := image.New(t.TempDir(), image.WithAllowedRegistries("index.docker.io", "GHCR.io"))
	if err != nil {
		t.Fatal(err)
	}
	remote := registry.WithGuard(t.Context())

	// Docker Hub's aliases are one registry, so naming one allows all three.
	for _, ref := range []string{"alpine:3.20", "docker.io/library/alpine:3.20", "registry-1.docker.io/library/alpine:3.20", "ghcr.io/org/app:1"} {
		if err := svc.Admit(remote, ref); err != nil {
			t.Errorf("Admit(%s) = %v, want it allowed", ref, err)
		}
	}

	err = svc.Admit(remote, "registry.internal:5000/app:1")
	refused, ok := errors.AsType[*image.RegistryNotAllowedError](err)
	if !ok || refused.Registry != "registry.internal:5000" || !strings.Contains(refused.Public(), "--allowed-registry registry.internal:5000") {
		t.Errorf("Admit of an unlisted registry = %v, want a refusal that names the opt-in", err)
	}

	// The socket is the operator, who pulls from anywhere.
	if err := svc.Admit(t.Context(), "registry.internal:5000/app:1"); err != nil {
		t.Errorf("an unguarded Admit = %v, want it allowed", err)
	}
}

func TestAdmitWithNoAllowListLetsARemoteCreateNameAnyRegistry(t *testing.T) {
	svc, err := image.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.Admit(registry.WithGuard(t.Context()), "registry.internal:5000/app:1"); err != nil {
		t.Errorf("Admit = %v, want every registry allowed", err)
	}
}
