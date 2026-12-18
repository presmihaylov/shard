//go:build integration

package cli

import (
	"bytes"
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
	for _, distro := range []struct{ name, image, rebuild string }{
		{"alpine", testImage, "apk add ca-certificates curl"},
		{"debian", debianImage, "apt-get update -qq && apt-get install -y -qq --reinstall ca-certificates && update-ca-certificates"},
	} {
		t.Run(distro.name, func(t *testing.T) {
			app, out := newCreateApp(t)
			name := "ITEST_TRUST_" + strings.ToUpper(distro.name)
			value := echoSecret(t, app, out, name)

			id := printedID(t, app, out, createArgs("--secret", name, distro.image))
			t.Cleanup(func() { cleanUp(t, app, id) })

			if got, err := runExec(t, app, "exec", id, "--", "/bin/sh", "-c", distro.rebuild); err != nil {
				t.Fatalf("%s: %v\n%s", distro.rebuild, err, got)
			}

			swap := "curl -sS --fail -H \"X-Shard-Token: $" + name + "\" " + echoURL
			assertSecretSwap(t, app, id, "the trust variables", swap, value)
			assertSecretSwap(t, app, id, "the system store", systemStoreOnly+swap, value)
		})
	}
}

// echoSecret stores name for the echo's host and answers its value; it removes it once the test's sandboxes are gone, and leaves out empty.
func echoSecret(t *testing.T, app App, out *bytes.Buffer, name string) string {
	t.Helper()

	echo, err := url.Parse(echoURL)
	if err != nil {
		t.Fatalf("parse %s: %v", echoURL, err)
	}
	value := "itest-trust-" + time.Now().Format("150405.000000")
	if err := app.Run(t.Context(), []string{"secret", "set", "--destination", echo.Hostname(), name, value}); err != nil {
		t.Fatalf("secret set: %v", err)
	}
	// secret set prints the name and a warning about the argv, which the create's id must not follow.
	out.Reset()
	// Registered before the sandbox's cleanup, so it runs after it.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := app.Run(ctx, []string{"secret", "remove", name}); err != nil {
			t.Errorf("secret remove: %v", err)
		}
	})

	return value
}

// assertSecretSwap runs command in the sandbox and checks the echo through the proxy carried value, which only the swap puts there.
func assertSecretSwap(t *testing.T, app App, id, trusting, command, value string) {
	t.Helper()

	got, err := runExec(t, app, "exec", id, "--", "/bin/sh", "-c", command)
	if err != nil {
		t.Fatalf("HTTPS through the proxy, trusting %s, after the rebuild: %v\n%s", trusting, err, got)
	}
	if !strings.Contains(got, value) {
		t.Errorf("the echo through %s did not carry the swapped secret:\n%s", trusting, got)
	}
}
