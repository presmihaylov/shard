package registry

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"path"
	"strconv"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/presmihaylov/shard/pkg/size"
)

// Limits caps what one pull makes the daemon read and write; a zero field leaves that cap off.
type Limits struct {
	// Manifest caps one manifest or index as the registry sends it, so the daemon never holds more of it.
	Manifest int64
	// Config caps the image config as the manifest declares it.
	Config int64
	// Download caps the config and the compressed layers together, as the manifest declares them.
	Download int64
}

// WithLimits caps every pull of the store.
func WithLimits(l Limits) Option {
	return func(s *Store) { s.limits = l }
}

// LimitError is a pull stopped at one of the daemon's image caps. It names no host path, so its text is public.
type LimitError struct {
	// What is the part of the image over the cap, as a sentence names it.
	What string
	// Size is what that part declares, zero when the read stopped at the cap before it knew.
	Size  int64
	Limit int64
	// Count says Size and Limit count entries, not bytes.
	Count bool
	// Flag is the shard daemon flag that raises the cap, empty when none can.
	Flag string
}

func (e *LimitError) Error() string {
	what := e.What
	if e.Size > 0 {
		what += " (" + e.amount(e.Size) + ")"
	}

	text := fmt.Sprintf("%s is over the %s cap", what, e.amount(e.Limit))
	if e.Flag == "" {
		return text
	}

	return text + "; start shard daemon with a larger " + e.Flag + " to pull it"
}

func (e *LimitError) Public() string { return e.Error() }

// amount writes a byte count the way the flag takes it when it is whole MiB, so the cap in the text is what to type.
func (e *LimitError) amount(n int64) string {
	if e.Count {
		return strconv.FormatInt(n, 10)
	}
	if n >= size.MiB && n%size.MiB == 0 {
		return size.Show(n / size.MiB)
	}

	return strconv.FormatInt(n, 10) + " bytes"
}

// checkDeclared refuses an image whose manifest declares more than the caps, before a byte of its config or layers moves.
func (l Limits) checkDeclared(ref string, img v1.Image) error {
	manifest, err := img.Manifest()
	if err != nil {
		return &FetchError{Ref: ref, Err: err}
	}

	var total int64
	for _, blob := range append([]v1.Descriptor{manifest.Config}, manifest.Layers...) {
		// ggcr reads a blob up to the size the manifest declares, and without any bound when that size is negative.
		if blob.Size < 0 {
			return fmt.Errorf("the manifest of %s declares the blob %s with a negative size", ref, blob.Digest)
		}
		total = min(total, math.MaxInt64-blob.Size) + blob.Size
	}

	if l.Config > 0 && manifest.Config.Size > l.Config {
		return &LimitError{What: "the config of " + ref, Size: manifest.Config.Size, Limit: l.Config, Flag: "--image-max-config-size"}
	}
	if l.Download > 0 && total > l.Download {
		return &LimitError{What: "the download of " + ref, Size: total, Limit: l.Download, Flag: "--image-max-download-size"}
	}

	return nil
}

// manifestCap stops the read of a manifest or an index at the cap, under ggcr's own 100 MiB.
type manifestCap struct {
	next  http.RoundTripper
	limit int64
}

func (t manifestCap) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || !isManifest(firstRequest(req).URL.Path) {
		return resp, err //nolint:wrapcheck // a RoundTripper returns the transport's error as it is
	}

	resp.Body = &cappedBody{ReadCloser: resp.Body, left: t.limit, limit: t.limit}

	return resp, nil
}

// firstRequest is the request a redirect chain started from, so a manifest sent on to a CDN URL stays capped.
func firstRequest(req *http.Request) *http.Request {
	for req.Response != nil && req.Response.Request != nil {
		req = req.Response.Request
	}

	return req
}

// isManifest matches /v2/<name>/manifests/<reference>, and never a blob of a repository with manifests in its name.
func isManifest(p string) bool {
	return strings.HasPrefix(p, "/v2/") && path.Base(path.Dir(p)) == "manifests"
}

// cappedBody hands over at most limit bytes, and fails the read that would go past them.
type cappedBody struct {
	io.ReadCloser
	left  int64
	limit int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}

	n, err := b.ReadCloser.Read(p)
	if int64(n) > b.left {
		return 0, &LimitError{What: "a manifest", Limit: b.limit, Flag: "--image-max-manifest-size"}
	}
	b.left -= int64(n)

	return n, err //nolint:wrapcheck // a body returns the transport's error as it is, EOF above all
}
