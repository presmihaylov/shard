package image_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ggcr "github.com/google/go-containerregistry/pkg/registry"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/presmihaylov/shard/pkg/registry"
	"github.com/presmihaylov/shard/services/image"
)

func TestPullStopsAtACapOverEveryLayerAndLeavesNothing(t *testing.T) {
	// Each layer alone is under every cap, so only a count over the whole image stops the pull.
	layers := []map[string]string{{"etc/a": "123456", "etc/b": "1"}, {"etc/c": "12345"}}

	for _, tc := range []struct {
		name      string
		over, fit image.Limits
		flag      string
	}{
		{"the unpacked size", image.Limits{Unpacked: 11}, image.Limits{Unpacked: 12}, "--image-max-unpacked-size"},
		{"the file count", image.Limits{Files: 2}, image.Limits{Files: 3}, "--image-max-file-count"},
		{"the file size", image.Limits{File: 5}, image.Limits{File: 6}, "--image-max-file-size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, ref := servedImage(t, "app:1.0", layers...)

			root := t.TempDir()
			_, err := newServiceAt(t, root, server, image.WithLimits(tc.over)).Pull(t.Context(), ref)
			limit, ok := errors.AsType[*registry.LimitError](err)
			if !ok || limit.Flag != tc.flag || !strings.Contains(limit.Public(), tc.flag) {
				t.Fatalf("got %v, want a LimitError that names %s", err, tc.flag)
			}
			assertLeftNothing(t, root, server)

			img, err := newServiceAt(t, t.TempDir(), server, image.WithLimits(tc.fit)).Pull(t.Context(), ref)
			if err != nil {
				t.Fatalf("Pull at the cap: %v", err)
			}
			if _, err := os.Stat(filepath.Join(img.RootFS, "etc/c")); err != nil {
				t.Errorf("the image at the cap did not unpack: %v", err)
			}
		})
	}
}

func TestPullStopsAPathLongerThanPathMax(t *testing.T) {
	long := strings.Repeat("d/", 2048) + "f"

	for _, tc := range []struct {
		name   string
		header tar.Header
	}{
		{"a name", tar.Header{Name: long, Mode: 0o644, Typeflag: tar.TypeReg}},
		{"a link target", tar.Header{Name: "etc/link", Linkname: long, Mode: 0o777, Typeflag: tar.TypeSymlink}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(ggcr.New())
			t.Cleanup(server.Close)
			ref := pushHeaders(t, server, tc.header)

			root := t.TempDir()
			_, err := newServiceAt(t, root, server).Pull(t.Context(), ref)
			limit, ok := errors.AsType[*registry.LimitError](err)
			if !ok || limit.Limit != 4096 || limit.Flag != "" {
				t.Fatalf("got %v, want a LimitError at the 4096 byte path cap", err)
			}
			assertLeftNothing(t, root, server)
		})
	}
}

func TestPullStopsAtTheLengthOfEveryPathTogether(t *testing.T) {
	// Each path is far under PATH_MAX, and two files fit a file count of 2; only their length together goes over 2 x 256 bytes.
	long := strings.Repeat("d/", 150)
	server := httptest.NewServer(ggcr.New())
	t.Cleanup(server.Close)
	ref := pushHeaders(t, server,
		tar.Header{Name: long + "a", Mode: 0o644, Typeflag: tar.TypeReg},
		tar.Header{Name: long + "b", Mode: 0o644, Typeflag: tar.TypeReg},
	)

	root := t.TempDir()
	_, err := newServiceAt(t, root, server, image.WithLimits(image.Limits{Files: 2})).Pull(t.Context(), ref)
	limit, ok := errors.AsType[*registry.LimitError](err)
	if !ok || limit.Flag != "--image-max-file-count" || limit.Limit != 512 {
		t.Fatalf("got %v, want a LimitError at 512 bytes of paths", err)
	}
	assertLeftNothing(t, root, server)

	if _, err := newServiceAt(t, t.TempDir(), server, image.WithLimits(image.Limits{Files: 3})).Pull(t.Context(), ref); err != nil {
		t.Fatalf("Pull with room for 768 bytes of paths: %v", err)
	}
}

func TestOnlyARegularFileCountsTowardTheBytes(t *testing.T) {
	server := httptest.NewServer(ggcr.New())
	t.Cleanup(server.Close)
	// A hard link may carry its target's size in its header, and writes none of those bytes.
	ref := pushHeaders(t, server,
		tar.Header{Name: "etc/", Mode: 0o755, Typeflag: tar.TypeDir},
		tar.Header{Name: "etc/hostname", Mode: 0o644, Typeflag: tar.TypeReg},
		tar.Header{Name: "etc/alias", Linkname: "etc/hostname", Size: 100, Mode: 0o644, Typeflag: tar.TypeLink},
		tar.Header{Name: "etc/link", Linkname: "hostname", Mode: 0o777, Typeflag: tar.TypeSymlink},
	)

	if _, err := newServiceAt(t, t.TempDir(), server, image.WithLimits(image.Limits{Unpacked: 1, File: 1})).Pull(t.Context(), ref); err != nil {
		t.Fatalf("Pull of an image with no file data: %v", err)
	}
}

// pushHeaders pushes one layer of bare entries, the shapes a map of file contents cannot write.
func pushHeaders(t *testing.T, server *httptest.Server, headers ...tar.Header) string {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, header := range headers {
		if err := tw.WriteHeader(&header); err != nil {
			t.Fatalf("write the tar header for %s: %v", header.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close the tar: %v", err)
	}

	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	})
	if err != nil {
		t.Fatalf("build the layer: %v", err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatalf("append the layer: %v", err)
	}

	ref, err := name.ParseReference(hostOf(t, server) + "/shard/app:1.0")
	if err != nil {
		t.Fatalf("parse the reference: %v", err)
	}
	if err := remote.Write(ref, img, remote.WithTransport(server.Client().Transport)); err != nil {
		t.Fatalf("push %s: %v", ref, err)
	}

	return ref.Name()
}

// assertLeftNothing proves a pull stopped at a cap left no tree, no staging tree, no index entry and no blob under root.
func assertLeftNothing(t *testing.T, root string, server *httptest.Server) {
	t.Helper()

	for _, dir := range []string{"rootfs", filepath.Join("layout", "blobs", "sha256")} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read %s: %v", dir, err)
		}
		if len(entries) != 0 {
			t.Errorf("a stopped pull left %d entries in %s", len(entries), dir)
		}
	}

	images, err := newServiceAt(t, root, server).List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(images) != 0 {
		t.Errorf("the store holds %v after a stopped pull", images)
	}
}
