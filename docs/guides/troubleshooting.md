---
type: Guide
title: Troubleshooting
description: Diagnose and fix common roborev issues.
generated: {by: human:rodboev, at: '2026-12-23T22:22:32Z'}
---

## Start with roborev doctor

Run `roborev doctor` in the repository that has the problem. It checks config,
the daemon, agents, recent failures, git hooks, and review guidelines, and
prints a fix for each problem it finds. It only reads state, so it is safe to
run at any time. Use `roborev doctor --json` to hand the report to an agent.

A common cause of failed reviews is a daemon that cannot find an agent your
shell can run. This happens when the daemon started from a login item, a service
manager, or a shell with a different `PATH`. The daemon adds common user tool
directories to its `PATH` when it starts, including ones created later, so an
agent installed there is found without a restart. On macOS and Linux:

- `~/.local/bin`
- mise and asdf shims
- Nix profiles
- Homebrew
- `/usr/local/bin`
- `~/.npm-global/bin`, `~/.bun/bin`, `~/.volta/bin`, and `~/.cargo/bin`

On Windows:

- `%USERPROFILE%\.local\bin`
- `%LOCALAPPDATA%\Programs\OpenAI\Codex\bin`
- `%APPDATA%\npm`
- `%ProgramFiles%\nodejs`

An agent installed elsewhere can still be missing. `roborev daemon status` then
shows the `agents` health component as unhealthy, and doctor lists the agent
under `agents.daemon_path`. On macOS and Linux, add the directory to the file
where your shell sets `PATH`, then click Check again on the first-run page. For
zsh, use `~/.zshrc` or `~/.zprofile`; for bash, use `~/.bash_profile`, or
`~/.profile` when `~/.bash_profile` doesn't exist; for fish, use
`~/.config/fish/config.fish`. The daemon runs your interactive login shell
(`-l -i`), using `SHELL` or your account's shell when `SHELL` is unset or
unusable. On Windows, command lookups and Check again refresh `PATH` from both
user and system entries so newly installed Git, review agents, and hook tools
work without restarting the daemon. Check again also applies the login shell's
directory order, but keeps directories already in the daemon's `PATH` if the
shell no longer lists them. To remove those directories, or when using only the
CLI, run `roborev daemon restart` from a shell where the agent works. You can
also set the agent's `*_cmd` config key to an absolute path.

See [Diagnosing Setup](/docs/commands/#diagnosing-setup) for the full list of
checks.

### Review agent not signed in

If an installed review agent CLI is not signed in, roborev fails the review
immediately (or moves to a configured backup agent) and prints the login command
(`codex login`, `claude auth login`, `agy login`, or generic CLI guidance).
Roborev also probes Codex, Claude Code (excluding `<model>@<base_url>` proxy
routes), and Gemini (`agy`) sign-in before review during setup, in
`roborev doctor` (marking affected agents, panel members, and synthesis agents
`sign-in needed`), and in the browser UI (**Sign-in needed**).
`roborev daemon status` degrades the `agents` health component when no usable
backup can take over.

Run the printed login command—or switch to another configured agent—and rerun
the failed review. In a local browser session, when Codex or Claude Code is
signed out and the other is installed and usable (with no per-level review agent
override pinning the signed-out agent), the setup step and sign-in-failed
default or exhaustive commit, range, and dirty reviews offer a one-click switch
that makes the other agent your default review agent, clears review model
overrides, and rechecks or reruns. Rerunning an ordinary sign-in failure uses
the repository's current agent (or backup).

## Missing or unstructured reviews after upgrade

Version 0.68.0 archived historical reviews that it could not convert to JSON,
which removed them from normal views. Upgrade to 0.68.1 or later to restore
those reviews automatically. This is a forward migration; do not downgrade or
edit database rows to recover the history.

Existing valid JSON remains authoritative. Recognized Markdown becomes
structured findings. Other text returns as an **unstructured historical
review**, with its original Markdown, recorded verdict, and open/closed state.
These records remain readable in the CLI, TUI, and web app, searchable and
exportable, and usable by `roborev fix`. Unavailable finding counts do not mean
there were no findings.

To convert an unstructured record, give an agent the
[canonical agent migration guide in PR #1219](https://github.com/kenn-io/roborev/pull/1219#agent-migration-guide).
It covers SQLite backup and rehearsal, exporting unresolved records, preserving
findings and synthesis attribution, validated import or the live migration
endpoint, and read-back verification. The archive ID, active review ID, and job
ID are different numeric IDs; the guide identifies which each command needs.

Conversion is optional. Leave a record unstructured when the original text
cannot support a complete finding document. Roborev does not launch an agent or
invent missing findings during upgrade. See
[Review storage and legacy migration](/docs/guides/reviewing-code/#review-storage-and-legacy-migration)
for the storage behavior and deterministic conversion formats.

## High memory use during historical review migration

Version 0.68.2 runs this migration automatically, including when upgrading
directly from 0.67.0 or 0.68.0 without installing intermediate versions. If
migration already completed in 0.68.1, there are no reviews left to migrate.
Historical review archival, restoration, and verdict backfill process at most
100 reviews per batch. These steps run on each start until they finish once;
later starts skip them. Archival and verdict updates commit each batch;
restoration saves each recovered review. Restarting after an interruption
preserves completed work and continues with the remaining records. Startup
restoration skips active reviews before loading their archived text and panel
sources. The explicit legacy export still returns the complete conversion input.

Startup logs identify each migration stage and report batch progress. The SQLite
job-ID migration also copies 100 jobs per statement, but keeps the table
replacement in one transaction. An interrupted table replacement rolls back and
restarts on the next launch. SQLite rebuilds each index as a single operation;
logs identify which index or trigger is being recreated.

## Reviews Not Triggering

The most common issue is commits going unreviewed. Walk through these checks in
order.

### Check the hook is installed

roborev uses a `post-commit` git hook to enqueue commits for review. Verify it
exists:

```bash
# Prints the hooks directory Git runs from this worktree,
# respecting core.hooksPath.
HOOKS="$(git rev-parse --path-format=absolute --git-path hooks)"
cat "$HOOKS/post-commit"
```

A healthy hook calls `roborev post-commit` through the `ROBOREV` variable. You
should see something like:

```bash
#!/bin/sh
# roborev post-commit hook v8 - auto-reviews every commit
ROBOREV="/usr/local/bin/roborev"
if [ ! -x "$ROBOREV" ]; then
    ROBOREV=$(command -v roborev 2>/dev/null) || true
    [ -z "$ROBOREV" ] || [ ! -x "$ROBOREV" ] && exit 0
fi
if ! _roborev_git_dir=$(git rev-parse --git-dir 2>/dev/null) ||
    { [ ! -d "$_roborev_git_dir/rebase-merge" ] &&
      { [ ! -d "$_roborev_git_dir/rebase-apply" ] || [ -f "$_roborev_git_dir/rebase-apply/applying" ]; }; }; then
    "$ROBOREV" post-commit
fi
# roborev hook end
```

If you already had a post-commit hook written as a shell script, roborev adds
the same call to it inside a `_roborev_hook` function. roborev doesn't edit
hooks in other languages, such as Python or Node.js; make those run
`roborev post-commit` themselves.

If the file is missing, run `roborev hook install` to create it.

If that command warns that reviews may not run, a global or system
`core.hooksPath` points Git to another directory. See
[Git Hook Maintenance](/docs/guides/repository-management/#git-hook-maintenance)
for when to ignore the warning and how to fix it.

### Check the daemon is running

The hook enqueues commits, but the daemon must be running to process the queue.
Check with:

```bash
roborev daemon status
```

If the daemon is stopped, start it:

```bash
roborev daemon start
```

If a v0.56 daemon is still running, startup reports the replacement's exit
without waiting for the readiness timeout. Stop the legacy daemon manually
before retrying.

`roborev init` starts the daemon automatically, but it won't survive a reboot
unless you've set up a launchd/systemd service. If the daemon was running but
reviews still aren't appearing, read the saved daemon diagnostics:

```bash
tail -50 "${ROBOREV_DATA_DIR:-$HOME/.roborev}/daemon.log"
```

Both foreground and detached daemons write standard timestamped diagnostics to
`daemon.log` in the data directory and continue writing to stderr. The active
file and its one previous rotation, `daemon.log.1`, each hold at most 10 MiB. A
record larger than that limit is marked `[truncated]` in the file; stderr
retains the complete record. The detached launcher also captures stdout and
stderr under the data directory's `logs/` directory for startup diagnostics.
Both destinations are attempted even if one fails. After a file rotation or
reopen failure, later messages retry file access; missed messages are not
replayed.

Only one daemon can own these log files in a data directory, even when `--db`
selects different databases. A second manual startup exits before changing the
running daemon's logs. Starting roborev as a systemd user service takes over a
manually started daemon using the same data directory, stopping it after its
running reviews finish. Use a separate `ROBOREV_DATA_DIR` for each daemon when
running multiple instances.

### CI repository discovery and polling failures

GitHub reads retry transient HTTP errors, interrupted response bodies, network
interruptions, and request timeouts up to four total attempts. HTTP/2 stream
resets with CANCEL, REFUSED_STREAM, or INTERNAL_ERROR count as network
interruptions; protocol errors remain permanent. Retries use exponential backoff
with jitter, starting at one second with an eight-second maximum interval.
Server `Retry-After` delays take precedence. A two-minute elapsed budget limits
scheduling the next attempt; it does not interrupt an attempt already running.
Each attempt keeps the HTTP client's timeout, and caller cancellation stops
attempts and waits. A server-required delay beyond the remaining budget surfaces
the failure without retrying early. Writes such as comments and commit statuses
are not retried.

Secondary rate limits pause reads and writes across clients for the same
credential and GitHub server. `Retry-After` takes precedence; otherwise, the
pause lasts one minute. Requests during the pause fail with
`rate limit cooldown` without contacting GitHub.

Retry messages appear in `daemon.log`, including transient failures that
recover. If all attempts fail, CI health and `errors.log` retain the failed
operation and a safe category, such as `list pull requests: timeout` or
`list organization repositories: HTTP 503`. Provider response text and
credentials are excluded from these summaries. Other failure details remain in
the daemon log. The next successful poll clears the current failure and
preserves error history; discovery continues to use previously known
repositories when available.

A failed lookup retries with exponential backoff starting at the lesser of
`repo_refresh_interval` and `15m` (default `5m`, then `10m`, `20m`, `40m`) up to
`max(repo_refresh_interval, 1h)`, so a token or access fix appears on the first
poll after that window.

Check the operation and category before changing configuration. For HTTP 401 or
403, check the CI credential and its repository permissions. For rate limits,
allow the server's reset interval to pass. For timeouts, interrupted reads, or
HTTP 5xx responses, check GitHub availability and the daemon's network access. A
persistent failure stays unhealthy until that operation succeeds.

### Post-commit hook log

Except during a rebase, roborev logs every post-commit hook invocation to
`~/.roborev/post-commit.log` as JSONL. Each entry records a timestamp, the
repository path, the outcome (`ok` or `error`), and a reason when the hook skips
or fails. This is useful for diagnosing silent hook failures, especially in
linked git worktrees where path resolution issues can prevent the hook from
firing.

When the hook cannot queue a commit, it also prints a warning after
`git commit`, for example
`roborev: commit not queued for review: daemon unavailable: ...`. The commit
itself still succeeds. Hooks installed before this warning existed discard it;
the daemon upgrades them when it starts, or run `roborev init`.

A commit the hook could not queue stays pending for its branch. The warning then
adds `roborev: the next commit or push will retry it`: the next commit's hook
queues one review covering both commits, and the pre-push hook queues it before
a push. A root commit or a detached HEAD has no branch range to keep, so the
warning omits that line.

A busy host can make the daemon slower to answer than the hook waits, which is 3
seconds by default (`hook_timeout_seconds`). The hook then reports a timeout,
and the next commit or push retries the review.

```bash
# View the last few hook invocations
tail -5 ~/.roborev/post-commit.log | jq .
```

### Mangled hook file

Other tools (Husky, lefthook, pre-commit, overcommit) can overwrite or corrupt
the post-commit hook. Symptoms include:

- A stray `fi` with no matching `if`
- No line that runs `roborev post-commit`, either directly or as
    `"$ROBOREV" post-commit`
- The hook file containing only another tool's boilerplate

To diagnose, inspect the hook file and look for either call. Hooks that roborev
installs use `"$ROBOREV" post-commit`. A hook that calls `roborev post-commit`
directly, such as one from a hook manager, also works and doesn't need
reinstalling.

If the call is missing or the file looks wrong, reinstall. This overwrites the
`post-commit`, `post-rewrite`, `pre-push`, and `post-applypatch` hooks,
including commands other tools added to them, so save those commands first:

```bash
roborev hook install --force
```

If your repo uses a hook manager, you may need to add a `roborev post-commit`
call to your hook manager's post-commit configuration instead. See
[Review Hooks](/docs/guides/hooks/) for details on hook managers and
`core.hooksPath`.

### The nuclear option

If the above steps don't resolve the issue, reset everything:

**Replace just the hooks** with known-good versions:

```bash
roborev hook install --force
```

This overwrites the existing `post-commit`, `post-rewrite`, `pre-push`, and
`post-applypatch` hooks entirely, including commands other tools added to them.

**Full reset:** replace the hooks, register the repo again, and restart the
daemon:

```bash
roborev hook install --force
roborev init
roborev daemon restart
```

Use this when you're not sure what's wrong and want a clean slate. Your config
and stored reviews are kept.

## Automation works in Claude Code CLI but not Claude Desktop

The agent hook (mid-session fix nudges) relies on harness hooks (`PreToolUse` /
`PostToolUse` / `Stop`) that the Claude Code CLI and Codex expose. Claude
Desktop does not expose these hooks, so the agent-hook layer does not run there.
Post-commit reviews still work in any environment - check
`roborev daemon status` and `roborev job show HEAD` to confirm reviews are
running.

## See Also

- [Quick Start](/docs/quickstart/): Initial setup and first review
- [CLI Commands](/docs/commands/): Full command reference
- [Review Hooks](/docs/guides/hooks/): Hook configuration and custom workflows
