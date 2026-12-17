#!/usr/bin/env bash
# Runs inside the Docker container. Drives tmux + freeze to produce SVG screenshots
# and Playwright to produce browser screenshots.
set -euo pipefail

OUTPUT_DIR="${1:-/output}"
FREEZE_CFG="/screenshots/freeze.json"
SESSION="rr"
CAPTURED=0

export TZ=UTC
export LANG=C.UTF-8
export LC_ALL=C.UTF-8
export ROBOREV_COLOR_MODE=dark

mkdir -p "$OUTPUT_DIR"

# Helper: capture current tmux pane to SVG via freeze
capture() {
    local name="$1"
    tmux capture-pane -pet "$SESSION" | freeze -o "$OUTPUT_DIR/${name}.svg" --language ansi -c "$FREEZE_CFG"
    CAPTURED=$((CAPTURED + 1))
    echo "  captured $name.svg"
}

# Helper: capture plain pane text
pane_text() {
    tmux capture-pane -pt "$SESSION"
}

# Helper: send keys
send() {
    tmux send-keys -t "$SESSION" "$@"
}

# Helper: wait until two consecutive pane captures match so async redraws finish.
wait_stable() {
    local timeout="${1:-10}"
    local prev curr
    local elapsed=0
    prev="$(pane_text)"
    while true; do
        sleep 0.2
        curr="$(pane_text)"
        if [[ "$curr" == "$prev" ]]; then
            return 0
        fi
        prev="$curr"
        elapsed=$((elapsed + 1))
        if [[ $elapsed -ge $((timeout * 5)) ]]; then
            echo "ERROR: timed out waiting for tmux pane to settle" >&2
            return 1
        fi
    done
}

# Helper: poll tmux pane (plain text, no ANSI) at 0.1s intervals until
# predicate "$predicate" "$text" "$@" succeeds.
poll_pane() {
    local timeout="$1"
    local error_msg="$2"
    local dump_pane="$3"
    local predicate="$4"
    shift 4
    local elapsed=0
    local text
    while true; do
        text="$(pane_text)"
        if "$predicate" "$text" "$@"; then
            return 0
        fi
        sleep 0.1
        elapsed=$((elapsed + 1))
        if [[ $elapsed -ge $((timeout * 10)) ]]; then
            echo "ERROR: $error_msg" >&2
            if [[ "$dump_pane" == true ]]; then
                printf '%s\n' "$text" >&2
            fi
            return 1
        fi
    done
}

pane_has_all() {
    local text="$1"
    shift
    local pattern
    for pattern in "$@"; do
        if ! printf '%s\n' "$text" | grep -qF -- "$pattern"; then
            return 1
        fi
    done
}

pane_has_none() {
    local text="$1"
    shift
    local pattern
    for pattern in "$@"; do
        if printf '%s\n' "$text" | grep -qF -- "$pattern"; then
            return 1
        fi
    done
}

pane_differs() {
    [[ "$1" != "$2" ]]
}

pane_equals() {
    [[ "$1" == "$2" ]]
}

pane_at_shell_prompt() {
    printf '%s\n' "$1" | sed '/^[[:space:]]*$/d' | tail -n 1 | grep -qE '^\$[[:space:]]*$'
}

# Helper: poll tmux pane (plain text, no ANSI) until every pattern matches.
wait_until_all() {
    local timeout="$1"
    shift
    poll_pane "$timeout" "timed out waiting for pane patterns: $*" true pane_has_all "$@"
}

# Helper: poll tmux pane until none of the given substrings are present.
wait_until_absent() {
    local timeout="$1"
    shift
    poll_pane "$timeout" "timed out waiting for patterns to clear: $*" true pane_has_none "$@"
}

# Helper: poll tmux pane until it differs from a prior snapshot.
wait_until_changed() {
    local before="$1"
    local timeout="${2:-15}"
    poll_pane "$timeout" "timed out waiting for tmux pane to change" false pane_differs "$before"
}

# Helper: poll tmux pane until it matches an expected snapshot.
wait_until_exact() {
    local expected="$1"
    local timeout="${2:-15}"
    poll_pane "$timeout" "timed out waiting for tmux pane to restore prior state" false pane_equals "$expected"
}

# Helper: wait for a shell command in tmux to finish and show a fresh "$ " prompt line.
wait_shell_prompt() {
    local timeout="${1:-30}"
    poll_pane "$timeout" "timed out waiting for shell prompt" true pane_at_shell_prompt
}

# Helper: return "<job_id> <true|false>" for the first job shown in the TUI queue.
first_queue_job_state() {
    node -e '
      (async () => {
        const res = await fetch("http://127.0.0.1:7373/api/jobs?exclude_job_type=fix&hide_classify_jobs=true&omit_prompt=true&limit=1");
        if (!res.ok) throw new Error("GET /api/jobs failed: " + res.status);
        const data = await res.json();
        const job = Array.isArray(data.jobs) ? data.jobs[0] : null;
        if (!job || typeof job.id !== "number" || typeof job.closed !== "boolean") {
          throw new Error("first queue job missing id or closed state");
        }
        console.log(job.id + " " + job.closed);
      })().catch((err) => {
        console.error(err.message || err);
        process.exit(1);
      });
    '
}

# Helper: poll the daemon API until a job reaches the expected closed state.
wait_job_closed() {
    local job_id="$1"
    local expected="$2"
    local timeout="${3:-15}"
    node -e '
      const jobId = process.argv[1];
      const expected = process.argv[2] === "true";
      const deadline = Date.now() + Number(process.argv[3]) * 1000;
      (async () => {
        let lastState = "unknown";
        while (true) {
          const res = await fetch("http://127.0.0.1:7373/api/jobs?id=" + encodeURIComponent(jobId) + "&omit_prompt=true");
          if (res.ok) {
            const data = await res.json();
            const job = Array.isArray(data.jobs) ? data.jobs[0] : null;
            if (job && typeof job.closed === "boolean") {
              if (job.closed === expected) process.exit(0);
              lastState = String(job.closed);
            }
          }
          if (Date.now() >= deadline) {
            console.error("ERROR: timed out waiting for job " + jobId + " closed=" + expected + " (last=" + lastState + ")");
            process.exit(1);
          }
          await new Promise((r) => setTimeout(r, 100));
        }
      })().catch((err) => {
        console.error(err.message || err);
        process.exit(1);
      });
    ' "$job_id" "$expected" "$timeout"
}

# Resolve a canonical UTC RFC3339 reference timestamp. When ROBOREV_SCREENSHOT_NOW
# is set (e.g. from DOCS_SCREENSHOTS_DATE), normalize and validate it. Otherwise
# derive a deterministic timestamp from the newest job in reviews.db (+24h) so
# local runs never read wall-clock time.
resolve_screenshot_now() {
    local raw="${1:-}"
    local db_path="$2"
    node --no-warnings -e '
      const raw = process.argv[1];
      const dbPath = process.argv[2];
      const parseTimestamp = (value) => {
        const trimmed = value.trim();
        const hasZone = /(?:[Zz]|[+-]\d{2}:\d{2})$/.test(trimmed);
        const normalized = trimmed.includes(" ")
          ? trimmed.replace(" ", "T") + (hasZone ? "" : "Z")
          : trimmed;
        const ms = Date.parse(normalized);
        if (!Number.isFinite(ms)) {
          throw new Error("invalid screenshot timestamp: " + value);
        }
        return ms;
      };
      if (raw) {
        console.log(new Date(parseTimestamp(raw)).toISOString());
        process.exit(0);
      }
      const { DatabaseSync } = require("node:sqlite");
      const db = new DatabaseSync(dbPath, { readOnly: true });
      try {
        const row = db.prepare(`
          SELECT COALESCE(finished_at, started_at, enqueued_at) AS ts
          FROM review_jobs
          WHERE COALESCE(finished_at, started_at, enqueued_at) IS NOT NULL
          ORDER BY datetime(COALESCE(finished_at, started_at, enqueued_at)) DESC, id DESC
          LIMIT 1
        `).get();
        if (!row || !row.ts) {
          console.log("2026-01-01T00:00:00.000Z");
          process.exit(0);
        }
        const refMs = Math.floor(parseTimestamp(String(row.ts)) / 1000) * 1000 + 24 * 60 * 60 * 1000;
        console.log(new Date(refMs).toISOString());
      } finally {
        db.close();
      }
    ' "$raw" "$db_path"
}

# Wait until the daemon is running, its first background agent health probe has
# completed cleanly, and its full-text search index mirror has zero backlog.
wait_daemon_settled() {
    local data_dir="$1"
    local label="$2"
    local last_status=""
    for _ in $(seq 1 120); do
        last_status=$(ROBOREV_DATA_DIR="$data_dir" roborev daemon status --json 2>/dev/null || true)
        if [[ -n "$last_status" ]] && node -e '
          const data = JSON.parse(process.argv[1]);
          if (!data.running || !data.health || !data.health.healthy) process.exit(1);
          const comps = Array.isArray(data.health.components) ? data.health.components : [];
          const agents = comps.find((c) => c.name === "agents");
          if (!agents || !agents.healthy || (agents.message && agents.message.length > 0)) process.exit(1);
          const search = data.health.search;
          if (!search || !search.mirror_complete || search.mirror_backlog !== 0) process.exit(1);
          process.exit(0);
        ' "$last_status" 2>/dev/null; then
            return 0
        fi
        sleep 0.25
    done
    echo "ERROR: $label did not settle within 30s" >&2
    echo "  last roborev daemon status --json:" >&2
    printf '%s\n' "$last_status" >&2
    ROBOREV_DATA_DIR="$data_dir" roborev daemon status 2>&1 || true
    return 1
}

# --- Validate environment and write deterministic daemon config ---
if [[ -z "${ROBOREV_DATA_DIR:-}" ]]; then
    echo "ERROR: ROBOREV_DATA_DIR must be set (this script runs inside Docker)"
    exit 1
fi

ROBOREV_SCREENSHOT_NOW="$(resolve_screenshot_now "${ROBOREV_SCREENSHOT_NOW:-}" "$ROBOREV_DATA_DIR/reviews.db")"
export ROBOREV_SCREENSHOT_NOW
echo "==> Screenshot reference clock: $ROBOREV_SCREENSHOT_NOW"

# Write an explicit config.toml before starting the daemon. Setting
# column_config_version = 1 prevents the TUI from running its one-shot column
# migration on launch and rewriting config.toml, which would otherwise trigger
# the daemon's ConfigWatcher and race a "Config reloaded" flash into captures.
cat > "$ROBOREV_DATA_DIR/config.toml" <<'EOF'
server_addr = "127.0.0.1:7373"
max_workers = 4
prompt_retention_days = 0
job_log_retention_days = 0
column_config_version = 1
hidden_columns = ["session_id", "requested_model", "requested_provider"]

[web]
listen = "127.0.0.1:7374"

[advanced]
tasks_enabled = false
EOF

# --- Start tmux session (large enough for the split-screen hero) ---
tmux -f /dev/null new-session -d -s "$SESSION" -x 160 -y 50
tmux set-option -g default-terminal "tmux-256color"
tmux set-option -ga terminal-overrides ",*:Tc"
send "export PS1='$ ' COLORTERM=truecolor TZ=UTC LANG=C.UTF-8 LC_ALL=C.UTF-8 ROBOREV_COLOR_MODE=dark" Enter
wait_shell_prompt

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
wait_shell_prompt

# Start the daemon in the background with a pinned domain clock and wait until
# health checks and full-text search indexing have settled. Keep daemon logs
# out of the pane so they cannot draw over the TUI.
send "roborev daemon run --fixed-now '$ROBOREV_SCREENSHOT_NOW' >/tmp/roborev-daemon.log 2>&1 &" Enter
wait_daemon_settled "$ROBOREV_DATA_DIR" "daemon"

TUI_LOADING_PLACEHOLDERS=(
    "Loading..."
    "Loading review..."
    "Loading more..."
    "Loading commit message..."
)

send "roborev tui" Enter
wait_until_all 30 "JobID" "Review #" "Queued:"
wait_until_absent 15 "${TUI_LOADING_PLACEHOLDERS[@]}" "Config reloaded"
wait_stable

# 1. Hero (taller window for landing page)
capture "tui-hero"

# Resize to standard 40 rows for remaining screenshots
tmux resize-window -t "$SESSION" -x 120 -y 40
wait_until_all 15 "Workers: 0/4" "Review Type" "Closed"
wait_until_absent 15 "Config reloaded"
wait_stable

# 2. Queue view (standard size)
capture "tui-queue"

# 3. Close: toggle closed on first job, then restore it cleanly
first_job_state="$(first_queue_job_state)"
read -r first_job_id first_job_closed <<<"$first_job_state"
if [[ "$first_job_closed" == true ]]; then
    toggled_job_closed=false
else
    toggled_job_closed=true
fi
queue_before_close="$(pane_text)"
send "a"
wait_until_changed "$queue_before_close"
wait_job_closed "$first_job_id" "$toggled_job_closed"
wait_stable
capture "tui-address"
send "a"
wait_until_exact "$queue_before_close"
wait_job_closed "$first_job_id" "$first_job_closed"

# 4. Review detail view: navigate down and open
queue_before_down="$(pane_text)"
send "j"
wait_until_changed "$queue_before_down"
send "Enter"
wait_until_all 30 "Review #" "Queued:" "esc back"
wait_until_absent 15 "${TUI_LOADING_PLACEHOLDERS[@]}"
wait_stable
capture "tui-review"

# 5. Copy: press y to copy review to clipboard
send "y"
wait_until_all 15 "Copied to clipboard"
capture "tui-copy"

# 6. Comment modal: press c to open
send "c"
wait_until_all 15 "Add Comment" "Type your comment..." "esc cancel"
wait_stable
capture "tui-respond"
send "Escape"
wait_until_all 15 "esc back"

# 7. Help overlay: press ? from review view
send "?"
wait_until_all 15 "Keyboard Shortcuts" "esc/q/? close"
wait_stable
capture "tui-help"

# Close help, back to queue, quit
send "?"
wait_until_all 15 "esc back"
send "q"
wait_until_all 15 "JobID" "Workers: 0/4"
send "q"
wait_shell_prompt

# Wait for search indexing triggered by the close/reopen toggle to settle
# before capturing roborev daemon status.
wait_daemon_settled "$ROBOREV_DATA_DIR" "daemon"

# =====================
# CLI Screenshots
# =====================
echo "==> CLI screenshots"

send "clear" Enter
wait_shell_prompt
wait_stable

# 1. roborev daemon status
send "roborev daemon status" Enter
wait_until_all 30 "Daemon: running" "Full-text search:" "Recent Jobs:"
wait_shell_prompt
wait_stable
capture "cli-status"

# Clear and capture the complete help page, plus the command and prompt rows.
help_rows=$(roborev help | wc -l)
tmux resize-window -t "$SESSION" -x 120 -y "$((help_rows + 2))"
send "clear" Enter
wait_shell_prompt
wait_stable
send "roborev help" Enter
wait_until_all 30 "for more information"
wait_shell_prompt
wait_stable
capture "cli-help"
tmux resize-window -t "$SESSION" -x 120 -y 40

# Clear and capture roborev repo list
tmux resize-window -t "$SESSION" -x 120 -y 9
send "clear" Enter
wait_shell_prompt
wait_stable
send "roborev repo list" Enter
wait_until_all 30 "NAME" "Total:"
wait_shell_prompt
wait_stable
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
cat > "$SETUP_DATA_DIR/config.toml" <<'EOF'
server_addr = "127.0.0.1:7375"
max_workers = 4
prompt_retention_days = 0
job_log_retention_days = 0

[web]
listen = "127.0.0.1:7376"
EOF
PATH="$STAND_INS:$PATH" ROBOREV_DATA_DIR="$SETUP_DATA_DIR" \
    roborev daemon run --fixed-now "$ROBOREV_SCREENSHOT_NOW" >/tmp/roborev-setup-daemon.log 2>&1 &
SETUP_DAEMON_PID=$!
trap 'kill "$SETUP_DAEMON_PID" 2>/dev/null || true' EXIT

wait_daemon_settled "$SETUP_DATA_DIR" "setup daemon"

ROBOREV_SCREENSHOT_ORIGIN="http://127.0.0.1:7374" \
ROBOREV_SCREENSHOT_SETUP_ORIGIN="http://127.0.0.1:7376" \
SCREENSHOT_DIR="$OUTPUT_DIR" \
npx playwright test --config /screenshots/playwright.config.ts --reporter=list
CAPTURED=$((CAPTURED + 3))

# Cleanup
kill "$SETUP_DAEMON_PID" 2>/dev/null || true
wait "$SETUP_DAEMON_PID" 2>/dev/null || true
tmux kill-session -t "$SESSION" 2>/dev/null || true

echo ""
echo "Done! Generated $CAPTURED screenshot files in $OUTPUT_DIR"
