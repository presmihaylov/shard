//go:build integration

package cli

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// echoURL is a public HTTPS endpoint that answers with the request's headers; SHARD_ITEST_ECHO_URL points a run at another.
var echoURL = cmp.Or(os.Getenv("SHARD_ITEST_ECHO_URL"), "https://postman-echo.com/headers")

// debianImage ships a CA bundle, which a fronted create needs and debian:bookworm lacks.
const debianImage = "buildpack-deps:bookworm-curl"

// systemStoreOnly unsets the trust variables, so curl reads the system store the package tools rebuild.
const systemStoreOnly = "env -u SSL_CERT_FILE -u CURL_CA_BUNDLE -u REQUESTS_CA_BUNDLE -u NODE_EXTRA_CA_CERTS "

// An agent that installs ca-certificates rebuilds the image's CA bundle; the proxy must still be trusted after it, and the secret still swapped.
func TestAPackageRebuildOfTheCABundleKeepsTheSecretSwap(t *testing.T) {
	echo, err := url.Parse(echoURL)
	if err != nil {
		t.Fatalf("parse %s: %v", echoURL, err)
	}

	for _, distro := range []struct{ name, image, rebuild string }{
		{"alpine", testImage, "apk add ca-certificates curl"},
		{"debian", debianImage, "apt-get update -qq && apt-get install -y -qq --reinstall ca-certificates && update-ca-certificates"},
	} {
		t.Run(distro.name, func(t *testing.T) {
			app, out := newCreateApp(t)

			name := "ITEST_TRUST_" + strings.ToUpper(distro.name)
			value := "itest-trust-" + distro.name + "-" + time.Now().Format("150405.000000")
			if err := app.Run(t.Context(), []string{"secret", "set", "--destination", echo.Hostname(), name, value}); err != nil {
				t.Fatalf("secret set: %v", err)
			}
			// Registered first, so it runs after the sandbox that holds the secret is gone.
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := app.Run(ctx, []string{"secret", "remove", name}); err != nil {
					t.Errorf("secret remove: %v", err)
				}
			})

			id := printedID(t, app, out, createArgs("--secret", name, distro.image))
			t.Cleanup(func() { cleanUp(t, app, id) })

			if got, err := runExec(t, app, "exec", id, "--", "/bin/sh", "-c", distro.rebuild); err != nil {
				t.Fatalf("%s: %v\n%s", distro.rebuild, err, got)
			}

			swap := "curl -sS --fail -H \"X-Shard-Token: $" + name + "\" " + echoURL
			for client, command := range map[string]string{"the trust variables": swap, "the system store": systemStoreOnly + swap} {
				got, err := runExec(t, app, "exec", id, "--", "/bin/sh", "-c", command)
				if err != nil {
					t.Fatalf("HTTPS through the proxy, trusting %s, after the rebuild: %v\n%s", client, err, got)
				}
				if !strings.Contains(got, value) {
					t.Errorf("the echo through %s did not carry the swapped secret:\n%s", client, got)
				}
			}
		})
	}
}
