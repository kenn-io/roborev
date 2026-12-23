FROM --platform=$BUILDPLATFORM oven/bun:1.4.4 AS bun

# The web bundle is platform-independent, so build it once on the builder.
FROM --platform=$BUILDPLATFORM node:26.12.1-bookworm AS web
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

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build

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

# internal/proctrack uses purego, which links the binary against glibc's loader
# even with CGO_ENABLED=0, so distroless static cannot run it. The cc variant
# adds libstdc++, which Node.js and agent CLIs in derived images need.
FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd AS base

# The daemon runs git for every review, sh for hooks, and agent CLIs, which
# inspect repositories through a shell and basic text and file tools. tini runs
# as PID 1 and reaps agent subprocesses that outlive their parent; roborev reaps
# only the processes it started. libatomic1 is also for Node.js.
FROM --platform=$BUILDPLATFORM debian:trixie-slim@sha256:a29215f6a35e51e22adffa17f89e9d2ef06214e64a2bad10d765c46aea49f11f AS packages
ARG TARGETARCH
COPY --from=base /var/lib/dpkg/status.d /base/status.d
COPY --from=base /etc/passwd /etc/group /runtime/etc/
COPY docker/release/unpack-packages.sh /usr/local/bin/
RUN unpack-packages.sh "$TARGETARCH" /base/status.d /runtime \
      bash coreutils dash findutils git grep libatomic1 mawk sed tini \
    && ln -s mawk /runtime/usr/bin/awk \
    && echo 'roborev:x:1000:1000::/data:/bin/sh' >> /runtime/etc/passwd \
    && echo 'roborev:x:1000:' >> /runtime/etc/group \
    && install -d -o 1000 -g 1000 /runtime/data

FROM base
COPY --from=packages /runtime/ /
COPY --from=build /out/roborev /usr/local/bin/roborev

ENV HOME=/data \
    ROBOREV_DATA_DIR=/data
WORKDIR /data
USER 1000:1000
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/roborev"]
CMD ["daemon", "run"]
