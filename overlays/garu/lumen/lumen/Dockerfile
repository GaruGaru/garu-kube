# syntax=docker/dockerfile:1

# ---------------------------------------------------------------------------
# lumen — article text/image extraction HTTP service
#
# Runtime layout (see README):
#   /app/lumen                    Go binary (statically linked)
#   /opt/lumen/driver/package     Playwright driver (node, from npm playwright-core)
#   /ms-playwright/...            headless Chromium downloaded at build time
#
# Node is required at runtime: the Playwright driver is a Node CLI that the Go
# binary spawns over stdio pipes; the driver then launches headless Chromium.
# ---------------------------------------------------------------------------

# ------------------------------- build stage -------------------------------
FROM golang:1.26-bookworm AS build

WORKDIR /src

# Cache module downloads
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# readability/Readability.js is embedded into the binary (go:embed)
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/lumen .

# ------------------------------ runtime stage ------------------------------
FROM node:22-bookworm-slim AS runtime

ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright \
    PLAYWRIGHT_DRIVER_PATH=/opt/lumen/driver \
    PLAYWRIGHT_NODEJS_PATH=node \
    HOME=/home/lumen

# useradd (passwd) + CA certs; the playwright CLI installs the chromium
# system libraries itself via --with-deps
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates passwd \
    && rm -rf /var/lib/apt/lists/*

# 1) Vendor the playwright driver: the npm playwright-core package IS the
#    driver bundle (kept in sync with the playwright-go version in go.mod)
RUN mkdir -p /opt/lumen/driver \
    && cd /opt/lumen/driver \
    && npm pack playwright-core@1.60.0 \
    && tar xzf playwright-core-1.60.0.tgz \
    && rm playwright-core-1.60.0.tgz

# 2) Download the headless Chromium shell (all we need — the service runs headless) and install its system dependencies
#    browsers land in $PLAYWRIGHT_BROWSERS_PATH
RUN node /opt/lumen/driver/package/cli.js install --only-shell --with-deps chromium \
    && rm -rf /var/lib/apt/lists/*

# 3) Drop privileges: chrome runs with --no-sandbox (already set in main.go),
#    so no elevated rights are needed
RUN useradd --create-home --uid 10001 lumen

WORKDIR /app
COPY --from=build /out/lumen /app/lumen

USER lumen
EXPOSE 8080
ENTRYPOINT ["/app/lumen"]
CMD ["-addr", ":8080"]
