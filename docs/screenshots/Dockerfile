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
    -ldflags="-X go.kenn.io/roborev/internal/version.Version=${VERSION}" \
    -o /roborev ./cmd/roborev

FROM node:22.23.4-bookworm AS tools

COPY --from=jdxcode/mise:2026.12.16 /usr/local/bin/mise /usr/local/bin/mise
WORKDIR /tools
COPY docs/screenshots/mise.toml docs/screenshots/mise.lock ./
RUN mise trust && mise install && cp "$(mise which freeze)" /usr/local/bin/freeze

FROM node:22.23.4-bookworm

# Install dependencies for freeze + tmux screenshots
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates git tmux && \
    rm -rf /var/lib/apt/lists/*

# Freeze captures terminals as SVG.
COPY --from=tools /usr/local/bin/freeze /usr/local/bin/freeze
RUN freeze --version

COPY --from=builder /roborev /usr/local/bin/roborev

WORKDIR /screenshots
COPY docs/screenshots/package.json docs/screenshots/package-lock.json ./
ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright
RUN npm ci && npx playwright install --with-deps chromium
COPY docs/screenshots/ ./

# Create config pointing to local daemon, plus the parent directory that
# screenshot-all.sh copies the source repo into. docker cp keeps the host
# owner, and git refuses a checkout owned by another user, so trust the copy.
# Otherwise the daemon finds no usable checkout and the browser shows
# "No review agent".
RUN mkdir -p /home/node/.roborev /repos && \
    echo 'server_addr = "127.0.0.1:7373"' > /home/node/.roborev/config.toml && \
    chown -R node:node /home/node/.roborev && \
    git config --system --add safe.directory /repos/roborev

# Mock xclip for clipboard operations (atotto/clipboard uses this on Linux)
RUN printf '#!/bin/sh\ncat > /dev/null\n' > /usr/local/bin/xclip && \
    chmod +x /usr/local/bin/xclip

# The base image's node user.
USER 1000:1000

ENTRYPOINT ["/bin/bash"]
