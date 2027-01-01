---
type: Guide
title: Terminal UI (TUI)
description: View and manage reviews in the interactive terminal interface.
generated: {by: claude-code/claude-opus-5-6, at: '2026-12-30T00:58:00Z'}
---

The interactive terminal UI (`roborev tui`) is the primary interface for working
with roborev reviews. The queue updates in real time by subscribing to the
daemon event stream over SSE; polling is retained as a 15-second fallback. The
review queue acts as a ledger: every commit review is recorded, and each entry
stays open until you explicitly close it (or until
[`auto_close_passing_reviews`](/docs/configuration/#auto-close-passing-reviews)
closes passing reviews automatically). This creates an accountability loop that
ensures every line of agent-generated code is reviewed and every finding is
resolved.

```bash
roborev tui                         # Open TUI
roborev tui --repo                  # Pre-filter to current repo
roborev tui --repo --branch         # Pre-filter to current repo + branch
roborev tui --repo=/path/to/repo    # Pre-filter to specific repo
roborev tui --branch=feature-x      # Pre-filter to specific branch
```

| Flag | Description |
|------|-------------|
| `--repo [path]` | Lock filter to a repo. Without a value, resolves to the current repo. |
| `--branch [name]` | Lock filter to a branch. Without a value, resolves to the current branch. |
| `--no-quit` | Suppress keyboard quit (`q`) in queue and tasks views. Useful for managed TUI instances controlled externally. The `quit` control socket command still works. |
| `--control-socket <path>` | Custom path for the control socket (default: `~/.roborev/tui.{PID}.sock`). |

When set via flags, the filter is locked and cannot be changed in the TUI. This
is useful for side-by-side working when you want to focus on a specific repo or
branch.

## Queue View

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/tui-queue.svg" alt="roborev TUI queue view" loading="lazy">
</figure>

| Key | Action |
|-----|--------|
| `Up`/`k`/`Ctrl-P`, `Down`/`j`/`Ctrl-N` | Navigate jobs |
| `PgUp`/`u`, `PgDn`/`d` | Page through list |
| `Enter` | View review |
| `Space` | Expand or collapse a panel run |
| `Right` | Expand a panel run |
| `Left` | Collapse a panel run |
| `l` | View job log |
| `p` | View prompt |
| `m` | View commit message |
| `a` | Toggle closed |
| `c` | Add comment |
| `y` | Copy review to clipboard |
| `e` | Expand or collapse hidden findings |
| `x` | Cancel running/queued job |
| `r` | Rerun completed/failed/canceled job with its stored agent |
| `R` | Choose another available agent, then rerun an ordinary terminal job |
| `F` | Launch fix job (requires [`advanced.tasks_enabled`](/docs/advanced/background-tasks/)) |
| `T` | Switch to Tasks view (requires [`advanced.tasks_enabled`](/docs/advanced/background-tasks/)) |
| `o` | Column options (reorder, toggle visibility) and the Tasks workflow switch |
| `f` | Open filter (repo/branch tree) |
| `b` | Open filter with branches expanded |
| `h` | Toggle hide closed/failed/canceled |
| `U` | View recent Roborev release notes |
| `L` | Toggle split-screen or stacked layout |
| `D` | Toggle distraction-free mode |
| `P` | Pause or resume queue processing |
| `Home`, `g` or `gg` | Jump to top of queue |
| `End`, `G` | Jump to bottom of loaded queue |
| `?` | Show all commands |
| `Esc` | Clear filters (one layer at a time) |
| `Ctrl-D` | Quit |
| `q` | Quit |

Choosing another agent with `R` uses its configured model and provider defaults
instead of the original request's explicit overrides. The job keeps the original
request for reference. The rerun reuses the job and replaces its previous
review.

Panel reviews appear as one synthesis parent row by default. The parent row
shows live progress while member reviewers run and a compact member summary
after completion. Expand the row to inspect individual member jobs. Close,
cancel, rerun, or fix the panel from the parent row, not from a member row.
Panel reruns keep their configured members, so use `r` on the synthesis parent.
The alternate-agent picker does not open for panel rows or experiment-attributed
jobs.

When a newer Roborev version is available, the queue banner points to the
release-notes viewer. Press `U` at any time to open it. The viewer renders the
recent GitHub release notes and supports `j`/`k`, page scrolling, and `U` to
refresh. Roborev caches the notes in its local SQLite database. It checks GitHub
again after one hour and uses GitHub's cache validator so edited notes replace
the saved copy.

Navigation shortcuts also work in the review, prompt, commit message, help, log,
patch, release-notes and task views. `Ctrl-P`/`Ctrl-N` match the up/down arrows,
`u`/`d` move one visible page, `g` or `gg` jumps to the top, and `G` jumps to
the bottom. In the queue, bottom means the last currently loaded visible row;
reaching it can fetch another page of older jobs. Text inputs keep printable
shortcuts as text. In the filter tree, use `Ctrl-P`/`Ctrl-N` to navigate while
typing a search. Existing `j`/`k` review and prompt shortcuts continue to move
between jobs.

## Split-Screen Review

At 140 columns by 36 rows or larger, the TUI automatically places the queue in a
left pane and the selected job in a right detail pane. Moving through the queue
updates the detail pane after a short debounce, so holding `j` or `k` does not
issue a request for every intermediate row.

The detail pane adapts to job state: completed jobs show the rendered review,
running jobs show a live log tail, failed jobs show the error, and queued jobs
show their metadata. When a running job finishes, its log is replaced by the
review automatically.

Press `Tab` to focus the detail pane and `Esc` to return to the queue. Review
actions and scrolling work in the focused detail pane. `Enter` is intentionally
a no-op while the split queue is focused because the detail already follows the
selection. While the queue has focus, mouse clicks focus either pane and the
wheel scrolls the pane below the pointer. When the detail pane has focus,
Roborev releases terminal mouse capture so you can drag to select review text.
Press `Esc` to restore the queue's mouse controls.

While the queue has focus, drag the vertical border between the panes with the
left mouse button to resize the queue. The width persists in
`[tui] split_list_width` in `~/.roborev/config.toml`; set it to `0` to return to
the automatic width. The queue keeps at least 40 columns and the detail pane
keeps at least 60. Dragging is unavailable while the detail pane has focus,
because mouse capture is released there for text selection.

Press `L` to lock the stacked or split preference for the TUI session. To start
every session with one, set `[tui] layout` to `stacked` or `split` in
`~/.roborev/config.toml`. A split preference falls back to stacked when the
terminal is too small and returns when it grows again. Prompt, comment, help,
log, and task screens remain full-screen. When the side-by-side queue is too
narrow for every column, it drops the rightmost ones first but keeps Status and
P/F, so you can still see which reviews failed. If you change the column order,
Status and P/F can drop too.

## Queue Pause

Press `P` in the queue to pause or resume daemon queue processing. Pausing is
global: running jobs continue, but workers do not claim new queued jobs until
the queue is resumed. The same state is controlled from the CLI with:

```bash
roborev daemon pause
roborev daemon resume
```

When paused, the TUI shows a persistent `[PAUSED]` marker in the title so the
state remains visible even with filters or compact mode enabled.
`roborev daemon status` also reports the paused state, and
`roborev daemon status --json` includes a `queue_paused` field.

## Log View

Press `l` from the queue view, review view, or prompt view to open the log
viewer. For running jobs, the view streams live output as it arrives. Logs are
persisted to disk, so they remain available after the job completes and across
daemon restarts.

| Key | Action |
|-----|--------|
| `Up`/`k`/`Ctrl-P`, `Down`/`j`/`Ctrl-N` | Scroll output |
| `PgUp`/`u`, `PgDn`/`d` | Page through output |
| `Home`, `g` or `gg` | Jump to top (disables follow mode) |
| `End`, `G` | Jump to bottom (enables follow mode) |
| `Left`, `Right` | Previous/next job log |
| `i` | Expand or collapse the full command line |
| `x` | Cancel running job |
| `?` | Show all commands |
| `Esc`, `q` | Back to previous view |

The log view features:

- **Follow mode**: When a job is still running, the view polls for new output
    and auto-scrolls to the bottom. Scrolling up disables follow mode; pressing
    `End` or `G` re-enables it.
- **Incremental fetching**: Only new bytes since the last fetch are downloaded,
    keeping the view responsive for long-running jobs.
- **Formatted output**: NDJSON agent output is rendered as compact progress
    lines showing tool calls (file reads, edits, bash commands) with a gutter
    prefix for visual grouping.

Logs are stored in `~/.roborev/logs/jobs/` and can also be viewed from the CLI
with `roborev job log <job-id>`. Use `roborev job log clean` to remove old log
files.

## Filtering

Press `f` to open the unified filter view, which shows repos as a tree with
expandable branch children. Press `b` to open the filter with branches already
expanded for the most relevant repo (active filter > current directory > first
repo).

| Key | Action |
|-----|--------|
| `Up`/`Ctrl-P`, `Down`/`Ctrl-N` | Navigate tree |
| `Right` | Expand repo to show branches |
| `Left` | Collapse repo (works during search too) |
| `Enter` | Apply selected filter |
| Type text | Search repos and branches |
| `Backspace` | Delete search character |
| `Esc` | Close filter |

Branches are lazy-loaded: they fetch from the daemon when you expand a repo or
type a search. Searching triggers background branch loads for all repos so
matches include branches you haven't expanded yet.

The current working directory's repo sorts to the top of the tree, and its
current branch sorts to the top of that repo's branch list.

To start the TUI with closed items already hidden, set
`hide_closed_by_default = true` in `~/.roborev/config.toml`.

When you start the TUI inside a git checkout, it filters the queue to that
checkout's repository and branch by default, including in linked worktrees.
Outside a checkout, it shows every repo.

- `filter_repo = false` in the `[tui]` section turns off the repository filter.
- `filter_branch = false` in the `[tui]` section turns off the branch filter.
- Auto-filters can be cleared with `Esc`.
- CLI flags (`--repo`, `--branch`) take priority and lock the filter. `Esc`
    skips locked filters.

To show all repositories and branches at startup, add this to
`~/.roborev/config.toml`:

```toml
[tui]
filter_repo = false
filter_branch = false
```

Starting with 0.70.0, the old top-level `auto_filter_repo` and
`auto_filter_branch` settings no longer apply. Replace them with the `[tui]`
settings above. Roborev removes the old keys the next time it saves the config.

See [Configuration](/docs/configuration/) for the full settings reference.

Pressing `h` toggles the hide-closed filter for the current session without
changing the config.

`Esc` clears filters one layer at a time in the order they were applied. Press
`h` again to toggle hide-closed off directly.

## Distraction-Free Mode

Press `D` in the queue view to toggle distraction-free mode. This hides the
status line, table header, scroll indicator, and help footer, leaving only the
title and the job list. Status messages, such as "Copied to clipboard", briefly
replace the title. Useful for focusing on reviews when screen space is limited.

The same compact layout activates automatically when the terminal height is
below 15 rows.

Distraction-free mode always uses the stacked single-column layout, even on
terminals large enough for the split view; toggling it off restores the split
view when the terminal fits.

## Column Customization

Press `o` in the queue or tasks view to open the column options modal. From
there you can reorder columns or toggle their visibility.

Custom column order is saved to `column_order` (queue) and `task_column_order`
(tasks) in `~/.roborev/config.toml`. Hidden columns are saved to
`hidden_columns`, which accepts these names: `ref`, `branch`, `repo`, `agent`,
`review_type`, `queued`, `elapsed`, `status`, `pf`, `closed`, `session_id`,
`requested_model`, `requested_provider`, `cost`, `reasoning`, `findings`. When
`hidden_columns` is not set, the Session, Req Model, and Req Provider columns
are hidden by default. To show separator lines between columns, set
`column_borders = true`.

The Findings column is visible by default. It shows Critical and High findings
together, followed by Medium and Low, for example `1/2/0`. Structured review
JSON gives exact counts, including findings below the configured minimum
severity. Reviews without usable structured JSON show `-`; Markdown output is
not parsed for counts. A valid structured review with no findings shows `0/0/0`.
Panel parents and members show counts from their own reviews. On narrow
terminals, the existing column drop rules may hide Findings to keep the
remaining cells readable.

The Reasoning column shows the recorded reasoning effort, such as `xhigh`,
separately from the model. It is visible by default. Jobs with no recorded
reasoning show `—`.

The Review Type column identifies standard reviews as `default` and shows the
configured name for specialized or custom reviews. Panel synthesis rows show
`panel`, while expanded panel members show their configured reviewer names. This
column stays visible during automatic narrowing while panel members are
expanded. Review details show the base review type and a separate `Reviewer:`
label for panel members.

The queue displays two separate status columns:

- **Status**: The job's lifecycle state: Queued (yellow), Running (blue), Done
    (default), Error (orange), Canceled (gray).
- **P/F**: The review verdict, shown once the review completes: Pass (green) or
    Fail (red). This reflects whether the code review found issues, not whether
    the job itself errored. A job can finish successfully (Status = Done) with a
    Fail verdict if the reviewer flagged problems.

For a commit review with no resolvable branch, the Branch column displays
`(detached @ <shortsha>)` instead of an empty value. The label is display-only;
branch filtering continues to group the review under `(none)`.

The default-visible "Cost" column shows the model-pricing estimate from
[agentsview](/docs/commands/#token-usage) for jobs that have reported usage. The
cell stays blank for unpriced models, for jobs whose usage has not been fetched
yet, or on AgentsView versions without cost support.

For panel parent rows, the cost column shows known member costs as soon as they
are available, including while other members are still running or unpriced.
After synthesis reports usage, synthesis cost is added to the parent value.
Until every member reports cost, the value is a lower-bound estimate.

The queue status line also shows approximate aggregate cost for the active
filter scope when the scope contains jobs where an agent ran. This is the same
lower-bound coverage model as `roborev report cost`: if only some eligible jobs
are fully priced, the status line includes the priced-job coverage.

## Mouse Interactions

Mouse support is enabled by default. Click to select rows, double-click to open
a review, and use the scroll wheel to navigate lists.

To disable mouse interactions globally, set `mouse_enabled = false` in
`~/.roborev/config.toml`. You can also toggle this from within the TUI by
pressing `o` to open the options menu and toggling "Mouse interactions". The
change takes effect immediately and is persisted to your config file.

## Review View

Press `Enter` on a job to view its review.

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/tui-review.svg" alt="roborev TUI review detail view" loading="lazy">
</figure>

| Key | Action |
|-----|--------|
| `Up`/`k`, `Down`/`j` | Scroll content |
| `Left`/`h`, `Right`/`l` | Previous/next review (loads more if at end) |
| `PgUp`, `PgDn` | Page through content |
| `a` | Toggle closed |
| `c` | Add comment |
| `y` | Copy review to clipboard |
| `e` | Expand or collapse hidden findings |
| `x` | Cancel running/queued job |
| `r` | Rerun completed/failed/canceled job with its stored agent |
| `F` | Open inline fix panel (requires [`advanced.tasks_enabled`](/docs/advanced/background-tasks/)) |
| `l` | View job log |
| `p` | Switch between review/prompt |
| `m` | View commit message |
| `?` | Show all commands |
| `Esc`, `q` | Back to queue |

In the inline fix panel, press `Ctrl+P` to toggle **Plan first**, then `Enter`
to submit. Planning runs in a separate disposable worktree and stores its text
before implementation starts. Completed results show Plan and Implementation
sections. The toggle resets when you submit or close the panel.

## Background Tasks

The TUI includes an optional workflow for running fix jobs, applying patches,
and rebasing directly from the terminal. This is disabled by default. To enable
it, set `tasks_enabled = true` under the `[advanced]` section in
`~/.roborev/config.toml`, or turn on Tasks workflow in the options menu (`o`),
which changes the same setting.

See [Background Tasks](/docs/advanced/background-tasks/) for the full reference.

!!! note

    Most users should address review findings from their coding agent session using
    [`/roborev-fix`](/docs/guides/agent-skills/) or
    [`roborev fix`](/docs/commands/#fixing-reviews). The background tasks workflow
    is intended for users who prefer to manage fixes entirely within the TUI.

## Prompt View

Press `p` from the queue view or review view to see the prompt that was sent to
the agent, along with the command line used to invoke it.

| Key | Action |
|-----|--------|
| `Up`/`k`, `Down`/`j` | Scroll content |
| `Left`/`h`, `Right`/`l` | Previous/next prompt |
| `PgUp`, `PgDn` | Page through content |
| `i` | Expand or collapse the full command line |
| `p` | Switch between prompt/review |
| `?` | Show all commands |
| `Esc`, `q` | Back to queue |

The prompt header shows the job ID, git ref, and agent. Below the header, the
full command line used to run the agent is wrapped by default; press `i` to
collapse it to one truncated line or expand it again. The Log view starts
collapsed, and its `i` toggle is independent from the Prompt view.

## Copying Reviews

Press `y` to copy the review content to your clipboard. This works from both the
queue view (on completed jobs) and the review detail view.

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/tui-copy.svg" alt="roborev TUI copy review to clipboard" loading="lazy">
</figure>

The copied content includes a metadata header for reference:

```
Review #42 /path/to/repo abc1234
[review content...]
```

A "Copied to clipboard" message confirms the action. The primary use case is
pasting the review into an AI coding agent session (like Claude Code) to address
the findings. Other uses include sharing with teammates, pasting into issue
trackers, or including in PR descriptions.

On Linux without a clipboard tool, and over SSH, `y` sends the review to your
terminal's clipboard instead, and "Sent to terminal clipboard" confirms it. Some
terminals, GNU screen, and tmux by default may not pass this request through, so
paste can keep the old clipboard content. If that happens in a local session,
install `wl-clipboard` on Wayland or `xclip` on X11, then reopen the TUI. Over
SSH, the TUI always uses the terminal's clipboard, so turn on clipboard access
(OSC52) in your terminal, and in tmux run `set -g set-clipboard on`.

## Viewing Commit Messages

Press `m` from either the queue view or review detail view to see the full
commit message for the selected job. This is useful for understanding the
context of the changes being reviewed.

## Keyboard Commands

Press `?` at any time to toggle the commands overlay. This displays all
available shortcuts for the current view.

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/tui-help.svg" alt="roborev TUI keyboard commands" loading="lazy">
</figure>

## Review Screen Layout

The review detail view shows:

```
Review #42 myrepo (codex: gpt-5.5)
/path/to/repo abc1234 on feature-branch
Review type: default | Reasoning: xhigh Verdict: Pass [CLOSED]
Queued: 2026-11-20 15:00 | Finished: 2026-11-20 15:04 | Took: 3m12s
```

- **Line 1**: Review identity: job ID, repo name, agent and model (if explicitly
    configured)
- **Line 2**: Location: repo path, git ref, branch
- **Line 3**: Review type, recorded reasoning, verdict and closed state. Missing
    reasoning displays as `—`.
- **Line 4**: Timing: when the job was queued and finished, in local time, and
    how long it ran. A job still running shows its start time instead.

## Verdicts

Reviews display a **Verdict** (Pass/Fail) parsed from the AI response:

- **Pass** (green): Code review passed with no issues
- **Fail** (red): Issues found that need attention

## Rich Markdown Rendering

Reviews and prompts are rendered with full Markdown formatting directly in the
terminal. Code blocks display with syntax highlighting, and headings, lists,
bold, italic, and inline code all render with appropriate styling.

Code blocks are displayed without word-wrapping. Long lines are truncated to the
terminal width so diffs and code snippets stay readable. Prose text outside code
blocks is word-wrapped naturally.

### Tab Width

Tabs in code blocks are expanded to spaces for consistent display. The default
width is 2 spaces. To change it, set `tab_width` in `~/.roborev/config.toml`:

```toml
tab_width = 4  # Expand tabs to 4 spaces (default: 2, range: 1-16)
```

### Terminal Escape Sanitization

Review content from AI agents is sanitized before display. Color and style codes
(SGR) are preserved, but potentially harmful escape sequences (cursor movement,
terminal title changes, screen clearing) are stripped. This prevents untrusted
content from interfering with your terminal.

## Adaptive Colors

The TUI automatically adapts to light and dark terminals. Colors are selected
based on your terminal's background to ensure readability in both environments.
In Windows Terminal, the TUI requests the background color after its input loop
starts and applies the palette when the terminal replies. It stays responsive
while waiting; if no reply arrives, it keeps the default dark palette.

To override auto-detection, set the `ROBOREV_COLOR_MODE` environment variable:

```bash
ROBOREV_COLOR_MODE=dark roborev tui    # Force dark palette
ROBOREV_COLOR_MODE=light roborev tui   # Force light palette
ROBOREV_COLOR_MODE=none roborev tui    # Strip all colors
```

`NO_COLOR` is honored across all TUI screens, including review and prompt detail
views. When set, all ANSI color sequences are stripped. See
[Color Mode](/docs/configuration/#color-mode) for details.

## Version Mismatch Warning

If the TUI binary version differs from the running daemon version, a persistent
red banner displays at the top of the screen. This prevents confusing behavior
from stale binaries (common in post-commit hooks). Restart the daemon with
`roborev daemon restart` to resolve.

## Workflow

The TUI is designed around a review, address, close cycle:

1. Run `roborev tui` to open the interface
1. Navigate to open reviews needing attention
1. Press `Enter` to read the full review
1. Address the findings: copy the review (`y`) into your agent, use
    `/roborev-fix`, or run `roborev fix`
1. Press `a` to mark the review as closed
1. Use `h` to hide closed items and focus on what remains

Open reviews are your backlog. When the queue is clear, every commit on your
branch has been reviewed and every finding has been addressed.

## Control Socket

The TUI exposes a Unix domain socket for programmatic interaction by external
tools. The socket uses a newline-delimited JSON protocol: send a JSON request,
receive a JSON response.

On startup, the TUI writes runtime metadata to `~/.roborev/tui.{PID}.json`
containing the PID, socket path, daemon server address, and on Linux a process
identity. External tools can read this file to discover running TUI instances.

### Query Commands

| Command | Description |
|---------|-------------|
| `get-state` | Current view, filters, hide-closed state, selected job ID, job counts, layout, focus |
| `get-filter` | Active repo and branch filters with lock status |
| `get-jobs` | List of visible jobs (ID, agent, status, repo, branch, verdict) |
| `get-selected` | Currently selected job and whether it has a review |

### Mutation Commands

| Command | Description |
|---------|-------------|
| `set-filter` | Set repo and/or branch filter (resolves display names to paths) |
| `clear-filter` | Set `repo` or `branch` to `true` in `params` to clear that filter. Omit `params` or send `{}` to clear both. If a filter it would clear was set with `--repo` or `--branch` at startup, the command returns an error and clears neither. |
| `set-hide-closed` | Toggle hide-closed state |
| `select-job` | Select a job by ID (rejects jobs hidden by filters) |
| `set-view` | Switch between `queue` and `tasks` views |
| `close-review` | Toggle closed state for a job |
| `cancel-job` | Cancel a running or queued job |
| `rerun-job` | Rerun a completed, failed, or canceled job with its stored agent |
| `quit` | Terminate the TUI (works even with `--no-quit`) |

### Protocol

Send a request as a single JSON line:

```json
{"command": "get-state"}
{"command": "set-filter", "params": {"repo": "myrepo", "branch": "main"}}
{"command": "close-review", "params": {"job_id": 42}}
```

The control socket's `rerun-job` command does not accept an agent override. It
uses the same default rerun path as lowercase `r`.

Responses include an `ok` field, optional `error`, and optional `data`:

```json
{"ok": true, "data": {"view": "queue", "job_count": 15, "layout": "split", "focus": "list", ...}}
{"ok": false, "error": "job not found"}
```

The `get-state` response's `layout` field is always `"stacked"` or `"split"`.
`focus` is only meaningful in split layout: it's `"list"` or `"detail"` when
`layout` is `"split"`, and an empty string otherwise.

### Example

```bash
# Find the socket path from runtime metadata
SOCKET=$(python3 -c "import json,glob; f=glob.glob('$HOME/.roborev/tui.*.json')[0]; print(json.load(open(f))['socket_path'])")

# Query current state
echo '{"command":"get-state"}' | nc -U "$SOCKET"

# Set filter to a specific repo
echo '{"command":"set-filter","params":{"repo":"myproject"}}' | nc -U "$SOCKET"
```

### Security

The control socket is created with `0600` permissions so only the owning user
can connect. The socket directory uses `0700` permissions. Stale sockets from
dead processes are cleaned up automatically via PID liveness checks.

## See Also

- [Commands Reference](/docs/commands/): Full command list
- [Responding to Reviews](/docs/guides/responding-to-reviews/): Add comments to
    reviews
- [Event Streaming](/docs/advanced/streaming/): Programmatic access to events
