#!/usr/bin/env bash
# Runs inside the Docker container. Drives tmux + freeze to produce SVG screenshots.
set -euo pipefail

OUTPUT_DIR="${1:-/tmp/output}"
FREEZE_CFG="/screenshots/freeze.json"
SESSION="rr"
CAPTURED=0

mkdir -p "$OUTPUT_DIR"

# Helper: capture current tmux pane to SVG via freeze
capture() {
    local name="$1"
    tmux capture-pane -pet "$SESSION" | freeze -o "$OUTPUT_DIR/${name}.svg" --language ansi -c "$FREEZE_CFG"
    CAPTURED=$((CAPTURED + 1))
    echo "  captured $name.svg"
}

# Helper: send keys and wait
send() {
    tmux send-keys -t "$SESSION" "$@"
}

# Helper: poll tmux pane (plain text, no ANSI) until a pattern appears (or timeout)
wait_until() {
    local pattern="$1"
    local timeout="${2:-30}"
    local elapsed=0
    while ! tmux capture-pane -pt "$SESSION" | grep -q "$pattern"; do
        sleep 0.5
        elapsed=$((elapsed + 1))
        if [[ $elapsed -ge $((timeout * 2)) ]]; then
            echo "  WARNING: timed out waiting for pattern: $pattern"
            return 1
        fi
    done
}

# --- Ensure tasks are disabled (default for most users) ---
# This script runs inside a Docker container with an ephemeral
# ROBOREV_DATA_DIR, so --global only affects the container's config.
if [[ -z "${ROBOREV_DATA_DIR:-}" ]]; then
    echo "ERROR: ROBOREV_DATA_DIR must be set (this script runs inside Docker)"
    exit 1
fi
roborev config set advanced.tasks_enabled false --global
roborev config set web.listen "127.0.0.1:7374" --global
# Hide noisy columns so screenshots match the default-ish view. This must be
# explicit: any "config set" rewrites the file with the hide-nothing sentinel
# (hidden_columns = ['_']), which would otherwise unhide the default-hidden
# Session / Req Model / Req Provider columns.
roborev config set hidden_columns "session_id,requested_model,requested_provider" --global

# --- Start tmux session (large enough for the split-screen hero) ---
tmux -f /dev/null new-session -d -s "$SESSION" -x 160 -y 50
tmux set-option -g default-terminal "tmux-256color"
tmux set-option -ga terminal-overrides ",*:Tc"
tmux send-keys -t "$SESSION" "export COLORTERM=truecolor" Enter
sleep 0.3

# =====================
# TUI Screenshots
# =====================
echo "==> TUI screenshots"

# The daemon reports health as degraded when it cannot find a review agent or
# agentsview on PATH. The screenshots show a configured installation, and no
# review runs during capture, so stand-ins that only answer --version suffice.
STAND_INS=/tmp/screenshot-tools
mkdir -p "$STAND_INS"
for tool in codex agentsview; do
    printf '#!/bin/sh\necho "%s 0.0.0"\n' "$tool" > "$STAND_INS/$tool"
    chmod +x "$STAND_INS/$tool"
done
send "export PATH=$STAND_INS:\$PATH" Enter

# Start the daemon in the background and wait for it to be ready
# Keep daemon logs out of the pane so they cannot draw over the TUI.
send "roborev daemon run >/tmp/roborev-daemon.log 2>&1 &" Enter
daemon_ready=false
for _ in $(seq 1 60); do
    status_out=$(roborev daemon status 2>&1 || true)
    if printf '%s' "$status_out" | grep -q 'Daemon:.*running'; then
        daemon_ready=true
        break
    fi
    sleep 0.5
done
if [[ "$daemon_ready" != "true" ]]; then
    echo "ERROR: daemon did not become ready within 30s"
    echo "  roborev daemon status output:"
    roborev daemon status 2>&1 || true
    exit 1
fi

send "roborev tui" Enter
wait_until "JobID"
sleep 0.5

# 1. Hero (taller window for landing page)
capture "tui-hero"

# Resize to standard 40 rows for remaining screenshots
tmux resize-window -t "$SESSION" -x 120 -y 40
sleep 1

# 2. Queue view (standard size)
capture "tui-queue"

# 3. Close: toggle closed on first job
send "a"
sleep 0.5
capture "tui-address"
send "a"
sleep 0.3

# 4. Review detail view: navigate down and open
send "j"
sleep 0.3
send "Enter"
wait_until "Review"
sleep 0.5
capture "tui-review"

# 5. Copy: press y to copy review to clipboard
send "y"
sleep 0.5
capture "tui-copy"

# 6. Comment modal: press c to open
send "c"
sleep 0.5
capture "tui-respond"
send "Escape"
sleep 0.3

# 7. Help overlay: press ? from review view
send "?"
sleep 0.5
capture "tui-help"

# Close help, back to queue, quit
send "?"
sleep 0.3
send "q"
sleep 0.3
send "q"
sleep 1

# =====================
# CLI Screenshots
# =====================
echo "==> CLI screenshots"

# Set up a clean prompt
send "export PS1='$ '" Enter
sleep 0.3
send "clear" Enter
sleep 0.5

# 1. roborev daemon status
send "roborev daemon status" Enter
wait_until "Status"
sleep 0.5
capture "cli-status"

# Clear and capture the complete help page, plus the command and prompt rows.
help_rows=$(roborev help | wc -l)
tmux resize-window -t "$SESSION" -x 120 -y "$((help_rows + 2))"
sleep 0.5
send "clear" Enter
sleep 0.5
send "roborev help" Enter
wait_until "for more information"
sleep 0.5
capture "cli-help"
tmux resize-window -t "$SESSION" -x 120 -y 40
sleep 0.5

# Clear and capture roborev repo list
tmux resize-window -t "$SESSION" -x 120 -y 9
sleep 0.5
send "clear" Enter
sleep 0.5
send "roborev repo list" Enter
wait_until "NAME"
sleep 0.5
capture "cli-repo-list"

# =====================
# Browser Screenshots
# =====================
echo "==> Browser screenshots"

# Run a second daemon against an empty data directory so Playwright can capture
# the first-run "Set up automatic reviews" screen alongside the populated views.
SETUP_DATA_DIR=/tmp/roborev-setup-data
rm -rf "$SETUP_DATA_DIR"
mkdir -p "$SETUP_DATA_DIR"
ROBOREV_DATA_DIR="$SETUP_DATA_DIR" roborev config set server_addr "127.0.0.1:7375" --global
ROBOREV_DATA_DIR="$SETUP_DATA_DIR" roborev config set web.listen "127.0.0.1:7376" --global
PATH="$STAND_INS:$PATH" ROBOREV_DATA_DIR="$SETUP_DATA_DIR" \
    roborev daemon run >/tmp/roborev-setup-daemon.log 2>&1 &
SETUP_DAEMON_PID=$!
trap 'kill "$SETUP_DAEMON_PID" 2>/dev/null || true' EXIT

setup_daemon_ready=false
for _ in $(seq 1 60); do
    status_out=$(ROBOREV_DATA_DIR="$SETUP_DATA_DIR" roborev daemon status 2>&1 || true)
    if printf '%s' "$status_out" | grep -q 'Daemon:.*running'; then
        setup_daemon_ready=true
        break
    fi
    sleep 0.5
done
if [[ "$setup_daemon_ready" != "true" ]]; then
    echo "ERROR: setup daemon did not become ready within 30s"
    cat /tmp/roborev-setup-daemon.log 2>/dev/null || true
    exit 1
fi

ROBOREV_SCREENSHOT_ORIGIN="http://127.0.0.1:7374" \
ROBOREV_SCREENSHOT_SETUP_ORIGIN="http://127.0.0.1:7376" \
SCREENSHOT_DIR="$OUTPUT_DIR" \
npx playwright test --config /screenshots/playwright.config.ts --output /tmp/test-results --reporter=list
CAPTURED=$((CAPTURED + 3))

# Cleanup
kill "$SETUP_DAEMON_PID" 2>/dev/null || true
wait "$SETUP_DAEMON_PID" 2>/dev/null || true
tmux kill-session -t "$SESSION" 2>/dev/null || true

echo ""
echo "Done! Generated $CAPTURED screenshot files in $OUTPUT_DIR"
