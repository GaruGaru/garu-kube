# lumen

A small Go HTTP service that extracts the readable **text** and **images** from any
web page and stores it as an EPUB in your library:

1. **Playwright** drives **headless Chromium** to load the page (scrolling to
   trigger lazy-loaded images).
2. **Mozilla Readability** — the exact library behind Firefox reader mode — is
   injected into the page and parses the article out of the DOM.
3. The result is turned into an EPUB (images embedded) and **stored in
   `DATA_PATH`**, where it immediately shows up in the OPDS catalog.

## API

```
GET /article?uri=<absolute-http(s)-url>            # auth required — extract, store as EPUB
GET /article?uri=<url>&timeout=15000   # override navigation timeout (ms, default 30000)
GET /healthz
GET /article                   # extraction UI (auth) — paste a URL, add it to the library
```

All `/article` routes are behind the same Basic auth as `/opds` and
`/upload` — the old open `/?uri=…` extraction endpoint is gone.

`/article?uri=…` always extracts the page, builds an EPUB with the images
embedded and **stores it in `DATA_PATH`** (never streamed to the client); the
response is a JSON `saveResult` with the stored file name and its OPDS URL.

`/article` is a small static UI (same auth as `/upload`): paste a URL, it
calls `/article?uri=…` — the generated EPUB is stored in the library and
immediately shows up in the OPDS catalog for your reader (recent URLs are
remembered in `localStorage`). The page sends the cached Basic-auth
credentials with its requests, so it works as long as the session is still
authenticated.

## Library (OPDS 2.0 + upload)

`DATA_PATH` is a directory where documents (EPUB, PDF, …) are stored. The
service exposes a minimal [OPDS 2.0](https://drafts.opds.io/opds-2.0.shtml)
catalog so an e-reader can browse and download them, plus a small upload UI:

```
GET  /opds            OPDS 2.0 JSON catalog
GET  /opds?page=N     paginated catalog (default page size 25)
GET  /opds/<name>     download a document (range requests supported)
GET  /upload          minimal upload UI (static HTML+JS)
POST /upload          store one document (multipart field "file")
GET  /upload/files    JSON file listing (used by the UI)
```

`/opds` serves **OPDS 2.0 JSON** (`application/opds+json`) only — OPDS 1.x
(Atom XML) is not implemented. Clients must be able to handle `application/opds+json`;
the `Accept` header is not negotiated and there is no `?format=` switch.

Catalog hrefs are absolute and built from the request's origin, honouring
`X-Forwarded-Proto` / `X-Forwarded-Host`. This matters behind a
TLS-terminating proxy (see `kubernetes/ingress.yml`): without it the feed would
advertise `http://` download links, and readers that treat the scheme change as
cross-origin (the Crosspoint firmware does) withhold their Basic-auth
credentials on the redirect — the catalog lists fine but every download 401s.

The feed is generated from the filesystem on each request: for EPUBs, the
title/author/language/dates are read from the book's own OPF metadata.
Catalogs are paginated (`?page=N`, 0-based) with `rel="next"`/`rel="previous"`
links; the page size is configurable via `-page-size` / `PAGE_SIZE`.
Duplicates are renamed (`file (1).epub`); filenames are sanitized against
path traversal.

`/opds`, `/upload` and `/article` are protected by static HTTP Basic auth:

```sh
./lumen -data-path ./library -opds-username opds -opds-password secret
# or
DATA_PATH=./library OPDS_USERNAME=opds OPDS_PASSWORD=secret ./lumen
```

Auth is **disabled** (with a warning) when `OPDS_PASSWORD` is empty — set it
for anything beyond local testing. There is no open extraction endpoint
anymore: `/article`, `/opds` and `/upload` are all behind the same auth.

The auth-protected routes are also rate-limited per client IP (default
60 requests/minute, token bucket; `-auth-rate 0` disables): failed login
attempts cost tokens too, so brute-forcing the password is slowed down. The
limiter is in-memory and per-instance — a fresh sweep drops idle clients, and
with multiple replicas each has its own budget.

### Example

```sh
curl -s -u opds:secret "http://localhost:8080/article?uri=https://en.wikipedia.org/wiki/Playwright_(software)"
```

```json
{
  "url": "https://en.wikipedia.org/wiki/Playwright_(software)",
  "title": "Playwright (software)",
  "saved": "playwright-software.epub",
  "opdsUrl": "/opds/playwright-software.epub",
  "size": 245102
}
```

Status codes: `201` EPUB stored in the library · `400` missing/invalid `uri` ·
`502` navigation or extraction failure · `500` EPUB generation/save failure
(JSON body includes `error`).

## Configuration

All options are flags with environment-variable defaults:

| Flag | Env | Default | Purpose |
|---|---|---|---|
| `-addr` | — | `:8080` | listen address |
| `-data-path` | `DATA_PATH` | `data` | library directory for OPDS/upload |
| `-opds-username` | `OPDS_USERNAME` | `opds` | basic auth user for `/article`, `/opds`, `/upload` |
| `-opds-password` | `OPDS_PASSWORD` | *(empty)* | basic auth password; empty = auth off |
| `-auth-rate` | `AUTH_RATE` | `60` | per-IP rate limit (requests/minute) on `/opds`, `/upload`, `/article`; `0` disables |
| `-page-size` | `PAGE_SIZE` | `25` | OPDS catalog page size |
| — | `PLAYWRIGHT_DRIVER_PATH` | `./.playwright/driver` | playwright driver directory |
| — | `PLAYWRIGHT_NODEJS_PATH` | `node` | node binary used to run the driver |

## How EPUBs are built

```sh
curl -u opds:secret "http://localhost:8080/article?uri=https://blog.garu.me/posts/homelab/"
# -> {"saved":"how-i-run-my-homelab.epub","opdsUrl":"/opds/how-i-run-my-homelab.epub",...}
```

The generated EPUB is **stored in `DATA_PATH`** (it is never streamed to the
client), so it immediately shows up in the OPDS catalog for the e-reader.

The stored EPUB 3 file contains:

- article text as XHTML with **images embedded** as local resources
- a cover (the first article image, shared with the content — no duplicate
  copy; or a generated title placeholder when the page has no images)
- metadata: title, byline → author, language, URL-derived identifier,
  excerpt → description
- auto-generated table of contents (NCX + NAV)

It validates cleanly with [EPUBCheck](https://github.com/w3c/epubcheck)
(`0 errors / 0 warnings`). EPUB writing uses `github.com/go-shiori/go-epub`,
which produces a spec-compliant OCF container out of the box (mimetype first
and stored, proper `dc:`/`epub:` namespaces, `dcterms:modified`), so no
post-processing is needed.

## Setup

Playwright's driver CDN is no longer publishing the Go driver zips, so the
driver is vendored from the npm `playwright-core` package (identical content).

```sh
# 1. Go dependencies
go mod tidy

# 2. Vendored driver: the npm playwright-core package IS the driver bundle
#    (keep 1.60.0 in sync with the playwright-go version pinned in go.mod)
mkdir -p .playwright/driver && cd .playwright/driver
npm pack playwright-core@1.60.0
tar xzf playwright-core-1.60.0.tgz   # extracts a top-level package/ dir
rm playwright-core-1.60.0.tgz
cd ../..

# 3. Download the headless Chromium browser (uses the vendored driver)
export PLAYWRIGHT_DRIVER_PATH=$PWD/.playwright/driver
export PLAYWRIGHT_NODEJS_PATH=$(command -v node)
node .playwright/driver/package/cli.js install chromium

# 4. Build & run
go build -o lumen .
./lumen -addr :8080
```

The env vars are picked up automatically if unset: the service defaults
`PLAYWRIGHT_DRIVER_PATH` to `<cwd>/.playwright/driver` and
`PLAYWRIGHT_NODEJS_PATH` to `node`. Run it from the project root.

## Docker

```sh
docker build -t lumen .
docker run -d --name lumen -p 8080:8080 lumen
curl -s -u opds:secret "http://localhost:8080/article?uri=https://en.wikipedia.org/wiki/Playwright_(software)"
curl -u opds:secret "http://localhost:8080/article?uri=<url>"   # stores the EPUB in the library
```

The image (multi-stage, ~860 MB) contains everything: the static Go binary,
Node (the Playwright driver is a Node CLI the binary spawns), and the headless
Chromium shell — downloaded at build time via the driver's own installer
(`install --only-shell --with-deps chromium`), so no browser CDN dependency at
runtime. It runs as an unprivileged user; Chromium uses `--no-sandbox` (already
set in `main.go`), which is required inside containers.

Tip: to point a domain at a specific server from inside the container (e.g. a
LAN dev box or your homelab), use `--add-host`:

```sh
docker run -d --name lumen --add-host myblog.local:192.168.1.50 -p 8080:8080 lumen
```

## Kubernetes

`kubernetes/` holds a kustomize set (mirroring the `inkture` project layout):

```sh
kubectl kustomize kubernetes/          # render
kubectl apply -k kubernetes/           # deploy
```

What it includes:

- `namespace.yml` — `lumen` namespace
- `statefulset.yml` — 1 replica (the library lives on a RWO iSCSI PV, so
  only one instance may run at a time; the static claim is referenced
  directly rather than via `volumeClaimTemplate`), readiness on `/healthz`,
  Chrome-friendly resources (256Mi/100m requests, 2Gi/2 CPU limits) +
  `/dev/shm` emptyDir
- `service.yml` — port 80 → 8080
- `ingress.yml` — nginx + cert-manager `letsencrypt-prod` (set your host)
- `pvc.yml` — `lumen-data` (local-path, 5Gi): `DATA_PATH`, so the library
  survives restarts
- `secret.yml` — `lumen-opds` with the OPDS Basic-auth credentials
  (**set a real password before deploying**)

Set your image tag in `kustomization.yaml` before applying.

> Note: egress from the cluster must reach the internet for article
> extraction; if your cluster egress is MITM'd by a TLS proxy, Chromium's
> certificate check will fail (same as the Docker sandbox issue).

## How it works

```
HTTP GET /article?uri=…   (Basic auth)
   └─ Playwright (headless Chromium, fresh isolated context per request)
        ├─ navigate (wait "load", best-effort networkidle)
        ├─ scroll to bottom → forces lazy image loads
        ├─ inject readability/Readability.js (Mozilla reader-mode engine)
        ├─ evaluate extractor: clone DOM → new Readability(clone).parse()
        │    → title / byline / excerpt / textContent / contentHtml
        │    → images: <img> URLs inside the article (deduped, absolute)
        └─ fetch each image in-page → base64 data URL
   └─ build EPUB (images embedded, cover, TOC) → store in DATA_PATH
```

## Notes

- A fresh browser context per request keeps cookies/storage isolated.
- Images are capped at 30 per request; base64 embeds cap at 4 MiB each.
- SSRF: only `http`/`https` absolute URLs are accepted; the service has no
  allow-list, so restrict access to trusted callers.
