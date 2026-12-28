# website

The useshards.com site: an Astro + Starlight static build. The landing page is
at `/` and the docs are at `/docs`. It lives outside the Go module and outside
`make check`, and it ships independently of the binary releases.

## Local dev

Node 22.23.4 or newer.

```
npm ci
npm run dev       # http://localhost:4321, live reload
npm run check     # astro check: types and content
npm run build     # static output in dist/, Pagefind index included
npm run verify    # every route exists, every internal link resolves, the landing page is byte-identical
npm run preview   # serve dist/ locally
```

`.github/workflows/website.yml` runs `check`, `build`, `verify` and `npm test` on every pull request
and every push to `main` that touches `website/`. It then builds the image and runs `verify:server`
against it.

## Layout

```
public/index.html            the landing page, with its fonts, scripts and images beside it
public/install               the installer, served as text/plain at /install
src/components/starlight/    the Starlight overrides: site title, social icons, theme toggle
src/content/docs/docs/       the docs pages, served under /docs
src/styles/tokens.css        the design tokens: every color, font, radius and shadow
src/styles/ui/               badge, banner and surface styles
src/styles/docs.css          the Starlight skin, mapped onto the tokens
```

The landing page is a finished static design: no build step touches
it, and `verify` fails when a byte of it changes. A new design replaces the
files and the hashes in `scripts/verify-dist.mjs` together. A docs color or font
changes in `tokens.css` only.

## Image

`Dockerfile` puts `dist/` behind Caddy, which serves https://useshards.com. `Caddyfile` holds the
redirects, file types and caching. A redirect also goes in `vercel.json`, the list that
`npm run verify:server` checks the image against.

```
npm run build
docker build -t website .
docker run --rm -p 8080:8080 website
npm run verify:server -- http://127.0.0.1:8080
```

On `main` the workflow publishes the image as `ghcr.io/presmihaylov/shard-website`, with the tags
`main` and `sha-<commit>`.
