---
last_edited: 2026-12-22
title: Command Cheat Sheet
description: Quick reference for all roborev commands and flags
---

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/cli-help.svg" alt="roborev help output" loading="lazy">
</figure>

Run `roborev --help` for a self-contained agent workflow, grouped commands,
repository and server selection, output modes, and exit codes. Every visible
command has an example; `roborev <command> --help` describes its local flags.
Subcommands list inherited flags compactly; root help has full descriptions.

## Command groups and migration

Use `job` to find and read review jobs, wait for results, and resolve findings.
`report` summarizes activity and costs. `daemon` controls the process and queue;
`hook` manages Git hooks, while `agent` manages provider checks, skills and
coding-agent harness hooks. `storage` holds repair and migration commands. The
main workflows remain `review`, `fix`, `refine`, `analyze`, and `run`.

| Previous command | Preferred command |
| --- | --- |
| `list` (`ls`) | `job list` (`job ls`) |
| `show` | `job show` |
| `wait` | `job wait` |
| `search` | `job search` |
| `comment`, `respond` | `job comment` |
| `close` (`address`, `resolve`) | `job close` (`job address`, `job resolve`) |
| `cancel` | `job cancel` |
| `stream` | `job stream` |
| `log`, `log clean` | `job log`, `job log clean` |
| `compact` | `job compact` |
| `status` | `daemon status` |
| `pause` | `daemon pause` |
| `unpause` | `daemon resume` |
| `install-hook`, `install-hook repair` | `hook install`, `hook install repair` |
| `uninstall-hook` | `hook uninstall` |
| `check-agents` | `agent check` |
| `skills <action>` | `agent skills <action>` |
| `agent-hook <action>` | `agent hook <action>` |
| `snooze` | `agent hook snooze` |
| `summary` | `report summary` |
| `cost` | `report cost` |
| `insights` | `report insights` |
| `backfill-tokens` | `storage backfill-tokens` |
| `backfill-verdicts` | `storage backfill-verdicts` |
| `legacy-reviews <action>` | `storage legacy-reviews <action>` |
| `signing-init` | `signing init` |

Every previous spelling remains accepted for at least one release, including its
flags and subcommands. These compatibility commands are hidden from help and
completion. A successful legacy invocation prints a migration notice to stderr.
Successful stdout, JSON payloads, exit codes and daemon requests retain their
existing contracts. Failed JSON commands keep a single error envelope; quiet
commands and harness hook callbacks do not print migration notices. Installed
Git and agent hooks continue to work without reinstalling them. HTTP routes, MCP
tools and daemon protocol names have not changed.

Regenerate shell completions with `roborev completion <shell>` to discover the
new groups. Use `roborev job --help` or another group's help to find its
actions.

## Find a command

Describe a task to find relevant commands without walking the help tree:

```bash
roborev cli search "review uncommitted changes"
roborev cli search add a note to a review --json
roborev cli search "show agent output log" --limit 3
```

Search reads the command tree locally. It needs no repository, configuration,
daemon, credentials or network. It returns five commands by default; `--limit`
accepts 1–20. Text output includes a help hint. `--json` returns `query` and
`results`, with `command`, `summary` and `usage` for each result. No matches is
success with an empty result list. Missing or blank tasks and invalid limits
exit with code 2.

Results use the preferred command paths. Hidden compatibility commands,
help-only groups, interactive UIs and internal hook/server entry points are
excluded. `roborev cli` shows discovery help. To search completed review
content, use `roborev job search` instead.

## Direct CLI workflow

Run these from your git checkout. Replace job `42` with the job ID printed by
`review` or `list`:

```bash
roborev cli search "review uncommitted changes"
roborev doctor
roborev init
roborev review HEAD
roborev job wait --job 42
roborev job show --job 42
roborev fix 42
roborev job comment --job 42 "Fixed and verified the findings"
roborev job close 42
```

`fix` runs a foreground agent that can edit and commit code and requests a
review of the fix commit. `fix --list` previews work, and `refine` automates
repeated review and fix cycles.

### IDs, repositories and servers

Job IDs are positive integers scoped to the selected daemon. `show`, `wait`, and
`comment` try a local git ref first, then a numeric job ID; add `--job` to force
a job ID. `show` and `wait` default to `HEAD`. `fix`, `close`, and `cancel` take
job IDs; `review` takes git refs.

Start in the repository checkout. Where supported, `--repo` chooses a path,
stored repository identity, or filter as described by that command. Outside a
checkout, `list` also discovers repositories in immediate child directories. For
`job list`, `report cost`, and `report summary`, `--repo` must point to a
registered repository; `doctor --repo` also accepts a new Git checkout. Without
`--server`, commands discover the local daemon through its runtime file under
`ROBOREV_DATA_DIR` (default `~/.roborev`) and start it when needed. `doctor`
diagnoses setup. MCP readiness checks may start the configured server and
daemon, and Codex may create its own state and bundled skills.

`--server` selects an existing loopback address, `unix://` socket, or remote
HTTPS base URL. The CLI does not start or replace explicit targets. Remote HTTPS
supports `list`, `show --job`, `wait --job`, and `stream`, with configured
signing credentials and repository grants; foreground fixes and daemon
management need local access. Remote commands do not resolve local git refs.

```bash
roborev --server 127.0.0.1:7373 list
roborev --server https://reviews.example.com list
roborev --server https://reviews.example.com show --job 42
```

### Output, errors and exit codes

Output flags belong to commands. There is no global `--json` or `--agent`. For
example, `job list --json` includes job status and verdict, while
`job show --json` returns the review record with its stored document.
`search --agent` prints concise text; the `--agent` flags on review, fix and
setup commands select an AI provider or integration profile. Export commands
emit JSON through their own `--format` option.

For an open failed local review, `job show` adds a stderr `hint:` with the
comment-and-close step, and `job show --json` adds a `hints` entry with code
`review_open`. For a panel member, the hint targets the run's synthesis parent,
since that is the review `job list --open` reports, and is omitted once the
parent is closed. Both follow-up commands retain an explicit local `--server`
selection. Remote history is read-only and omits this hint.

`job list --json` and `daemon status --json` omit stored prompts from finished
jobs. Queued and running jobs keep their prompts. Read a stored prompt with
`roborev job show --prompt --job <id>`, including failed and canceled jobs.

A skipped job prints its skip reason and exits 0. When a job has no review for
any other reason, `job show` exits 1 with an error that gives the job's state,
unless `--prompt` finds a stored prompt to print. A queued or running job's hint
points to `roborev job wait --job <id>`. A canceled job says so, and a failed
job includes its failure reason. For a commit or no argument (HEAD), `job show`
reports the state of the commit's newest review job. Inside a repository,
`no review found` means the commit has no review job. A job ID the daemon does
not know reports `job <id> not found`.

Errors go to stderr and include an actionable recovery hint. Commands supporting
`--json` emit a JSON error envelope with `error.code`, `error.message`,
`error.hint`, and `error.exit_code`. `search --agent` uses a separate `Hint:`
line; human errors use `hint:`. Quiet and hook commands keep their reduced
output.

| Code | Meaning |
| --- | --- |
| 0 | Success, including displaying a completed FAIL review with `show`. |
| 1 | Runtime failure, failed diagnosis, or a completed FAIL verdict from a waiting review command. |
| 2 | Invocation error, such as unknown flags, missing arguments, or incompatible flags. |
| 3 | Export cursor can no longer be resumed; discard the cursor and backfill. |
| 4 | Invalid user-supplied value. |

A blank value that would widen what a command changes or uploads is refused,
such as `--min-severity="$LEVEL"` with `LEVEL` unset. Leave the option off to
get its default.

### Environment

| Variable | Purpose |
| --- | --- |
| `ROBOREV_DATA_DIR` | Local config, runtime, database and logs; default `~/.roborev`. |
| `ROBOREV_AUTH_KEY` | Shared daemon auth key when neither `auth_key` nor `auth_key_file` is set in global config; see [Daemon authentication](/docs/configuration/#daemon-authentication). |
| `ROBOREV_AUTH_KEY_FILE` | Path to an owner-only file containing the daemon auth key; cannot be set alongside `ROBOREV_AUTH_KEY`. |
| `ROBOREV_COLOR_MODE` | Color theme: `auto`, `dark`, `light`, or `none`. |
| `NO_COLOR` | Disable color output. |
| `ROBOREV_TELEMETRY_ENABLED` | Set to `0` to turn off usage telemetry. |
| `VISUAL`, `EDITOR` | Editor opened by `comment` when no message is supplied; `VISUAL` wins, and flags such as `code --wait` work. |
| `GH_TOKEN`, `GITHUB_TOKEN` | GitHub authentication for CI commands. |
| `GITLAB_TOKEN`, `GL_TOKEN` | GitLab authentication for CI commands. |

The [configuration reference](/docs/configuration/) covers provider settings and
the [README](https://github.com/kenn-io/roborev#environment-variables) lists
specialized hook and sync overrides.

## Essentials

If the repository already has a `post-commit` hook, `roborev init` adds its
review command only when the hook is a shell script. Make a hook in another
language, such as Python or Node, run `roborev post-commit` itself. On macOS and
Linux, Git skips a hook that isn't executable, so run `chmod +rx` on it. Run
`roborev doctor` to check whether Git can run the hook and whether it calls
roborev.

```bash
roborev init --agent codex    # Initialize repo + daemon + hook
                                 # --no-daemon: skip auto-starting daemon
roborev fix                      # Fix open reviews
roborev daemon status            # Check daemon, web UI, and queue
roborev job search "query"           # Search completed review history
roborev daemon pause                    # Pause queue processing
roborev daemon resume                  # Resume queue processing
roborev job cancel 42          # Cancel one queued or running job
roborev report summary                  # Aggregate review statistics
roborev report cost                     # Approximate aggregate review cost
roborev report insights                 # Analyze review patterns
roborev report experiment <id>          # Compare enrolled experiment arms
roborev tui                      # Interactive terminal UI
                                 # --repo: pre-filter to repo
                                 # --branch: pre-filter to branch
                                 # --no-quit: suppress keyboard quit
                                 # --control-socket: custom socket path
roborev ui                       # Open the native browser application
roborev ui 42                    # Open browser review detail for local job 42
roborev version                  # Show version
roborev version --json           # Show stable machine-readable version data
roborev doctor                   # Diagnose setup and configuration problems
```

If `.roborev.toml` already exists, `roborev init --agent codex` doesn't change
it. To set this repo's default agent, set `agent = 'codex'` in `.roborev.toml`,
above any `[section]`. Workflow settings in `.roborev.toml`, like
`review_agent`, override that default.

When the binary was built without the production web assets, the human-readable
`roborev version` output appends
`(no embedded web assets; reinstall from an official release or build with 'make build')`
to the version line.

### Version JSON contract

`roborev version --json` prints one JSON object and exits successfully without
requiring a repository or a running daemon:

```json
{"name":"roborev","version":"v0.62.1","web_assets":true}
```

The stable fields are:

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Canonical tool name; always `roborev` |
| `version` | string | Build version, using the release semantic version for release builds |
| `web_assets` | bool | Whether this binary embeds the production web assets required to serve the [browser UI](/docs/web-ui/) |

Consumers should ignore additional fields so the contract can grow compatibly.

## Reviewing Code

```bash
# Single commits
roborev review                   # Review HEAD
roborev review HEAD~1             # Review specific commit

# Commit ranges
roborev review HEAD~2 HEAD     # Review range (inclusive)
roborev review --since HEAD~1  # Review since commit (exclusive)
roborev review --since HEAD~5    # Review last 5 commits

# Branch reviews
roborev review --branch          # All commits since diverged from main
roborev review --branch=feature-xyz     # Review a specific branch
roborev review --branch --base develop  # Against specific base

# Uncommitted changes
roborev review --dirty           # Review working tree

# Review types
roborev review --type security   # Security-focused review
roborev review --type design     # Design-focused review
roborev review --type lookahead  # Time-series look-ahead bias review
roborev review --type test-value # Find tests that add no value
roborev review --type exhaustive # Default review that reports every supportable finding
roborev review --type goal       # Superpowers spec/plan and open Kata graph

# Review panels
roborev review --branch --panel branch_final  # Run a named review panel
roborev review --branch --panel none          # Force single-agent review
```

If every uncommitted file is excluded from review, `--dirty` stops with an error
that says how many files were excluded, unless one is a dependency file such as
`package-lock.json`. See
[Exclude Patterns](/docs/configuration/#exclude-patterns).

| Flag | Description |
|------|-------------|
| `--all` | Show low-severity and unlikely findings with `--wait` (local reviews always show all findings) |
| `--wait` | Block until review completes (intended for CI, scripting, and orchestrators; not recommended in interactive agent sessions) |
| `-q, --quiet` | Suppress informational output and usage, but still show runtime errors |
| `--branch [name]` | Review all commits on branch since base (optionally specify branch name) |
| `--base <branch>` | Base branch for `--branch` comparison (default: auto-detect) |
| `--agent <name>` | Use a specific agent for review: a built-in (`codex`, `claude-code`, `gemini`, `copilot`, `opencode`, `cursor`, `kiro`, `kilo`, `droid`, `pi`, `grok`, `muse`, `omp`) or a configured ACP agent |
| `-m, --model <model>` | Model to use (format varies by agent) |
| `--type <type>` | Review type (`security`, `design`, `lookahead`, `test-value`, `exhaustive`, `goal`); `goal` reviews Superpowers intent artifacts. Runs a single-agent review even when `default_panel` is configured; with `--panel <name>`, the panel's members use their own types |
| `--spec <path>` | Design spec for `--type goal`; omit for unambiguous discovery |
| `--plan <path>` | Linked implementation plan for `--type goal` |
| `--reasoning <level>` | Set a reasoning level; prefer exact `low`/`medium`/`high`/`xhigh`/`max`, while legacy presets remain supported. See [Reasoning Levels](/docs/configuration/#reasoning-levels) |
| `--fast` | Legacy shorthand for `--reasoning fast` |
| `--min-severity <level>` | Lowest severity that fails the review (`low`/`medium`/`high`/`critical`); lower findings are still reported |
| `--panel <name or none>` | Run a named review panel. Use `none` to bypass configured defaults |
| `--local` | Run review locally without the daemon (streams output to console) |
| `--repo <path>` | Specify repository path |

See: [Reviewing Code](/docs/guides/reviewing-code/)

For compatibility with Git hooks, `review --quiet` exits successfully outside a
Git repository and skips automatic Git hook installation and upgrades. These
exceptions do not apply to `--type goal`.

Daemon-backed `review --wait` folds low-severity and unlikely findings unless
you pass `--all`. The verdict and exit code include the hidden findings.
`review --local` streams the full review without folding. Both exit 1 when the
verdict is fail or the review can't finish, and 0 when it passes or is skipped.

A commit or range review is skipped when its diff is empty after
[file exclusions](/docs/configuration/#exclude-patterns), for example an empty
commit or a docs-only commit in a repo that excludes `*.md`. No agent runs, the
job gets the `skipped` status with a reason, and `--wait` prints
`Skipped: nothing to review ...` and exits 0. A skip has no verdict, so it is
neither a pass nor a failure. Changes to dependency lockfiles still count,
because the prompt lists them.

To review a range, pass its oldest commit, then a later commit on the same line
of history. The review includes both. Passing the same commit twice reviews that
commit. `roborev review` exits with a usage error, without starting a review,
when you pass:

- more than two commits
- an empty commit argument
- a first commit that isn't an ancestor of the second, such as one on another
    branch
- a positional commit together with `--sha`
- a commit together with `--dirty`, `--branch`, or `--since`
- an empty `--since=` or `--branch=`, for example from an unset shell variable.
    For the current branch, use `--branch` alone.
- an empty `--base=` with `--branch`. To detect the base automatically, omit
    `--base`.

In a shallow clone, a review fails when the clone's history stops at the commit,
or at `<start>` in `roborev review <start> <end>`, even if its parent was
fetched separately. This includes `--local` and
`roborev ci review --ref <commit>`. Fetch more history with
`git fetch --deepen=<n>`, or review a later commit.

For spec-only review, linked plan selection, automatic polling and the Kata
candidate gate, see
[Superpowers Intent Reviews](/docs/integrations/goal-review/). Goal reviews
support Pi and Claude Code and reject commit selectors and panels.

## Waiting for Reviews

```bash
roborev job wait                     # Wait for most recent job for HEAD
roborev job wait abc123              # Wait for most recent job for commit
roborev job wait 42                  # Job ID (if "42" is not a valid git ref)
roborev job wait 42 43 44            # Wait for multiple jobs
roborev job wait --job 42            # Force as job ID
roborev job wait --sha HEAD~1        # Wait for job matching HEAD~1
roborev job wait --quiet             # Suppress output (for hooks/agents)
```

| Flag | Description |
|------|-------------|
| `--all` | Show low-severity and unlikely findings |
| `--sha <ref>` | Git ref to find the most recent job for |
| `--job` | Force argument to be treated as job ID |
| `-q, --quiet` | Suppress output (exit code only) |

Unlike `roborev review --wait`, this does not enqueue a new review. It waits for
an already-running job, making it useful when a post-commit hook has already
triggered the review. A single job shows its review, folding low-severity and
unlikely findings by default. Use `--all` to show every finding. Multiple jobs
report status only. For interactive workflows, use `roborev tui` to browse
completed reviews.

`job wait`, `review --wait`, and `review --type goal --wait` keep waiting when a
status check temporarily fails or the daemon restarts on the same address. If
the daemon stays unreachable for 10 minutes, they exit 1 with the job ID; the
job may still be running.

If the local queue pauses while your job is queued, these commands show how to
resume it and keep waiting. So do `run --wait`, `analyze --wait`,
`analyze --fix`, `compact --wait`, and `report insights`. `--quiet` hides the
message. `job wait` also omits it for multiple jobs or a remote daemon.

See: [Reviewing Code](/docs/guides/reviewing-code/)

## Viewing Reviews

```bash
roborev job show                     # Show review for HEAD
roborev job show HEAD~1               # Show review for commit
roborev job show 42            # Show review by job ID
roborev job show --job 42          # Force interpretation as job ID
roborev job show --prompt 42   # Show the prompt sent to the agent
roborev job list                     # List jobs for current repo/branch
roborev job list --all-branches      # List jobs for every branch in the current repo
roborev job list --open              # List open reviews; failed and canceled
                                 # jobs are excluded unless --status
                                 # selects them
roborev job list --closed            # List only closed reviews
roborev job list --analysis-type refactor # List recorded refactor analyses
roborev job list --file pkg/a.go     # List analyses that recorded this file
roborev tui                      # Interactive terminal UI
roborev tui --repo --branch      # Pre-filtered to current repo+branch
roborev ui                       # Open the browser review workspace
roborev ui 42                    # Deep-link to browser review detail
roborev job log 42             # View job log
```

| Flag | Description |
|------|-------------|
| `--job` | Force interpretation as job ID |
| `--all` | Show low-severity and unlikely findings |
| `--prompt` | Show the prompt sent to the agent instead of the review output |
| `--json` | Output as JSON for machine-readable workflows |
| `--analysis-type <name>` | Filter by the recorded `roborev analyze` type |
| `--file <path>` | Filter by an exact recorded repository-relative file path; repeatable |

When the latest review of a commit was skipped, for example because every
changed file is excluded, `roborev job show` prints the skip reason instead of
reporting no review. This works for a job ID, a commit, or no argument (HEAD).
`--json` returns the job with `status` `skipped`, its `skip_reason`, and no
verdict.

If a commit has no review of its own, `job show` and `job wait` use the newest
review of a range ending at that commit.

Local `job show HEAD` and `job wait HEAD` select the newest review job for that
commit across checkouts of the
[same repository](guides/repository-management.md#multiple-clones), ignoring
[automatic design reviews](/docs/configuration/#auto-design-review) and the
decisions about whether to run them. Use `--job` to select a specific run,
including either of those.

`roborev job list` includes committed reviews from those checkouts. Pass
`--repo <path>` to list only jobs from one checkout. The list filters to the
current branch by default. Use `--all-branches` to omit the branch filter.
`--all-branches` and `--branch` cannot be combined.

`--status` takes one of `queued`, `running`, `done`, `failed`, `canceled`,
`applied`, `rebased` or `skipped`. An unknown or empty status exits with code
`4`. A repeated `--status` or a positional argument exits with code `2`. Run one
command per status to check several states.

Jobs created by `roborev analyze` record the analysis type and the files that
were supplied to the prompt. File paths use slash separators and are relative to
the repository root. The file filter checks exact array membership, so
`pkg/a.go` does not match `pkg` or `pkg/a.go.bak`. The table adds a `Files`
column when a returned job has recorded files. The human-readable table also
includes a `Verdict` column with `P` for pass, `F` for fail, and `-` when no
verdict is recorded. `Files` remains the last column. Older jobs and pulled jobs
have no analysis metadata.

Analysis jobs also record `analysis_commit_sha` when the prompt contains the
exact contents of tracked files at one commit. Dirty or untracked input and a
path-only prompt leave that field empty. An unresolved commit does not prevent
the job from being queued.

`roborev job list --json` and `roborev job show --json` include `web_url` when
the daemon has an active browser listener. See
[Review links](/docs/integrations/mcp/#review-links) for how to use these URLs.

A local Git ref takes precedence when it has a review. If a positive numeric
argument resolves to a ref with no review, `show` retries it as a job ID and
prints a note on stderr that names the commit and the job. With `--json`, a
failed command leaves out the note so stderr holds only the JSON error. Use
`--job` to skip the ref lookup.

`--prompt` accepts a job ID, a commit, or no argument (HEAD). It also prints the
stored prompt of a queued, running, failed, or canceled job that has no review.

`roborev job show` displays review comments after the review output when
comments exist, matching the layout in the TUI review detail view. For custom
review types, it also prints `Rubric: <type>@<digest>` in the header; see
[Rubric identity](/docs/advanced/custom-review-types/#rubric-identity).

Failed Codex jobs report the final turn error when supplied; raw logs retain
reconnect notices.

When the daemon measured the review input, review details report the reviewed
and excluded file counts. The counts describe change-set paths supplied to and
filtered out of the review input, and a rename counts as two paths. Older
reviews, dirty reviews, prebuilt CI prompts, prompt-native jobs, fix jobs, and
panel synthesis records have no coverage. The prompt sent to the agent remains
unchanged.

`roborev ui` starts the daemon when needed, reads the browser origin and path
prefix from the live daemon runtime, and opens `/reviews` below that prefix when
one is configured. It prints `Opening <url>` before launching the browser, so
you can open the printed URL yourself. An optional positive numeric job ID opens
`/reviews/<job-id>` below the same prefix. Job IDs are local to that daemon's
SQLite database, so a numeric deep link is not portable to another machine even
when review data is synchronized. Authentication tokens are never placed in the
launch URL. The browser listener is enabled on loopback by default, so an
installed release needs no additional configuration for local use: run
`roborev ui` and the application displays the reviews from the same SQLite
database used by the CLI and terminal UI.

See [Browser UI](/docs/web-ui/) for analytics definitions, remote HTTPS access,
and the production Tailscale Serve setup.

For panel parent reviews, `roborev job show` also displays a one-line reviewer
summary. `roborev job show --json` includes an additive `panel` object on both
synthesis parents and panel members, with the run UUID, panel name, synthesis
job ID, and member reviewer statuses; on a member, `synthesis_job_id` names the
parent to comment on and close.

See: [Terminal UI](/docs/integrations/tui/)

!!! tip

    Press `l` in the TUI to open the log viewer for any job (running or completed).

## Searching Review History

```bash
roborev job search "retry provider failures" --agent
roborev job search "database is locked" --lexical
roborev job search "shutdown race" --semantic --repo roborev
roborev job search "authentication" --branch main --since 720h --verdict fail --open
roborev job search "deadlock" --limit 10 --json
```

Search covers all repositories in the local review database unless `--repo` is
set. It does not infer a repository from the current directory. Results are
grouped so one multi-agent panel occupies at most one result slot, while the
returned job ID and excerpt identify the panel member that matched.

| Flag | Description |
|------|-------------|
| `--repo <path-or-name>` | Filter by repository path, name, or registered identity |
| `--branch <name>` | Filter by exact branch name |
| `--since <value>` | Lower bound as a positive Go duration or RFC3339 timestamp |
| `--verdict pass\|fail` | Filter by parsed verdict |
| `--open` | Search open reviews only; mutually exclusive with `--closed` |
| `--closed` | Search closed reviews only; mutually exclusive with `--open` |
| `--limit <n>` | Return 1 to 100 grouped results; default 20 |
| `--lexical` | Local full-text and identifier search; never calls an embedding provider |
| `--hybrid` | Require lexical and semantic retrieval, then combine their ranking |
| `--semantic` | Require semantic retrieval |
| `--agent` | Emit a concise header and one key=value row per result; formatting only |
| `--json` | Emit the daemon search response unchanged; mutually exclusive with `--agent` |

With no mode flag, `auto` uses hybrid search when the current vector generation
is ready. Without embeddings configured, it uses ordinary lexical search. A
configured semantic path that is temporarily unavailable falls back to lexical
with a degradation reason. Quoted and unquoted query words behave the same.
Human output also reports `partial` coverage, bounded semantic retrieval, and
mirror/vector progress. A hexadecimal lexical query from 7 through 40 characters
matches commit SHA prefixes case-insensitively. An unfiltered, empty multi-word
lexical search with complete coverage writes a fewer-words hint to stderr;
`--json` carries its `code` and `message` in `hints` instead.

See [Review History Search](/docs/search/) for mode semantics, Voyage setup,
privacy, freshness, panel grouping, and the HTTP/MCP interfaces.

## Canceling a Job

```bash
roborev job cancel 42                # Cancel job 42 if it is queued or running
```

`roborev job cancel` accepts one positive numeric job ID. It asks the daemon to
cancel that job and prints `Job 42 canceled` when successful. Jobs that have
already reached a terminal state, including done, failed, or canceled jobs,
cannot be canceled and return an error.

## Exporting Reviews

```bash
roborev export reviews
roborev export reviews --profile metadata
roborev export reviews --schema-version 2
roborev export reviews --since 2026-06-01 --until 2026-06-30
roborev export reviews --closed-only --repo github.com/org/repo
roborev export reviews --project my-workspace --limit 1000
roborev export reviews --cursor "$NEXT_CURSOR" --until 2026-07-01
roborev export reviews --updated-since 2026-07-01T00:00:00Z
```

| Flag | Description |
|------|-------------|
| `--format json` | Output format. JSON is the only supported format and the default |
| `--profile content\|metadata` | Export profile. `content` is the default |
| `--schema-version <n>` | Export schema version to request (supported: `2`). Omit to use the connected daemon's current default (`2`); consumers requiring stability across upgrades should pass `--schema-version 2` explicitly |
| `--since <time>` | Inclusive `completed_at` lower bound. Accepts RFC3339 or `YYYY-MM-DD`. Cannot be empty or later than `--until` |
| `--until <time>` | `completed_at` upper bound. RFC3339 is exclusive; `YYYY-MM-DD` includes that full UTC day. Cannot be empty |
| `--cursor <opaque>` | Resume strictly after a previous `next_cursor`. Mutually exclusive with `--since` |
| `--closed-only` | Include only reviews you have marked resolved |
| `--updated-since <time>` | Inclusive `updated_at` lower bound. Accepts RFC3339 or `YYYY-MM-DD`. Combines with every other flag, including `--cursor`. Cannot be empty |
| `--repo <id>` | Repository as exported in `repo`, such as `github.com/org/repo`. Also accepts its HTTPS, `ssh://`, or `git@host:org/repo` remote address. Cannot be empty |
| `--project <name>` | Exact local project/workspace label. Cannot be empty |
| `--limit <n>` | Maximum top-level reviews to emit |

`roborev export reviews` emits one JSON document containing completed reviews.
Both profiles include these fields on each top-level review:

| Field | Type | Meaning |
|-------|------|---------|
| `source_machine_id` | UUID | Machine that ran the review. Omitted when unknown. It differs from `exported_by_machine_id` when sync pulled the review from another machine |
| `exported_by_machine_id` | UUID | Machine running the export |
| `repo` | string | Repository the review belongs to. HTTPS, `ssh://`, and `git@host:org/repo` remotes export as `host/org/repo`, so clones of one repository share a value. A `.roborev-id` value or any other remote address exports unchanged. A repository without a remote exports `local://` plus its path, while older records with no identity export the directory name |

A daemon that predates the machine ID fields omits both.

roborev stores each review as a JSON review document. The default `content`
profile exports that document in two fields, on every top-level review and on
every review nested under `subagents`:

| Field | Type | Meaning |
|-------|------|---------|
| `document` | JSON object or `null` | The stored review document in its canonical form. `null` when the review has no stored document |
| `content` | string or `null` | The Markdown rendering of `document`. `null` when the review has no stored document |

`document` is the canonical form, and `content` is a rendering of it. Use
`document` when you need the summary, verdict, or findings as data.

The `metadata` profile keeps the same review metadata. Both keys stay present,
and `document` and `content` are always `null`. Both profiles include
`non_voting` on each panel member: `true` for advisory members and `false` for
voting members.

A `document` has these members:

| Member | Type | Meaning |
|--------|------|---------|
| `schema_version` | integer | Version of the document format. It is separate from the export `schema_version`. Export `schema_version: 2` writes structured reviews as document version `3` (including reviews stored in older structured versions) and historical unstructured Markdown reviews as version `0` |
| `summary` | string | The reviewer's summary |
| `verdict` | string | The agent's own assessment: `pass`, `fail`, or `unable_to_review`. Omitted when the review stated none, as in some converted historical reviews. The exported top-level `verdict` comes from the findings, not from this value |
| `findings` | array | Zero or more findings |
| `source_labels` | array of strings | Only on combined panel reviews and compact reviews. Names the member or source reviews that findings cite |
| `check` | object | Only when the [CI checker](/docs/integrations/github/#checking-findings-before-posting) ran on the review, and on every [compact review](#consolidating-reviews). Records what it kept and dropped, and why |

Each finding has `severity` (`critical`, `high`, `medium`, or `low`), `problem`,
`fix`, and `location`. `location` is always present and is `null` when the
finding has no location. Findings in a combined panel review also have
`sources`, the 1-based positions in `source_labels` of the reviews that reported
the finding.

The reviewer can mark a minor style or naming suggestion with `nit: true` or a
finding that requires unlikely conditions with `unlikely: true`. The export
omits each flag when false.

Findings also have these members. They are `null` when the review that produced
the finding did not set them, as in goal reviews and converted historical
reviews:

| Member | Type | Meaning |
|--------|------|---------|
| `kind` | string or `null` | `defect` when the code behaves wrongly, or `improvement` when it works but should still change |
| `topic` | string or `null` | `tests`, `documentation`, `security`, `performance`, or `design`, or `null` when no topic applies |
| `confidence` | number or `null` | The reviewer's estimate, from 0 to 1, that the problem is real. Models are poorly calibrated, so treat it as a weak signal. `null` exactly when `kind` is `null` |
| `file` | string or `null` | Path relative to the repository root |
| `start_line`, `end_line` | integer or `null` | First and last line of the problem, or `null` when the finding covers the whole file or has no file |

When `file` is set, `location` is derived from `file`, `start_line`, and
`end_line`, for example `internal/foo.go:12-14`. Otherwise `location` is free
text, such as a goal review's `Kata abc123`, or `null`.

A `check` has these members:

| Member | Type | Meaning |
|--------|------|---------|
| `status` | string | `completed` when the checker returned verdicts, and always on a compact review. `failed` when it ran but failed or timed out, so the review was stored unchecked |
| `findings` | array | One entry per finding the checker received, in that order. On a compact review, one entry per original finding of its sources. Empty when `status` is `failed` |

Each entry in `check.findings` has these members:

| Member | Type | Meaning |
|--------|------|---------|
| `outcome` | string | `kept` when the finding stayed in the review. `dropped` when the checker refuted it and roborev removed it from `findings`. On a compact review, `dropped` covers fixed, false-positive and duplicate findings |
| `finding` | object | The finding as the checker received it, in the same form as a member of `findings` |
| `verdicts` | array | Every verdict the checker returned for this finding. Each has `keep` (boolean), `evidence` (the command it ran and its output, or what refutes the finding), and `reason` (one sentence). A member the checker left blank is omitted. A compact review has one verdict per finding, whose `evidence` holds one `file:start-end: quote` line per accepted reference, or `duplicate of Fn` |
| `labels` | array | Only on kept findings that [CI labeling](/docs/integrations/github/#labeling-checked-findings) classified. Every label returned for this finding, each with `label` (`real`, `nit`, `unlikely`, or `wrong`) and `reason` |

With the CI checker, a finding drops only when exactly one verdict has `keep`
set to `false` and both `evidence` and `reason` set. Every other finding is
kept, including one with no verdict. Kept entries appear in the same order as
`findings`, so the second kept entry is the second finding. A rewrite can change
the wording of a kept finding in `findings`; `check.findings` keeps the text the
checker tried. In a compact review, a dropped duplicate is merged into a kept
finding rather than lost, and `check.findings` keeps both originals unmerged.
The Markdown in `content` does not include the check.

Other Go modules can import `go.kenn.io/roborev/pkg/structuredreview` to read a
`document`. `structuredreview.Decode` validates strictly against the imported
package version (rejecting unknown members and newer document versions), and
`Document.Markdown("")` produces the same Markdown as `content`. External
consumers that need forward compatibility across roborev upgrades should decode
`document` with unknown-field tolerance rather than strict schema validation.

Each top-level review has an `experiments` field. It is an array of assignments
when an experiment applies and an empty array (`[]`) otherwise. Every assignment
contains the experiment `id`, `arm`, `subject_hash`, `definition_hash`, and
`effective_config_hash`.

Each top-level review reports its closed state in both profiles:

| Field | Type | Meaning |
|-------|------|---------|
| `closed` | boolean, never `null` | `true` when the review is marked closed |
| `updated_at` | RFC3339 UTC string, never `null` | When the review last changed. Closing or reopening a review advances it. It equals `completed_at` for a review that has no recorded update time |

Reviews nested under `subagents` do not have these fields.

Finished review jobs with a verdict and historical legacy reviews are exported.
Legacy reviews without a recorded verdict use `"unknown"`, including panel
members. Their original Markdown remains available in the content profile. Task,
fix, insights, compact, queued, running, failed, and canceled jobs are excluded.
Goal reviews are exported with a `null` `commit_sha`. Panel reviews export as
one top-level synthesis review with completed member reviews nested under
`subagents`; member reviews do not appear as separate top-level rows.

The export window filters on `completed_at`. Date-only bounds are interpreted as
UTC days, so `--since 2026-06-01 --until 2026-06-30` includes reviews from the
start of June 1 through the end of June 30 UTC. When `--limit` is omitted, the
CLI follows daemon cursors until all matching rows are included in the one JSON
document. With `--limit`, the CLI still pages through bounded daemon responses
until the requested top-level count is reached or no more rows match.

Review export documents use `schema_version: 2`. Version 2 added `closed` and
`updated_at` to every top-level review, and `document` to every top-level review
and subagent. No version 1 field changed meaning. Documents also include a
stable `database_id` for the local review database. `database_id` did not bump
`schema_version` because it is an additive header field.

Within a `schema_version`, export evolution is strictly additive: existing
fields are never removed, renamed, or changed in type or nullability, and
existing CLI flag semantics and exit code `3` (cursor cannot resume) stay
stable. Consumers must ignore unknown fields on the document header, reviews,
subagents, and nested objects (including `document` and its findings). Export
`schema_version: 2` emits structured `document` objects in document version `3`
with optional `unlikely` and `nit` flags (and version `0` for historical
unstructured Markdown reviews); any breaking wire change to the envelope,
reviews, subagents, or nested `document` introduces a new export
`schema_version` while prior supported versions remain selectable via
`--schema-version` (CLI) or `schema_version` (HTTP `GET /api/export/reviews`).

Omitting `--schema-version` or `schema_version` uses the connected daemon's
current default version (`2`). Consumers that require wire stability across
roborev upgrades must pass `--schema-version 2` (CLI) or `schema_version=2`
(HTTP) explicitly. Invalid or unsupported schema versions return HTTP `400` on
`GET /api/export/reviews` and exit code `4` on `roborev export reviews`,
including when an explicitly pinned `--schema-version` does not match the
version returned by the daemon. Cursor tokens are versioned independently of
`schema_version` and remain valid across export schema versions.

Review exports preserve complete content and metadata strings. Pagination limits
control the number of rows returned; they do not truncate individual fields.

Rows are ordered by `(completed_at, review_id)` ascending. `next_cursor` is an
opaque, internally versioned token containing that compound position and the
`database_id`; version 1 cursors are stable across invocations and roborev
upgrades, and future cursor encoding changes must keep old cursor versions
resolvable or reject them clearly. Every non-empty export includes a
`next_cursor`, even when `truncated` is `false`; `truncated` only means more
matching rows are available immediately. `--cursor <opaque>` resumes strictly
after the cursor position, cannot be combined with `--since`, and still honors
`--until`, `--limit`, `--profile`, `--closed-only`, `--updated-since`, `--repo`,
and `--project`. A rejected cursor fails instead of silently producing a full or
empty export.

- **Exit code `3`:** the cursor cannot resume. It belongs to a different
    `database_id`, or its review was rerun or removed. Discard it and backfill
    with `--since`. A `database_id` change between pages of one export also
    exits `3`.
- **Exit code `1`:** the cursor is empty, malformed, or its version is
    unsupported. Passing an explicit empty `--cursor` (such as from an empty
    checkpoint file) fails instead of exporting the full history; omit
    `--cursor` until a checkpoint exists. A cursor rejected on a later page was
    created by this export, so it also exits `1`; retry the original command.

Cursor resume is not an overlap scan. A review that completes later with
`completed_at` earlier than an already consumed cursor position will not be
returned by cursor resume. Consumers that need convergence for late-completing
reviews should run their own overlapping completed-at window separately.

Cursor resume also misses later close and reopen changes. Closing or reopening a
review advances `updated_at` but leaves `completed_at` alone, so a review that
was already consumed stays behind the cursor. `--updated-since` filters on
`updated_at` instead: it returns every matching review whose `updated_at` is at
or after the bound, however long ago the review completed. It is a filter, not a
second ordering. Rows stay ordered by `(completed_at, review_id)`, and
`next_cursor` pagination works the same with the filter applied.

Consumers that track closed state should combine two pulls:

1. A `--cursor` pull on `completed_at` to collect new reviews.
1. An `--updated-since` pull to pick up later close and reopen changes. Use a
    bound at or before the start of the previous pull. The bound is inclusive,
    so expect reviews you have already seen, and replace the stored `closed`
    and `updated_at` for each returned `review_id`.

With [PostgreSQL sync](/docs/advanced/postgres-sync/), a change pulled from
another machine keeps the `updated_at` that machine recorded. Overlap the bound
by more than your sync delay so those changes are not missed.

After upgrading, run one full export without `--cursor` or `--updated-since` to
correct reviews exported by older releases: `source_machine_id` on any review,
`repo`, which held the raw remote address, `commit_sha`, which was `null` on
panel reviews of a single commit, and `agent` and `model`, which named the
unused synthesis agent and its model on panel reviews copied from a single
reviewer. Reviews already stamped with the local machine remain
indistinguishable from local reviews.

That full export also adds goal reviews, which older releases left out. Resuming
from a saved `next_cursor` skips any goal review that completed before the
cursor's position.

!!! warning "Review content may be sensitive"

    The `content` profile exports the review text in `document` and `content`.
    Review text can include repository-specific details or other sensitive context.
    Use `--profile metadata` when you do not need review prose, and handle content
    exports with the same care as local review data.

## Exporting CI Metrics

```bash
roborev export ci-metrics
roborev export ci-metrics --since 2026-07-01 --until 2026-07-31
roborev export ci-metrics --limit 1000
roborev export ci-metrics --cursor "$NEXT_CURSOR" --until 2026-08-01
roborev export ci-metrics --legacy
```

| Flag | Description |
|------|-------------|
| `--format json` | Output format. JSON is the only supported format and the default |
| `--since <time>` | Inclusive `posted_at` lower bound. Accepts RFC3339 or `YYYY-MM-DD`. Cannot be empty or later than `--until` |
| `--until <time>` | `posted_at` upper bound. RFC3339 is exclusive; `YYYY-MM-DD` includes that full UTC day. Cannot be empty |
| `--cursor <opaque>` | Resume strictly after a previous `next_cursor`. Mutually exclusive with `--since` |
| `--limit <n>` | Maximum panels to emit |
| `--legacy` | Export the frozen pre-panel CI era as a one-time backfill instead of panel runs |

`roborev export ci-metrics` emits one JSON document containing finalized CI
panel runs for external turnaround-time analysis. Each panel records its GitHub
repository, pull request, head SHA, timestamps, attempt count, terminal outcome,
and synthesis agent and model. It also includes retained member and synthesis
jobs with their timing and model metadata. The panel's `experiments` field is an
array of assignments when an experiment applies and `null` otherwise.

Terminal outcomes distinguish `review_posted`, `review_suppressed`,
`no_review_posted`, `giveup_posted`, and `abandoned`. `review_suppressed` means
a usable synthesized review completed without creating or updating a PR comment
under the clean-comment policy. An actual cleanup update remains
`review_posted`. `giveup_posted` is historical; exhausted retries now finish
with `no_review_posted` and an error status without a PR comment. roborev
backfills metrics for older finalized panels from retained jobs and attempts
when the daemon starts. If the source rows have already been deleted, the panel
remains exportable with outcome `unknown` and unavailable fields set to `null`.

Export documents use `schema_version: 1` and the same stable `database_id`
contract as review exports. Rows are ordered by `(posted_at, panel_id)`
ascending. Every non-empty export includes an opaque `next_cursor`; pass it to
`--cursor` to resume strictly after the last panel. A cursor from a different
database, or one whose panel was removed or changed, exits with code `3`;
discard it and backfill with `--since`. Other cursor rejections exit with code
`1`, as in review exports. Date-only `--until` bounds include the full named UTC
day.

`--legacy` exports the frozen pre-panel CI era as `legacy_review` pseudopanels,
grouped from related completed review jobs before the database's first panel
activity. It is intended for a one-time historical backfill. Legacy and
panel-era cursors are namespaced and cannot be resumed against each other.

## Exporting CI Costs

```bash
roborev export ci-costs
roborev export ci-costs --since 2026-07-01 --until 2026-07-31
roborev export ci-costs --limit 1000
roborev export ci-costs --cursor "$NEXT_CURSOR" --until 2026-08-01
roborev export ci-costs --legacy
```

| Flag | Description |
|------|-------------|
| `--format json` | Output format. JSON is the only supported format and the default |
| `--since <time>` | Inclusive `finished_at` lower bound. Accepts RFC3339 or `YYYY-MM-DD`. Cannot be empty or later than `--until` |
| `--until <time>` | `finished_at` upper bound. RFC3339 is exclusive; `YYYY-MM-DD` includes that full UTC day. Cannot be empty |
| `--cursor <opaque>` | Resume strictly after a previous `next_cursor`. Mutually exclusive with `--since` |
| `--limit <n>` | Maximum jobs to emit |
| `--legacy` | Export the frozen pre-panel CI era as a one-time backfill instead of panel jobs |

`roborev export ci-costs` emits one JSON document containing job-level cost
records for CI review work. Eligible terminal attempts are included even when a
later retry replaced them in a panel. Skipped, passthrough, pre-agent, and
manual jobs are excluded. Each row contains `job_uuid`, `finished_at`, `agent`,
`role`, `status`, and `cost_usd`. Its `experiments` field is an array of
assignments when an experiment applies and `null` otherwise.

Cost is approximate and can be partial. A job whose agent ran but whose usage
cannot be priced remains in the export with `cost_usd: null`. A known zero-cost
job uses `0`, which is distinct from missing pricing. Consumers can therefore
measure cost coverage without dropping eligible work.

Rows are ordered by `(finished_at, job_id)` ascending for stable pagination. A
fresh export over an overlapping window returns current pricing for every
matching job, so an idempotent consumer can pick up prices stored or backfilled
after an earlier export. Documents use the same stable `database_id`, opaque
cursor, and cursor exit codes as the other exports; exit code `3` also covers a
cursor whose job was rerun or removed. Without `--limit`, the CLI follows
cursors and emits all matching rows in one document. With `--limit`, it stops
after the requested number and preserves the daemon's `truncated` and
`next_cursor` fields for resumption.

`--legacy` exports structurally identified CI review jobs from the frozen
pre-panel era. It is intended for a one-time historical backfill. Legacy and
panel-era cursors are namespaced and cannot be resumed against each other.

## Job Logs

```bash
roborev job log 42             # Human-friendly rendered output
roborev job log --raw 42       # Stored log bytes
roborev job log --path 42      # Print the log file path
roborev --server 127.0.0.1:7373 log 42 # Select a running daemon

roborev job log clean                # Remove logs older than 7 days
roborev job log clean --days 3       # Remove logs older than 3 days
```

| Flag | Description |
|------|-------------|
| `--raw` | Print exact stored bytes without formatting |
| `--path` | Print the log file path instead of contents |

Job logs are persisted to `~/.roborev/logs/jobs/` so agent output remains
available after daemon restarts. By default, `roborev job log` renders NDJSON
into compact, human-readable progress lines showing tool calls and agent text.
It requests the log and its stored metadata through the daemon API to select
that renderer. Use `--raw` for the exact stored bytes when scripting, debugging,
or reading an orphaned log file. Stored Pi logs may omit repeated identical
cumulative usage from message deltas. Changed and final usage remain in the
stored log. Compaction leaves live rendering and invocation capture unchanged.
For a daemon using a custom database, select that daemon with `--server`; the
CLI does not open SQLite.

To remove old logs automatically, set
[`job_log_retention_days`](/docs/configuration/#stored-prompts-and-retention).

The `clean` subcommand asks the selected daemon to remove log files older than
the specified number of days (default: 7).

## Commenting on Reviews

`roborev job comment HEAD "message"` comments on the review shown by
`roborev job show HEAD`, even when another checkout ran the review. To choose a
specific review, use `roborev job comment --job 42 "message"`.

```bash
roborev job comment 42 "message"   # Add comment with message
roborev job comment 42 "message" --close # Add comment and close review
roborev job comment 42             # Opens editor
roborev job close 42               # Mark as closed
roborev job close 42 --reopen      # Reopen a closed review
```

| Flag | Description |
|------|-------------|
| `--message, -m` | Comment message (inline) |
| `--commenter` | Name of commenter |
| `--job` | Force interpretation as job ID |
| `--rebuttal` | Re-evaluate one finding in its original agent session and wait |
| `--finding` | Excerpt of the original review to re-evaluate |
| `--close` | Close the whole review after recording the comment or assessment; requires a job ID |

!!! note

    `roborev address` is still accepted as an alias for `roborev job close`.

See: [Responding to Reviews](/docs/guides/responding-to-reviews/)

## Auto-Fix Agentic Loop

`refine` and `refine --list` skip automatic design reviews. Design reviews you
request yourself remain eligible.

```bash
roborev refine                   # Fix failed reviews on branch
roborev refine --max-iterations 5
roborev refine --since HEAD~3    # Refine specific range
roborev refine --quiet           # Show elapsed time only
roborev refine --stop-on-stall   # Stop on either stall advisory
roborev refine --plan            # Plan each fix before editing
roborev refine --plan-only       # Print plans for existing failures
roborev refine --list            # Preview what would be refined
roborev refine --all-branches    # Refine all branches with failures
roborev refine --branch feature  # Validate branch before refining
roborev refine --min-severity high  # Only fix high and critical findings
```

| Flag | Description |
|------|-------------|
| `--agent <name>` | Use specific agent |
| `-m, --model <model>` | Model to use (format varies by agent) |
| `--reasoning <level>` | Set reasoning depth |
| `--fast` | Shorthand for `--reasoning fast` |
| `--max-iterations <n>` | Limit fix attempts (default: 10) |
| `--skip-trivial-rereview` | Do not wait for re-reviews of documentation/test-only fixes (default: off) |
| `--stop-on-stall` | Return an error at either stall advisory, leaving the new review open |
| `--plan` | Produce and store a plan before each fix |
| `--plan-only` | Print and store plans for existing failed reviews, without edits, commits, or new reviews |
| `--since <commit>` | Refine commits since specific commit |
| `--branch <name>` | Validate current branch before refining |
| `--all-branches` | Discover and refine all branches with failed reviews (implies `--open`) |
| `--list` | List failed reviews that would be refined without running |
| `--newest-first` | Process newest first (requires `--all-branches` or `--list`) |
| `--quiet` | Only show progress/elapsed time |
| `--allow-unsafe-agents` | Allow agents without sandboxing |
| `--min-severity <level>` | Only fix findings at or above this severity (`low`/`medium`/`high`/`critical`) |

`--skip-trivial-rereview` stops refine from waiting for the individual re-review
of a fix that changes only documentation and tests. See
[skipping trivial re-reviews](/docs/guides/auto-fixing/#skipping-trivial-re-reviews).

`refine`, `--list`, `--plan-only`, and `--all-branches` share committed reviews
across clones of the same repository. Branch discovery checks that the local
branch contains the reviewed commit or range endpoint. `roborev fix` skips
uncommitted and compacted reviews from other checkouts.

`--plan-only` snapshots completed failed reviews in the selected branch or
`--since` range, including range reviews. Single-branch selection uses commit
ancestry, so reviews remain eligible after a branch rename or when a side branch
is merged after `--since`. It skips passing and pending reviews and does not
queue re-reviews. With `--all-branches`, it analyzes local branch heads in
detached worktrees without switching your checkout. Plans are printed even with
`--quiet`. `--list` cannot be combined with either planning flag.

Refine planning requires a clean working tree with no rebase in progress. Commit
or stash changes, and finish or abort any rebase before planning. If the
caller's working tree, HEAD, or branch changes during planning, refine stops
even when the planning agent fails.

During the same refine run, later fixes receive earlier implementation results,
trusted comments, and any stored plans as context, with or without `--plan`.
This history follows the fix chain only while the new review covers the latest
fix commit. Comments remain attached to their original reviews. Oversized
prompts use complete prompt files in the disposable worktree. When an agent
leaves findings unresolved without changes, refine stores its full output as a
comment and leaves the review open.

Three consecutive completed fix/re-review rounds trigger an advisory when
located finding files stay within the preceding review's files, or when the
positive High plus Medium finding count does not decrease. The severity signal
needs no locations and excludes Low and Critical findings. The original review
is baseline zero. Each signal advises once per streak, even with `--quiet` or on
the final iteration; simultaneous signals produce one advisory. It names located
files when available and suggests changing the plan or splitting the change into
smaller reviewable pieces.

Refine continues by default; `--stop-on-stall` exits before the next fix or
whole-branch fallback. With `--all-branches`, other branches still run and the
original branch is restored. The flag has no effect with `--list` or
`--plan-only`. See
[Repeated finding files](/docs/guides/auto-fixing/#repeated-finding-files) for
location matching and independent streak resets.

Refine waits for re-reviews the same way as [`job wait`](#waiting-for-reviews).
If the daemon stays unreachable for 10 minutes, refine stops, including with
`--all-branches`, and restores the original branch.

If you edit files in the checkout while refine runs, it stops at its next check
and leaves your edits in place. `--all-branches` then stays on the branch it was
refining and does not continue with the others.

Your commit hooks run on the fix in your checkout. If a hook rejects it, an
agent repairs the fix in a temporary worktree, and refine tries the commit
again. Changes that a failed hook makes to the files of the fix, such as
formatting, become part of it. If anything else in your checkout changes before
the next attempt, refine stops and leaves the changes in place.

While refine commits the fix, which includes the time your hooks run, it cannot
always tell your changes from theirs. Until it ends, do not edit the files of
the fix or stage other files, because the fix commit can include them.

`refine` creates its own fix commits, so `fix_commit_author` and
`fix_commit_co_authored_by` are applied directly with Git's `--author` and
`--trailer` options. See
[Fix Commit Metadata](/docs/configuration/#fix-commit-metadata).

See: [Auto-Fix Agentic Loop with Refine](/docs/guides/auto-fixing/)

## Fixing Reviews

`roborev fix` queues a review of the fix commit if it doesn't already have one.
A hook review of a range ending at the fix commit counts. If the hook batches
commits or waits for a quiet period and hasn't queued that review yet, the fix
commit also gets its own review.

Without job IDs, `roborev fix` skips a review that you close before its turn.

`roborev fix` closes a review after the agent makes changes for it. If the agent
changes nothing, the review stays open with a comment containing the agent's
report, unless the agent reports that every finding is below the minimum
severity. A commit, a change to a tracked file (even one with uncommitted
edits), or adding or removing an untracked file that Git doesn't ignore counts
as a change. Edits to existing untracked files count, too.

The fix prompt tells an agent that changed nothing to end its report with
`NO_CHANGES_MADE`. `fix` and `analyze --fix` then leave the job open, even if
HEAD moved or files changed during the run, and don't commit those edits.

With `--batch` or `--batch-size`, each batch closes or stays open as a whole. If
the agent changes anything, roborev closes every review in that batch, including
ones whose findings the agent skipped.

If `fix` can't queue a review of the fix commit, it leaves the original reviews
open and comments on each with the commit ID. If the fix commit is excluded from
reviews, or reviews are paused for the repository, no review is queued and the
original reviews still close.

```bash
roborev fix                        # Fix all open reviews on this branch
roborev fix 123                    # Fix a specific review by job ID
roborev fix 123 --agent codex --goal # Continue until Codex completes the goal
roborev fix 42 43 44               # Fix multiple reviews sequentially
roborev fix --batch                # Batch all open into one agent prompt
roborev fix --plan                 # Plan, then implement
roborev fix --plan-only --batch    # Print a joint plan without edits
roborev fix --batch 42 43 44       # Batch specific jobs into one prompt
roborev fix --batch-size 5         # Pack up to 5 reviews per agent invocation
roborev fix --resume               # Reuse agent session across calls
roborev fix 123 --agent codex --resume-session SESSION_ID
roborev fix --branch main          # Fix all open on a specific branch
roborev fix --all-branches         # Fix all open across all branches
roborev fix --list                 # List open reviews without fixing
roborev fix --min-severity medium  # Skip low-severity findings
```

| Flag | Description |
|------|-------------|
| `--agent <name>` | Use specific agent |
| `-m, --model <model>` | Model to use |
| `--reasoning <level>` | Set reasoning depth |
| `--quiet` | Suppress agent output |
| `--branch <name>` | Filter by branch (default: current branch) |
| `--all-branches` | Include open jobs from all branches |
| `--plan` | Produce and store a plan before each fix or batch |
| `--plan-only` | Print and store plans without editing, committing, enqueueing, or closing reviews |
| `--goal` | Run implementation in Codex Goal mode until Codex completes the goal |
| `--batch` | Concatenate multiple reviews into a single agent prompt instead of fixing one at a time |
| `--batch-size <n>` | Pack up to N reviews into each agent invocation, bounded by `max_prompt_size`. Multiple invocations are issued when more than N reviews are open. Mutually exclusive with `--batch` and `--list`. |
| `--resume` | Reuse the agent's session ID across calls within a single fix run so chained fixes build on prior context |
| `--resume-session <id>` | Start fixing in an existing agent session and reuse it across calls |
| `--list` | List open reviews with details (job ID, ref or analysis type and files, branch, agent, verdict) without running any fixes |
| `--newest-first` | Process jobs newest first instead of oldest first |
| `--min-severity <level>` | Only fix findings at or above this severity (`low`/`medium`/`high`/`critical`) |

For `--resume-session`, use the session ID from the agent that created it. Pass
`--agent` if that agent differs from your configured fix agent. The selected
agent must support session resume. Availability and checkout requirements depend
on the agent. If the adapter reports that the supplied session cannot resume,
the fix exits with an error.

`fix` refuses a job recorded for another repository. When a job fails or its
review can't be closed, `fix` prints a warning, continues with the remaining
jobs, and exits 1 at the end. With listed job IDs and no `--batch` or
`--batch-size`, it stops at the first failed job instead. A failed goal stops
the run. An invalid `--min-severity` or `--reasoning` exits 4 before any job
runs.

Planned fixes require a clean working tree. Each planning call uses a fresh
session in a disposable worktree using the agent's planning or read-only
controls. For example, Claude uses plan permission mode with only Read, Glob,
and Grep tools and MCP tools disabled; Droid runs without an `--auto` permission
level. These controls depend on the agent. The worktree and Git state checks do
not provide filesystem isolation for writes outside the worktree or changes to
shared Git metadata.

The plan covers root causes, file/function changes, their order, and
verification risks. It is stored as a `roborev-plan` comment and included before
the findings during implementation. Later fix prompts list stored plans under
**Previous Plans**, separately from implementation attempts. Batch mode shares
one plan across the batch's reviews. `--plan-only` takes one snapshot of open
jobs and exits; plans still print with `--quiet`. Plan-only processing stops at
the first job or planning error; remaining reviews stay open. Planning errors
stop implementation. Both phases use the complete prompt file transport when
their context exceeds the configured inline threshold. `--list` is incompatible
with either planning flag and with `--resume-session`. `--resume` and
`--resume-session` are incompatible with `--plan-only`. With `--plan`, only
implementation resumes a session.

`--goal` requires the Codex CLI with App Server Goal support. Codex can continue
the fix across turns. RoboRev waits for goal completion before closing the
review. A blocked, interrupted, or failed goal leaves its reviews open. Reviews
that already passed are skipped and stay open. Each job or batch gets its own
goal. With `--resume`, those goals share the Codex session. With `--plan`, the
read-only planning step runs before the goal starts. `--goal` is incompatible
with `--list` and `--plan-only`.

Planning adds Superpowers guidance when it finds both `brainstorming` and
`writing-plans` skills in immediate subdirectories of the repository's
`.agents/skills`, `.claude/skills`, or `.pi/skills`. Each subdirectory must
contain a `SKILL.md` declaring the skill name; flat namespaced directories and
symlinks work. Discovery does not search nested namespace directories or
user-level plugin installations. Superpowers is optional, and discovering it
does not enable planning by itself.

For reviews of uncommitted changes, run `roborev fix <job-id>` in your checkout.
Background fixes need a Git revision to create a separate worktree.

For background fixes, set `plan_first: true` on `POST /api/job/fix`. In the TUI,
press `F` to open the fix panel and `Ctrl+P` to toggle **Plan first** before
submitting. Completed fix results show separate Plan and Implementation sections
alongside the patch. Queued phase requests survive daemon restarts, and retries
run a fresh planning pass. The worker deadline includes an additional planning
budget equal to the resolved per-job timeout.

For foreground `fix` and `analyze --fix` flows, the selected agent owns the
commit. `fix_commit_author` and `fix_commit_co_authored_by` are included as
prompt instructions only, so agent-level Git config can still add its own
trailers. See [Fix Commit Metadata](/docs/configuration/#fix-commit-metadata).

See: [Assisted Refactoring](/docs/guides/assisted-refactoring/)

## Consolidating Reviews

`analyze --branch` checks the named branch against `excluded_branches`.
`compact` skips excluded target branches, including in dry runs. By default it
uses the current branch, with `--branch` it uses the named branch, and with
`--all-branches` it uses each review’s branch.

```bash
roborev job compact                              # Enqueue consolidation (background)
roborev job compact --wait                       # Wait for completion
roborev job compact --branch main                # Compact jobs on main branch
roborev job compact --all-branches               # Compact jobs across all branches
roborev job compact --dry-run                    # Show what would be done
roborev job compact --limit 10                   # Compact at most 10 reviews
roborev job compact --agent claude-code          # Use specific agent for verification
roborev job compact --reasoning thorough         # Use thorough reasoning level
```

| Flag | Description |
|------|-------------|
| `--wait` | Block until every enqueued compact job completes, even after one fails |
| `--branch <name>` | Filter by branch (default: current branch) |
| `--all-branches` | Compact jobs across all branches, one compact job per source branch plus one for reviews with no branch |
| `--dry-run` | Count open reviews without fetching or compacting them |
| `--limit <n>` | Maximum number of reviews with usable findings to compact, across all compact jobs (default: 20) |
| `--agent <name>` | Agent for verification |
| `-m, --model <model>` | Model to use |
| `--reasoning <level>` | Set reasoning depth (`thorough`/`standard`/`fast`) |
| `--timeout <duration>` | How long `--wait` waits for each job (default: 10m). A job that takes longer keeps running in the background. |
| `--quiet` | Suppress progress output |

Compact discovers open completed reviews, including earlier compact reviews, and
asks an agent to check each of their findings against their branch's code. This
adds a quality layer between `review` and `fix` to reduce false positives. Each
original finding gets one outcome:

| Outcome | Meaning | Kept in the compact review |
|---------|---------|----------------------------|
| Valid | The finding still applies | Yes |
| Fixed | The current code no longer has the problem | No |
| False positive | The finding was wrong | No |
| Duplicate | Another original finding reports the same problem | Merged into that finding |
| Unresolved | The agent could not decide, or its decision was rejected | Yes |

The agent returns only decisions, so it never rewrites a finding, and one it
leaves out stays unresolved. roborev copies each kept finding's text, severity,
location, original job and reviewers from its source review. Only a merged
duplicate, described below, can raise its severity, kind or confidence, add
original jobs and reviewers, or append text.

The compact review's summary starts with finding counts and the agent's
commentary. It then has one line per original finding with its id, original job,
finding number, severity, location, outcome, reason, and the file and lines of
each accepted evidence reference. The review's `check` member is the only place
that keeps every original finding's full problem and fix text, with its outcome,
reason and quoted evidence, so a dismissed finding survives even if its source
review is later rerun.

`roborev fix` reads the Markdown review. Its findings section holds only the
kept findings. `fix` also reads the whole summary, with the audit lines and the
agent's commentary and reasons, including those for dismissed findings. The
prompt asks the agent not to repeat dismissed finding text there; roborev does
not filter what it writes.

Compact checks each branch's findings against that branch's code. If you run
compact in a checkout of that branch, it uses the code there, including
uncommitted changes; otherwise it uses the branch's last commit. A branchless
compact job uses the checkout `roborev compact` ran in, including uncommitted
changes. If a branch no longer exists locally, its compact job fails naming the
branch, and its reviews stay open. Later `--all-branches` runs fail for that
branch again until you close those reviews.

A fixed or false-positive decision must cite a file, a line range and an exact
quote. After the agent answers, roborev reads the file from the same code. A
matching quote shows the agent read that code but does not prove its conclusion
is right. The check ignores CRLF and LF line-ending differences, and evidence on
any other decision is checked the same way. A decision with no reason, a missing
or mismatched quote, an unknown outcome, a malformed entry, or more than one
decision for the same finding leaves that finding unresolved; other decisions in
the same response still apply. A rejected decision's evidence is discarded, so
the summary and `check` never cite a reference that did not resolve.

A duplicate must name a valid or unresolved original as its survivor; a
duplicate of itself, of another duplicate, or of a dismissed finding stays
unresolved. The survivor takes the higher severity and confidence and both
original jobs. When the duplicate's wording differs, its problem and fix are
appended under "Also reported (job N)".

Each compact review lists every kept finding whatever your review severity
threshold, so `roborev fix` can find it after its source closes; `fix` still
applies its own threshold when it runs.

`--limit` counts reviews with usable findings, newest first. Reviews that are
skipped do not count against it. Compact then creates compact jobs for the
selected reviews:

- On a branch, a default run creates one compact job on the current branch, and
    `--branch` creates one on the named branch. Selected reviews with no branch
    go into that job too.
- `--all-branches` creates one compact job per source branch, plus one
    branchless job for reviews with no branch.
- From a detached HEAD, a default run creates one branchless compact job.

A branchless compact job, made only by `--all-branches` or a detached HEAD,
appears in shared history. In its own clone, `roborev fix` finds it from any
branch or detached HEAD, including a branch that lacks its original commits, but
not with `fix --branch`. Compact prints every job it creates; with `--wait` it
waits for each in turn and prints how to fix it. If one fails, compact keeps
waiting for the rest and reports every failure at the end.

Each compact review replaces its sources. They close in the same database
transaction that saves it, so a failed or canceled compact closes nothing.
Reviews that cannot be read or have no usable findings are skipped and stay
open; reviews skipped after fetching are named in the output unless `--quiet` is
set. Compact records each source's content when it selects it. If a source's
content changes or it closes before the compact finishes, for example because it
was converted to a structured review, a sync replaced it, or another compact got
there first, the job fails without replacing anything. It closes no source and
saves no result, and you can run `roborev compact` again. If you ran compact
from a linked worktree and that worktree is removed, or its path no longer holds
a valid checkout, before the job starts, the job fails the same way instead of
checking evidence against the main checkout. Run `roborev compact` again from a
valid checkout.

Your comments on the sources go to the agent that checks the findings. They are
also copied to the compact review, so `roborev fix` still sees that you asked to
keep something as it is.

A compact review stays open like any other review, so a later `roborev compact`
can select it as a source, recheck its findings against the newer code, and
replace it. A failed or canceled compact can be rerun; a completed one cannot,
because rerunning would delete the only copy of the findings its closed sources
handed over. Run `roborev compact` again instead.

## Review Statistics

For the current repository, `report summary` and `report cost` include committed
reviews from matching checkouts, even when reviews synced before you cloned the
repository. Use `--repo` to limit results to one checkout.

```bash
roborev report summary                     # Last 7 days, current repo
roborev report summary --all               # Last 7 days, all repos
roborev report summary --since 30d         # Last 30 days
roborev report summary --branch main       # Filter by branch
roborev report summary --repo /path/to/repo
roborev report summary --json              # Structured output for scripting
roborev report summary --findings          # Finding outcomes by severity
roborev report summary --findings --by agent --min-samples 5
roborev report summary --findings --by member
```

| Flag | Description |
|------|-------------|
| `--since <duration>` | Time window (e.g. `24h`, `7d`, `30d`; default: `7d`) |
| `--branch <name>` | Scope to a single branch |
| `--repo <path>` | Scope to a single repo (default: current repo) |
| `--all` | Show summary across all repos (mutually exclusive with `--repo`) |
| `--findings` | Include structured finding outcomes |
| `--by <group>` | With `--findings`: `severity` (default), `review-type`, `agent`, `model`, `arm`, or `member` |
| `--min-samples <n>` | With `--findings`: minimum labeled findings (confirmed + refuted) for displaying rates (default: `5`) |
| `--json` | Structured output for scripting |

The summary includes:

- **Overview**: Job counts by status (done, failed, canceled, skipped, queued,
    running)
- **Verdicts**: Pass/fail counts, pass rate, and resolution rate for addressed
    failures
- **Agent breakdown**: Per-agent job counts, pass rate, and median review
    duration
- **Duration**: Review and queue time percentiles (p50, p90, p99)
- **Job types**: Counts by job type (review, fix, task, etc.)
- **Repos** (with `--all`): Per-repo breakdown with pass/fail/addressed counts
- **Failures**: Total failures, retries, and error categories
- **Cost**: Approximate agent spend for eligible jobs in the same time window,
    with coverage when only some jobs are fully priced

A review panel counts once, by its combined verdict, in **Verdicts** and in the
pass, fail, and addressed counts under **Repos**. **Agent breakdown** counts
each job's own verdict, so its passes and failures can differ from those totals.
For example, a panel whose combined verdict is fail adds one failure to
**Verdicts**, while a member that passed still adds a pass for its agent. When
only one voting member's review succeeds and the panel has no synthesis
instructions, the combined review copies that review. **Agent breakdown** leaves
out the copy because it already counts the member.

### CI run health

When the selected window contains CI panel runs, `summary` also shows a **CI Run
Health** block. Use `roborev report summary --all --since 7d` to inspect all
repositories monitored by the daemon, including separate CI checkouts.

- **Panels** counts one run per panel, including reruns. Panel size does not
    change this count. Active, finalized, and retired-unposted counts partition
    the selected runs.
- **Outcomes** counts finalized runs by their recorded outcome. Finalization
    means `posted_at` was recorded; an abandoned run can be finalized without a
    review comment.
- **Retirement reasons** counts all retired rows, including finalized history
    retired to release ownership for a rerun. Reasons are `closed_pr`,
    `superseded`, `stale_head`, `deferred_retry`, `repo_mismatch`, and
    `canceled`. Older rows or unspecified ownership transitions appear as
    `unknown`.
- **Runs per PR** reports p50, p90, and maximum. A PR is identified by both its
    GitHub repository and number. Fractional percentiles use interpolation.
- **Per PR** lists every PR by descending run count, then repository and PR
    number, with its recorded cost and its busiest hour: the most runs created
    within one hour of each other. JSON exposes this as `peak_hour_runs`.
- **Turnaround** measures the first review attempt through finalization,
    including time spent queued, reviewing, and retrying. Only runs with valid,
    nonnegative timestamps contribute. The sample count is displayed; no samples
    means unavailable. Missing first-attempt timestamps are excluded.
- **Cost** includes retained member and synthesis jobs for the selected panels.
    Total, per-PR, and retired-unposted amounts each report priced/eligible job
    coverage. Eligibility requires a terminal job with evidence that an agent
    ran; synthesis passthroughs are excluded. Failed or canceled agent calls can
    still contribute cost. Missing pricing is unavailable; a recorded free call
    contributes a priced zero.
- **Retired unposted cost** includes only runs retired before finalization.
    Active work is excluded. This measures retained recorded spend in that
    cohort, rather than every run that failed to produce a useful comment.

CI runs enter the window by panel creation time. Their associated job costs
remain included even when the jobs were queued outside the window. Repository
and branch filters match the synthesis job exactly. Unfiltered results retain
panel history whose synthesis job has been deleted; scoped results exclude
history that can no longer be mapped to that repository or branch.

JSON exposes this block as `ci`, omitted when no panels match. See
[GitHub integration](/docs/integrations/github/) for CI polling and delivery.

### Finding outcomes

`roborev report summary --findings` adds a completion-time (`finished_at`)
snapshot of logical code reviews: standalone commit, range and dirty reviews,
plus panel synthesis parents. Panel members, goal reviews, tasks, fixes,
insights and compact jobs are excluded. Existing summary fields keep their
enqueue-time window. The additive `findings` JSON block reports the `as_of`
timestamp, all raw counts, coverage and nullable rates with a suppression state.
Zero-finding structured reviews count toward document coverage. Missing,
invalid, legacy and unable-to-review documents remain in the logical review
denominator. All structured severities count, including findings below a passing
review's configured threshold.

- **Confirmed / refuted**: A completed rebuttal assessment confirms or refutes
    one uniquely matched finding in the current review version. This is an agent
    reassessment, not proof that someone applied a fix. New rebuttals bind their
    quoted finding and review UUID in their stored prompt. Old unbound, stale,
    failed, canceled, malformed and ambiguous assessments do not label findings.
    The latest valid assessment wins. Comments never create labels.

- **Superseded**: Superseded findings remain visible but do not enter the
    labeled denominator. Labeled is confirmed plus refuted; unlabeled is
    separate.

- **Confirmed rate**: Confirmed / labeled, meaning the share of labeled
    rebuttals where the agent stood by its finding. A zero denominator is
    unavailable. `--min-samples` governs only this rate. Fewer than
    `--min-samples` labels shows `n<5` with the default threshold while
    preserving every underlying count. This display threshold is adapted from
    [lever's five-example evidence rule](https://github.com/github/lever/blob/f859d0a/automations/precision-review/improver-prompt.md).
    It does not limit reads or agent execution.

- **Review resolution**: Distinct closed failing reviews / distinct failing
    reviews contributing to the cell. Each review counts once per cell. Severity
    cells can overlap: a review with several severities counts in each of its
    cells, so cell counts do not add up to the total. Resolution is not governed
    by `--min-samples`; its percentage is always shown with its closed/failing
    counts. Closure never turns a finding into a confirmed or refuted label.

- **Coverage**: Structured / logical reviews, labeled / total findings,
    `eligible_findings` (structured findings from local standalone reviews
    eligible for rebuttal labeling, without promising every stored session can
    still be resumed), rejected rebuttal coverage (invalid rebuttals include
    failed or canceled assessments, malformed selection headers or assessment
    evidence, and sibling-repo sync drift; unmatched or ambiguous rebuttals are
    counted separately), and Kata reply coverage (`kata`).

- **Refute reasons**: The additive `refute_reasons` block in `total` and each
    row partitions effective refuted findings into:

    - `false_positive`: the claimed failure cannot happen in the supported path.
    - `spurious`: the observation is real but has no relevant user consequence.
    - `risk_accepted`: a real risk remains because fixing it costs more than
        leaving it (a tradeoff, not technical invalidity).
    - `unspecified`: unmarked Kata refutes, conflicting Kata refute reasons, and
        rebuttal refutes. Never inferred as `false_positive`.

    Reason coverage also reports `absent`, `invalid`, and `conflicting` counts.
    When `[integrations.kata] enabled = true`, local summary and insights reads
    enrich published failing local reviews from Kata within a shared two-second
    budget and at most two concurrent reads (without retries). Only direct typed
    assertions on a verified finding root vote; the newest assertion per author
    and teammate as of the snapshot cutoff is checked before qualification so an
    invalid edit cannot revive an older decision or fall back to a local
    rebuttal. Mixed kinds become unlabeled (`conflicting`), while unanimous
    refutes with differing or missing reasons remain refuted with `unspecified`
    reason and `conflicting` coverage. Unavailable, unauthenticated, incomplete,
    stale, or unmapped Kata reads preserve local rebuttal outcomes; when Kata is
    disabled or the caller is remote, `kata` is omitted and no Kata requests are
    made.

Agent and model groups describe the logical parent's configuration, including
panels that passed through one member's output. Arm groups use experiment ID,
definition hash and arm; unassigned reviews have an explicit bucket.
Non-severity groups retain zero-finding and unavailable-document reviews.

`--by member` adds a `members` block attributing synthesized findings back to
voting panel members (`non_voting` advisory members are excluded). Each row
groups by repository, panel and member name, reporting total, attributed,
structured and skipped runs, findings raised, synthesis citations (`cited`),
multi-member agreements (`agreed`) and solo citations (`solo`). Citation counts
measure volume, not confirmed outcomes (panel parents do not receive rebuttal
labels), and multi-member findings count under each citing member. Single-input
passthrough runs increment `cited` without incrementing `agreed` or `solo`.
Panel runs whose stored `source_labels`, member documents, or completion times
cannot be attributed cleanly are skipped and counted in `skipped_panel_runs`.
`--min-samples` does not apply to `--by member`. `members.cost` and per-row
member spend cover attributed voting members only; whole-panel spend (including
synthesis and non-voting members) remains in `findings.cost`.

Cost is approximate spend on distinct retained eligible execution rows of the
completed logical reviews in the window, not all historical retries. Failed,
canceled and skipped parent runs, and members of panels whose parent did not
complete, are outside this cohort. Whole-panel cost includes parent and member
work, including failed invoked and advisory members of completed panels. Each
execution is charged once per cell; severity cells overlap when a review
contains several severities, so their spend is not additive. Runs that never
invoked an agent do not reduce cost coverage. A fully priced zero-dollar
execution counts as priced. A partly priced execution adds its recorded dollars
to spend and leaves coverage incomplete. Cost per confirmed finding is
unavailable without confirmed findings. Partial prices show a lower bound such
as `≥$2.00 (0/1 priced)`. The human output always shows total retained spend for
completed reviews only, with priced/eligible coverage when any execution is
eligible, including clean reviews that produce no severity row; it reads
`unavailable` when nothing was priced and no dollars were recorded. Per-cell
cost columns are omitted when no row has usable prices. JSON always preserves
eligible and priced denominators.

## Aggregate Cost

```bash
roborev report cost                     # All-time, current repo
roborev report cost --all               # All-time, all repos
roborev report cost --branch main       # Filter by branch
roborev report cost --repo /path/to/repo
roborev report cost --since 30d         # Last 30 days
roborev report cost --json              # Structured output for scripting
```

| Flag | Description |
|------|-------------|
| `--since <duration>` | Time window (e.g. `24h`, `7d`, `30d`; default: all time) |
| `--branch <name>` | Scope to a single branch |
| `--repo <path>` | Scope to a single repo (default: current repo) |
| `--all` | Aggregate across all repos (mutually exclusive with `--repo`) |
| `--json` | Structured output for scripting |

Cost is approximate and partial by design. roborev sums stored `cost_usd` values
from jobs where an agent actually ran, so the result is a lower bound when some
agents or models do not report cost. Human output shows coverage, for example
`Approx cost: ~$12.50  (8/10 jobs fully priced)`. JSON output includes
`total_usd`, `jobs_with_cost`, `jobs_total`, and `complete`.

`report cost`, the cost total in `report summary`, and the aggregate cost in the
terminal UI's queue status line mark coverage incomplete when this machine
records that a job discarded an attempt in which an agent ran, whether through a
retry, failover, rerun, interruption, or promotion to a design review by the
classifier; the total includes only the latest attempt's known cost.

See [Token Usage](#token-usage) for how per-job token and cost data is
collected.

## Experiment Reports

```bash
roborev report experiment review-session-resumption-v1
roborev report experiment review-session-resumption-v1 --since 2026-01-01T00:00:00Z --until 2026-02-01T00:00:00Z
roborev report experiment review-session-resumption-v1 --min-subjects 2 --json
```

| Flag | Description |
|------|-------------|
| `--since <RFC3339>` | Inclusive lower bound on assignment time; default: all time |
| `--until <RFC3339>` | Exclusive upper bound on assignment time; default: all time |
| `--min-subjects <N>` | Minimum contributing subjects per arm for each metric; positive integer, default: `4` |
| `--json` | Full structured report, including each arm's costliest review unit and its job/session references |

The daemon reports the immutable enrolled experiment, across repositories where
that ID was used. Unknown IDs return an error. Bounds accept RFC3339 timestamps
with offsets and are normalized to UTC. Reversed bounds and nonpositive minimums
are rejected. These windows select enrollment cohorts using
`experiment_assignments.assigned_at`, not historical result snapshots. `as_of`
records when the report was read. A before/after-promotion comparison is
descriptive and does not establish causality.

Each assignment is one review unit: a standalone review or an entire panel.
Subjects are repository-scoped branches identified by `subject_hash`. Most
metrics first average eligible units within each subject, then weight subjects
equally, so a busy branch counts once. Duration metrics instead calculate each
subject's p50 or p90 review duration, then average those percentiles. Standalone
duration runs from start to finish; panel duration runs from the earliest voting
member start to synthesis completion. Values use USD, seconds, finding counts
per review, or fractional rates as named below.

The report separates enrolled subjects, review units, pending units, and
failed/canceled/skipped units. It describes the **latest retained attempts**:
automatic retries and standalone reruns can replace earlier failures, timing,
and usage. It does not recover historical attempt spend. A panel's synthesis
alone supplies verdicts and findings; every member, including non-voting
members, and synthesis contributes spend. Missing components and running
advisory members keep panel cost incomplete.

| Metric | Meaning and direction |
|--------|-----------------------|
| `cost_per_review` | USD per review unit; lower is better |
| `duration_p50_seconds`, `duration_p90_seconds` | Subject-weighted review duration percentiles in seconds; lower is better |
| `job_failure_rate` | Fraction of terminal components failed or canceled in a complete unit; lower is better; skipped remains separate |
| `off_plan_rate` | Fraction of matched invoked components whose final agent differs from the frozen plan; lower is better |
| `fail_verdict_rate` | Fraction of readable review outputs with a fail verdict; descriptive higher/lower |
| `findings_critical_per_review`, `findings_high_per_review`, `findings_medium_per_review`, `findings_low_per_review` | Findings by severity per readable structured review; descriptive higher/lower |

Missing outputs, invalid verdicts, unknown plans, and unknown dollars stay
unknown; a missing outcome never counts as a pass or as zero findings. Each
metric shows its contributing subject and unit counts and coverage. Pending,
failed, canceled, and skipped units stay visible in the counts. Cost, duration,
failure, and off-plan metrics require complete coverage. Each is
`not enough data` when any required unit has no observation, even if enough
other subjects contribute. Verdict comparisons use only units with a known
verdict, and findings use only readable structured outputs. These metrics
compare the outcomes that exist and show partial coverage. Every metric still
needs the minimum number of contributing subjects. Cost comparison requires
complete units and full priced/eligible component coverage in both arms. Run
`roborev backfill-tokens` when stored usage is missing; a provider may still
lack prices. Off-plan attribution detects final-agent changes, not changed
models or earlier retries.

Closing a review does not confirm its findings. More findings or fail verdicts
do not demonstrate greater correctness. Finding-level correctness metrics are
omitted until durable finding labels exist.

Comparisons report experiment minus default. They use deterministic two-sided
subject-label permutation tests and within-arm subject bootstrap 95% intervals,
with 4,096 resamples. Permutations enumerate every allocation when at most 4,096
are possible; larger samples use Monte Carlo with an add-one correction. The
report identifies approximate permutation results. Bootstrap intervals always
remain approximate, even with exact permutations. At p=0.05, 4,096 Monte Carlo
resamples give standard error about 0.0034. The **95% randomization threshold**
is the null 95th percentile of absolute differences, not a minimum detectable
effect, power estimate, or A/A run. These are exploratory, unadjusted per-metric
comparisons.

The default minimum is four contributing subjects per arm. Balanced 3+3 samples
allow only 20 label allocations and a smallest two-sided p-value of 0.10; 4+4
allows 2/70, about 0.0286. Smaller positive minimums are accepted, but
attainable p-values still govern significance. This minimum establishes
eligibility, not statistical power.

Conflicting subject arms or incomplete frozen attribution block inference.
Allocation counts are compared with the stored ratio using a chi-square
diagnostic; small expected counts are marked approximate. Imbalance is a
warning, and ratios of zero or one cannot support two-arm inference.
Insufficient subjects or required coverage yields `not enough data`. A detected
increase in failure or off-plan rate gates other conclusions with
`reliability worse`. Detection requires both two-sided p \<= 0.05 and a
bootstrap interval excluding zero. Eligible metrics say `better`/`worse`, or
descriptive `higher`/`lower`, and otherwise `no detectable difference`. The free
comparisons declare no overall winner.

When the enrolled definition includes a
[success bar](/docs/configuration/#review-configuration-experiments), the report
also prints `bar met`, `bar not met`, or `not enough data`, with a reason and
per-guard results. The text heading reads
`Success bar across enrolled repositories`. The report's `method` fields add
`(exploratory, unadjusted look)` when both qualifiers apply. The optional JSON
`success` object is omitted when no bar was configured. Evaluation always uses
the stored definition; current config edits cannot move the bar. Success applies
to the selected assignment cohort and can change as outcomes accrue.

The primary needs a detected improvement in its declared direction, including
when its minimum is zero. Its conservative endpoint from the 95% bootstrap
interval (one-sided 97.5%) must meet the minimum effect. Guards bound
experiment-minus-default changes using the upper interval endpoint for `<=` and
the lower endpoint for `>=`. Percent conditions scale by `abs(default)` using
the default arm's point estimate; a zero baseline makes them unavailable, so use
an absolute tolerance such as `+0.05` when the default may be zero. Missing
required metric observations, incomplete coverage in either arm, insufficient
subjects, or incomplete integrity evidence yield `not enough data`.

A requirement that fails on available evidence makes the bar `bar not met`, even
when other requirements are `not enough data`. Failures are a detected
job-failure or off-plan regression, a primary without a detected improvement or
whose improvement bound misses the minimum, and a guard whose raw endpoint
misses its bound. A primary without detected improvement fails even when a
relative minimum is unavailable for a zero baseline; with detected improvement,
and nothing else failing, the bar is `not enough data`. The bar is
`not enough data` only when nothing fails and some required evidence is
unavailable. Each guard line shows its own state and reason. A detected
reliability regression blocks success even when reliability itself is the
primary objective.

Explicit guards, and a primary with a positive minimum, account for uncertainty
at the extremes. For `job_failure_rate`, `off_plan_rate`, or
`fail_verdict_rate`, an all-zero or all-100% arm widens the endpoint by an exact
one-sided bound when that extreme could hide an adverse change. When both arms
widen, each uses half the confidence tail. An arm near an extreme clears no more
easily than the same cohort with that arm exactly at the extreme; this orders
results and is not a coverage guarantee. On any other metric, an all-zero
endpoint-setting arm gives `not enough data`, because zero observations cannot
bound it. A guard or primary that clears only before widening reports
`not enough data`. A zero minimum asks only for detected improvement. The
implicit reliability gate tests only for a detectable regression and still
passes all-zero or all-100% cohorts.

Each report is an exploratory, unadjusted look at its selected assignment cohort
at `as_of`: `bar met` does not control error across repeated looks, promise the
bar will stay met, or establish causality.

See
[Review configuration experiments](/docs/configuration/#review-configuration-experiments)
to enroll reviews. The API is `GET /api/experiments/{id}/report`, with `since`,
`until`, and `min_subjects` query parameters. Invalid options return HTTP 400;
unknown IDs return HTTP 404. Reports exclude frozen configurations, prompts,
review output, and local paths.

## Insights

```bash
roborev report insights                          # Analyze last 30 days
roborev report insights --since 7d              # Last 7 days
roborev report insights --branch main           # Filter to main branch
roborev report insights --repo /path/to/repo    # Specific repository
roborev report insights --agent gemini          # Use specific agent
roborev report insights --wait=false            # Enqueue without waiting
roborev report insights --json                  # Output as JSON
```

| Flag | Description |
|------|-------------|
| `--since <duration>` | Time window for reviews (e.g. `7d`, `30d`, `90d`, `2w`; default: `30d`) |
| `--branch <name>` | Scope to a single branch |
| `--repo <path>` | Scope to a single repo (default: current repo) |
| `--agent <name>` | Agent to use for analysis |
| `-m, --model <model>` | Model to use |
| `--reasoning <level>` | Set reasoning depth (`thorough`/`standard`/`fast`) |
| `--wait` | Wait for completion and display result (default: true) |
| `--json` | Return job info immediately, overriding the default wait. Omit `--wait` or use `--wait=false`. |

Analyzes failing code reviews together with measured finding outcomes for the
same completion-time window to identify recurring patterns and recommend at most
one concrete improvement to review guidelines. The command loads the currently
resolved `review_guidelines` from global and repo config, full-window finding
counts, validated rebuttal labels (including labels on passing reviews), and any
prior completed insights run for the same repository and branch scope. If your
guidelines are longer than 10% of
[`max_prompt_size`](/docs/configuration/#prompt-size-budget), the agent sees
only the beginning, and roborev prints a warning to stderr (with `--json` too).

Each review panel contributes its synthesis review once; individual panel
members are excluded. Panel entries include the panel name and configured member
count, including advisory members. Closed reviews and trusted comments remain
available as context, while closure itself is treated as resolution rather than
a finding label.

The agent produces five numbered sections:

- **Recurring finding patterns** across distinct review job IDs
- **Hotspot areas** (files/packages with concentrated failures)
- **Noise candidates** backed by validated refuted rebuttal assessments
- **Guideline gaps** (patterns flagged by reviews but not covered by guidelines)
- **Suggested guideline additions**: at most one concrete guideline line in a
    ```` ```guideline ```` block backed by at least three distinct review job
    IDs and checked against confirmed or open counterexamples in the supplied
    evidence, or `"No guideline change recommended"` with a reason. When a prior
    completed insights run exists for the same scope, the analysis checks exact
    inclusion against the complete current guidelines and compares before/after
    counts only where denominators and windows are comparable.

If no failing reviews match the time window and branch filter, the command exits
with a message instead of queuing a job.

## Token Usage

Token usage is tracked automatically for completed jobs. Usage appears in the
TUI review header and `roborev job show` output (e.g. `118.0k ctx · 28.8k out`).
roborev reads it from two places:

- **The job log.** Codex and Claude Code write their own usage into the per-job
    log, so these jobs need no other tool. Codex logs token counts. Claude Code
    logs input, cache read, cache write, and output tokens plus the CLI's own
    cost figure, summed over every model the run used. If a `claude_code_cmd`
    wrapper runs the CLI more than once in a job, each run is counted once and
    the job records their total.
- **A usage provider.** The local `agentsview` CLI or a configured usage server
    adds peak context size and a cost estimate, and supplies usage for agents
    that do not log it. When a provider reports a price, that price replaces the
    logged one. A job that ran the Claude CLI more than once keeps its logged
    total, because a provider lookup covers a single session.

When supported, roborev uses `session usage --no-sync` to read archived usage,
including subagents, without synchronizing source transcripts. Run AgentsView's
watcher or synchronize separately to keep the archive current. On older CLIs,
roborev retries without `--no-sync` or uses the legacy `token-use` command when
`session usage` is unavailable. These fallback commands may synchronize sources.

When pricing is available, the usage summary also includes a model-pricing cost
estimate (e.g. `118.0k ctx · 28.8k out · ~$0.42`), and the TUI queue displays a
default-visible "Cost" column with the per-job estimate. The cost column stays
blank for unpriced models and for jobs whose usage has not yet been fetched. The
tilde marks the value as a model-pricing estimate rather than a billed amount.
AgentsView versions without cost support still provide token counts.

Background fixes with **Plan first** track separate planning and implementation
sessions. The job's usage combines both phases. Cost remains unpriced until all
expected sessions have pricing data; the daemon's reconciliation and
`backfill-tokens` fetch every recorded session. Session IDs alone do not produce
a usage summary. This accounting also preserves usage for a failed or canceled
attempt when a phase has already run.

Fresh agent sessions can finish before agentsview has indexed their final usage.
roborev briefly retries a missing session lookup before storing the job-log
token fallback. The daemon then continues reconciling recent unpriced jobs (up
to a week old) in the background, including after a restart, so a price that
appears later is stored without an operator running a backfill. If the database
missed the session ID, the daemon first recovers it from the per-job JSONL log
when that log is still available.

For local or remote AgentsView servers, configure global `[agentsview] url` and
optionally `token_file` (or the daemon's `AGENTSVIEW_SERVER_TOKEN`). This uses
authenticated HTTP, includes subagents, and supports raw session IDs on
AgentsView v0.46.1 or later through session ID resolution. The server must index
the sessions first. `roborev doctor` reports the running daemon's provider and
probes reachability and authentication in the daemon's environment. When the
daemon cannot supply this diagnostic, the shell-only result remains a warning.
Backfill uses the same provider as live jobs. See
[AgentsView](/docs/configuration/#agentsview).

For other usage services, `[cost] endpoint` continues to provide a generic HTTP
URL template. It cannot be combined with `agentsview.url`. See
[Cost Usage Endpoint](/docs/configuration/#cost-usage-endpoint).

To backfill token data for older jobs:

```bash
roborev storage backfill-tokens             # Fetch token data for all eligible jobs
roborev storage backfill-tokens --dry-run   # Preview without writing
```

| Flag | Description |
|------|-------------|
| `--dry-run` | Preview candidates without fetching or storing data |

The backfill scans eligible terminal jobs that need token or price data. This
includes failed, canceled, and skipped jobs when an agent ran. Codex and Claude
Code jobs are filled from their job logs while those logs still exist, with or
without a usage provider. Jobs whose session files have been deleted are skipped
unless the job log supplies the data. Sessions reused by more than one started
job are also skipped because their cumulative usage cannot be assigned safely to
one job.

## CI Review

```bash
roborev ci review                            # Auto-detect from GitHub Actions / GitLab CI env
roborev ci review --ref HEAD~3..HEAD         # Explicit ref range
roborev ci review --gh-repo myorg/myrepo --pr 42  # Explicit GitHub repo and PR
roborev ci review --gl-repo mygroup/myproject --pr 42  # Explicit GitLab project and MR
roborev ci review --agent codex,gemini        # Multiple agents
roborev ci review --comment                  # Post results as PR/MR comment
```

| Flag | Description |
|------|-------------|
| `--ref <range>` | Git ref or range to review (default: in GitHub Actions, the PR's merge base to its head, from `GITHUB_EVENT_PATH`; in GitLab CI, the [detected range](/docs/integrations/gitlab/)) |
| `--comment` | Post results as a PR comment (GitHub) or MR note (GitLab) |
| `--gh-repo <owner/repo>` | GitHub repo (case-insensitive; default: `GITHUB_REPOSITORY` env var) |
| `--gl-repo <group/project>` | GitLab project path, subgroups allowed (case-insensitive; default: `CI_MERGE_REQUEST_PROJECT_PATH`, then `CI_PROJECT_PATH`); mutually exclusive with `--gh-repo` |
| `--gl-host <url>` | GitLab server URL or hostname; selects GitLab (default: `CI_SERVER_URL`, then `GITLAB_HOST`/`GL_HOST`); hardcode it in the job script when `GITLAB_TOKEN` is protected; mutually exclusive with `--gh-repo` |
| `--pr <number>` | PR number / GitLab MR IID (default: `GITHUB_EVENT_PATH` or `CI_MERGE_REQUEST_IID`) |
| `--agent <names>` | Agents to use (comma-separated, default: `[ci]` config, then auto-detect) |
| `--review-types <types>` | Review types to run (comma-separated: `security`, `design`, `lookahead`, `test-value`, `exhaustive`, `default`; default: `[ci]` config, then `security`) |
| `--reasoning <level>` | Legacy (`fast`/`standard`/`thorough`/`maximum`) or exact (`low`/`medium`/`high`/`xhigh`/`max`) reasoning |
| `--min-severity <level>` | Lowest severity that fails the combined review (`low`/`medium`/`high`/`critical`); lower findings are still reported |
| `--upsert-comments` | Update the previous roborev comment instead of adding one (overrides `[ci] upsert_comments`) |
| `--synthesis-agent <name>` | Agent for combining multi-job results |
| `--synthesis-model <model>` | Model for combining multi-job results (overrides project and `[ci]` config) |

Runs a one-shot review without a daemon or database. Designed for CI pipelines
where you want review results as part of the build, not as a background service.
Refs such as `HEAD~3..HEAD` resolve to commit SHAs before the agents start.
Prompts, finding location checks, synthesis, and the final comment use those
same commits even if a branch moves during the review.

Without flags, `ci review` runs the agents and review types from the `[ci]`
config, including a `[ci.reviews]` table. With only `--agent`, each agent runs
the types the config gives it. An agent with no types in the table, whether
unlisted or set to `[]`, runs every type in the table; to skip an agent, leave
it out of `--agent`. With `--review-types`, every agent runs the types you name.
The agents come from `--agent`, or else from `[ci] agents` or auto-detection,
not from the table. If the config lists no reviews, as with an empty
`[ci.reviews]` table in the repo, `ci review` skips the review and exits `0`
unless you pass `--review-types`.

With `--comment`, roborev calls the forge only when at least one completed agent
produced substantive review output. Empty responses and roborev's empty-output
placeholder do not qualify. If every agent fails before producing output, the
command writes its diagnostic summary to the CI log, makes no comment request,
and exits nonzero for actionable failures. A batch stopped only by exhausted
quota or provider outages exits successfully because there is no actionable
review failure.

In GitHub Actions, `ci review` auto-detects `GITHUB_REPOSITORY`, `GITHUB_REF`,
and `GITHUB_EVENT_PATH` so you can run it with no flags. Outside GitHub Actions,
pass `--gh-repo` and `--ref` explicitly.

In GitLab CI, `ci review` auto-detects the project
(`CI_MERGE_REQUEST_PROJECT_PATH`, the merge request's target project, falling
back to `CI_PROJECT_PATH`), `CI_MERGE_REQUEST_IID`, `CI_SERVER_URL`, and the
review range: `CI_MERGE_REQUEST_DIFF_BASE_SHA` as the base and
`CI_MERGE_REQUEST_SOURCE_BRANCH_SHA` (merged results pipelines) or
`CI_COMMIT_SHA` as the head. Forge detection precedence is: explicit flags
(`--gl-repo`/`--gl-host` for GitLab, `--gh-repo` for GitHub), then GitLab CI
(`GITLAB_CI=true`), then GitHub Actions (`GITHUB_ACTIONS=true`) — the GitLab
indicator wins when both are set because a GitLab pipeline starter can inject
`GITHUB_ACTIONS=true`, while the reverse requires committed workflow code.
Posting an MR note requires a project access token with the `api` scope exposed
as `GITLAB_TOKEN` — `CI_JOB_TOKEN` cannot create notes. When that token is a
protected variable, hardcode `--gl-host https://gitlab.example.com` in the job
script: `CI_SERVER_URL` is overridable by whoever starts the pipeline, the
script is not. See the [GitLab Integration](/docs/integrations/gitlab/) trust
model.

Exit codes: `0` on success or when all agents were skipped due to quota
exhaustion or provider outages, non-zero on real failures.

See: [GitHub Integration](/docs/integrations/github/),
[GitLab Integration](/docs/integrations/gitlab/)

## GitHub Actions Setup

```bash
roborev init gh-action                          # Generate workflow file
roborev init gh-action --agent codex            # Specify agents
roborev init gh-action --output .github/workflows/review.yml
roborev init gh-action --force                  # Overwrite existing
roborev init gh-action --include-drafts         # Also review draft PRs
roborev init gh-action --roborev-version 0.34.0 # Pin version
```

| Flag | Description |
|------|-------------|
| `--agent <names>` | Agents to include in the workflow (repeatable) |
| `--output <path>` | Output path (default: `.github/workflows/roborev.yml`) |
| `--force` | Overwrite an existing workflow file |
| `--include-drafts` | Review draft PRs too (default: skip drafts) |
| `--roborev-version <ver>` | Pin roborev version in the workflow (default: latest) |

Generated workflows skip draft PRs by default and run when a PR is marked ready
for review. `--include-drafts` also permits draft reviews. Both modes cancel
overlapping runs for the same workflow and PR. Regenerate existing files with
`roborev init gh-action --force` to adopt this behavior; add `--include-drafts`
if you want draft reviews.

Generates a GitHub Actions workflow that:

1. Checks out the repository
1. Downloads and installs roborev with SHA256 verification
1. Runs `roborev ci review --comment` on eligible PRs
1. Posts review results as PR comments

Agent API keys are read from repository secrets (e.g. `ANTHROPIC_API_KEY` for
Claude Code, `OPENAI_API_KEY` for Codex). Add the required secrets in your
repository's Settings > Secrets and variables > Actions.

See: [GitHub Integration](/docs/integrations/github/)

## Code Analysis

```bash
roborev analyze duplication ./...                   # Find duplication
roborev analyze refactor --fix "*.go"              # Suggest and apply refactors
roborev analyze complexity --per-file "src/*.go"    # One job per file
roborev analyze test-fixtures "internal/*_test.go" # Find test helper opportunities
roborev analyze refactor --branch                  # Analyze changed files on branch
roborev analyze refactor --branch=feature-xyz      # Analyze a specific branch
roborev analyze security ./...                     # Security-focused analysis
roborev analyze --list                             # List analysis types
```

With `--fix`, the analysis job stays open if the agent makes no changes or
leaves changes uncommitted without making any commit. If the agent commits only
part of a fix, the job still closes, so check `git status` for the rest.

| Flag | Description |
|------|-------------|
| `--agent <name>` | Use specific agent |
| `-m, --model <model>` | Model to use |
| `--reasoning <level>` | Set reasoning depth |
| `--wait` | Wait for completion and display result |
| `--quiet` | Suppress output |
| `--branch [name]` | Analyze files changed on branch (optionally specify branch name) |
| `--base <branch>` | Set the comparison base (default: auto-detect). Requires `--branch`. |
| `--per-file` | One analysis job per file |
| `--fix` | Analyze then apply fixes automatically. With `--branch`, check out the named branch first. |
| `--fix-agent <name>` | Agent for fix step |
| `--json` | Return job info immediately, including in `--per-file` mode. Incompatible with `--wait` and `--fix`. |
| `--list` | List available analysis types |
| `--show-prompt <type>` | Show prompt template |

With `--fix`, if roborev can't queue a review of the fix commit, it leaves the
analysis job open and comments on it with the commit ID. It prints a warning
even with `--quiet`. If the fix commit is excluded from reviews, the analysis
job still closes.

See: [Assisted Refactoring](/docs/guides/assisted-refactoring/)

## Custom Agent Tasks

```bash
roborev run "Explain the architecture"
roborev run --wait "Review src/auth/ for security issues"
roborev run "Find simplification opportunities in src/utils/"
roborev run --agentic "Add input validation to all endpoints"
roborev run --json "Explain the architecture"
cat review-checklist.txt | roborev run --wait
git diff | roborev run --wait "Summarize this change"  # Task first, then the piped diff
```

When stdin is not a terminal, `run` reads it to the end (EOF) before starting,
even if you give a task. In scripts and loops with no input to send, add
`</dev/null` so `run` doesn't wait for input or consume the loop's:

```bash
roborev run "Explain the architecture" </dev/null
```

| Flag | Description |
|------|-------------|
| `--wait` | Wait for completion and display result |
| `--quiet` | Only show progress/elapsed time |
| `--agent <name>` | Use specific agent |
| `--reasoning <level>` | Set reasoning depth |
| `--agentic, --yolo` | Enable agentic mode (can modify files) |
| `--no-context` | Don't include repository context |
| `--label <string>` | Custom label displayed in TUI (default: `run`) |
| `--json` | Emit one launch receipt with `job_id`, `job_uuid`, `git_ref`, and `status`; incompatible with `--quiet`, `--wait`, and global `--verbose` |

See: [Custom Agent Tasks](/docs/advanced/custom-tasks/)

## Configuration

By default, `config get` and `config list` show each key's own value across
global, project, and repo settings. They don't substitute another key's value
when a review would fall back to it.

```bash
roborev config get agent             # Get merged value for this repo
roborev config get default_agent --global    # Get from global config only
roborev config get agent --local     # Get from repo config only

roborev config set agent codex     # Set in repo config (default)
roborev config set default_agent codex --global  # Set in global config

roborev config list                  # List merged config
roborev config list --show-origin    # Show where each value comes from

roborev config validate              # Validate merged config and experiments
roborev config validate --global     # Validate global config only
roborev config validate --local      # Validate repo config only
```

| Flag | Description |
|------|-------------|
| `--global` | Use global config (`~/.roborev/config.toml`) |
| `--local` | Use repo config (`.roborev.toml`) |
| `--show-origin` | Show where each value comes from (`local`, `project`, `global`, `default`, or `local+global`) in list output |

See: [Configuration](/docs/configuration/)

## Repository Management

```bash
roborev repo list                       # List all repos
roborev repo show example                # Show repo details
roborev repo rename example renamed         # Rename display name
roborev repo move example renamed  # Update root path after a directory move
roborev repo delete example              # Remove from tracking
roborev repo merge source target          # Merge reviews between repos
```

See: [Repository Management](/docs/guides/repository-management/)

## Daemon & Hooks

Automatic daemon discovery uses live runtime records from the selected data
directory (`~/.roborev` by default, or `ROBOREV_DATA_DIR`). A response on the
default loopback port does not identify your daemon: another local account may
own that port. When no runtime is found, commands that start the daemon launch
your own instance; other requests report that the daemon is not running. When
`daemon_managed = true` (or `ROBOREV_NO_AUTOSTART=1`) is set, commands never
launch a detached daemon and instead start `daemon_service_unit` and wait up to
10 seconds. See [Managed daemon mode](/docs/configuration/#managed-daemon-mode).

Use `--server <address>` to select an endpoint explicitly, including a manually
managed daemon without a runtime record. The CLI probes that endpoint and does
not start or restart a local daemon on its behalf.

```bash
roborev daemon start             # Start background daemon
roborev daemon stop              # Stop daemon
roborev daemon restart           # Restart daemon
roborev daemon restart --running=interrupt # Requeue running jobs and restart
roborev daemon status            # Show daemon, web UI, and queue status
roborev daemon run               # Run in foreground
roborev daemon pause                    # Pause queue processing
roborev daemon resume                  # Resume queue processing
roborev job cancel 42          # Cancel one queued or running job

roborev daemon status --json     # Structured status for scripting

roborev post-commit              # Hook entry point (called by git hook)
roborev hook install             # Install post-commit hook
roborev hook install --force     # Overwrite existing hook with a fresh one
roborev hook uninstall           # Remove hook
```

| Flag | Description |
|------|-------------|
| `--json` | Emit daemon, web UI, and queue status as JSON. Includes the canonical browser origin as `web_url` (with `web_disabled_reason` set to `config` or `missing-web-assets` when the browser listener is not running), active snoozes under `daemon.active_snoozes`, and the active daemon endpoint as `network`, `address`, and `port` fields alongside queue counters and version fields |
| `--running=wait\|interrupt` | On daemon restart, finish running jobs by default (`wait`) or interrupt and requeue them (`interrupt`) |
| `--force` | Overwrite an existing post-commit hook with a fresh one |

Restart waits for running jobs to finish by default. With `--running=interrupt`,
running jobs go back to the queue without using a retry and start over after the
restart; rebuttals resume their agent session. A daemon from an older roborev
release rejects the flag, so restart it once without it. If Ctrl-C stops a
waiting restart, rerun it with `--running=interrupt` while the daemon is still
draining.

`roborev daemon start`, `roborev daemon restart`, and `roborev daemon status`
print the canonical browser URL. If the running daemon has no browser listener,
they explain why when the daemon published a reason —
`Web UI: disabled (this build has no embedded web assets; reinstall from an official release)`
or `Web UI: disabled ([web] enabled = false)` — and print `Web UI: unavailable`
otherwise, instead of silently omitting the application. The older
`roborev status` spelling remains a hidden compatibility command with identical
stdout.

When Agent Hook reminders are snoozed, `roborev daemon status` lists every
active scope with its repository, exact worktree, branch, and local expiry time.
The section is omitted when no snoozes are active. JSON output exposes the same
records under `daemon.active_snoozes`.

If daemon access is denied, `roborev daemon status` reports the status as
unavailable and suggests allowing loopback or Unix-socket access when running in
a sandbox. It does not treat permission denial as proof that the daemon is
stopped, and it does not start or restart the daemon. JSON output keeps
`running: true` and includes the access error.

`pause` and `unpause` are daemon-wide queue controls. Pausing prevents workers
from starting new queued jobs, but running jobs continue to completion. A paused
queue survives daemon restarts and is shown in `roborev daemon status` and the
TUI. Use `cancel` when you need to stop one queued or running job instead of
pausing the whole queue.

Daemon shutdown also stops workers from claiming new jobs. If work is active, a
graceful restart reports that it is waiting, lets running jobs and worker
finalization finish without a timeout, and only then starts the replacement
daemon. On macOS, `daemon restart` restarts an owned daemon through its
LaunchAgent; on Linux, through its systemd user service.

!!! tip "Broken post-commit hook?"

    If your post-commit hook was corrupted during a previous upgrade (e.g. a stray
    `fi` or missing lines), run:

    ```bash
    roborev hook install --force
    ```

    This replaces the hook entirely with a known-good version.

### Post-Commit Hook Entry Point

`roborev post-commit` is the command the git hook calls after each commit. You
do not need to run it manually. It silently exits on any error so hooks never
block commits.

```bash
roborev post-commit              # Called by the git post-commit hook
```

| Flag | Description |
|------|-------------|
| `--repo <path>` | Path to git repository (default: current directory) |
| `--base <branch>` | Base branch for branch review comparison |

By default, `post-commit` reviews the single commit at HEAD. To review the
entire branch (all commits since diverging from the base branch) instead, set
`post_commit_review = "branch"` in `.roborev.toml`:

```toml
# .roborev.toml
post_commit_review = "branch"
```

When set to `"branch"`, each commit triggers a `merge-base..HEAD` range review.
On the base branch itself, detached HEAD, or any error, it falls back to a
single-commit review.

To reduce review noise from small commits, batch them globally in
`~/.roborev/config.toml` or per repository in `.roborev.toml`:

```toml
post_commit_batch_size = 5
post_commit_quiet_period = "5m"
```

The hook queues one review over the pending commits when five have accumulated
or five minutes pass without a new commit, whichever comes first. Either setting
works alone. The pre-push hook attempts to queue a partial batch before push,
but it does not block the push if queueing fails. A batch size below `2` and an
empty or `"0"` quiet period each turn off that threshold.

See: [Configuration](/docs/configuration/#post-commit-review-mode) and
[Post-Commit Review Batching](/docs/configuration/#post-commit-review-batching)

## Agent Hook

```bash
roborev agent setup                     # Connect Claude Code and Codex
roborev agent setup --mcp               # Also register MCP
roborev agent setup --check             # Check readiness
roborev agent setup --print             # Print Claude and Codex MCP commands
roborev agent hook install              # Install profiles for detected agents
roborev agent hook install --agent all  # Install all twelve integrations
roborev agent hook install --agent hermes --config ~/.hermes/config.yaml
roborev agent hook install --binary ~/.local/bin/roborev
roborev agent hook check --agent codex  # Inspect hook registration and trust
roborev agent hook uninstall --agent qwen --dry-run
roborev agent hook uninstall --agent qwen
roborev agent hook dump --agent qwen    # Native JSON config on stdout
roborev agent hook dump --agent hermes  # Native YAML config on stdout
roborev agent hook run --agent codex --source roborev-agent-hook              # Internal harness runtime installed by agent-hook install
roborev agent hook status               # Tracked session counters as JSON
roborev agent hook reset example-session   # Reset one session (or --all)
```

If Codex asks for review, run `/hooks` in Codex, then recheck. The MCP check may
start the configured server, and Codex may update its runtime state.

An app that has obtained the user's consent can run
`roborev agent setup --agent codex --codex-executable /path/to/codex --approve-new-codex-hooks`.
This approves only hooks installed by that run. The caller must avoid editing
hook config while setup runs. If approval fails, the final check reports the
hook's state and next step. For `untrusted` or `modified`, approve the hook in
Codex's `/hooks`. For `disabled` or `unknown`, follow the reported next step,
then review the hook in `/hooks`. A retry treats it as an existing hook. In a
terminal, setup may offer its usual approval prompt in the same run if its own
initial snapshot succeeded and the final check finds an enabled, untrusted or
modified new hook.

### Setup flags

| Flag | Description |
|------|-------------|
| `--agent <name>` | Select `claude` or `codex`; repeat or use a comma-separated list |
| `--codex-executable <path>` | Use this Codex executable for setup and checks |
| `--approve-new-codex-hooks` | Approve newly installed Codex hooks after obtaining the user's consent; cannot be combined with `--check` or `--print` |
| `--mcp[=false]` | Select MCP or CLI mode; omission keeps the installed mode |
| `--replace` | Take over foreign roborev hooks and selected same-named MCP servers |
| `--check` | Check readiness without installing |
| `--json` | Print the readiness report as JSON |
| `--print` | Print manual MCP registration commands |
| `--server <address>` | Select the daemon for setup or printed commands; cannot be combined with `--check` |

### Hook registration flags

| Flag | Description |
|------|-------------|
| `--agent <name>` | `claude`, `codex`, `copilot`, `cursor`, `droid`, `gemini`, `hermes`, `omp`, `pi`, `qwen`, `grok`, `zcode`, or `all` for install, check, or uninstall |
| `--dry-run` | Report whether each target needs changes without writing (`install` and `uninstall`) |
| `--config <path>` | Override the native config path for one explicit profile |
| `--replace` | Take over foreign roborev hooks only, for one explicit Kit profile (not Grok or ZCode) |
| `--command <cmd>` | Override the full command for one explicit profile; it must select the same agent |
| `--binary <path>` | Bare `roborev` or `roborev.exe` is checked on PATH and kept as given. Other values (including shims) are saved as absolute paths; pass a full path to pin one. Replaces the path in an existing hook, even if the old program still runs. Mutually exclusive with `--command` |

If another manager owns a hook with roborev's marker, Kit leaves it alone and
reports the conflict. Use `roborev agent setup --check` to inspect Claude Code
and Codex. To take over a hook, stop managing it in the other tool, then preview
with `roborev agent hook install --agent claude --replace --dry-run` and omit
`--dry-run` to apply. Keep the same config and command overrides.

Install and check detect agents by executable or existing config directory.
Uninstall requires a profile or `--agent all`, which skips detection. See
[checking and removing registrations](/docs/agent-hook/#check-and-remove-registrations)
for readiness states and what uninstall preserves. Factory Droid remains
user-scoped and rejects project `.factory/hooks.json` paths. Hermes queues
post-tool reminders for a later `Stop`. Cursor records the same events as other
profiles but emits no control response.

See [Agent Hook](/docs/agent-hook/) for profile detection, threshold
configuration, the exact-ID fix workflow, and declarative config details.

## Diagnosing Setup

```bash
roborev doctor                 # Check config, daemon, agents, and this repo
roborev doctor --json          # Machine-readable report for scripts and agents
roborev doctor --repo /path/to/repo   # Check a different repository
```

`roborev doctor` reads configuration and daemon state and reports problems with
a suggested fix for each. MCP readiness checks may start the configured server
and daemon. Doctor reports the daemon's state before and after those checks.

| Area | What doctor checks |
|------|--------------------|
| Configuration | Global and repo config load and validate; unknown (usually misspelled) keys; `.roborev.toml` on the default branch parses |
| Daemon | Running, same version as the CLI, queue not paused, healthy components, recent daemon errors |
| Agents | Agents the daemon can run; agents found in your shell but not on the daemon's `PATH`; agents that need sign-in (`sign-in needed`); what runs post-commit and manual reviews (the selected review panel's members and synthesis agent, planned by the same code that queues a review, including a review experiment's experimental arm, or the single review agent and its backup); every agent named in config or an experiment's experimental arm. The daemon resolves each agent itself |
| Recent failures | Failed jobs queued in the last 7 days, grouped by agent; post-commit hook runs that failed to queue a review. If the hook log records skips but no queued reviews, doctor reports the most recent skip as information |
| Repository | Registered with the daemon; git hooks installed and current; `snapshot_dir` usable |
| Review guidelines | `review_guidelines` or `REVIEW.md` exist; when security reviews are enabled, the guidelines describe security or a threat model; loaded `[agent_hook] review_flow` source or load error |
| Integrations | `[[hooks]]` entries that can never fire or whose `kata` or `bd` CLI is missing from the daemon's `PATH` (a `kata` hook does not need the CLI when the Kata API connection is on), `integrations.kata` for the daemon's Kata API connection (its state, the project a hook files into for this repo, and the server version), `[sync]` problems, CI poller settings and per-PR CI run bursts, and `integrations.kata_rubrics` for the daemon's rubric archiving setup |

Each check reports `ok`, `info`, `warn`, or `fail`. The command exits `1` when
any check fails and `0` otherwise, including when there are only warnings.

In a terminal, `doctor` colors the status labels and summary. Set `NO_COLOR=1`
or `ROBOREV_COLOR_MODE=none` to disable color. Redirected output and `--json`
always use plain text.

When CI polling is enabled, doctor checks the last 7 days of CI panel runs
across all repositories, including when `--repo` selects a repository. The
`integrations.ci_bursts` check warns when any PR started more than 10 runs
within one hour, and lists each such PR. The total number of runs on a PR does
not matter: a PR that takes dozens of refinement rounds over several days is
normal. A fast refinement loop runs a round every 5 to 10 minutes, and the
default `ci.throttle_interval` allows one run per hour for authors who do not
bypass it, so more than 10 in an hour usually means repeated reruns or the
poller re-enqueuing the PR.

The burst check skips disabled polling, a stopped daemon, and a summary without
CI panel data. A summary API error produces an `info` check with the error. To
see each PR's busiest hour, run `roborev report summary --all --since 7d`.
Doctor also reports an empty `ci.repos` or invalid `ci.quiet_hours` when CI
polling is enabled.

Security reviews count as enabled for a repository when the panel selected by
`review.default_panel` or `review.hook_review_panel`, in the default config or
in a review experiment's experimental arm, has a member with
`review_type = "security"`. In that case, missing review guidelines are a
failure: security reviewers need a threat model to judge what is trusted.
Without security reviews, missing guidelines are a warning.

With `--json`, the report has this shape. Check IDs are stable.

```json
{
  "version": "v0.71.0",
  "repo": "/path/to/repo",
  "checks": [
    {
      "id": "agents.daemon_path",
      "category": "agents",
      "status": "warn",
      "summary": "1 agent installed here cannot be run by the daemon",
      "details": ["claude-code: found at /opt/bin/claude in this shell, but not on the daemon's PATH"],
      "fix": "run 'roborev daemon restart' from this shell, or set the agent's *_cmd config key to an absolute path"
    }
  ],
  "summary": {"ok": 12, "info": 1, "warn": 1, "fail": 0}
}
```

## Checking Agents

```bash
roborev agent check                # Smoke-test all installed agents
roborev agent check --agent codex  # Test a specific agent
roborev agent check --timeout 30   # Set timeout per agent (seconds)
```

| Flag | Description |
|------|-------------|
| `--agent <name>` | Test one agent by name or alias (such as `claude` for `claude-code`). Unknown names return an error. |
| `--timeout <secs>` | Timeout per agent (default: 60) |

Health checks honor configured `*_cmd` overrides, so they test the same binary
or wrapper that roborev uses.

Agents with structured output (Codex, Claude Code, Pi, omp, Grok, Gemini on agy)
are checked through the JSON Schema mode their reviews use. For those agents the
check does not exercise the plain prompt path that fix and refine use.

## Agent Skills

```bash
roborev agent skills install            # Install skills for agents
roborev agent skills install --replace  # Replace skills that differ from this release
roborev agent skills update             # Update installed skills
roborev agent skills update --replace   # Replace skills that differ from this release
```

Installed skills that differ from this release are kept by default; the command
lists the kept skills and exits with an error until you rerun with `--replace`.
Bundled skills pass the hidden `--from-skill` flag on the roborev commands they
run. Eligible calls count as agent activity instead of app opens.

See: [Agent Skills](/docs/guides/agent-skills/)

## Kata Finding Discussions

When `[integrations.kata] enabled = true`, use `roborev kata` to inspect,
publish, and reply to individual structured review findings in Kata through the
local daemon's configured connection (not exposed over remote HTTPS or remote
browser sessions):

```bash
roborev kata show 42                              # Read-only view of findings and replies
roborev kata show --issue reviews#abc4 --json     # Inspect an explicit Kata issue as JSON
roborev kata create 42                            # Publish or resume within the 7-day window
roborev kata comment 42 --confirm 1 -m 'Reproduced on main: TestSessionNil panics when the session is nil.'
roborev kata comment 42 --refute c:000001 --reason false-positive -m 'Guarded in middleware.go:24 before handler runs.'
```

| Subcommand | Description |
|------------|-------------|
| `kata show <job\|issue>` | Read-only inspection of issue status, finding roots, and attributed replies (`--issue`, `--json`) |
| `kata create <job>` | Publish or resume finding comments for an eligible failing review matching a configured `findings` hook (`--json`) |
| `kata comment <job\|issue>` | Send a typed `--reply`, `--confirm`, `--refute`, or `--supersede` targeting a 1-based finding number, comment UID, or `c:<handle>` (`-m`, `--reason`, `--teammate`, `--issue`, `--force`, `--json`) |

See:
[Kata Integration](/docs/integrations/kata/#individual-finding-comments-and-typed-replies)

## MCP Server

```bash
roborev mcp serve                # Serve review reads and bookkeeping tools over stdio
roborev mcp status               # List daemons serving the HTTP MCP endpoint
roborev mcp status --json        # Same as a JSON listener array
```

Exposes roborev review data to MCP clients. The stdio server reads from the
daemon over its HTTP API and starts the daemon when needed. Set
`[mcp] enabled = true` to also serve streamable HTTP at `/mcp` on the daemon
listener.

See: [MCP Server](/docs/integrations/mcp/)

## Sync & Streaming

```bash
roborev sync status              # Show PostgreSQL sync status
roborev sync now                 # Trigger immediate sync

roborev job stream                   # Stream all events (JSONL)
roborev job stream --repo .          # Filter to current repo
```

If the local event stream ends, `roborev job stream` prints an error and exits
with code 1. Run it again to keep streaming. You will miss any events sent
before it reconnects. Ctrl-C exits with code 0.

See: [PostgreSQL Sync](/docs/advanced/postgres-sync/),
[Event Streaming](/docs/advanced/streaming/)

## Multi-Repo Workspaces

`roborev job list` lists jobs for repos anywhere under the current directory, so
you can run it from a parent directory that contains multiple repos. When no
jobs match, a hint points to jobs outside the directory or on other branches.
Outside a repository, `roborev fix` and `roborev job compact` also point to
repos with completed, unclosed jobs when no jobs match the current directory.
Use `roborev repo list`, then `roborev job list --repo <path> --all-branches` to
inspect those jobs. `roborev review` suggests repo-level review commands when
run from a workspace root, making it easy to review across projects.

## Global Flags

These flags work across most commands:

An explicit `--server` selects a daemon you manage. If that daemon is
unavailable, the command returns an error without starting or restarting a local
daemon.

| Flag | Description |
|------|-------------|
| `--server <addr>` | Daemon address. Without it, the CLI uses the daemon named by this data directory's runtime records. Accepts `unix://` for Unix domain sockets |
| `-v, --verbose` | Verbose output |

## Update

```bash
roborev update                       # Update to latest version
roborev update --force               # Replace a development build
roborev update --running=wait        # Finish active reviews first
roborev update --running=interrupt   # Requeue active attempts, then update
roborev update --running=abort       # Update only when no reviews are active
roborev update --no-restart          # Install without daemon coordination
```

The updater coordinates daemon replacement with the review queue:

- `--running=wait` prevents new reviews from starting and waits for active
    reviews to finish.
- `--running=interrupt` cleanly stops active attempts and requeues them without
    consuming a retry.
- `--running=abort` updates only when the daemon atomically confirms that no
    reviews are running. A busy result exits nonzero.
- Without `--running`, interactive updates prompt when reviews are active.
    `--yes` defaults to `wait`.
- `--no-restart` skips daemon preparation, restart, and Git hook repair.
    Installed bundled skills are still updated (keeping skills that differ from
    this release).

On macOS, `update` restarts an owned daemon through its LaunchAgent; on Linux,
through its systemd user service. When `daemon_managed = true` (or
`ROBOREV_NO_AUTOSTART=1`) is set, `update` behaves as if `--no-restart` were
given so the service manager restarts the daemon on its own schedule. When the
daemon is running at the start, an ownership failure stops the update before
installation; use `--no-restart` to install without restarting it. A daemon that
appears during installation is checked afterward. If that ownership check fails,
the update reports that the binary is installed and instructs you to restart the
daemon through its job or unit.

When an interactive update finds active reviews, it asks once:

```text
3 reviews are currently running.

  [w] Wait for them to finish, then update
  [u] Update now; interrupt and restart them automatically
  [a] Abort

Choice [a]:
```

The daemon continues accepting enqueues during an update drain but does not
claim them until the replacement daemon is ready. A user cancellation remains
terminal. An update interruption starts a fresh attempt and discards the partial
attempt log, except that a rebuttal preserves and resumes its original agent
session. Non-interactive waits have no updater-specific deadline; they are
bounded by the configured job timeout (30 minutes by default).

Successful updates use a compact phase summary. The final success line appears
only after the replacement daemon is responsive and reports the installed
version:

```text
Downloading  100% (20.3 MB)
Installing   done
Daemon       restarted (v0.65.0)
Git hooks    done
Skills       done

Updated roborev to v0.65.0
```

If no daemon is running initially, the updater checks again before and after
installation so a daemon started concurrently is still drained, restarted, and
version-verified. The daemon phase says `not running` only when both checks stay
empty. Pressing Ctrl-C before installation releases the update drain. Pressing
it after installation exits nonzero and tells you to run
`roborev daemon restart` rather than claiming the update completed.
