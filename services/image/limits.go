package image

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/pkg/size"
)

const gib = 1024 * size.MiB

// maxPath is the kernel's PATH_MAX: a longer name or link target fails the unpack anyway, so no flag raises it.
const maxPath = 4096

// pathRoom is the average name and link target each allowed file gets, since containerd keeps every path of a layer in memory.
const pathRoom = 256

// Limits caps one pull, so an image from a registry anyone can push to cannot fill the host's disk or the daemon's memory.
type Limits struct {
	// Manifest caps one manifest or index in bytes.
	Manifest int64
	// Config caps the image config in bytes.
	Config int64
	// Download caps the config and the compressed layers together, in bytes.
	Download int64
	// Unpacked caps the bytes every layer writes together, counted before a later layer deletes or replaces a file.
	Unpacked int64
	// File caps the bytes of any one file.
	File int64
	// Files caps the entries of every layer together: files, directories, links and whiteouts.
	Files int64
}

// DefaultLimits is what a pull is capped at unless a shard daemon flag raises a cap.
func DefaultLimits() Limits {
	return Limits{
		// distribution, the reference registry, refuses to store a larger manifest.
		Manifest: 4 * size.MiB,
		Config:   8 * size.MiB,
		Download: 16 * gib,
		Unpacked: 32 * gib,
		File:     8 * gib,
		// containerd holds every path a layer applies in memory, so this also bounds the daemon's heap.
		Files: 1_000_000,
	}
}

// or is l with every zero field taken from fallback.
func (l Limits) or(fallback Limits) Limits {
	pick := func(set, otherwise int64) int64 {
		if set > 0 {
			return set
		}

		return otherwise
	}

	return Limits{
		Manifest: pick(l.Manifest, fallback.Manifest),
		Config:   pick(l.Config, fallback.Config),
		Download: pick(l.Download, fallback.Download),
		Unpacked: pick(l.Unpacked, fallback.Unpacked),
		File:     pick(l.File, fallback.File),
		Files:    pick(l.Files, fallback.Files),
	}
}

// registry is the part of the caps the store applies before the unpack starts.
func (l Limits) registry() registry.Limits {
	return registry.Limits{Manifest: l.Manifest, Config: l.Config, Download: l.Download}
}

// budget counts what one image's layers write, so a cap holds over the whole image and not each layer on its own.
type budget struct {
	limits Limits
	ref    string
	bytes  int64
	files  int64
	paths  int64
}

// admit counts one tar entry before containerd writes it, and stops the unpack at the first entry over a cap.
func (b *budget) admit(hdr *tar.Header) (bool, error) {
	if len(hdr.Name) > maxPath || len(hdr.Linkname) > maxPath {
		return false, &registry.LimitError{What: "a path in " + b.ref, Limit: maxPath}
	}

	b.files++
	if b.files > b.limits.Files {
		return false, &registry.LimitError{What: "the file count of " + b.ref, Limit: b.limits.Files, Count: true, Flag: "--image-max-file-count"}
	}
	b.paths += int64(len(hdr.Name) + len(hdr.Linkname))
	if room := min(b.limits.Files, math.MaxInt64/pathRoom) * pathRoom; b.paths > room {
		return false, &registry.LimitError{What: "the length of every path in " + b.ref, Limit: room, Flag: "--image-max-file-count"}
	}

	// Only a regular file writes data; the reader already turned the legacy type into TypeReg.
	if hdr.Typeflag != tar.TypeReg {
		return true, nil
	}
	if hdr.Size > b.limits.File {
		return false, &registry.LimitError{What: fmt.Sprintf("the file %q in %s", hdr.Name, b.ref), Size: hdr.Size, Limit: b.limits.File, Flag: "--image-max-file-size"}
	}
	if hdr.Size > b.limits.Unpacked-b.bytes {
		return false, &registry.LimitError{What: "the unpacked size of " + b.ref, Limit: b.limits.Unpacked, Flag: "--image-max-unpacked-size"}
	}
	b.bytes += hdr.Size

	return true, nil
}

// withinLimits reads every layer of ref through the caps and writes nothing, so a load the unpack would stop never replaces a tag.
func (s *Service) withinLimits(ref string, layers []v1.Layer) error {
	spent := &budget{limits: s.limits, ref: ref}
	for i, layer := range layers {
		if err := countLayer(layer, spent); err != nil {
			return fmt.Errorf("check layer %d of %s: %w", i, ref, err)
		}
	}

	return nil
}

// countLayer hands each entry to spent the way containerd's filter would, with the name cleaned first.
func countLayer(layer v1.Layer, spent *budget) (err error) {
	rc, err := layer.Uncompressed()
	if err != nil {
		return fmt.Errorf("open the layer: %w", err)
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close the layer: %w", cerr)
		}
	}()

	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the layer: %w", err)
		}

		hdr.Name = filepath.Clean(hdr.Name)
		if _, err := spent.admit(hdr); err != nil {
			return err
		}
	}
}
