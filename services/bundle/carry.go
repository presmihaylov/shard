package bundle

import (
	"errors"
	"slices"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/runspec"
)

// carried is spec with what create set explicitly, told from the old image's defaults, resolved over the new image.
func (b Bundle) carried(spec models.RebuildSpec) (models.SandboxSpec, error) {
	old, err := b.readSpec()
	if err != nil {
		return models.SandboxSpec{}, err
	}
	user, err := explicitUser(old.Annotations, spec.From.User)
	if err != nil {
		return models.SandboxSpec{}, err
	}

	next := spec.SandboxSpec
	next.Env = explicitEnv(old, spec.From.Env)
	next.User = user
	next.WorkDir = supervisorFlag(old.Process.Args, "-workdir")
	if next.WorkDir == spec.From.WorkDir {
		next.WorkDir = ""
	}

	return runspec.Resolve(next, spec.To), nil
}

// explicitEnv drops what the old image, the PATH default and the trust plant put there, which the new image brings anew.
func explicitEnv(old *specs.Spec, image []string) []string {
	planted := old.Annotations[trustAnnotation]
	env := slices.DeleteFunc(slices.Clone(old.Process.Env), func(entry string) bool {
		key, value, _ := strings.Cut(entry, "=")
		trust := planted != "" && value == TrustPath && slices.Contains(TrustEnv, key)

		return entry == defaultPath || trust || slices.Contains(image, entry)
	})

	// The plant took SSL_CERT_FILE over, so a bundle create named itself is known only by where the plant read it.
	if planted == "" || slices.Contains(rootPaths, relative(planted)) || envValue(image, "SSL_CERT_FILE") == planted {
		return env
	}

	return append(env, "SSL_CERT_FILE="+planted)
}

// explicitUser is the user create named, empty when the sandbox runs as the old image's own.
func explicitUser(annotations map[string]string, image string) (string, error) {
	ids := annotations[userAnnotation]
	name := annotations[userNameAnnotation]
	if ids == "" || name == image && name != "" {
		return "", nil
	}
	if name != "" {
		return name, nil
	}
	if image == "" {
		return ids, nil
	}

	// A bundle older than the name annotation holds ids alone, so the image's user is known by its ids.
	identity, err := ResolveUser(annotations[rootfsAnnotation], image)
	var unknown *UnknownUserError
	if errors.As(err, &unknown) {
		return ids, nil
	}
	if err != nil {
		return "", err
	}
	if identity.String() == ids {
		return "", nil
	}

	return ids, nil
}
