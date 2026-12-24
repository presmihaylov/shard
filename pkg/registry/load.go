package registry

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// ErrBadArchive is a load from a file that is not a docker save tarball this host can run. Match it with errors.Is.
var ErrBadArchive = errors.New("bad image archive")

// loaded is one image of an archive and the tag it lands under.
type loaded struct {
	ref string
	img v1.Image
}

// Load caches the images of the docker save tarball at file under their own tags, or its one image under tag; it checks all, by check too unless nil, before it writes any.
func (s *Store) Load(file, tag string, progress Progress, check func(ref string, layers []v1.Layer) error) ([]Image, error) {
	if progress == nil {
		progress = quiet{}
	}

	images, err := s.readArchive(file, tag)
	if err != nil {
		return nil, err
	}

	if check != nil {
		if err := checkLayers(images, check); err != nil {
			return nil, err
		}
	}

	out := make([]Image, 0, len(images))
	for _, l := range images {
		if err := s.write(l.ref, l.img, progress); err != nil {
			return nil, err
		}

		img, err := s.Get(l.ref)
		if err != nil {
			return nil, err
		}
		out = append(out, img)
	}

	return out, nil
}

// checkLayers runs check once per image, however many tags the archive gives it.
func checkLayers(images []loaded, check func(ref string, layers []v1.Layer) error) error {
	checked := map[v1.Hash]bool{}
	for _, l := range images {
		digest, err := l.img.Digest()
		if err != nil {
			return fmt.Errorf("%w: hash %s: %w", ErrBadArchive, l.ref, err)
		}
		if checked[digest] {
			continue
		}
		checked[digest] = true

		layers, err := l.img.Layers()
		if err != nil {
			return fmt.Errorf("%w: read the layers of %s: %w", ErrBadArchive, l.ref, err)
		}
		if err := check(l.ref, layers); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) readArchive(file, tag string) ([]loaded, error) {
	opener := func() (io.ReadCloser, error) {
		return os.Open(file) //nolint:gosec // G304: the file is the upload the daemon spooled itself
	}

	manifest, err := tarball.LoadManifest(opener)
	if err != nil {
		return nil, fmt.Errorf("%w: read manifest.json, so this is not a docker save tarball: %w", ErrBadArchive, err)
	}
	if len(manifest) == 0 {
		return nil, fmt.Errorf("%w: the archive holds no image", ErrBadArchive)
	}

	var images []loaded
	switch {
	case tag != "":
		images, err = s.tagged(opener, manifest, tag)
	default:
		images, err = s.ownTags(opener, manifest)
	}
	if err != nil {
		return nil, err
	}

	for _, l := range images {
		if err := s.runnable(l); err != nil {
			return nil, err
		}
	}

	return images, nil
}

// tagged names the archive's one image tag, or picks the image already tagged tag out of several.
func (s *Store) tagged(opener tarball.Opener, manifest tarball.Manifest, tag string) ([]loaded, error) {
	parsed, err := name.NewTag(tag)
	if err != nil {
		return nil, fmt.Errorf("%w: %q is not an image tag: %w", ErrBadReference, tag, err)
	}

	pick := &parsed
	if len(manifest) == 1 {
		pick = nil
	}

	img, err := tarball.Image(opener, pick)
	if err != nil {
		return nil, fmt.Errorf("%w: the archive holds %d images and none is tagged %s: %w", ErrBadArchive, len(manifest), tag, err)
	}

	return []loaded{{ref: parsed.Name(), img: img}}, nil
}

func (s *Store) ownTags(opener tarball.Opener, manifest tarball.Manifest) ([]loaded, error) {
	var images []loaded
	for i, desc := range manifest {
		if len(desc.RepoTags) == 0 {
			return nil, fmt.Errorf("%w: image %d of the archive has no tag: pass one with --tag", ErrBadArchive, i+1)
		}

		for _, repoTag := range desc.RepoTags {
			parsed, err := name.NewTag(repoTag)
			if err != nil {
				return nil, fmt.Errorf("%w: the archive tags an image %q: %w", ErrBadArchive, repoTag, err)
			}

			img, err := tarball.Image(opener, &parsed)
			if err != nil {
				return nil, fmt.Errorf("%w: read %s from the archive: %w", ErrBadArchive, repoTag, err)
			}
			images = append(images, loaded{ref: parsed.Name(), img: img})
		}
	}

	return images, nil
}

// runnable refuses an image built for another platform, which would otherwise fail only at exec with a bare ENOEXEC.
func (s *Store) runnable(l loaded) error {
	cfg, err := l.img.ConfigFile()
	if err != nil {
		return fmt.Errorf("%w: read the config of %s: %w", ErrBadArchive, l.ref, err)
	}

	if cfg.OS != s.platform.OS || cfg.Architecture != s.platform.Architecture {
		return fmt.Errorf("%w: %s is built for %s/%s and this host runs %s/%s: build or save it with --platform %s/%s",
			ErrBadArchive, l.ref, cfg.OS, cfg.Architecture, s.platform.OS, s.platform.Architecture, s.platform.OS, s.platform.Architecture)
	}

	return nil
}
