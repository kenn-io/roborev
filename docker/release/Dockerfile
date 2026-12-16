FROM --platform=$BUILDPLATFORM mirror.gcr.io/oven/bun:1.4.4 AS bun

# The web bundle is platform-independent, so build it once on the builder.
FROM --platform=$BUILDPLATFORM mirror.gcr.io/library/node:26.12.1-bookworm AS web
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun

WORKDIR /src
COPY package.json bun.lock ./
COPY web/package.json web/
COPY packages/roborev-ui/package.json packages/roborev-ui/
# @kenn-io/kit-ui is a commit-pinned public git dependency; git ships in the
# node:bookworm image.
RUN bun install --frozen-lockfile

COPY . .
RUN cd web && bun run build && bun run assets:check

FROM --platform=$BUILDPLATFORM mirror.gcr.io/library/golang:1.27.5-bookworm AS build

# "|" falls back to the source repo on any proxy error, including HTTP/2 stream resets mid-download.
ENV GOPROXY="https://proxy.golang.org|direct"

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN rm -rf internal/web/dist
COPY --from=web /src/web/dist internal/web/dist

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
# docker makes roborev update refuse to replace the binary; upgrade by pulling
# a newer image. No PostHog ingest key is linked, so the image sends no
# telemetry.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X go.kenn.io/roborev/internal/version.Version=${VERSION} -X go.kenn.io/roborev/internal/version.Distribution=docker -X go.kenn.io/kit/telemetry/posthog.distribution=docker" \
      -o /out/roborev ./cmd/roborev

# Not Alpine: internal/proctrack uses purego, which links the binary against
# glibc's loader even with CGO_ENABLED=0. Match the build stage's Debian 12
# (bookworm) release.
FROM mirror.gcr.io/library/debian:12.15-slim

# The daemon runs git for every review. tini runs as PID 1 and reaps agent
# subprocesses that outlive their parent; roborev reaps only the processes it
# started.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git tini \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 1000 roborev \
    && useradd -u 1000 -g roborev -d /data -m -s /usr/sbin/nologin roborev

COPY --from=build /out/roborev /usr/local/bin/roborev

ENV HOME=/data \
    ROBOREV_DATA_DIR=/data
WORKDIR /data
USER 1000:1000
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/roborev"]
CMD ["daemon", "run"]
