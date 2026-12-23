#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
DOCS_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
REPO_ROOT="$(cd "$DOCS_ROOT/.." && pwd)"
IMAGE_NAME="roborev-screenshots"
DEMO_DATA_DIR="${TMPDIR:-/tmp}/roborev-demo-data"
OUTPUT_DIR="$DOCS_ROOT/assets/generated"

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

Generate Roborev CLI, TUI, and browser screenshots in Docker.

Options:
  --repo PATH     Path to roborev source repo (default: current repo)
  --local         Use the current roborev repo
  --skip-data     Skip demo data preparation
  --skip-build    Skip Docker image build
  -h, --help      Show this help
EOF
}

REPO="${ROBOREV_REPO:-$REPO_ROOT}"
SKIP_DATA=false
SKIP_BUILD=false
USE_LOCAL=false

while [[ $# -gt 0 ]]; do
    case "$1" in
        --repo)       [[ $# -ge 2 ]] || { echo "ERROR: --repo requires a path"; exit 1; }; REPO="$2"; shift 2 ;;
        --local)      USE_LOCAL=true; shift ;;
        --skip-data)  SKIP_DATA=true; shift ;;
        --skip-build) SKIP_BUILD=true; shift ;;
        -h|--help)    usage; exit 0 ;;
        *)            echo "Unknown option: $1"; usage; exit 1 ;;
    esac
done

# Resolve repo path
if [[ "$USE_LOCAL" == "true" ]]; then
    REPO="$REPO_ROOT"
    echo "[INFO] Using local roborev: $REPO"
fi

REPO_RESOLVED="$(cd "$REPO" 2>/dev/null && pwd)" || {
    echo "Error: roborev repo not found at $REPO"
    echo "Pass --repo PATH or set ROBOREV_REPO."
    exit 1
}
REPO="$REPO_RESOLVED"

echo ""
echo "=========================================="
echo "  roborev Documentation Screenshot Generator"
echo "=========================================="
echo ""

# --- Step 1: Prepare demo data ---
if [[ "$SKIP_DATA" == false ]]; then
    echo "==> Preparing demo database..."
    if [[ -f "$SCRIPT_DIR/prepare-demo-db.sh" ]]; then
        "$SCRIPT_DIR/prepare-demo-db.sh"
    fi
    echo ""
fi

# --- Step 2: Build Docker image ---
if [[ "$SKIP_BUILD" == false ]]; then
    # The screenshots show the build's version. Keep the Dockerfile's fixed
    # "dev" so they change only when a view changes, not at each release.
    echo "==> Building Docker image: $IMAGE_NAME"
    DOCKER_BUILDKIT=1 docker build \
        -t "$IMAGE_NAME" \
        -f "$SCRIPT_DIR/Dockerfile" "$REPO"
    echo ""
fi

# --- Step 3: Generate screenshots ---
mkdir -p "$OUTPUT_DIR"

echo "==> Generating documentation screenshots..."
# Copy inputs and outputs with docker cp instead of bind mounts. Docker
# runtimes such as Colima share only some host directories with their VM, and
# an unshared bind mount silently becomes an empty directory.
# Run as the caller, who owns the copied files.
CONTAINER_ID=$(docker create --user "$(id -u):$(id -g)" -e HOME=/tmp \
    -e ROBOREV_DATA_DIR=/data \
    -e ROBOREV_SCREENSHOT_NOW="${ROBOREV_SCREENSHOT_NOW:-}" \
    "$IMAGE_NAME" /screenshots/generate-screenshots.sh /tmp/output)
REPO_COPY_DIR=""
trap 'docker rm -f "$CONTAINER_ID" >/dev/null 2>&1 || true; [[ -z "$REPO_COPY_DIR" ]] || rm -rf "$REPO_COPY_DIR"' EXIT
docker cp "$DEMO_DATA_DIR/." "$CONTAINER_ID:/data"
# The daemon reads the watched checkout to decide whether a review agent can
# run. A linked worktree's .git file points into a host repository the
# container cannot see, so copy a standalone clone of the same commit instead.
REPO_SOURCE="$REPO"
if [[ -f "$REPO/.git" ]]; then
    REPO_COPY_DIR="$(mktemp -d)"
    REPO_SOURCE="$REPO_COPY_DIR/roborev"
    git clone --quiet --no-checkout "$REPO" "$REPO_SOURCE"
    git -C "$REPO_SOURCE" checkout --quiet --detach "$(git -C "$REPO" rev-parse HEAD)"
fi
docker cp "$REPO_SOURCE/." "$CONTAINER_ID:/repos/roborev"
docker start -a "$CONTAINER_ID"
docker cp "$CONTAINER_ID:/tmp/output/." "$OUTPUT_DIR/"

echo ""
echo "Done! Output files are in $OUTPUT_DIR"
