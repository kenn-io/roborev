FROM oven/bun:1.4.4-alpine AS web-builder

RUN apk add --no-cache git

WORKDIR /src

COPY package.json bun.lock ./
COPY web/package.json web/package.json
COPY packages/roborev-ui/package.json packages/roborev-ui/package.json
RUN bun install --frozen-lockfile

COPY web web
COPY packages packages
RUN bun run web:build

# Match the bookworm runtime stage: internal/proctrack uses purego, which links
# the binary against the builder's libc loader even with CGO_ENABLED=0.
FROM golang:1.27.5-bookworm AS builder

WORKDIR /src

# "|" falls back to the source repo on any proxy error, including HTTP/2 stream resets mid-download.
ENV GOPROXY="https://proxy.golang.org|direct"

# Copy go mod files first for caching
COPY go.mod go.sum ./
RUN go mod download

# Copy source and build
COPY . .
COPY --from=web-builder /src/web/dist ./internal/web/dist
ARG VERSION=dev
RUN CGO_ENABLED=0 go build \
    -buildvcs=false \
    -ldflags="-X go.kenn.io/roborev/internal/version.Version=${VERSION} -X go.kenn.io/roborev/internal/version.Distribution=docker" \
    -o /roborev ./cmd/roborev

FROM node:22.23.4-bookworm

ENV TZ=UTC \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8

# Install dependencies for freeze + tmux screenshots
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates git tmux wget && \
    rm -rf /var/lib/apt/lists/*

# Install freeze for SVG screenshots (detect architecture)
RUN ARCH=$(uname -m) && \
    if [ "$ARCH" = "aarch64" ]; then FREEZE_ARCH="arm64"; else FREEZE_ARCH="x86_64"; fi && \
    wget -qO- "https://github.com/charmbracelet/freeze/releases/download/v0.2.2/freeze_0.2.2_Linux_${FREEZE_ARCH}.tar.gz" | tar xz -C /tmp && \
    mv /tmp/freeze_*/freeze /usr/local/bin/freeze && \
    rm -rf /tmp/freeze_* && \
    freeze --version

COPY --from=builder /roborev /usr/local/bin/roborev

WORKDIR /screenshots
COPY docs/screenshots/package.json docs/screenshots/package-lock.json ./
RUN npm ci && npx playwright install --with-deps chromium
COPY docs/screenshots/ ./

# Create a clean standalone repository at /repos/roborev so the daemon sees a
# valid watched checkout without inheriting host hooks, branches, or commits.
RUN mkdir -p /root/.roborev /repos && \
    echo 'server_addr = "127.0.0.1:7373"' > /root/.roborev/config.toml && \
    git init -q -b main /repos/roborev && \
    git config --system --add safe.directory /repos/roborev

# Mock xclip for clipboard operations (atotto/clipboard uses this on Linux)
RUN printf '#!/bin/sh\ncat > /dev/null\n' > /usr/local/bin/xclip && \
    chmod +x /usr/local/bin/xclip

ENTRYPOINT ["/bin/bash"]
