package client_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/client"
)

func TestLoadImageStreamsTheArchiveWithItsTag(t *testing.T) {
	var asked, body string
	c := serve(t, shortRoot(t), func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.RequestURI()
		read, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the load: %v", err)
		}
		body = string(read)
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"images":[{"reference":"index.docker.io/library/app:v1","digest":"sha256:beef"}]}`); err != nil {
			t.Errorf("answer the load: %v", err)
		}
	})

	images, err := c.LoadImage(t.Context(), strings.NewReader("a tar"), "app:v1")
	if err != nil {
		t.Fatalf("LoadImage: %v", err)
	}
	if want := "POST /v0/images/load?tag=app%3Av1"; asked != want || body != "a tar" {
		t.Errorf("the client asked %s with %q, want %s with the tar", asked, body, want)
	}
	if len(images) != 1 || images[0].Reference != "index.docker.io/library/app:v1" {
		t.Errorf("LoadImage answered %+v, want the one image the daemon named", images)
	}
}

func TestLoadImageKeepsTheDaemonsRefusal(t *testing.T) {
	c := serve(t, shortRoot(t), answer(http.StatusBadRequest, `{"error":{"code":"invalid_request","message":"bad image archive: app:v1 is built for linux/amd64"}}`))

	_, err := c.LoadImage(t.Context(), strings.NewReader("a tar"), "")
	var refused *client.APIError
	if !errors.As(err, &refused) || refused.Code != models.CodeInvalidRequest || !strings.Contains(err.Error(), "linux/amd64") {
		t.Fatalf("LoadImage gave %v, want the daemon's invalid_request naming the platform", err)
	}
}
