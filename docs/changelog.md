---
title: Changelog
description: Release history for roborev
---

All notable changes to roborev, grouped by minor release.

## Unreleased

**Upgrade notes**

- Rerunning a job now creates a new job entry with its own ID and UUID instead
    of resetting the old row in place. The original job, its finished review,
    its comments, and its recorded spend stay intact while the rerun waits or
    runs, and if the rerun fails or is canceled. When a rerun succeeds, roborev
    automatically closes the previous open review in the rerun chain and adds a
    note pointing to the new job (if that review was already closed, it leaves
    its close state and comments alone and only adds the note). The TUI control
    socket's `rerun-job` command now returns `job_id` for the new job. See
    [TUI](/docs/integrations/tui/) and
    [Streaming API](/docs/advanced/streaming/).
- `roborev fix` and `roborev refine` were removed, along with background fix
    jobs in the TUI (the `F` and `T` keys, the Tasks view, and patches). Fix
    findings from your coding agent with
    [`/roborev-fix` and `/roborev-refine`](/docs/guides/agent-skills/), which
    remain, or have the [Agent Hook](/docs/agent-hook/) hand failed reviews to
    your agent. `roborev analyze --fix` still works.
    - Apply or save any finished background patch before you upgrade; no command
        shows it afterwards. A fix job that is still queued fails.
    - If you edited the `roborev-fix` skill, `roborev update` keeps your copy,
        which finds open reviews with `roborev fix --list`. That command no longer
        exists, so move your edits to the new version. Run
        `roborev agent skills update --replace` to install it.
    - `refine_*`, `fix_min_severity`, `task_column_order`, and
        `advanced.tasks_enabled` are now unknown settings: roborev ignores them,
        and `roborev doctor` lists them. The other `fix_*` settings still apply to
        `compact`, panel synthesis, and `analyze --fix`.
    - `POST /api/job/fix`, `/api/job/applied`, and `/api/job/rebased` and
        `GET /api/job/patch` were removed from the daemon API.
- The container image is now built on distroless Debian 13 and no longer
    includes `apt`, `tar`, or Perl. The user (UID 1000), `/data`, and the
    entrypoint are unchanged. If you build a derived image, replace `apt-get`
    and `npm` steps with files copied from a Debian 13 image before you upgrade.
    See [Container Image](/docs/installation/#container-image).
- `ROBOREV_AUTH_KEY` is now an active daemon authentication source alongside
    `auth_key_file` and `ROBOREV_AUTH_KEY_FILE`. Unset `ROBOREV_AUTH_KEY` if you
    export it only for `curl` and do not intend to enable daemon authentication,
    and do not set both `ROBOREV_AUTH_KEY` and `ROBOREV_AUTH_KEY_FILE` when no
    config key is set. Older releases ignore `auth_key_file`, so restore an
    inline `auth_key` before rolling back. On macOS and Linux, root-owned daemon
    auth key files must also deny group and other access. See
    [Daemon authentication](/docs/configuration/#daemon-authentication).
- Installing or updating bundled skills (`roborev agent skills install`,
    `roborev agent skills update`, `roborev agent setup`,
    `roborev agent hook install`, and `roborev update`) now keeps skills that
    you edited and replaces older ones, and hook setup now preserves hooks
    managed by another tool by default. Pass `--replace` to
    `roborev agent skills install` or `update` to overwrite kept skills, or to
    `roborev agent hook install --agent <profile>` (one explicit Kit profile,
    not Grok or ZCode) or `roborev agent setup` to take over foreign hooks after
    stopping the other manager. See
    [Agent Skills](/docs/guides/agent-skills/#updating-skills) and
    [Hook registration flags](/docs/commands/#hook-registration-flags).
- `roborev export reviews`, `export ci-metrics`, and `export ci-costs` now exit
    `1` when given an explicit empty `--cursor` (such as from an empty
    checkpoint file) instead of exporting the full history; omit `--cursor`
    until a checkpoint exists. `roborev export reviews` also now exports
    `commit_sha` for single-commit panel reviews instead of `null`; run one full
    export without `--cursor` or `--updated-since` after upgrading to backfill
    previously exported rows. See
    [Exporting Reviews](/docs/commands/#exporting-reviews).
- A trailing slash in `exclude_patterns` (such as `build/`) now matches
    directories only instead of also excluding files with the same name (such as
    `bin/build`). Because Git treats a submodule as a single entry, exclude a
    submodule with its literal path from the repository root (`vendor/dep/`) or
    a parent directory (`vendor/`), not a bare directory name. See
    [Exclude Patterns](/docs/configuration/#exclude-patterns).

**New features**

- Multiple local clones sharing a repository identity (`.roborev-id`, or
    equivalent `origin` HTTPS, `ssh://`, or `git@host:owner/repo.git` URLs) now
    share committed review history across local `job list`, `job show`,
    `job wait`, prompt history, Agent Hook, and
    `job search --repo <identity|name>` (pass `--repo <path>` to narrow to one
    checkout; uncommitted reviews stay checkout-local). In the browser UI,
    **Settings > Repositories** groups checkouts by repository identity, adds a
    search filter, and applies **Pause reviews** and **Remove** across all
    checkouts sharing that origin, including future clones (rolling back to an
    older daemon can re-enable automatic reviews). See
    [Multiple Clones](/docs/guides/repository-management/#multiple-clones) and
    [Repositories](/docs/web-ui/#repositories).

- Load the daemon shared key from `auth_key_file`, `ROBOREV_AUTH_KEY`, or
    `ROBOREV_AUTH_KEY_FILE` (environment variables are stripped from agent
    processes and hooks run by agents). Serve the browser UI on a non-loopback
    `web.listen` address behind a reverse proxy in another container by setting
    exact HTTP or HTTPS origins in `web.allowed_origins` with a browser token or
    daemon auth key (incompatible with `web.auth_mode = "proxy"`; every session
    on a non-loopback listener gets remote permissions, even from loopback; use
    plain HTTP only on a trusted network). See
    [Daemon authentication](/docs/configuration/#daemon-authentication) and
    [Proxy in Another Container](/docs/web-ui/#proxy-in-another-container).

- Inspect coding-agent hook registrations and readiness with
    `roborev agent hook check` (exits nonzero unless every hook is `ok` or
    `registered`) and remove only roborev's hook registrations with
    `roborev agent hook uninstall --agent <profile|all>` (supports `--dry-run`;
    preserves unrelated hooks, MCP settings, skills, and trust). See
    [Check and remove registrations](/docs/agent-hook/#check-and-remove-registrations).

- Run foreground Codex fixes across turns until goal completion with
    `roborev fix --goal` (requires Codex CLI with App Server Goal support;
    incompatible with `--list` and `--plan-only`), and start fixes in an
    existing agent session with `roborev fix --resume-session <id>` (pass
    `--agent` if it differs from your configured fix agent; stops with an error
    if the session cannot resume; incompatible with `--list` and `--plan-only`).
    See [Fixing Reviews](/docs/commands/#fixing-reviews).

- Record a comment and close the review in one command with
    `roborev job comment <job-id> "<message>" --close` without requiring
    `--rebuttal` (requires a numeric job ID; aborts without commenting or
    closing if a rerun replaces the review while editing). See
    [Commenting on Reviews](/docs/commands/#commenting-on-reviews).

- In the browser UI, **Settings > Agents** now provides a **Default model**
    picker for Reviews, Fixes, Analysis, and the backup agent (using the
    installed Codex client catalog when available, plus configured models and
    completed jobs, while still accepting custom model IDs). In a local browser
    session, when Codex or Claude Code is signed out and the other is installed
    and usable (with no per-level review agent override pinning the signed-out
    agent), the Reviews setup step and sign-in-failed default or exhaustive
    commit, range, and dirty reviews offer a one-click switch to the other
    agent. See [Settings](/docs/web-ui/#settings) and
    [Review agent not signed in](/docs/guides/troubleshooting/#review-agent-not-signed-in).

- CI poller panel members that report `unable_to_review` on a file-delivered
    prompt now split the diff by file across two members (recursively if needed)
    and synthesize all parts into one PR comment instead of retrying the same
    prompt (single-file failures fall back to the backup agent, then fail as
    `too large`; local reviews and `roborev ci review` do not split). Configure
    wildcard repository discovery refresh with `[ci] repo_refresh_interval`
    (default `5m`, down from `1h`, minimum `30s`), revalidating unchanged lists
    with conditional `If-None-Match` (`304 Not Modified`) requests. See
    [Pull requests too large to read](/docs/integrations/github/#pull-requests-too-large-to-read)
    and
    [Wildcard Repository Patterns](/docs/integrations/github/#wildcard-repository-patterns).

- MCP `roborev_get_review` now returns `review_state` (`pending`, `not_queued`,
    `failed`, `canceled`, or `skipped`) instead of a `not_found` error when a
    review is still running or ended without output (an unknown `job_id` still
    returns `not_found`). See [MCP Server](/docs/integrations/mcp/#tools).

- `roborev init`, `roborev daemon start`, or the web UI now mentions the Kenn
    app private beta once per data directory. Set `KENN_NO_PROMO=1` or
    `disable_promo = true` to never see it.

**Bug fixes**

- `roborev update` and generated GitHub Actions workflows now download release
    archives and `SHA256SUMS` directly from `kenn-io/roborev` instead of relying
    on GitHub redirects from `roborev-dev/roborev`.
- Semantic search indexing no longer stalls behind a review whose chunks exceed
    the 30-second pass deadline: a pass that finishes no reviews retries that
    single review alone without the 30-second pass limit (each embedding request
    still honors `timeout_seconds`), allowing replacement generations to
    activate. See [Review History Search](/docs/search/).
- Signed-out Claude Code (excluding `<model>@<base_url>` proxy routes) and
    Gemini (`agy`) agents are now detected before review during setup, in
    `roborev doctor` (including panel members and synthesis agents), and in the
    browser UI footer (**Sign-in needed**). See
    [Review agent not signed in](/docs/guides/troubleshooting/#review-agent-not-signed-in).
- On Windows, the daemon now discovers Git, review agents, and hook tools added
    to user or system `PATH` after startup without restarting. See
    [Start with roborev doctor](/docs/guides/troubleshooting/#start-with-roborev-doctor).

## 0.79.0

<small>2026-12-14</small>

Publish review findings as individual Kata comments and reply to them, run omp
reviews with custom review types and checked JSON output, and let a coding agent
act on the first failed review in the same turn.

**Upgrade notes**

- Back up the database before upgrading: SQLite migration 27 cannot be opened by
    releases 0.72.0 through 0.78.x (and older releases skip the schema check).
    Stop the daemon (`roborev daemon stop`) and back up `~/.roborev` (or
    `$ROBOREV_DATA_DIR`) plus any custom `--db` path. See
    [Upgrading to 0.79.0](/docs/installation/#upgrading-to-0790).
- omp reviews, rebuttals, classification, and `roborev refine` reviews now
    require omp 19.5.1 or later (planning and other read-only runs still require
    19.2.0 or later).
- Tighten permissions on secret files before upgrading: roborev now refuses
    user-owned secret files readable by other users or inside
    group/world-writable parent directories (`chmod 600` on macOS and Linux;
    protected ACL with `icacls` on Windows), requires owner-only request-signing
    `secret_file`, and no longer falls back to personal GitHub tokens when a
    GitHub App key fails to load. See
    [Secret Files](/docs/configuration/#secret-files) and
    [Request Signing](/docs/advanced/request-signing/).
- Claude Code and Codex MCP setup (`roborev mcp install`,
    `roborev agent setup --mcp`, `roborev agent hook install --mcp`) now refuses
    to overwrite an existing `roborev` entry whose launch settings differ or
    that carries `_managedBy`; save custom settings, remove the entry, and rerun
    setup. See
    [Install for coding agents](/docs/integrations/mcp/#install-for-coding-agents).
- Source builds now require Go 1.27.5 or later (picking up Go 1.27.5 and
    `golang.org/x/net` v0.64.0 security fixes, including
    [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051) and
    [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052)).

**New features**

- Publish per-finding Kata comments and typed replies (`findings = "comments"`
    or `"summary"` on `kata` hooks), inspect and reply with
    `roborev kata show`/`create`/`comment` (including `--refute --reason`),
    count refute reasons in `roborev report summary --findings` and `insights`,
    and feed replies into later fixes and reviews. See
    [Individual finding comments and typed replies](/docs/integrations/kata/#individual-finding-comments-and-typed-replies)
    and [Kata Finding Discussions](/docs/commands/#kata-finding-discussions).
- omp now supports [custom review types](/docs/advanced/custom-review-types/),
    `classify_agent`, schema-checked JSON output, and agent hook, skills, and
    MCP setup (`roborev agent hook install --agent omp`). See
    [omp](/docs/agents/#omp) and [omp hook](/docs/agent-hook/#omp).
- Act on the first failed review in the same coding-agent turn with
    `[agent_hook] act_on_first_failed_review = true` in `.roborev.toml`
    (reinstall hooks to raise the Stop timeout), and attach a repository DOT
    review flow to reminders with `[agent_hook] review_flow`. See
    [Acting on the first failed review](/docs/agent-hook/#acting-on-the-first-failed-review)
    and [Repository review flow](/docs/agent-hook/#repository-review-flow).
- Let launchd or systemd own the daemon with `daemon_managed = true` in
    `~/.roborev/config.toml` (or `ROBOREV_NO_AUTOSTART=1`) and an optional
    `daemon_service_unit` naming a launchd label or systemd user unit. When no
    daemon is running, CLI commands start that unit and wait up to 10 seconds
    instead of spawning a detached daemon with the caller's environment, Git
    hooks check once without waiting, and `roborev update` skips the daemon
    restart. See [Managed daemon mode](/docs/configuration/#managed-daemon-mode).
- Approve newly installed Codex hooks during consented setup with
    `roborev agent setup --agent codex --codex-executable <path> --approve-new-codex-hooks`.
    See [Setup flags](/docs/commands/#setup-flags).
- Set `[tui] layout` to `split` or `stacked` in `~/.roborev/config.toml` to
    choose the default `roborev tui` layout. See
    [Split-Screen Review](/docs/integrations/tui/#split-screen-review).
- **Settings > Repositories** in the browser UI now warns when an unpaused
    repository's post-commit hook is missing until `roborev init` restores it.
    See [Repositories](/docs/web-ui/#repositories).

**Improvements**

- `roborev job show` now explains why a job has no review (queued or running
    with a `job wait` hint, canceled, failed with its reason, or not found),
    reports skipped reviews and their skip reasons by job ID, commit, or `HEAD`
    (and exposes `skip_reason` in MCP `roborev_list_jobs` and
    `roborev_get_review`), and tells you to close a panel's combined synthesis
    review instead of a member (adding `panel` to `job show --json` for members
    and `synthesis_job_id` to MCP `roborev_get_review`). See
    [Viewing Reviews](/docs/commands/#viewing-reviews) and
    [MCP Server](/docs/integrations/mcp/#tools).
- `roborev job list --status` now rejects unknown statuses (including
    comma-separated lists) with exit code `4` and a list of valid statuses
    instead of printing `[]`, exits `2` on repeated `--status` or positional
    arguments, and `GET /api/jobs` returns HTTP `400` for an unknown `status`.
    See [Viewing Reviews](/docs/commands/#viewing-reviews).
- Rebuttals on an omp session that cannot resume in the current checkout or
    default session store are refused with HTTP `400` before saving the comment
    or queuing a job, and `roborev fix --resume` warns and starts a fresh omp
    session. See [omp](/docs/agents/#omp).
- `roborev agent check` now checks Codex, Claude Code, Pi, omp, Grok, and Gemini
    on `agy` through the JSON Schema mode their reviews use, so installs with
    broken structured output fail the check. See
    [Checking Agents](/docs/commands/#checking-agents).
- Pressing `y` in `roborev tui` on Linux without `xclip`, `xsel`, or
    `wl-clipboard` now copies reviews through the terminal clipboard (OSC52),
    and the Tasks-off hint now points to the switch in the queue's `o` options
    menu. See [Copying Reviews](/docs/integrations/tui/#copying-reviews).
- In the browser UI, Settings moved to a top-right gear, job status filters live
    under **Filter**, unposted review comments persist across jobs, tabs, and
    reloads, the Prompt tab shows the full agent command in a copy box, and
    failed loads offer **Try again** and **Copy details** without clearing rows.
    See [Browser UI](/docs/web-ui/).
- Concurrent Kata rubric archiving reuses one rubric reference per resolved
    Docbank version when using Kata CLI v0.24.0 or later (requires Kata daemon
    API 0.47.0 or later). See
    [Archiving custom rubrics](/docs/integrations/kata/#archiving-custom-rubrics).
- Event streams now merge waiting `review.updated` events into one slot so an
    open review stays on screen while token costs backfill; merged updates can
    arrive out of order with lifecycle events. See
    [Event Types](/docs/advanced/streaming/#event-types).

**Bug fixes**

- On Linux, `roborev daemon restart`, `roborev update`, and automatic recovery
    now restart systemd-owned daemons through their unit and treat daemons
    running under other user services (such as terminal servers or agent
    harnesses) as unmanaged.
- Local review panels now fail instead of passing and auto-closing when a
    required member fails, is canceled, or times out (set `allow_failure = true`
    on optional members). See
    [Subagent Review Panels](/docs/advanced/subagent-review-panels/).
- Fixed review execution failures across agents: Windows global npm Claude Code
    installs now invoke `claude.exe` directly instead of truncating JSON schemas
    through `claude.cmd`, read-only Antigravity reviews over `agy` and ACP now
    return a verdict, and ACP reviews no longer fail to parse after agent
    commentary or tool calls.
- Signed-out review agents now fail immediately (or fall back to the backup
    agent) with the login command instead of retrying raw exit errors, appear as
    `sign-in needed` in `roborev doctor` and Settings (and in
    `roborev daemon status` when no backup can take over), and rerun with the
    current agent once switched. See
    [Troubleshooting](/docs/guides/troubleshooting/#review-agent-not-signed-in).
- The daemon now discovers review agents installed after startup (including
    standard Windows tool folders), and browser **Check again** refreshes `PATH`
    from your login shell (or Windows user `PATH`) so newly installed agents
    work without restarting the daemon. See
    [Troubleshooting](/docs/guides/troubleshooting/#start-with-roborev-doctor).
- Reviews now show only roborev's pass or fail verdict without a conflicting
    "Agent assessment" line (keeping the agent's verdict when it could not
    review the change), and `roborev init` prints "Not reviewing yet" pointing
    to `roborev doctor` when no review agent can run.
- On Windows, the daemon now runs with its data directory as its working
    directory so linked git worktrees can be deleted while it runs, and elevated
    post-commit hooks can now find a daemon started from an administrator
    terminal.

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Alexander Haeggman](https://github.com/Dangerboi) added omp
    schema-constrained reviews, classification, agent hook, skills, MCP setup,
    and session-resume checks, checked structured agents in schema mode, and
    fixed Linux systemd daemon restarts and recovery in
    [roborev#1939](https://github.com/kenn-io/roborev/pull/1939),
    [roborev#1967](https://github.com/kenn-io/roborev/pull/1967),
    [roborev#1968](https://github.com/kenn-io/roborev/pull/1968),
    [roborev#1969](https://github.com/kenn-io/roborev/pull/1969),
    [roborev#1970](https://github.com/kenn-io/roborev/pull/1970),
    [roborev#1971](https://github.com/kenn-io/roborev/pull/1971),
    [roborev#1973](https://github.com/kenn-io/roborev/pull/1973),
    [roborev#2013](https://github.com/kenn-io/roborev/pull/2013), and
    [roborev#2015](https://github.com/kenn-io/roborev/pull/2015).
- [Chris Truter](https://github.com/crisptrutski) added the `[tui] layout`
    startup layout setting in
    [roborev#1979](https://github.com/kenn-io/roborev/pull/1979).
- [DROdio](https://github.com/drodio) added opt-in managed daemon mode for
    launchd and systemd in
    [roborev#2028](https://github.com/kenn-io/roborev/pull/2028).
- [Marius van Niekerk](https://github.com/mariusvniekerk) fixed local panel
    required-member failures, `roborev job list` status validation,
    `roborev job show` diagnostics, skipped-review reporting, and panel-member
    closing hints, and defined the multi-arch release container image in
    [roborev#1980](https://github.com/kenn-io/roborev/pull/1980),
    [roborev#1982](https://github.com/kenn-io/roborev/pull/1982),
    [roborev#2001](https://github.com/kenn-io/roborev/pull/2001),
    [roborev#2060](https://github.com/kenn-io/roborev/pull/2060),
    [roborev#2061](https://github.com/kenn-io/roborev/pull/2061),
    [roborev#2063](https://github.com/kenn-io/roborev/pull/2063),
    [roborev#2064](https://github.com/kenn-io/roborev/pull/2064),
    [roborev#2065](https://github.com/kenn-io/roborev/pull/2065), and
    [roborev#2073](https://github.com/kenn-io/roborev/pull/2073).
- [Phillip Cloud](https://github.com/cpcloud) added progress logging for failed
    GitHub reads in
    [roborev#1994](https://github.com/kenn-io/roborev/pull/1994).
- [Rod Boev](https://github.com/rodboev) added
    `[agent_hook] act_on_first_failed_review`, consented Codex hook approval,
    secret-file permission checks, signed-out agent detection and recovery,
    post-startup agent discovery, Windows npm Claude Code and Antigravity/ACP
    review fixes, TUI OSC52 copying, stream coalescing, and browser UI setup and
    navigation improvements across
    [roborev#1955](https://github.com/kenn-io/roborev/pull/1955),
    [roborev#1964](https://github.com/kenn-io/roborev/pull/1964),
    [roborev#1981](https://github.com/kenn-io/roborev/pull/1981),
    [roborev#1991](https://github.com/kenn-io/roborev/pull/1991),
    [roborev#1992](https://github.com/kenn-io/roborev/pull/1992),
    [roborev#2005](https://github.com/kenn-io/roborev/pull/2005),
    [roborev#2006](https://github.com/kenn-io/roborev/pull/2006),
    [roborev#2007](https://github.com/kenn-io/roborev/pull/2007),
    [roborev#2016](https://github.com/kenn-io/roborev/pull/2016),
    [roborev#2017](https://github.com/kenn-io/roborev/pull/2017),
    [roborev#2022](https://github.com/kenn-io/roborev/pull/2022),
    [roborev#2025](https://github.com/kenn-io/roborev/pull/2025),
    [roborev#2027](https://github.com/kenn-io/roborev/pull/2027),
    [roborev#2033](https://github.com/kenn-io/roborev/pull/2033),
    [roborev#2034](https://github.com/kenn-io/roborev/pull/2034),
    [roborev#2035](https://github.com/kenn-io/roborev/pull/2035), and
    [roborev#2041](https://github.com/kenn-io/roborev/pull/2041).
- [Rusty Shackleford](https://github.com/salmonumbrella) added atomic Kata
    rubric attachment reuse, preserved `_managedBy` MCP entries, added build
    quality evaluation, and clarified quiet-mode Git hook docs in
    [roborev#1678](https://github.com/kenn-io/roborev/pull/1678),
    [roborev#1787](https://github.com/kenn-io/roborev/pull/1787),
    [roborev#2051](https://github.com/kenn-io/roborev/pull/2051), and
    [roborev#2052](https://github.com/kenn-io/roborev/pull/2052).
- [Wes McKinney](https://github.com/wesm) added Kata per-finding comments, typed
    replies, prompt feedback, and refute-reason reporting, repository DOT review
    flows, Windows daemon working-directory fixes, idle status-poll
    optimizations, and the Go 1.27.5 update in
    [roborev#1952](https://github.com/kenn-io/roborev/pull/1952),
    [roborev#1976](https://github.com/kenn-io/roborev/pull/1976),
    [roborev#1977](https://github.com/kenn-io/roborev/pull/1977),
    [roborev#1978](https://github.com/kenn-io/roborev/pull/1978),
    [roborev#2004](https://github.com/kenn-io/roborev/pull/2004), and
    [roborev#2030](https://github.com/kenn-io/roborev/pull/2030).

## 0.78.0

<small>2026-12-08</small>

Configure roborev from the browser in the new **Settings** workspace, review
with omp (oh-my-pi), connect review hooks and goal reviews straight to a Kata
server, and compare experiment arms with `roborev report experiment`.

**Upgrade notes**

- Back up the database before upgrading. This release adds five SQLite
    migrations (schema versions 22 through 26). Releases 0.72.0 through 0.77.x
    refuse to open the upgraded database, and releases before 0.72.0 do not
    check the schema version and may try to use it. Stop the daemon with
    `roborev daemon stop` and back up its data directory (`~/.roborev` or
    `$ROBOREV_DATA_DIR`) plus any custom `--db` path first; to roll back,
    restore that backup before running an older release.
- Upgrade every machine that shares a PostgreSQL mirror before restarting any of
    them. This release advances the mirror schema from version 25 to 27 (adding
    repository identity sources and custom rubric digests), which older releases
    refuse. Stop every daemon using the mirror, back up each local data
    directory and the mirror, upgrade every machine (using `--no-restart` with
    `roborev update`), and then start each daemon again.
- Update saved prompts and MCP tool allowlists from 0.76.0 or 0.77.0 that name
    `roborev.skills` to `roborev_skills`. No alias remains. See
    [Read bundled skills](/docs/integrations/mcp/#read-bundled-skills).
- When using `--server`, `repo show` requires a daemon from this release or
    later. `repo list` also requires one when repositories are present.

**New features**

- Configure roborev from the browser in the new **Settings** workspace at
    `/settings`: set default agents, models, reasoning levels, backup agents,
    review instructions, skip patterns, severity thresholds, concurrency and
    timeout limits, soft daily spend routing, prompt and log retention, and
    tracked repositories (add, pause, or remove). Only local sessions on the
    daemon host can save; remote sessions are read-only. An empty **Reviews**
    page now walks new users through missing agent or repository setup, offers a
    **Review latest commit** action for local users, and shows **No review
    agent** when no manual review agent can run. See
    [Browser UI](/docs/web-ui/#settings).
- Review with [omp](https://github.com/can1357/oh-my-pi) (oh-my-pi), a fork of
    Pi, using `--agent omp`. Reviews and planning allow only omp's `read`,
    `grep`, and `glob` tools and need omp 19.2.0 or later. omp can't review
    untrusted checkouts. omp resumes sessions for branch session reuse,
    `roborev fix`, and rebuttals. See [omp](/docs/agents/#omp).
- Include linked coding-agent sessions and, with AgentsView v0.48.0 or later,
    prompt excerpts in local commit and range reviews with global
    `[session_context] mode = "on"`. Repositories can opt out with
    `mode = "off"` but cannot opt in, and reviewers treat session text as
    untrusted intent context. See
    [Agent session context](/docs/configuration/#agent-session-context).
- Connect review hooks, Kata task context, and goal reviews directly to Kata's
    API with roborev's own credential via global `[integrations.kata]` (HTTPS,
    loopback HTTP, or Unix socket), without requiring the `kata` CLI on `PATH`.
    `roborev doctor` reports the connection state, target hook project, and
    server version. Rubric archiving still uses the `kata` CLI. See
    [Explicit API connection](/docs/integrations/kata/#explicit-api-connection).
- Record SHA-256 digests of rendered custom review rubrics
    (`Rubric: <type>@<digest>` in `roborev job show`, `rubric_sha256` in job
    JSON, review events, webhooks, and MCP job listings, and `{rubric_sha256}`
    in shell hooks). Opt in globally with `[kata_rubrics] mode = "current"` to
    archive rendered rubrics onto referenced Kata issues, and verify setup with
    `roborev doctor`. See
    [Rubric identity](/docs/advanced/custom-review-types/#rubric-identity) and
    [Archiving custom rubrics](/docs/integrations/kata/#archiving-custom-rubrics).
- Set up an optional Kata swarm with `/roborev-kata-swarm`
    (`$roborev-kata-swarm` in Codex) to confirm or refute review findings with
    independent evidence. See
    [Confirm or refute findings with a swarm](/docs/integrations/kata/#confirm-or-refute-findings-with-a-swarm).
- Inspect confirmed and refuted finding outcomes, label coverage, and retained
    spend with `roborev report summary --findings`, grouped by `severity`,
    `review-type`, `agent`, `model`, `arm`, or `member` (voting panel-member
    citations, agreements, solo findings, and member spend).
    `roborev report insights` now pairs failing reviews with full-window finding
    outcomes, validated rebuttals, prior-suggestion comparison, and at most one
    evidence-backed guideline recommendation. See
    [Finding outcomes](/docs/commands/#finding-outcomes) and
    [Insights](/docs/commands/#insights).
- Compare enrolled experiment arms with `roborev report experiment <id>`,
    reporting subject-weighted permutation tests and bootstrap intervals across
    cost, duration, reliability, verdicts, and findings. Declare an optional
    immutable `[experiments.<id>.success]` bar (metric, direction, minimum
    effect, and guards) before enrollment. See
    [Experiment Reports](/docs/commands/#experiment-reports).
- Account for every original finding in `roborev job compact` with explicit
    decisions (`valid`, `fixed`, `false positive`, `duplicate`, or `unresolved`)
    and checked file/line/quote evidence for dismissals, preserving full
    original finding text in `check`. Completed accountable compact reviews
    reject reruns so findings handed over from closed sources cannot be erased.
    See [Consolidating Reviews](/docs/commands/#consolidating-reviews).
- Resize the TUI split-screen queue pane by dragging the vertical divider while
    the queue pane has focus. The width persists in `[tui] split_list_width`
    (`0` restores automatic sizing). See
    [Split-Screen Review](/docs/integrations/tui/#split-screen-review).
- Pin the synthesis model per invocation in `roborev ci review` with
    `--synthesis-model`, overriding project and `[ci] synthesis_model` settings.
    See [CI Review](/docs/commands/#ci-review).

**Improvements**

- Starting roborev as a systemd user service stops a manually started daemon
    using the same data directory, after its running reviews finish.
- Agent Hook reminders use the same triage diagram for Stop, commit,
    failed-review, and injected reminders. Custom instructions still replace the
    built-in flow, and saved copies of shipped defaults follow its current
    version. When the user paused or asked to see findings first, the flow ends
    waiting for their decision instead of returning to other work.
- A review that hits `job_timeout_minutes` now moves immediately to its
    configured backup agent instead of retrying the timed-out primary, giving
    the backup its own full timeout. See
    [Backup Agents](/docs/configuration/#backup-agents).
- `test-value` reviews flag default-suite performance benchmarks and
    production-scale fixtures at medium severity (with carve-outs for hang
    checks, virtual time, and non-injectable limits), while default code reviews
    prefer small injected boundary sizes. See
    [Review Types](/docs/guides/reviewing-code/#review-types).
- Browser UI dark mode uses shared dark theme colors and respects host-supplied
    workspace themes, including Quiet dark. See
    [Browser UI](/docs/web-ui/#open-the-application).
- Historical review restoration when upgrading from pre-0.68 databases now
    batches archived rows per page, reducing first-start restore time by 3.3x to
    4.5x on large histories.

**Bug fixes**

- Post-commit hooks no longer block `git commit` to wait for running reviews
    when a newer `roborev` binary is installed at the same path; the hook leaves
    the busy daemon running, queues the commit with it, and tells you to run
    `roborev daemon restart`.
- `roborev job wait`, `review --wait`, `review --type goal --wait`, and `refine`
    keep waiting through transient status-check failures and daemon restarts on
    the same address for up to 10 minutes instead of exiting on one failed poll.
    `refine --all-branches` stops and restores the original branch when a wait
    gives up. See [Waiting for Reviews](/docs/commands/#waiting-for-reviews).
- Unpriced reviews stay in the daemon's token-cost reconciliation scan for 7
    days instead of stopping after two empty lookups, and the daemon emits a
    stream-only `review.updated` event so late review costs refresh in the
    browser table without reloading. See
    [AgentsView](/docs/configuration/#agentsview) and
    [Event Types](/docs/advanced/streaming/#event-types).
- `roborev repo list` and `roborev repo show` now count completed reviews once
    (matching `roborev export reviews`, one per panel) instead of counting
    queued, failed, and member jobs. See
    [Repository Management](/docs/guides/repository-management/).
- Switching a repository's `origin` between SSH and HTTPS for the same host and
    path keeps Agent Hook reminders active, and PostgreSQL sync matches
    teammates' reviews across SSH and HTTPS checkouts of the same repository.
    See
    [Changing a Repository's Remote](/docs/guides/repository-management/#changing-a-repositorys-remote)
    and
    [Multiple Clones](/docs/guides/repository-management/#multiple-clones).
- `roborev export reviews`, `ci-metrics`, and `ci-costs` now exit `3` (HTTP
    `410 Gone`) when a cursor names a rerun or removed review, panel, or job so
    collectors can discard the cursor and backfill. See
    [Exporting Reviews](/docs/commands/#exporting-reviews).
- Renamed the MCP bundled-guides tool from `roborev.skills` to `roborev_skills`
    so MCP clients that reject dots in tool names can list and read guides. See
    [Read bundled skills](/docs/integrations/mcp/#read-bundled-skills).
- Review event hooks now read from an unbounded ordered queue so review bursts
    no longer drop hook events, and shell hooks are bounded to 5 seconds during
    daemon shutdown so a hung hook cannot block shutdown or the final sync push.
    See [Review Hooks](/docs/guides/hooks/).
- Failed scheduled analysis jobs wait until the next scheduled interval before
    retrying instead of re-enqueueing on every check, while untried files run
    first. See [Scheduled analysis](/docs/configuration/#scheduled-analysis).
- The goal-review watcher retries a failed goal review of an unchanged spec
    after 2 and 4 minutes (up to 3 watcher jobs total) instead of skipping it
    until the daemon restarts. See
    [Superpowers and Kata](/docs/integrations/goal-review/).
- CI poller `git fetch` calls now time out after 5 minutes so one stalled
    repository cannot halt polling of other repositories; default-branch commit
    status updates retry missing tokens, 403, and 404 for up to 72 hours so
    restoring GitHub access publishes pending results; and PR review comments
    refused with HTTP 422 (outside rate-limit or spam errors) stop retrying,
    mark the run `abandoned`, and set an error commit status. See
    [GitHub Integration](/docs/integrations/github/).
- PostgreSQL sync sanitizes invalid UTF-8 and NUL bytes in commit authors and
    subjects before writes, retries comment batches individually after a
    rollback so valid comments still sync, keeps pulling after duplicate
    automatic design reviews across machines, shows why sync cannot connect in
    `roborev sync status` without exposing credentials, prints `Sync incomplete`
    in `roborev sync now` when the 500-item push limit leaves more work waiting,
    and fails `roborev sync now` when the daemon stream ends without a
    completion record or after a non-data upload refusal. See
    [PostgreSQL Sync](/docs/advanced/postgres-sync/).
- `roborev doctor` reports `info` with the most recent skip reason when the
    post-commit hook log has skips but no queued reviews in the last 7 days,
    instead of reporting that every review was queued. See
    [Diagnosing Setup](/docs/commands/#diagnosing-setup).

## 0.77.0

<small>2026-12-01</small>

Local reviews and pull request comments fold nits and unlikely findings by
default, Gemini reviews on `agy` support custom review types, and prebuilt
wheels are now published on [PyPI](https://pypi.org/project/roborev/).

**Upgrade notes**

- Back up the database before upgrading. This release adds one SQLite migration
    (schema version 21). Releases 0.72.0 through 0.76.x refuse to open the
    upgraded database, and releases before 0.72.0 do not check the schema
    version and may try to use it. Stop the daemon with `roborev daemon stop`
    and back up its data directory (`~/.roborev` or `$ROBOREV_DATA_DIR`) plus
    any custom `--db` path first; to roll back, restore that backup before
    running an older release.
- Upgrade `agy` to 1.1.8 or later if you run Gemini reviews through Antigravity
    (1.1.10 or later when configuring a model). Every review type on `agy` now
    uses `--json-schema`, so older `agy` versions fail with an upgrade message.
    See
    [Gemini: Antigravity vs Legacy CLI](/docs/agents/#gemini-antigravity-vs-legacy-cli).
- Run one full review export after upgrading synced machines. Exports now omit
    `source_machine_id` for synced reviews whose origin is unknown instead of
    crediting them to the exporting machine. Rows stamped with the local ID by
    older releases keep that ID. See
    [Upgrading to 0.77.0](/docs/installation/#upgrading-to-0770).

**New features**

- Prebuilt release binaries are now available on
    [PyPI](https://pypi.org/project/roborev/) for macOS, Linux, and Windows via
    `uv tool install roborev` or `pip install roborev`. See
    [Python (PyPI)](/docs/installation/#python-pypi).
- Synthesized pull request comments fold findings marked `nit` or `unlikely`
    into a collapsible section. High, Critical, and security findings stay
    inline. Review documents advance to version 4 with `nit` and `unlikely`
    fields, while export schema 2 keeps document version 3. See
    [Comment display policy](/docs/integrations/github/#comment-display-policy).
- `roborev job show`, `review --wait`, `job wait`, and the TUI fold nits and
    unlikely findings into a hidden count. Expand them with `--all` in the CLI
    or `e` in the TUI. Unmarked Low findings stay visible, High, Critical, and
    security findings stay inline, and stored reviews keep every finding.
    `review --local` and `--from-skill` keep full output. See
    [Viewing Reviews](/docs/commands/#viewing-reviews) and
    [Review View](/docs/integrations/tui/#review-view).
- The TUI review view and split pane show when a review was queued, when it
    finished, and how long it took. A running job shows `Started:` instead of
    `Finished:`. See
    [Review Screen Layout](/docs/integrations/tui/#review-screen-layout).
- Run custom review types on Gemini through `agy`. The Gemini agent passes
    `--model` (`agy` 1.1.10 or later) and `--json-schema` (`agy` 1.1.8 or
    later). `roborev config validate` rejects a custom type when any assigned
    agent cannot run it, including panel members, `[ci.reviews]` entries,
    backups, and experiment overrides. See
    [Custom Review Types](/docs/advanced/custom-review-types/#structured-results-and-compatible-agents).
- Pin the review export format with `--schema-version` (or the optional
    `schema_version` HTTP parameter), which defaults to `2`. Version 2 keeps
    structured review documents at v3 and legacy Markdown at v0. The CLI checks
    the pinned version across pages. See
    [Exporting Reviews](/docs/commands/#exporting-reviews).
- Retained Codex runs record the project label assigned when they started, so
    AgentsView keeps them under that label after scan folders change. roborev
    rejects labels with leading or trailing whitespace.

**Improvements**

- First sync to PostgreSQL batches repository and commit lookups. Pushing
    100,000 reviews with distinct commits across 2 repos took 205 s instead of
    507 s through a proxy adding 1 ms one-way delay. See
    [PostgreSQL Sync](/docs/advanced/postgres-sync/).
- The review prompt asks agents to rate nits as Low, keeping more nits out of CI
    comments.
- roborev sets `CLAUDE_CODE_ENTRYPOINT=roborev` on Claude Code runs, replacing
    any inherited value, so transcript viewers such as AgentsView can identify
    roborev reviews.
- Scrollable areas in the web UI use overlay scrollbars that take no layout
    width, removing the blank right-edge gutter while keeping wheel, trackpad,
    touch, and keyboard scrolling. See [Browser UI](/docs/web-ui/).

**Bug fixes**

- On a new machine, first sync keeps running after a pass hits its five-minute
    limit instead of waiting for the next hourly pass. After three timed-out
    passes with no progress, sync returns to its configured schedule.
- Scheduled analysis loads when `max_files` is omitted and defaults to 20 files
    per run. Runs skip binary files and files over `max_prompt_size`, and
    skipped files do not count toward `max_files`. Failed analyses and enqueues
    lost to a restart retry at the next check. See
    [Scheduled analysis](/docs/configuration/#scheduled-analysis).
- A silently dropped HTTP/2 connection to GitHub no longer stalls CI polling or
    GitHub App token refreshes for about 14 minutes. roborev closes the dead
    connection within 20 seconds, and a token exchange redials once after a lost
    connection without retrying timeouts.
- When `api_key` is unset, roborev reads a non-empty removed
    `search.embeddings.api_key_env` setting as `api_key = { env = "NAME" }` and
    records a deprecation notice instead of calling the embedding provider
    without credentials. When the value is empty or invalid,
    `roborev daemon status` reports the missing credential and explains the
    replacement, and the daemon logs deprecation warnings and unknown global
    config keys at startup. See
    [Embedding credentials](/docs/search/#embedding-credentials).
- Exports omit `source_machine_id` for synced reviews whose origin is unknown
    instead of crediting them to the exporting machine.
- The CI checker asks for a regression test showing a security control's safe
    behavior when verifying security findings, avoiding prompt refusals during
    security checks.

**Dependency updates**

- Update `go.kenn.io/kit` to `v0.60.0` and Mermaid in the web UI to `12.2.0`.

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Rod Boev](https://github.com/rodboev) added finding folding for PR comments
    and local reviews, Codex label recording, faster PostgreSQL initial sync,
    scheduled analysis bounds, and CI security-check fixes in
    [roborev#1856](https://github.com/kenn-io/roborev/pull/1856),
    [roborev#1858](https://github.com/kenn-io/roborev/pull/1858),
    [roborev#1865](https://github.com/kenn-io/roborev/pull/1865),
    [roborev#1871](https://github.com/kenn-io/roborev/pull/1871),
    [roborev#1873](https://github.com/kenn-io/roborev/pull/1873),
    [roborev#1852](https://github.com/kenn-io/roborev/pull/1852), and
    [roborev#1851](https://github.com/kenn-io/roborev/pull/1851).
- [Phillip Cloud](https://github.com/cpcloud) added custom review types on
    Gemini via `agy`, Claude Code entrypoint tagging, and overlay scrollbars in
    the web UI in [roborev#1847](https://github.com/kenn-io/roborev/pull/1847),
    [roborev#1862](https://github.com/kenn-io/roborev/pull/1862), and
    [roborev#1870](https://github.com/kenn-io/roborev/pull/1870).
- [Marius van Niekerk](https://github.com/mariusvniekerk) added `schema_version`
    negotiation for review exports in
    [roborev#1849](https://github.com/kenn-io/roborev/pull/1849).
- [Wes McKinney](https://github.com/wesm) added HTTP/2 dead-connection eviction
    and bounded token-exchange retries for GitHub calls in
    [roborev#1853](https://github.com/kenn-io/roborev/pull/1853) and
    [roborev#1861](https://github.com/kenn-io/roborev/pull/1861).
- [AnomalRoil](https://github.com/AnomalRoil) added queued, finished, and
    elapsed timestamps to TUI review details in
    [roborev#1864](https://github.com/kenn-io/roborev/pull/1864).
- [Aloneangel20](https://github.com/aloneangel45) handled deprecated
    `search.embeddings.api_key_env` configs and added startup logging for
    deprecations and unknown global keys in
    [roborev#1868](https://github.com/kenn-io/roborev/pull/1868).

## 0.76.0

<small>2026-11-22</small>

Exported reviews now include their source and exporting machine. You can review
commits on the default branch, set up agent hooks with one command, and run
review panels through the daemon API. The CI poller can check findings before
posting them.

**Upgrade notes**

- Back up the database before you upgrade. This release adds six SQLite
    migrations (schema versions 15 through 20). Releases 0.72.0 through 0.75.x
    refuse to open the upgraded database, and releases before 0.72.0 do not
    check the schema version and may try to use it. Before the upgrade, stop the
    daemon with `roborev daemon stop` and back up its data directory
    (`~/.roborev` or `$ROBOREV_DATA_DIR`) plus any custom `--db` path. To roll
    back, restore that backup before running an older version.
- Upgrade every machine that shares a PostgreSQL mirror before restarting any of
    them. This release advances the mirror schema from version 24 to 25, which
    older releases refuse. If a CI host on the mirror runs the findings checker,
    older releases also stop pulling reviews and comments at the first checked
    review. To roll back, stop every daemon that uses the mirror, restore the
    local and mirror backups made before the upgrade, then start the older
    release. Restoring the mirror backup discards writes made to the mirror
    after that backup. See
    [Upgrading to 0.76.0](/docs/installation/#upgrading-to-0760) for the stop,
    update, start, and rollback steps.
- Merge gates and scripts that read review verdicts must handle `skipped`. A
    review with nothing to review, such as an empty commit or a commit whose
    changed files are all excluded, now ends as `skipped` with no verdict
    instead of passing. See
    [Exclude Patterns](/docs/configuration/#exclude-patterns).
- CI reviews with Codex or Pi fail when the installed CLI cannot skip project
    configuration. roborev checks for the flag, not a version. Run
    `codex exec --ignore-user-config --help` and `pi --help`, and upgrade the
    CLI if the first exits with an error or the second does not list
    `--no-approve`.
- Regenerate GitHub Actions workflows with `roborev init gh-action --force` so
    they find the latest release without calling the GitHub API. Existing
    workflows keep the API call, which shared runners can push past GitHub's
    limit of 60 unauthenticated requests per hour.
- Source builds need Go 1.27.4 or newer, which fixes
    [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859).

**New features**

- Keep analysis findings current with scheduled analysis. With
    `[schedule] enabled = true`, an interval, analysis types, and `max_files` in
    global or repository config, the daemon analyzes up to `max_files` tracked
    files per run, starting with files that have no previous attempt. A waiting
    review can cancel a running scheduled job when all workers are busy. See
    [Scheduled analysis](/docs/configuration/#scheduled-analysis).
- The browser review list shows each completed review's finding counts, as in
    `2/1/0` for critical and high, medium, and low, and can sort by them. Its
    search box matches the start of a ref, any part of a branch name, and CI
    reviews of a pull request number such as `123`, `#123`, or `PR 123`. See
    [Reviews Workspace](/docs/web-ui/#reviews-workspace).
- Limit the memory of a review's agent processes with `agent_memory_max_mb`.
    When their resident memory, added together, exceeds the limit, the daemon
    stops them and fails the job without retry. The limit is off by default,
    works on Linux and macOS, and is checked every 2 seconds, so a job can
    overshoot between checks. See
    [Global Options](/docs/configuration/#global-options).
- Browser tabs distinguish the review list, open reviews, and Analytics.
- Review commits that land on the default branch. With global
    `[ci] review_default_branch = true`, the CI poller reviews each new
    first-parent commit on each polled repo's default branch, with the same
    panel and `.roborev.toml` as pull request reviews, and posts the result as
    the `roborev/default-branch` commit status. Turning it on does not review
    past commits, and a failed review is not retried automatically. See
    [Review commits on the default branch](/docs/integrations/github/#review-commits-on-the-default-branch).
- Kata hooks file one issue per review panel, from its synthesis review; panel
    members no longer file their own. A review of a landed commit reuses its
    issue across reruns. New issue titles name the reviewed commit and its
    subject instead of a job ID, and existing issues are not duplicated. Add
    `sources = ["ci_branch"]` to a hook to file issues only for landed commits.
    Reviews you start yourself have no source and never match a `sources` list.
    Review events and webhook payloads now include `source` and `panel_role`.
    See
    [Filing Findings as Kata Issues](/docs/integrations/kata/#filing-findings-as-kata-issues).
- Connect agent hooks and skills with `roborev agent setup`, optionally register
    MCP, and see hook trust and readiness in setup, quickstart, and doctor. If
    Codex asks you to review hooks, run `/hooks` in Codex, then
    `roborev agent setup --check`. See [Agent Hook](/docs/agent-hook/).
- Find the command for a task with `roborev cli search "<task>"`, for example
    `roborev cli search "review uncommitted changes"`. It works without a
    daemon. See [Find a command](/docs/commands/#find-a-command).
- Restart a busy daemon without waiting for long reviews with
    `roborev daemon restart --running=interrupt`. Running jobs go back in the
    queue without using a retry and start over after the restart. A daemon from
    an older release rejects the flag, so restart it once without it.
- Show committed images and other binary files to built-in reviews with
    `[review] binary_evidence = true` in global or repository config. It applies
    to reviews of commits and ranges, not uncommitted changes. See
    [Binary Evidence](/docs/configuration/#binary-evidence).
- Hide low-confidence findings from synthesized pull request comments with
    `[ci] comment_min_confidence`, for example `0.8`. The stored review keeps
    every finding, and findings without a score stay visible. See
    [Comment display policy](/docs/integrations/github/#comment-display-policy).
- Gemini and Antigravity reviews support
    [session reuse](/docs/guides/reviewing-code/#session-reuse). Gemini needs
    0.20.0 or later and Antigravity 1.1.8 or later; older Antigravity versions
    also print plain text instead of streamed JSON. A failed resume starts a new
    conversation.
- MCP clients can list and read roborev's bundled guides and skills with the
    `roborev.skills` tool, without installing the skills locally. See
    [MCP](/docs/integrations/mcp/).
- Run review panels through the daemon API. `POST /api/panel/enqueue` takes a
    prompt and settings for each reviewer. `hold_synthesis: true` with
    `POST /api/panel/synthesize` lets you read member reviews before combining
    them. `GET /api/job/invocations` returns each agent call's output, error,
    and usage, including retries, backup agents, and synthesis. An optional
    `request_id` lets you resend a submission whose response was lost without
    starting a second paid review. The generated Go and TypeScript clients
    include these operations. See
    [Manual Panel Synthesis](/docs/automation/manual-panel-synthesis/) and
    [Supplied Review Prompts](/docs/automation/supplied-review-prompts/).
- Read the CI checker's results as data. A checked review's document has a
    `check` member that says whether checking completed or failed and, for each
    finding, whether it was kept or dropped, with the checker's evidence and
    reason. Dropped findings keep their full text. See the
    [review document format](/docs/commands/#exporting-reviews). Older releases
    reject these documents: a machine on an older release that shares a
    PostgreSQL mirror with a checking CI host stops pulling reviews and comments
    at the first checked review, and Go programs that decode documents with an
    older `pkg/structuredreview` fail on them. Upgrade those programs before or
    with the CI host; see the upgrade notes for shared mirrors.

**Improvements**

- Include the source and exporting machine IDs in review exports.
- `roborev status` reports the `cost` component as unhealthy when the daemon has
    no usage source, and the daemon logs a warning at startup. Install
    `agentsview` or set `[agentsview] url` or `[cost] endpoint` to get complete
    cost totals.
- Claude Code reviews record input, cache, and output tokens and the CLI's cost
    from the job log, without a usage provider. Run
    `roborev storage backfill-tokens` to fill in older jobs.
- The daemon stops asking for usage of sessions that have none, such as Codex
    reviews that end within a second. One daemon could send thousands of these
    requests a day. With AgentsView 0.47.0 or later, usage lookups run in
    batches, so pricing a backlog of 21 jobs starts AgentsView twice instead of
    21 times.
- `roborev job show` on an open failed review ends with a hint that shows how to
    comment on and close it. `--json` returns the hint in a `hints` array.
- Receive failed-review reminders only for commits the session gains during
    `git commit`, `git cherry-pick`, or `git revert`, including amends and
    batched reviews containing them. Find older reviews and reviews moved by a
    rebase in the TUI or `/roborev-fix`. ZCode's prompt-only events leave
    automatic reminders silent.
- Sync runs while historical maintenance proceeds, and reconnecting machines
    keep the original reviews on the PostgreSQL mirror. Maintenance resumes
    immediately after making progress.
- The web UI retries brief connection failures while it loads jobs, reviews,
    branches, and analytics. The review drawer and branch picker show a failed
    load with a Retry button instead of an empty result. Search, analytics, and
    error messages use plainer wording; JSON fields and reason strings are
    unchanged.
- MCP tools declare whether they are read-only, destructive, or idempotent, and
    whether they reach outside services, so MCP clients can set permissions
    without guessing. Review search counts as reaching outside services, because
    semantic and hybrid modes send the query to the embedding provider.
- Pi job logs no longer repeat unchanged usage data on every message delta, so
    they take less disk space.
- Droid reviews use the configured model, such as `model`, `review_model`,
    `backup_model`, or `--model`, by passing it to `droid exec -m`. Set
    `droid_cmd` to run a different Droid executable. When Droid's error output
    says the subscription allowance for the period is used up, the job goes to
    the backup agent without retries and Droid cools down.

**Bug fixes**

- TUI text wrapping no longer splits emoji across lines.
- Usage telemetry is off unless you have opted in or set `TELEMETRY_ENABLED=1`.
- Stop CI reviews from running hooks, MCP servers, and plugins that a pull
    request adds to the reviewed checkout. Claude Code, Codex, Gemini, Pi,
    Cursor, Grok, Copilot, and Kilo now skip project agent configuration in
    `roborev ci review` and daemon CI reviews. Codex and Pi fail the review when
    the installed CLI cannot skip it. See
    [Agent configuration in the pull request](/docs/integrations/github/#agent-configuration-in-the-pull-request)
    for the agents that cannot.
- A review with nothing to review ends as `skipped` with a reason and no
    verdict, instead of passing. No agent runs. `--wait` prints
    `Skipped: <reason>` and exits 0, and the CI poller posts a `success` status
    that reads "Review skipped: nothing to review". In a shallow clone,
    `roborev review <start> <end>` fails when the parent of `<start>` was not
    fetched, instead of reviewing the whole tree.
- Run the agent you pick with `--agent` on its own default model when you do not
    also pass `--model`. A workflow model such as `review_model` or `fix_model`
    set for a different agent is no longer passed to it, so
    `roborev review --agent claude-code` no longer fails every retry on a Codex
    model. This covers `roborev compact` and panel members that set only
    `agent`; ACP agents already worked this way.
- Review repositories with private submodules when `isolate_reviews` is on. The
    daemon's isolated checkout now clones submodules with your normal Git
    configuration, so credential helpers and `url.insteadOf` rewrites apply, as
    they already did for refine. Before, these reviews failed during checkout
    setup with `could not read Username` while terminal prompts were disabled.
    See
    [Isolated Review Checkouts](/docs/configuration/#isolated-review-checkouts).
- Keep reviewing commits when the daemon is too busy to answer the post-commit
    hook. A commit the hook cannot queue stays pending, and the next commit or
    push reviews it; a quiet-period batch that cannot be queued is retried. Idle
    workers no longer take the database write lock to find an empty queue, so
    enqueues wait less, and a daemon on a busy host no longer exits during
    startup because its first readiness check was slow.
- A CI wildcard such as `jane/*` for a personal account finds the account's
    private repositories when the poller authenticates as a GitHub App. Before,
    only public ones were reviewed. Forks count toward `max_repos` (100 by
    default), so an installation on all of an account's repositories can now
    reach it.
- `roborev refine` and fix patches applied from the TUI work when global Git
    config sets `core.autocrlf = true`. Before, the patch failed to apply to a
    CRLF working tree unless the repository set it locally.
- `roborev show 12345` shows job 12345 when `12345` also resolves as a Git ref
    with no review.
- roborev waits up to five seconds for the Cursor CLI's version check, so a slow
    Cursor CLI is no longer treated as missing. An uncached check can take
    longer than the post-commit hook's default 3-second timeout on Linux and
    macOS; raise `hook_timeout_seconds` if hooks time out.
- The generated Go client's `Validate` accepts review findings whose `location`
    is `null`, as the API documents.

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Marius van Niekerk](https://github.com/mariusvniekerk) added search by
    branch, ref, and pull request, and improved read-only Codex reviews and CI
    handling in [roborev#1835](https://github.com/kenn-io/roborev/pull/1835),
    [roborev#1838](https://github.com/kenn-io/roborev/pull/1838),
    [roborev#1804](https://github.com/kenn-io/roborev/pull/1804), and
    [roborev#1805](https://github.com/kenn-io/roborev/pull/1805).
- [Wes McKinney](https://github.com/wesm) added default-branch reviews, issue
    filing for landed commits, supplied review panels, and process limits in
    [roborev#1779](https://github.com/kenn-io/roborev/pull/1779),
    [roborev#1780](https://github.com/kenn-io/roborev/pull/1780),
    [roborev#1750](https://github.com/kenn-io/roborev/pull/1750), and
    [roborev#1823](https://github.com/kenn-io/roborev/pull/1823).
- [Rusty Shackleford](https://github.com/salmonumbrella) added command
    discovery, committed binary evidence, confidence filtering for CI comments,
    and bundled guide access in
    [roborev#1649](https://github.com/kenn-io/roborev/pull/1649),
    [roborev#1756](https://github.com/kenn-io/roborev/pull/1756),
    [roborev#1752](https://github.com/kenn-io/roborev/pull/1752), and
    [roborev#1701](https://github.com/kenn-io/roborev/pull/1701).
- [Kevin Ushey](https://github.com/kevinushey) fixed private submodule checkouts
    and agent model selection in
    [roborev#1819](https://github.com/kenn-io/roborev/pull/1819) and
    [roborev#1817](https://github.com/kenn-io/roborev/pull/1817).
- [Phillip Cloud](https://github.com/cpcloud) added the seven-day package
    release wait in
    [roborev#1820](https://github.com/kenn-io/roborev/pull/1820).
- [Alex Zylman](https://github.com/azylman) added session reuse for Gemini and
    Antigravity in [roborev#1758](https://github.com/kenn-io/roborev/pull/1758).
- [Christophe Dervieux](https://github.com/cderv) improved the refine skill in
    [roborev#1785](https://github.com/kenn-io/roborev/pull/1785).
- [akinolur](https://github.com/akinolur) fixed Zed ACP links and added link
    checks in [roborev#1797](https://github.com/kenn-io/roborev/pull/1797) and
    [roborev#1798](https://github.com/kenn-io/roborev/pull/1798).
- [Andy Yu](https://github.com/yu2971512385-ui) fixed TUI glyph wrapping in
    [roborev#1725](https://github.com/kenn-io/roborev/pull/1725).

## 0.75.0

<small>2026-11-09</small>

Reviews check whether a change does what it says, `--type exhaustive` reports
every problem a reviewer can support, and the CI poller can check findings
before posting them. CLI commands moved into groups and exit codes changed, so
check scripts that call roborev before updating.

**New features**

- Reviews now check whether a change does what its commit messages and pull
    request description say it should. Findings also carry a kind, topic,
    confidence, and file and line location, and roborev ranks them by severity,
    panel agreement, and confidence. Rendered reviews look the same as before.
    Exported reviews use schema version 3, so export clients generated for
    schema version 2 or lower need to be regenerated.
- `roborev review --type exhaustive` asks the reviewer to report every problem
    it can support, including small concrete ones. It works with CI
    `review_types` and panel members too. In our tests it found about 50% more
    real issues at the same accuracy, but reviews take longer and cost more, so
    it is opt-in. The name `exhaustive` is now reserved, and a custom review
    type with that name no longer loads.
- Review panels accept `synthesis_instructions`. When set, the synthesis agent
    can read the repository with read-only tools, for example to check each
    finding against the code or label which findings are safe to fix. Commit and
    range reviews run synthesis against a checkout of the reviewed commit, and
    reruns keep the instructions the run was queued with.
- The CI poller can check findings before posting them. With
    `[ci] check = true`, roborev-ci tests each synthesized finding in a
    sandboxed copy of the pull request and posts only the findings that hold up.
    On a held-out set, precision rose from 56% to 82% and every real finding was
    kept. Findings that suggest removing a test are posted only when the checker
    shows another test catches the same changes. The checker can install npm,
    Bun, and PyPI packages and use installed mise toolchains for Node, Bun,
    OpenTofu, and Terraform. It needs Linux on amd64, a pinned nono build,
    Codex, and a few host tools, all listed in the GitHub integration docs. If the
    checker fails, roborev posts the original review unchanged.
- With `[ci] rewrite = true` set alongside `check`, the checker rewrites kept
    findings in plain words and names where each fix goes.
- New `[ci]` settings control which pull requests the poller reviews:
    - `skip_drafts = true` skips draft pull requests until they are marked ready.
    - `allowed_authors` and `allowed_author_associations` limit reviews to trusted
        authors, which keeps outside contributors' prompt text away from review
        agents.
    - `allow_codeowners = true` also trusts anyone the base branch's `CODEOWNERS`
        file names.
    - `include_branches` and `exclude_branches` filter pull requests by head
        branch name, for example to skip `dependabot/*`.
- `[ci] comment_max_findings` caps how many findings a pull request comment
    shows and links to the full review. `comment_when_clean = false` skips the
    comment when a review finds nothing.
- `roborev init gh-action` now generates workflows that skip draft pull requests
    and cancel older runs for the same pull request. Pass `--include-drafts` to
    keep reviewing drafts, and regenerate an existing workflow with `--force` to
    pick up the change.
- Automatic reviews can batch commits machine-wide. `post_commit_batch_size` now
    works in the global config, and the new `post_commit_quiet_period` setting
    queues one review after the branch has gone quiet for that long. Repository
    settings still override the global ones.
- `roborev refine` keeps earlier fix attempts in the next round, with or without
    `--plan`, and records why a round made no changes. It also applies your
    `fix_guidelines` while making fixes, and its summaries list declined
    findings with evidence and the commands the agent actually ran.
- `roborev refine` warns when three fix rounds in a row keep touching the same
    files or fail to reduce High and Medium findings. `--stop-on-stall` stops
    the loop at that point.
- `roborev refine --skip-trivial-rereview` skips the wait for a re-review when a
    fix commit only changes docs or tests. The branch review still covers those
    commits.
- Related CLI commands are grouped under `job`, `agent`, `hook`, `report`,
    `storage`, and `signing`, and queue controls live under `daemon pause` and
    `daemon resume`. Root help lists 27 commands, down from 47. The old
    spellings still work for at least one release and print a migration notice.
    See the [command mapping](/docs/commands/#command-groups-and-migration).
- CLI help explains the review workflow, output modes, environment variables,
    and exit codes. Errors include a hint, and commands with `--json` write a
    JSON error object to stderr. Usage mistakes now exit with code 2 and invalid
    values with code 4, so scripts that check exit codes may need updating.
    Runtime failures and FAIL verdicts keep exit code 1, and export cursor
    resets keep exit code 3. `ls` aliases `list`, and `resolve` aliases `close`.
- The daemon API accepts a `review_prompt` with a commit or range and runs it as
    a normal review in a detached checkout. Callers can also send
    `review_settings` to choose file exclusions, tool restrictions, binary
    attachments, and backup agents without the repository's `.roborev.toml`
    changing them. Retries, reruns, and synced copies keep the prompt and
    settings.
- roborev can read usage from an authenticated AgentsView server. Set
    `[agentsview] url` and an optional `token_file` in the global config, or use
    `AGENTSVIEW_SERVER_TOKEN`. Subagent spend is included, and `roborev doctor`
    checks the connection.
- `roborev summary` shows CI run health, including panel outcomes, retirement
    reasons, runs and cost per pull request, and turnaround. `roborev doctor`
    warns when one pull request started more than 10 CI runs within an hour.
- Changing `max_workers` in `config.toml` resizes the running daemon's worker
    pool without a restart. Running reviews finish before extra workers retire.
- Exported panel reviews mark advisory members with `non_voting`.

**Improvements**

- Agent Hook reminders now ask agents to triage findings: fix them, decline
    them, mark them invalid, or ask you. The `roborev-fix` skill works the same
    way, and the reminder puts your latest instruction first. Design reviews no
    longer count toward the failed-review threshold, and a design review of a
    change with no design document passes.
- Fix agents get clearer findings. Each finding describes what triggers the
    problem, the wrong result, the expected behavior, and the cases a fix must
    keep working.
- Low severity now means a real problem with minor impact or a named
    code-quality fix. Ideas with no concrete problem go in the review summary
    instead.
- `roborev insights` reads each panel's combined review, with its comments and
    closed state, and no longer counts member reviews separately.
- The web Reviews page loads older jobs as you scroll, and sorting a column
    sorts the whole job list on the daemon, so a cost sort no longer misses
    expensive jobs you haven't scrolled to yet.
- New users see how to get their first review in an empty queue in both the web
    UI and the TUI.
- `roborev job list` explains where matching jobs are when the current directory
    or branch hides them. `fix` and `compact` give similar hints outside a
    repository.
- An empty multi-word `roborev search --lexical` explains that every word must
    match. JSON and MCP output include the same hint.
- `roborev list --json` and `status --json` no longer include stored prompts for
    finished jobs, which cut 50 jobs from 448 KB to 37 KB.
    `roborev job show --prompt` prints the prompt, including for failed and
    canceled jobs.
- The post-commit hook tells the committer when a commit was not queued for
    review and points to `roborev doctor`. Existing hooks update when the daemon
    next starts.
- On macOS and Linux the daemon adds common tool directories, such as mise and
    asdf shims, Nix profiles, Homebrew, and `~/.local/bin`, to its `PATH`, so it
    finds agents even when a service manager starts it. If a configured agent
    still can't run, `roborev status` and `roborev doctor` report it.
- On macOS, `roborev daemon restart`, `roborev update`, and automatic recovery
    restart a LaunchAgent-managed daemon through launchd, so you end up with one
    daemon.
- The MCP server reports roborev's website and icon, and the web UI has a
    favicon.
- macOS users can install roborev with `brew install roborev` from Homebrew
    core.
- PostgreSQL sync is much faster on large histories:
    - The first push of 20,000 reviews takes about 3 s, down from 100 s.
    - A new machine's first pull takes 35% less time.
    - `roborev sync status` takes 0.05 s at 1M jobs, down from 6 s.
    - `roborev sync now` shows progress at once while a background push runs.
    - Status commands stay responsive when the PostgreSQL connection stalls.
    - Teams with 100,000 central reviews can connect again without hitting the
        connect timeout.
- Writes during a sync pull, such as enqueueing a review, commenting, or closing
    a review, no longer stall for seconds or fail with "database is locked".
- Large local databases are faster across the board. On 100,000-job databases:
    - Branch-filtered and closed-review queue pages return in milliseconds.
    - `roborev export` of 94,000 reviews takes 8 s, down from 90 s.
    - `summary` and `doctor` time windows use indexes.
    - The TUI cost header refreshes in 24 ms.
    - `insights --since` queues in milliseconds.
    - Daemon startup no longer rereads every review.
    - The Agent Hook's failed-review lookup stays near 1.5 ms.
- Several schema migrations build new indexes once on the first daemon start
    after upgrading. At 1M jobs this can take up to about 30 seconds.
- Review search stays fast as history grows. A search that matches nothing takes
    a few milliseconds, common-word searches run about 5x faster, the idle
    background sweep no longer re-renders every review, and sync no longer
    forces a full search rescan.
- The CI poller uses far less GitHub API quota. It revalidates pull request
    lists with ETags and stops rereading `CODEOWNERS` for heads it already
    reviewed. It also publishes each skip once per commit, posts "Review
    deferred" once, and backs off failed repository lookups.
- After a GitHub secondary rate limit, roborev pauses every client on that token
    for as long as GitHub asks, or one minute if GitHub doesn't say. During the
    pause, errors read `rate limit cooldown`.
- Range reviews build their prompt in milliseconds in repositories with
    thousands of past range reviews.
- Agents that print very long lines no longer stall the daemon.
- The daemon's memory use no longer grows with core count. A 256-core machine
    saves about 300 MB.
- Status stays fast with many worktrees or deleted repositories registered.
- The Agent Hook drops sessions idle for 30 days from its state file, which
    keeps each tool call fast.
- The web UI's DOMPurify dependency is updated to 3.4.17, which fixes three
    security advisories.

**Bug fixes**

- `job_timeout_minutes` now counts wall-clock time, so a review that spans a
    laptop sleep times out on schedule.
- `roborev analyze` runs with read-only agent permissions. `--fix` still edits
    in a separate step.
- Agents that roborev launches for reviews, synthesis, and fixes no longer
    trigger the Agent Hook.
- A launchd or systemd daemon that briefly stops answering HTTP keeps running.
    Commands no longer drain and restart it, and `roborev status --json` reports
    it as running.
- `roborev daemon restart` and post-upgrade restarts finish in containers
    without an init process.
- Pi reviews report the provider's real error message. Amazon Bedrock's
    rejection of image input for text-only models moves the job to the backup
    agent without retrying.
- Linked worktrees of a bare repository that keeps `core.bare` in
    `config.worktree` work again.
- With the TUI's "(none)" branch filter active, the queue stays responsive,
    scrolling loads more jobs, and the listed jobs match the picker's count.
- Scrolling TUI release notes is no longer slow.
- Ctrl-C now stops `roborev refine` while it waits for a review.
- When a newly started daemon exits during startup, commands report the failure
    at once, with the startup log and a diagnostic command, instead of waiting
    for the readiness timeout.
- `roborev ui` prints the URL before it opens the browser, so you can open it
    yourself if the browser doesn't appear.
- On Windows, the daemon no longer flashes console windows during background
    work.
- Web UI content no longer jumps sideways when a scrollbar appears on the
    Analytics page, the job table, the repository picker, release notes, or the
    login page.

______________________________________________________________________

## 0.74.0

<small>2026-10-27</small>

Set up a custom review by talking it through with your agent, review documents
and the PDFs committed with them, and limit a review type to read-only tools
plus the MCP tools you grant. Before updating, check the
[0.74.0 upgrade steps](/docs/installation/#upgrading-to-0740) for the Claude
Code requirement.

**New features**

- Set up a specialized review by conversation with `/roborev-setup-review`
    (`$roborev-setup-review` in Codex). Your agent asks what reviewers should
    catch, proposes the review types, rubrics, and panel, and writes nothing
    until you approve. It can also set up binary evidence and MCP tool grants.
    See
    [Set up a custom review](/docs/guides/agent-skills/#set-up-a-custom-review).
- Limit a custom review type to read-only tools plus the exact MCP tools it
    names, with `[review.types.<name>.tools]`. Only global config defines the
    MCP servers and the tools reviews may request, through `review_mcp_config`
    and `review_mcp_allowed_tools`. Strict policies require Claude Code. See
    [Strict Review Tool Policies](/docs/configuration/#strict-review-tool-policies).
- Strict Claude Code reviews run in a fresh, locked-down session that loads only
    `Read`, `Glob`, `Grep`, and the granted MCP tools, ignores user and project
    Claude settings, and fails if Claude reports any other tool or server. See
    [Strict Claude Code Reviews](/docs/agents/#strict-claude-code-reviews).
- Show reviewers committed PDFs, images, and other binary files with
    `binary_evidence = true` on a custom review type. Reviews of commits and
    ranges get a saved copy of each changed binary file. See
    [Binary evidence](/docs/advanced/custom-review-types/#binary-evidence).
- Review documents as well as code. Panels with a custom review type describe
    the work as reviewed material, label each finding with its rubric, and do
    not treat a reviewer with a different rubric as disagreeing. See the
    [document review example](/docs/advanced/custom-review-types/#document-review-example).

**Improvements**

- Reviews, reruns, and fixes start as soon as they are queued, instead of up to
    two seconds later.
- Sync [Agent Hook](/docs/agent-hook/) configs across machines with
    `--binary roborev` or `--binary roborev.exe`. Installation still checks
    PATH, but keeps the bare name in hooks and the optional MCP stdio server
    entry.

**Bug fixes**

- Read-only Claude reviews and panel synthesis no longer get write, shell, web,
    subagent, or MCP tools or skills, even when Claude settings bypass
    permissions. Reviews fail if the Claude CLI lacks `--tools`; upgrade Claude
    to continue.
- `roborev daemon stop` and SIGTERM stop the daemon promptly while the TUI or
    another client holds the event stream open. Before, the daemon waited 35
    seconds and exited with an error, which made systemd units with
    `Restart=on-failure` restart it.
- `review_context_count` in a repo's `.roborev.toml` now overrides the global
    value, and `0` gives that repo's reviews no earlier reviews as context.
    Before, every review used the global value.
- Reviews no longer fail when a git text converter fails on a file, as Git for
    Windows does by default for some PDF and Word files. The diff shows the file
    as binary instead.
- Rebasing a conflicting fix patch from the TUI Tasks view now builds the new
    patch on the tip of the review's branch. Before, a rebase for a
    single-commit review reused the reviewed commit, so the new patch conflicted
    again and each rebase repeated the same failure.
- The daemon keeps starting jobs when an agentsview token usage lookup hangs.
    The lookup returns at its timeout even when a process agentsview started is
    still running, and jobs no longer wait for it before they start. A job that
    cannot start fails or retries at its job timeout instead of staying
    `running` until it is canceled by hand.
- On Windows, a timed-out agentsview lookup also terminates processes it
    started, including grandchildren launched through Scoop shims. Successful
    lookups can still start the agentsview server.
- Codex reviews work when the Codex login is stored in the OS keyring and
    `ignore_review_user_config = true`. roborev forwards
    `cli_auth_credentials_store` and the other login settings from the Codex
    user config. A missing Codex login now fails without retries and the error
    explains how to fix it. See
    [Codex login storage](/docs/configuration/#codex-login-storage).

Thanks to everyone who contributed to this release:

- [Jarek Potiuk](https://github.com/potiuk) fixed Codex reviews when the Codex
    login is stored in the OS keyring in
    [#1459](https://github.com/kenn-io/roborev/pull/1459).
- [Marius van Niekerk](https://github.com/mariusvniekerk) added strict review
    tool policies and MCP grants in
    [#1461](https://github.com/kenn-io/roborev/pull/1461),
    [#1462](https://github.com/kenn-io/roborev/pull/1462), and
    [#1463](https://github.com/kenn-io/roborev/pull/1463), binary evidence in
    [#1465](https://github.com/kenn-io/roborev/pull/1465), and document review
    panels in [#1460](https://github.com/kenn-io/roborev/pull/1460); kept the
    daemon starting jobs when a token usage lookup hangs in
    [#1478](https://github.com/kenn-io/roborev/pull/1478); and fixed daemon
    shutdown, per-repo `review_context_count`, failing text converters, and fix
    patch rebases.
- [Rod Boev](https://github.com/rodboev) started queued jobs immediately in
    [#1456](https://github.com/kenn-io/roborev/pull/1456), kept daemon and TUI
    runtime records correct inside sandboxes in
    [#1435](https://github.com/kenn-io/roborev/pull/1435) and
    [#1454](https://github.com/kenn-io/roborev/pull/1454), and made polling and
    retry tests faster.
- [Rusty Shackleford](https://github.com/salmonumbrella) added the
    `/roborev-setup-review` skill in
    [#1416](https://github.com/kenn-io/roborev/pull/1416), kept Claude reviewers
    read-only when permissions are bypassed in
    [#1406](https://github.com/kenn-io/roborev/pull/1406), and made Agent Hook
    configs portable across machines in
    [#1481](https://github.com/kenn-io/roborev/pull/1481).
- [Wes McKinney](https://github.com/wesm) added package builds that turn off
    self-update in [#1458](https://github.com/kenn-io/roborev/pull/1458),
    documented the 0.73.0 release, and made TUI branch rendering tests reliable.

______________________________________________________________________

## 0.73.0

<small>2026-10-23</small>

Find tests that protect no behavior the repository owns, run reviews with Muse
Code, and configure embedding text for search models such as EmbeddingGemma 2.
Before updating, check the
[0.73.0 upgrade steps](/docs/installation/#upgrading-to-0730) for the newly
reserved `test-value` review type and source-build requirements.

**New features**

- Find tests that protect no behavior the repository owns with
    `roborev review --type test-value`. This opt-in review recommends removing
    low-value tests and never asks for more tests. Findings default to medium
    severity. Rename or remove any custom `[review.types.test-value]` definition
    before upgrading, because `test-value` is now reserved. See
    [Review Types](/docs/guides/reviewing-code/#review-types).
- Run reviews, planning, fix, and refine with Muse Code 1.4.10 or later. Put
    `muse` on your PATH or set `muse_cmd`. For pay-as-you-go use, set
    `model = "muse-spark-1.3"`. See [Muse Code](/docs/agents/#muse-code) for
    setup and limitations.
- Configure separate prefixes and suffixes for indexed text and search queries
    under `[search.embeddings]`, including those required by EmbeddingGemma 2.
    See the
    [EmbeddingGemma 2 recipe](/docs/search/#configure-embeddinggemma-2-text-embeddings).

**Improvements**

- Review diagrams preserve pan and zoom when you resize the browser's review
    pane. See the [Reviews workspace](/docs/web-ui/#reviews-workspace).
- Submit browser searches immediately by pressing Enter, without waiting for the
    preview delay.
- Anonymous telemetry records review reads, fixes, closes, the first readable
    review, searches with no results, displayed errors, and PostgreSQL sync
    outages. Reports omit search queries and error text. Repository and review
    totals use ranges instead of exact counts. See
    [telemetry](/docs/configuration/#telemetry) for event details and opt-outs.

**Bug fixes**

- Anonymous telemetry respects `DO_NOT_TRACK=1` and stays off in CI and
    non-release builds. Clients stop sending reports after the daemon says
    telemetry is disabled, and the browser excludes that time from session
    length.
- Client commands retain their settings when an unrelated daemon configuration
    section is invalid and report the bad section in a warning. Daemon startup
    and configuration validation still reject invalid settings.
- Ordinary commands replace outdated daemons through supported systemd user
    services after active reviews finish. Pausing before replacement preserves
    queued reviews, and unsupported setups receive a manual restart command. See
    [service configuration](/docs/configuration/#persistent-daemon).
- Reviews detect Claude Code, Codex, and Copilot upgrades without requiring a
    daemon restart. This prevents stale capability information from breaking
    Copilot's structured review output.
- CLI commands, MCP processes, and the terminal interface limit telemetry exit
    waits to 50 ms when the daemon stalls.
- New builds include the certificate distrust fix for
    [CVE-2026-111943](https://pkg.go.dev/vuln/GO-2026-6809). Building from
    source requires Go 1.27.3 or later. DOMPurify, Vite, Vitest, Orval, and
    affected transitive JavaScript dependencies also receive upstream security
    fixes.

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Marius van Niekerk](https://github.com/mariusvniekerk) added the `test-value`
    review type in [#1398](https://github.com/kenn-io/roborev/pull/1398),
    refreshed agent capabilities after CLI upgrades in
    [#1396](https://github.com/kenn-io/roborev/pull/1396), and updated build
    tools and CI checks.
- [Rod Boev](https://github.com/rodboev) added Muse Code support in
    [#1382](https://github.com/kenn-io/roborev/pull/1382), improved telemetry
    and its opt-outs, recovered managed daemons through systemd, preserved
    diagram pan and zoom, and improved search submission and CI reliability.
- [Rusty Shackleford](https://github.com/salmonumbrella) added embedding text
    prefixes and suffixes in
    [#1346](https://github.com/kenn-io/roborev/pull/1346), preserved client
    settings when daemon configuration is invalid in
    [#1386](https://github.com/kenn-io/roborev/pull/1386), and isolated
    telemetry test settings.
- [Wes McKinney](https://github.com/wesm) updated Go and browser security
    dependencies in [#1433](https://github.com/kenn-io/roborev/pull/1433),
    restored lint checks, moved CI to GitHub-hosted runners, and documented
    release upgrades.

______________________________________________________________________

## 0.72.0

<small>2026-10-16</small>

Ask reviewers to reassess findings, plan fixes before editing, and check that
specifications and implementation plans agree. Large review histories also load
faster. Before updating, read the
[0.72.0 upgrade steps](/docs/installation/#upgrading-to-0720): the first start
converts stored data, needs extra disk space, and does not support downgrading.
Upgrade all machines sharing a PostgreSQL mirror together.

**New features**

- Ask the original reviewer to reassess a finding with
    `comment --rebuttal --finding` or the same options on `respond`. Codex,
    Claude Code, Pi, and Grok return a confirmed, refuted, or superseded
    assessment. Add `--close` to close the whole review after recording the
    assessment, even if the reviewer confirms the finding. See
    [re-evaluating a finding](/docs/guides/responding-to-reviews/#re-evaluating-a-finding).
- Plan fixes before implementation with `roborev fix --plan` or
    `roborev refine --plan`. Use `--plan-only` to print and store plans without
    editing code. Background fixes also offer a **Plan first** toggle in the
    TUI. See [fix options](/docs/commands/#fixing-reviews) and
    [the refine workflow](/docs/guides/agent-skills/#refine-a-branch).
- Review specifications, linked plans, and open Kata tasks with
    `roborev review --type goal`. The new `roborev-superpowers` skill connects
    these reviews with implementation and verification. An optional watcher
    requests reviews when the documents or tasks change. Goal reviews require a
    configured Pi reviewer or Claude Code with an Anthropic API key or proxy
    model. See
    [engineering with Superpowers and Kata](/docs/integrations/goal-review/).
- Read remote review history over HTTPS with repository-scoped signing keys. The
    `list`, `show --job`, `wait`, and `stream` commands support this optional
    read-only listener. See
    [remote history access](/docs/advanced/request-signing/).
- Require client certificates for TCP daemon connections with `[daemon_tls]`.
    `roborev doctor` identifies certificate files that fail to load. See
    [transport security](/docs/configuration/#transport-security).
- Receive failed-review reminders in ZCode through `roborev agent-hook install`.
    The installer detects ZCode and delivers reminders at session start and
    prompt submission. See [ZCode reminders](/docs/agent-hook/#zcode).
- Anonymous telemetry now records daily screen use, session duration, and agent
    activity through MCP tools, hooks, and commands marked `--from-skill`. Agent
    activity counts separately from human app opens. Existing telemetry opt-outs
    apply. See [telemetry](/docs/configuration/#telemetry).

**Improvements**

- Load the [review queue](/docs/web-ui/#reviews-workspace) and expand
    multi-reviewer panels faster, especially with a large review history. Queue
    totals remain exact.
- Load [Analytics](/docs/web-ui/#analytics) faster and use less memory. In one
    measured history with a warm cache, the default 30-day view dropped from
    about 530 ms to 46 ms. Results depend on the history and machine; see the
    [measurement details](https://github.com/kenn-io/roborev/pull/1339).
- Inspect the recorded reasoning level in the web review drawer. Local owner
    sessions also show the agent command with a copy button. See
    [review details](/docs/web-ui/#reviews-workspace).
- Give reviewers the declared Go version for each module affected by Go source
    or `go.mod` changes. Each version includes its manifest path.
- Store prompts, saved dirty-review diffs, and fix patches once in compressed
    form. The first startup converts existing data; follow the
    [upgrade steps](/docs/installation/#upgrading-to-0720) first. See
    [stored prompts and retention](/docs/configuration/#stored-prompts-and-retention).
- Remove old prompts and job logs automatically with `prompt_retention_days` and
    `job_log_retention_days`. Both default to keeping everything. Prompt cleanup
    waits for upload when sync is enabled, and active job logs remain available.
    See [retention settings](/docs/configuration/#stored-prompts-and-retention).
- Track numbered database migrations and apply each one only once. The daemon
    refuses to start on a database written by a newer schema version. This check
    does not make older releases safe to run against converted data.
- Recover exhausted CI agent failures with a fresh bounded retry budget when the
    daemon starts. Health reports distinguish automatic recovery from failures
    that need intervention and stay unhealthy until delivery succeeds. See
    [CI health](/docs/advanced/streaming/#ci-health).
- Retry transient GitHub reads before reporting a CI failure. Persistent
    failures retain the failed operation and diagnostic details, and daemon
    output is saved in rotating log files. See
    [CI retries and recovery](/docs/integrations/github/#safe-ci-retries).
- Reduce repeated cost lookups for jobs that remain unpriced. The delay doubles
    after each unsuccessful lookup, reducing repeated process launches for
    unresolved sessions.

**Bug fixes**

- Keep completed Codex reviews after a stream reconnect succeeds, instead of
    discarding them and running the review again. Failed reviews show the final
    failure reason.
- Switch to the configured backup immediately when Codex access is denied.
    Usage-limit messages with curly apostrophes also trigger quota cooldown and
    failover, and dated reset times are recognized.
- Start a fresh review session when another running review already uses the
    session selected for reuse. Sequential reviews still reuse sessions.
- Record structured reviews when a reviewer such as Kiro writes narration before
    its final JSON answer.
- Recognize clean verdicts preceded by bracketed timestamps instead of marking
    them failed.
- Read back reviews whose summaries contain roborev's own Findings heading or an
    assessment line.
- Reject ambiguous repository names and list the matching checkout paths.
    Repeated names show paths in the web filter, and renaming affects only the
    selected checkout. Use a stored checkout path to select one explicitly. See
    [repository management](/docs/guides/repository-management/).
- Exclude failed and canceled jobs from `roborev list --open` and the web UI's
    open filter. These jobs have no completed review to resolve.
- Discover the daemon through the selected data directory instead of accepting
    another account's process on the default port. Commands no longer send
    `auth_key` to guessed addresses.
- Review the current fork PR commit reported by GitHub after a force-push, even
    when GitHub's pull ref remains stale. A fetch failure for one PR no longer
    blocks reviews of other PRs.
- Publish explicit CI panel reruns to their original PR and commit. Failed
    final-status deliveries retry after daemon restarts without reposting review
    comments.
- Keep failed-review hooks responsive on detached HEAD, even with many open
    reviews.
- Replace agent configuration files on Windows when running programs permit file
    replacement, avoiding the previous "Access is denied" error during
    agent-hook and MCP installation.
- Include subprocess diagnostic messages in Git and agent errors instead of
    reporting only an exit status.
- Keep isolated review sessions out of later session reuse, and build their
    prompts from the prepared checkout even if the caller's checkout disappears.
- Mark jobs failed when the daemon cannot save their result or failed status,
    instead of leaving them stuck "running" and holding up panel summaries. The
    next 60-second sweep records "daemon did not save the job's outcome".

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Ben Gimpert](https://github.com/someben) fixed verdict parsing for reviews
    with bracketed timestamps in
    [#1349](https://github.com/kenn-io/roborev/pull/1349).
- [Dmitriy Shvadskiy](https://github.com/dshvadskiy) recovered structured
    reviews after agent narration in
    [#1358](https://github.com/kenn-io/roborev/pull/1358).
- [Marius van Niekerk](https://github.com/mariusvniekerk) added mutual TLS and
    corrected daemon discovery in
    [#1325](https://github.com/kenn-io/roborev/pull/1325), preserved recovered
    Codex reviews, prevented concurrent session reuse, reduced repeated cost
    lookups, and maintained the docs and screenshots.
- [Phillip Cloud](https://github.com/cpcloud) sped up Analytics in
    [#1339](https://github.com/kenn-io/roborev/pull/1339) and
    [#1344](https://github.com/kenn-io/roborev/pull/1344), fixed fork PR head
    selection and Windows configuration replacement, improved detached-HEAD
    hooks and subprocess errors, and updated dependencies.
- [Rod Boev](https://github.com/rodboev) added screen, session, and agent
    activity telemetry in [#1335](https://github.com/kenn-io/roborev/pull/1335),
    [#1336](https://github.com/kenn-io/roborev/pull/1336), and
    [#1337](https://github.com/kenn-io/roborev/pull/1337). Rod also improved
    Codex failure handling, recovered stuck jobs, and maintained CI and lint
    checks.
- [Rusty Shackleford](https://github.com/salmonumbrella) added fix planning in
    [#1293](https://github.com/kenn-io/roborev/pull/1293), goal reviews in
    [#1294](https://github.com/kenn-io/roborev/pull/1294), remote history in
    [#1307](https://github.com/kenn-io/roborev/pull/1307), and finding
    reassessment in [#1372](https://github.com/kenn-io/roborev/pull/1372). Rusty
    also fixed isolated reviews, daemon discovery, and ambiguous repository
    names.
- [sean0407](https://github.com/sean0407) excluded failed and canceled jobs from
    open-review filters in
    [#1365](https://github.com/kenn-io/roborev/pull/1365).
- [strawberry-little-bear](https://github.com/strawberry-little-bear) fixed
    reading back summaries containing roborev's own markers in
    [#1374](https://github.com/kenn-io/roborev/pull/1374).
- [subaru-ye](https://github.com/subaru-ye) added ZCode reminders in
    [#1368](https://github.com/kenn-io/roborev/pull/1368) and declared Go
    versions in review prompts in
    [#1332](https://github.com/kenn-io/roborev/pull/1332).
- [Wes McKinney](https://github.com/wesm) added compressed prompt storage and
    retention in [#1357](https://github.com/kenn-io/roborev/pull/1357) and
    numbered migrations in
    [#1359](https://github.com/kenn-io/roborev/pull/1359). Wes also improved
    queue and panel loading, review details, CI recovery and delivery, quota
    detection, and reproducible web assets.

[All changes since 0.71.0](https://github.com/kenn-io/roborev/compare/v0.71.0...v0.72.0).

## 0.71.0

<small>2026-10-03</small>

Diagnose setup problems with `roborev doctor`, route jobs against a daily spend
budget, and protect the daemon with a shared key. Before updating, check the
[0.71.0 upgrade steps](/docs/installation/#upgrading-to-0710) for the TUI
release-notes shortcut and the removed `roborev log --db` flag.

**New features**

- `roborev doctor` diagnoses setup problems and suggests fixes. It checks config
    files (including misspelled keys roborev ignores and `.roborev.toml` on the
    default branch), the daemon, agents, recent failed reviews and post-commit
    queueing failures, git hooks, and review guidelines for the current
    repository. It compares the agents your shell can run with the agents the
    daemon can run, so a daemon started with a different `PATH` is easy to spot.
    When security reviews are enabled and the repository has no review
    guidelines or threat model, doctor reports a failure. `--json` prints the
    report for scripts and agents. See
    [Diagnosing Setup](/docs/commands/#diagnosing-setup).
- Route daemon jobs to cheaper agents as recorded daily spend rises. Enable
    `[budget]` in the global config and set a daily limit and an estimated cost
    per job for each candidate agent. Routing is off by default. The limit is
    soft, so reviews keep running after spend reaches it. See
    [budget-aware agent routing](/docs/configuration/#budget-aware-agent-routing).
- Require a shared key for daemon API access with the global `auth_key` setting.
    Generate it with `openssl rand -hex 32`, add it to the global config, and
    restart the daemon. CLI commands, hooks, and the TUI send the key
    automatically. The web UI asks for it at login unless a separate browser
    token is configured. TCP connections still use plaintext HTTP. See
    [daemon authentication](/docs/configuration/#daemon-authentication).
- Set `isolate_reviews = true` globally or per repository to run commit and
    range reviews in temporary daemon-owned checkouts. You can then remove a
    linked worktree while its review is running. Agents see committed files
    only, and queued jobs and retries still need the registered repository path.
    See
    [isolated review checkouts](/docs/configuration/#isolated-review-checkouts).
- Set `synthesis_reasoning` on a review panel to choose the reasoning level for
    its synthesis step without changing `fix_reasoning`. This includes named
    panels used in CI. See
    [panel configuration](/docs/advanced/subagent-review-panels/#panels).

**Improvements**

- Navigate the TUI with `u`/`d` to page up/down, `g`/`G` to jump to the
    top/bottom, and `Ctrl-P`/`Ctrl-N` to move up/down. The release-notes
    shortcut moves from `u` to uppercase `U`. In the log view, `g` stops
    following output and `G` resumes it. See
    [TUI keyboard commands](/docs/integrations/tui/#keyboard-commands).
- Daemons that sync through PostgreSQL now share review-search vectors. A daemon
    imports vectors another machine already computed for the same review text
    instead of sending that text to its embedding provider again. There is no
    setting. See
    [shared vectors](/docs/search/#shared-vectors-across-synced-machines).
- CLI commands, including `roborev log` and `roborev legacy-reviews`, read and
    change the database only through the daemon. Commands start the local daemon
    when needed. An explicit `--server` selects a daemon you manage; if it is
    unavailable, the command returns an error instead of starting a local
    daemon. You no longer stop the daemon before converting or importing legacy
    reviews. See [Global Flags](/docs/commands/#global-flags).
- Anonymous telemetry now records opens of the web UI, the TUI, and CLI commands
    that work through the daemon. The daemon sends at most one `app_opened`
    event per surface (`web`, `tui`, or `cli`) per UTC day. Git hooks, agent
    hooks, MCP, and commands run by the bundled agent skills are not counted.
    Events also carry the install's age in hours when it is known.
    `ROBOREV_TELEMETRY_ENABLED=0` turns all telemetry off. See
    [Telemetry](/docs/configuration/#telemetry).

**Bug fixes**

- Codex structured reviews accept a valid final JSON answer when Codex writes a
    short note before it. These reviews no longer retry three times and fall
    back to the backup agent.
- Native Windows Codex reviews select the `elevated` sandbox when
    `ignore_review_user_config = true`. Codex no longer rejects every shell
    command as `blocked by policy`. An explicit `[agent.codex.config.windows]`
    setting takes precedence. See
    [Windows sandbox](/docs/configuration/#windows-sandbox).
- On Windows, paths through NTFS directory junctions work for ACP agent file
    access and snapshot validation. ACP writes through a junction that leads
    outside the repository are rejected, as is a junction used as `snapshot_dir`
    inside the repository.
- Semantic search works with embedding servers that reject a zero `dimensions`
    field when no dimensions are configured. An embedding configuration error,
    such as an unknown model, leaves reviews pending instead of skipping them.
    Reviews whose text is too long or refused by content policy are still
    skipped.
- CI health stays unhealthy until a failed review produces usable output and
    posts it. Queueing another attempt no longer reports recovery, failures
    survive restarts, and a skip label clears a failure only after the skipped
    status is published. See [CI health](/docs/advanced/streaming/#ci-health).
- CI health no longer stays unhealthy forever when a review target turns out to
    be an ordinary GitHub issue. Cleanup removes the stale review records after
    GitHub confirms the number is not a pull request.
- Reviews from linked worktrees show the repository name instead of the checkout
    folder name. Startup corrects existing names that match a checkout folder,
    including removed checkouts. Other custom names stay unchanged.

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Marius van Niekerk](https://github.com/mariusvniekerk) added `roborev doctor`
    in [#1274](https://github.com/kenn-io/roborev/pull/1274), shared search
    vectors in [#1285](https://github.com/kenn-io/roborev/pull/1285), and
    daemon-owned database access with repository names in
    [#1282](https://github.com/kenn-io/roborev/pull/1282), and fixed embedding
    error handling in [#1279](https://github.com/kenn-io/roborev/pull/1279).
- [Phillip Cloud](https://github.com/cpcloud) added panel `synthesis_reasoning`
    in [#1305](https://github.com/kenn-io/roborev/pull/1305).
- [Rod Boev](https://github.com/rodboev) added web, TUI, and CLI open reporting
    in [#1299](https://github.com/kenn-io/roborev/pull/1299),
    [#1300](https://github.com/kenn-io/roborev/pull/1300), and
    [#1302](https://github.com/kenn-io/roborev/pull/1302), tagged telemetry with
    install age in [#1283](https://github.com/kenn-io/roborev/pull/1283), and
    fixed Codex structured reviews in
    [#1287](https://github.com/kenn-io/roborev/pull/1287).
- [Rusty Shackleford](https://github.com/salmonumbrella) added budget routing in
    [#1289](https://github.com/kenn-io/roborev/pull/1289), daemon authentication
    in [#1290](https://github.com/kenn-io/roborev/pull/1290), and TUI navigation
    shortcuts in [#1288](https://github.com/kenn-io/roborev/pull/1288). The
    shared vector cache builds on their design in
    [#1236](https://github.com/kenn-io/roborev/pull/1236).
- [Steve Francia](https://github.com/spf13) fixed Windows directory junctions in
    [#1286](https://github.com/kenn-io/roborev/pull/1286).
- [Wes McKinney](https://github.com/wesm) added isolated review checkouts in
    [#1297](https://github.com/kenn-io/roborev/pull/1297), fixed the Windows
    Codex sandbox in [#1291](https://github.com/kenn-io/roborev/pull/1291), and
    improved CI health in [#1292](https://github.com/kenn-io/roborev/pull/1292)
    and [#1277](https://github.com/kenn-io/roborev/pull/1277).

## 0.70.0

<small>2026-09-30</small>

Compare review performance across agents and models, use light mode in the
browser, and search large review histories with less CPU use. Before updating,
check the [0.70.0 upgrade steps](/docs/installation/#upgrading-to-0700) for TUI
filters, search credentials, and Agent Hook reminders.

**New features**

- Compare web analytics by agent, model, project, or source with **Break down
    by**. Choose p50, p90, or p99 for latency, and hide or highlight individual
    chart series. See [Analytics](/docs/web-ui/#analytics).
- Use light mode in the web UI. It follows your system setting by default, and
    the header toggle remembers your preference. See
    [Browser UI](/docs/web-ui/).
- Set up roborev with your coding agent using the
    [agent-assisted setup guide](/docs/agent-setup/). The guide covers hooks,
    skills, and review guidelines, and tells the agent to ask before each
    change.

**Improvements**

- Open the TUI directly to the current repository and branch, including in
    linked worktrees. Press `Esc` to clear the filters. The settings are now
    `filter_repo` and `filter_branch` under `[tui]`; the old `auto_filter_repo`
    and `auto_filter_branch` keys no longer apply. Set either new key to `false`
    to disable that filter. See
    [TUI filtering](/docs/integrations/tui/#filtering).
- Agent Hook reminders now require project review guidance. Add
    `review_guidelines` in `.roborev.toml` on the default branch, or use
    `REVIEW.md` when that setting is unset. Global guidelines alone do not
    enable reminders. See
    [the guidance requirement](/docs/agent-hook/#review-guidelines-are-required).
- Configure semantic search, which finds reviews by meaning, with a key string,
    an environment variable, or a private key file. Under `[search.embeddings]`,
    replace `api_key_env = "NAME"` with `api_key = { env = "NAME" }`. Local
    servers can receive requests without authentication when no key is
    configured. Existing embeddings are kept. See
    [search credentials](/docs/search/#embedding-credentials).
- Search uses less CPU on large review histories. Review events update only
    affected reviews, and embedding backfill avoids repeated scans of unchanged
    history. See [search freshness](/docs/search/#freshness-and-backfill).
- Review instructions require evidence for findings, check dependency behavior
    against pinned versions, and match severity to plausible triggers. They also
    tell reviewers to respect prior developer responses unless a code change
    invalidates them.
- See more reviews at once in the web table. Each row shows the model beside the
    agent, and the commit cell includes the repository, branch, ref, and
    subject. See [Reviews Workspace](/docs/web-ui/#reviews-workspace).
- Read GitHub review comments with less repetition. Reviewers appear once in the
    footer, and each finding separates the problem from its suggested fix.
- Follow slow daemon starts without opening the logs yourself. Start and restart
    allow up to two minutes for readiness and report progress every 15 seconds,
    including the startup log path and latest message. See
    [daemon startup](/docs/configuration/#persistent-daemon).

**Bug fixes**

- Sort any column in the web review table without loading the entire history.
    Sorting applies to loaded rows; a note identifies when older jobs remain
    unloaded.
- Analytics charts show gaps when failure-rate or latency data is missing
    instead of plotting zero. The unfinished final period is faded or dashed.
- Reviews of fix commits receive instructions to suppress resolved findings and
    avoid asking users to undo fixes made for earlier feedback. Reviewers must
    still report problems that remain or were introduced by a fix.
- Reviews and keyword search continue when configured embedding credentials are
    missing. Status and health explain missing or rejected credentials.
- Deleted reviews no longer appear in search results or affect their scores.
    Reruns refresh the search index immediately.
- CI reviews find older pull requests in repositories with more than 100 open
    PRs. Wildcard discovery skips repositories that explicitly disable pull
    requests.
- CI reviews continue after a branch such as `feature` is replaced by nested
    branches such as `feature/login`. Retries honor skip labels, and cleanup
    retries unfinished work for closed or superseded reviews.
- CI polling and recovery failures mark application health as unhealthy while
    unaffected reviews continue. Recorded retry failures remain visible after
    restart until recovery or removal.
- Health checks respect each active review's configured deadline, including
    repository and panel overrides. Reviews allowed to run longer than 30
    minutes are no longer flagged as stuck at that point.
- `roborev list` and `roborev show` can display reviews whose stored prompts
    contain invalid UTF-8 text. Responses replace malformed bytes without
    changing the stored text.
- PostgreSQL sync accepts review text containing invalid UTF-8 or NUL bytes.
    Existing pending reviews retry automatically.
- `review --branch` uses the detected default branch when a PR-head or
    feature-branch upstream is missing locally. Explicit base settings still
    take precedence; missing trunk upstreams still produce an error. See
    [branch reviews](/docs/guides/reviewing-code/#feature-branches).
- Linked worktrees use their own branch's tracked hooks when `core.hooksPath`
    names a relative directory tracked in Git. See
    [hook maintenance](/docs/guides/repository-management/#git-hook-maintenance).
- Claude Code weekly-limit errors trigger quota handling. Reviews move to a
    configured backup instead of retrying the same agent during cooldown.

**Acknowledgements**

Thanks to everyone who contributed to this release:

- [Chris K Wensel](https://github.com/cwensel) reduced search CPU use and sped
    up comment lookups in [#1261](https://github.com/kenn-io/roborev/pull/1261)
    and [#1262](https://github.com/kenn-io/roborev/pull/1262).
- [Marius van Niekerk](https://github.com/mariusvniekerk) improved review
    instructions, setup, TUI filters, search configuration, GitHub comments,
    worktree hooks, and text handling. See
    [#1037](https://github.com/kenn-io/roborev/pull/1037),
    [#1246](https://github.com/kenn-io/roborev/pull/1246), and
    [#1267](https://github.com/kenn-io/roborev/pull/1267).
- [Oliver Mannion](https://github.com/tekumara) fixed branch reviews with
    missing upstream refs in
    [#1269](https://github.com/kenn-io/roborev/pull/1269).
- [Rod Boev](https://github.com/rodboev) fixed Claude Code weekly-limit handling
    in [#1252](https://github.com/kenn-io/roborev/pull/1252) and improved test
    isolation, parallel tests, and Windows lint coverage.
- [Rusty Shackleford](https://github.com/salmonumbrella) kept reviews running
    without search credentials in
    [#1264](https://github.com/kenn-io/roborev/pull/1264) and fixed PostgreSQL
    text sync in [#1234](https://github.com/kenn-io/roborev/pull/1234).
- [subaru-ye](https://github.com/subaru-ye) added instructions to suppress
    resolved findings in [#1271](https://github.com/kenn-io/roborev/pull/1271).
- [Wes McKinney](https://github.com/wesm) added the web UI improvements in
    [#1270](https://github.com/kenn-io/roborev/pull/1270), reduced search work
    in [#1276](https://github.com/kenn-io/roborev/pull/1276), and improved CI
    recovery, health checks, and daemon startup diagnostics.

## 0.69.0

<small>2026-09-24</small>

**New features**

- `roborev list` shows each review's verdict in a `Verdict` column: `P` for
    pass, `F` for fail, and `-` when no verdict is recorded. See
    [Viewing Reviews](/docs/commands/#viewing-reviews).
- The browser reviews table has a Closed column that shows whether each review
    is open or closed, with `--` when no closed state is available. See
    [Reviews Workspace](/docs/web-ui/#reviews-workspace).

**Bug fixes**

- The review, design-review, lookahead-review, and refine skills accept valid
    Git refs instead of stopping with `fatal: Needed a single revision`. The fix
    covers the branch variants and the Claude, Codex, Droid, and Grok skills.
- Claude Code reviews and design classification work through
    Anthropic-compatible proxies configured with `model@base_url` that omit
    optional tool-call metadata.
- Grok reviews no longer fail on machines where Grok's default sandbox cannot
    start, such as with OrbStack. roborev retries once with Grok's `workspace`
    sandbox, and `[agent.grok] sandbox` lets you choose the profile. See
    [Grok sandbox profile](/docs/agents/#sandbox-profile).
- The daemon keeps processing jobs after an interrupted SQLite transaction
    instead of stalling until restart. This also prevents related
    `roborev status` hangs and post-commit enqueue timeouts.

Thanks to [Rod Boev](https://github.com/rodboev) for list verdicts in
[#1228](https://github.com/kenn-io/roborev/pull/1228) and the browser Closed
column in [#1227](https://github.com/kenn-io/roborev/pull/1227), and to
[Shun Kakinoki](https://github.com/shunkakinoki) for the SQLite transaction fix
in [#1237](https://github.com/kenn-io/roborev/pull/1237). Thanks to
[Marius van Niekerk](https://github.com/mariusvniekerk) for the Grok sandbox fix
in [#1231](https://github.com/kenn-io/roborev/pull/1231), the proxy
compatibility fix in [#1239](https://github.com/kenn-io/roborev/pull/1239), and
the skill ref fix in [#1240](https://github.com/kenn-io/roborev/pull/1240).

## 0.68.2

<small>2026-09-22</small>

Migration runs automatically when you start this version. You can upgrade
directly from 0.67.0 or 0.68.0 to 0.68.2 without installing intermediate
versions. If the 0.68.1 migration already completed, there are no reviews left
to migrate. No manual conversion is required to use historical reviews.

**Bug fixes**

- Historical review migration now processes 100 reviews per batch, reducing
    startup memory use when upgrading from 0.68.0. Completed review updates
    survive an interrupted upgrade, and startup logs show migration progress.
    This fixes the migration memory problem in 0.68.1 while preserving review
    content, IDs, and open/closed state. See
    [migration troubleshooting](/docs/guides/troubleshooting/#high-memory-use-during-historical-review-migration).
- An index speeds up archived panel-source lookup during migration. SQLite job
    table copying also uses batches; the table replacement remains atomic.

To optionally convert remaining legacy text into structured findings, follow the
[canonical agent migration guide](https://github.com/kenn-io/roborev/pull/1219#agent-migration-guide).

Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
migration batching fix in [#1224](https://github.com/kenn-io/roborev/pull/1224).

## 0.68.1

<small>2026-09-22</small>

This release restores review history affected by the 0.68.0 JSON migration. For
records that still need conversion, follow the
[canonical agent migration guide](https://github.com/kenn-io/roborev/pull/1219#agent-migration-guide).
Start with
[troubleshooting missing or unstructured reviews](/docs/guides/troubleshooting/#missing-or-unstructured-reviews-after-upgrade).

**New features**

- Search completed review history by keyword, repository, branch, time, verdict,
    and open/closed state with `roborev search`. Optional semantic and hybrid
    search use an OpenAI-compatible embedding provider; lexical search works
    without one. See [Review History Search](/docs/search/).

**Improvements**

- Historical reviews return automatically on upgrade, including reviews archived
    by 0.68.0. Recognized Markdown becomes structured findings; other text stays
    readable as a labeled legacy JSON document with its recorded verdict and
    open/closed state. No AI calls are needed. Agents can optionally convert the
    remaining text through the existing `legacy-reviews export/import` workflow
    or the new local `POST /api/review/migrate` endpoint. Imports reject invalid
    documents and never replace an already structured review. See
    [legacy migration](guides/reviewing-code.md#review-storage-and-legacy-migration)
    and the
    [agent conversion procedure](https://github.com/kenn-io/roborev/pull/1219#agent-migration-guide).

- `roborev export reviews` reports whether each review is closed. Every
    top-level review has a `closed` boolean and an `updated_at` timestamp, and
    review export documents now use `schema_version: 2`. The new
    `--updated-since` flag returns reviews that changed after a given time, so
    consumers can pick up reviews closed or reopened after they were first
    exported. See [Exporting Reviews](/docs/commands/#exporting-reviews).

- `roborev export reviews` exports each review as data. In the `content`
    profile, every review and subagent has a `document` field with the stored
    JSON review document: the summary, verdict, and findings. `document` is the
    canonical form, and `content` is still the Markdown rendering of it. Other
    Go modules can import `go.kenn.io/roborev/pkg/structuredreview` to decode
    and render a document. See
    [Exporting Reviews](/docs/commands/#exporting-reviews).

- Filter recorded analyses by type and file with `roborev list --analysis-type`
    and `--file`. See [Viewing Reviews](/docs/commands/#viewing-reviews).

**Bug fixes**

- Legacy review text remains available in search and comments instead of
    appearing empty or as "No issues found." Exports include legacy reviews with
    an unknown verdict, and generated Go clients preserve the required JSON null
    value when serializing those documents.
- SQLite job IDs are no longer reused after deletion. Removing a repository with
    its jobs also removes their archived reviews.
- Agent Hook continuation reminders retain the original review IDs, including
    across daemon restarts. Newly queued reviews do not expand an active fix
    session. Bundled skills explain how to update the selected binary, daemon,
    hook registration, and installed skills. See
    [Agent Hook](/docs/agent-hook/).

**Acknowledgements**

- Thanks to [salmonumbrella](https://github.com/salmonumbrella) for review
    history search, [Rod Boev](https://github.com/rodboev) for analysis metadata
    and filters, and [Wes McKinney](https://github.com/wesm) for release checks
    and documentation improvements.

## 0.68.0

<small>2026-09-20</small>

Before updating, check the
[0.68.0 upgrade instructions](/docs/installation/#upgrading-to-0680).

**New features**

- Define custom review types in `.roborev.toml` or global configuration, with
    reusable templates, included files, and agent, model, or reasoning settings.
    Custom types support Codex, Claude Code, Pi, and Grok. See
    [Custom Review Types](/docs/advanced/custom-review-types/).
- Connect coding agents through the optional Model Context Protocol server with
    `roborev mcp serve` or the daemon's HTTP endpoint. MCP tools read reviews
    and record comments, closures, snoozes, and completed hook fix sessions.
    Review creation stays on the CLI. See [MCP Server](/docs/integrations/mcp/).
- Configure MCP with `roborev mcp install`, or select it for skills and Agent
    Hooks with `--mcp`. Installation supports Claude Code, Codex, Factory Droid,
    Grok Build, Copilot, Cursor, Gemini, Hermes, and Qwen. CLI mode remains the
    default. See
    [MCP installation](/docs/integrations/mcp/#install-for-coding-agents).
- Trial a reviewer without affecting the result by setting `non_voting = true`
    on a panel member. Panels combine multiple reviewers into one review.
    Non-voting reviews remain available to read, but do not affect or delay the
    combined verdict, PR comment, or CI status. See
    [Subagent Review Panels](/docs/advanced/subagent-review-panels/#subagents).
- Choose review models and reasoning effort per project from global
    configuration, matched by Git remote. Separate settings control the combined
    panel review, and optional overrides replace settings pinned to panel
    members. See
    [Project Defaults by Git Remote](/docs/configuration/#project-defaults-by-git-remote).
- Skip automatic post-commit reviews for branch families with
    `excluded_branch_patterns` in `.roborev.toml`, such as `worktree-agent-*`.
    See [Excluded Branches](/docs/configuration/#excluded-branches).
- Rerun a completed or failed ordinary job with another agent by pressing `R` in
    the terminal interface. The rerun uses that agent's defaults and replaces
    the previous review. Lowercase `r` keeps the existing rerun behavior. See
    [Terminal queue](/docs/integrations/tui/#queue-view).
- See reviewed and excluded file counts for committed and range reviews in
    `roborev show`, terminal review details, and the review API. See
    [Viewing Reviews](/docs/commands/#viewing-reviews).
- Read recent release notes before updating. Press `u` in the terminal interface
    or open them from the web application header.
- List jobs across every branch in the current repository with
    `roborev list --all-branches`.
- Copy review Markdown with the new copy button in the web review view. See
    [Browser review workspace](/docs/web-ui/#reviews-workspace).

**Improvements**

- Reviews retain findings below `review_min_severity` or `--min-severity`. The
    threshold determines pass or fail without removing lower-severity findings
    from the stored review. Passing reviews do not trigger fixes. They close
    automatically when `auto_close_passing_reviews` is enabled. GitHub comments
    show only findings at or above the threshold. See
    [Severity Filtering](/docs/guides/reviewing-code/#severity-filtering).
- Codex, Claude Code, Pi, and Grok return structured findings for all review
    types. Combined panel reviews identify which reviewers reported each
    finding. Pi reviews now require the `pi-json-schema` extension. See
    [Pi Structured Output](/docs/agents/#pi-structured-output).
- Review history stores and syncs validated JSON, with Markdown generated for
    display and export. During upgrade, reviews that cannot be converted
    faithfully move to an archive and disappear from normal review views. Use
    `roborev legacy-reviews export` and `import` to convert and restore them.
    See
    [Legacy review migration](/docs/guides/reviewing-code/#review-storage-and-legacy-migration).
- Compare reviews directly in the queue. Both interfaces show review types,
    while the terminal queue also shows recorded reasoning effort and finding
    severity counts.
- Large reviews retain complete prompts, findings, discussion, and diagnostics
    without the former fixed cutoffs. Prompts above the inline budget move to a
    file the reviewer reads. Model context limits, configured policies, and
    provider comment limits still apply. See
    [Large Diffs](/docs/guides/reviewing-code/#large-diffs).
- Follow-up branch reviews receive earlier reviews and responses as optional
    context when the branch keeps the same base.
- CI queues load faster with large review histories, and upgrades from before
    0.67.0 avoid repeated history scans during daemon startup. The web
    application also begins loading reviews sooner.
- CLI JSON and MCP job listings and review results include `web_url` when the
    daemon has an active browser listener. See
    [Review links](/docs/integrations/mcp/#review-links).
- Codex and Droid review sessions carry a `roborev` label in their session
    metadata or logs. Older Codex versions keep their existing invocation.
- AgentsView usage lookup prefers archived usage, including subagents, without
    synchronizing source transcripts when supported. Older versions retain token
    reporting through fallback commands.
- CI review processes no longer inherit publishing credentials or Git credential
    helpers. Regenerate existing CI configurations to adopt the changes. Copilot
    requires a separate `COPILOT_GITHUB_TOKEN` with Copilot Requests permission.
    See
    [Generated CI workflows](/docs/integrations/github/#how-the-generated-workflow-works).
- Obsolete Agent Hook registrations now require manual removal before
    reinstalling. If an outdated hook reports an error, remove its command from
    the agent configuration and run `roborev agent-hook install`. See
    [Agent Hook runtime](/docs/agent-hook/#runtime-model).
- Roborev no longer provides Nix flake packaging.
- Fix agents check Git history when asked to restore or revert behavior,
    preserving established names and migration definitions when compatible with
    current requirements. See
    [Responding to Reviews](/docs/guides/responding-to-reviews/).

**Bug fixes**

- Reviews that report an unreadable diff no longer count as reviews that found
    problems. They fail over to a configured backup or finish with a
    `no-verdict` error. Panels with no usable reviewer output finish as errors
    without posting PR comments.
- CI reviewers and combined panel reviews use their configured backup agent and
    model when the primary reaches a quota, session limit, or cooldown.
- Git hook repair reads registered repositories without running migrations, so
    it can proceed while the daemon holds a database write lock.
- GitHub Enterprise Server authentication uses the configured Enterprise API for
    GitHub App token exchange and repository operations. Set `ci.github_api_url`
    to `https://HOST/api/v3` and restart the daemon.
- Automatic Git hook maintenance leaves working-tree and external hooks
    unchanged, including hooks reached through symlinks. Update these hooks
    explicitly with `roborev init`, `roborev install-hook`, or
    `roborev install-hook repair`. See
    [Git hook maintenance](/docs/guides/repository-management/#git-hook-maintenance).
- Agent Hook fix reminders assign one active fix session per worktree,
    preventing concurrent reminders from directing multiple sessions to edit it.
    Reminders also warn when the active fix skill is missing or outdated.
- `roborev refine` initializes private HTTPS submodules with your configured Git
    credentials.
- Claude Code hooks preserve Windows paths when Git Bash launches
    Scoop-installed roborev binaries.
- Non-agentic Pi reviews use read-only tools, plus the structured-output tool
    when needed. Agentic jobs and runs with `allow_unsafe_agents = true` retain
    Pi's default tools.
- Antigravity review tools use the exact review worktree as their workspace.
- Bundled Codex skills follow `AGENTS.md`. Branch-review skills fetch missing
    remote branches before retrying validation.
- Live logs show Agent Client Protocol tool calls and streamed plain text before
    a newline arrives. Empty logs display "Waiting for output...".
- Automatic colors use Windows Terminal's reported background when available.
    Explicit light and dark modes remain available if detection fails.
- Diffs containing invalid UTF-8 no longer prevent agents from reading review
    prompts. Repository files remain unchanged.
- Failed reviews in the web application show the recorded failure reason instead
    of a generic empty-output message.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for custom
    review types, MCP workflows, non-voting panel members, structured review
    storage, severity handling, CI fixes, and Agent Hook improvements.
- Thanks to [Rod Boev](https://github.com/rodboev) for alternate-agent reruns,
    file coverage, queue details, branch exclusion patterns, prior branch-review
    context, private submodule initialization, and more reliable tests.
- Thanks to [Wes McKinney](https://github.com/wesm) for project-specific model
    and reasoning settings, faster CI queues and upgrades, Git hook maintenance
    fixes, browser error messages, and the rebuilt documentation site.
- Thanks to [Shun Kakinoki](https://github.com/shunkakinoki) for archived
    AgentsView usage lookup and Antigravity worktree selection.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for streaming
    running-job output into the terminal log view.
- Thanks to [Novica Nakov](https://github.com/novica) for automatic Windows
    Terminal background detection.
- Thanks to [skundalkar](https://github.com/skundalkar) for preserving
    historical names and migration definitions in restoration fixes.
- Thanks to [subaru-ye](https://github.com/subaru-ye) for keeping automatic hook
    maintenance from changing working-tree and external hooks.

[Full release changes](https://github.com/kenn-io/roborev/compare/v0.67.0...v0.68.0).

______________________________________________________________________

## 0.67.0

<small>2026-08-26</small>

**New features**

- Teams can now compare two review configurations without repeatedly sorting
    branches into test groups. Each source branch stays in the same default or
    experimental group across daemon-backed and CI poller reviews. Explicit
    request settings still win, and `roborev config validate` checks an
    experiment without starting a review. See
    [Review Configuration Experiments](/docs/configuration/#review-configuration-experiments).
- Maintainers can skip automated reviews for pull requests that do not need one,
    such as drafts or generated updates. Add their labels to `[ci].skip_labels`;
    removing a label makes the current commit eligible again. GitHub App
    installations report the decision as a `skipped` check, while personal
    authentication skips the review without creating a check. See
    [GitHub Integration](/docs/integrations/github/#setup-with-github-app-recommended).
- Repositories with many small commits can now get one useful review instead of
    a stream of repetitive ones. Set `post_commit_batch_size` to review several
    commits together. Roborev tracks pending batches per branch across linked
    worktrees and tries to review any partial batch before a push. See
    [Post-Commit Reviews](/docs/automation/post-commit-reviews/#batch-small-commits).

**Improvements**

- Agent Hook fix reminders no longer turn into an open-ended cleanup of every
    review. The task you asked the agent to do remains the scope boundary. Each
    reminder names the exact reviews to handle and uses only the bundled
    `roborev-fix` skill; it does not search for unrelated work. Custom
    instructions still replace the default behavior completely.
- Fix agents now check each finding against the current code before changing
    anything. They close invalid findings with an explanation and leave valid
    but unrelated work open for you to decide, reducing speculative edits and
    surprise scope growth.
- Installing Agent Hook now also installs or refreshes the skills it needs for
    Claude Code, Codex, Factory Droid, and Grok Build. One command keeps the
    hook and its agent workflow in sync.

**Bug fixes**

- Large Antigravity reviews no longer fail when the prompt exceeds the operating
    system's command-line limit. Non-agentic reviews can also run the workspace
    inspection commands they need.
- You can select and copy text with the mouse from the split-screen TUI review
    pane again. Queue clicks and scrolling continue to work as before. See
    [Split-Screen Review](/docs/integrations/tui/#split-screen-review).
- Agent Hook no longer repeats the same fix reminder throughout an agent
    session. It remembers which reviews it already delivered while still
    surfacing genuinely new review work.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for review
    configuration experiments, label-based CI review skips, and the Agent Hook
    reminder changes.
- Thanks to [Wes McKinney](https://github.com/wesm) for automatic post-commit
    review batching and restored TUI text selection.
- Thanks to [Shun Kakinoki](https://github.com/shunkakinoki) for reliable large
    Antigravity prompts and workspace inspection.

______________________________________________________________________

## 0.66.0

<small>2026-08-22</small>

**New features**

- Teams can now put the browser application behind an existing private-network
    login proxy instead of giving each user a Roborev token. Set
    `web.auth_mode = "proxy"`; the daemon validates the forwarded request before
    creating a restricted remote session. Local and token authentication still
    work as before. See
    [Proxy Authentication](/docs/web-ui/#proxy-authentication).
- The browser application can now live at a path such as `/roborev` on a shared
    domain. Set `web.base_path`, and Roborev applies it consistently to pages,
    assets, deep links, API calls, live events, and session cookies. This solves
    routing under a path prefix; it does not isolate Roborev from other apps on
    the same origin. See
    [Private Network Access](/docs/web-ui/#private-network-access).
- You can now give every fix agent the same standing instructions about which
    review suggestions to verify, apply, or intentionally reject. Set
    `fix_guidelines` in `~/.roborev/config.toml` to cover Agent Hook and
    foreground `roborev fix` sessions. Leaving it empty preserves the previous
    behavior. See [Fix Guidelines](/docs/configuration/#fix-guidelines).
- Agent Hook now shares the regular Roborev daemon, so there is only one
    background service to start, inspect, and reset. Existing counters are
    preserved. Before upgrading from a release that still runs the old helper
    daemon, stop it with that release's `roborev agent-hook daemon stop`
    command. See [Runtime Model](/docs/agent-hook/#runtime-model).

**Improvements**

- Updating Roborev no longer means blindly interrupting active review work.
    `roborev update` lets you wait, requeue interrupted attempts, or abort. New
    jobs stay queued until the replacement daemon is ready and running the new
    version. See [Update](/docs/commands/#update).
- Recent reviews are less likely to remain permanently unpriced when usage data
    arrives late. The daemon retries new misses and revisits eligible jobs from
    the previous week, even across restarts. Use `roborev backfill-tokens` for
    older history. See
    [Cost Usage Endpoint](/docs/configuration/#cost-usage-endpoint).
- Browser startup failures now tell you whether the UI was disabled in
    configuration or left out of the build. The same explanation appears in
    status, restart, UI, and version commands. Release checks also verify that
    published archives contain the production web application. See
    [Open the Application](/docs/web-ui/#open-the-application).
- Security reviews now spend less attention on known low-value warning classes.
    They compare changed code with the repository's established secure pattern
    and favor a smaller set of findings that developers can act on.
- Building Roborev from source now requires Go 1.27 across development, CI,
    release, screenshot, Nix, and CodeQL workflows. Published binaries remain
    self-contained. See
    [Build from Source](/docs/installation/#build-from-source).
- Source builds now use refreshed Go dependencies, including `grpc-go` 1.82.1,
    which is outside the range affected by `GHSA-hrxh-6v49-42gf`.

**Bug fixes**

- Pull and merge requests no longer receive misleading comments when a
    daemon-free CI agent fails to start or produces no review. Those errors stay
    in the CI job where operators can diagnose them.
- Failed agent jobs now finish promptly instead of hanging when a child process
    keeps an output stream open. Successful jobs still retain their complete
    output.
- Grok reasoning now appears as readable blocks instead of a separate terminal
    row for every streamed fragment.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for trusted-proxy browser
    authentication, browser base paths, coordinated self-updates, delayed price
    recovery, safe zero-output CI handling, and the `grpc-go` security upgrade.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for global autofix
    guidelines, promptly failing jobs after agent-process errors, and correctly
    assembled Grok reasoning output.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for moving
    Agent Hook onto the regular daemon, calibrating security reviews, and the Go
    1.27 migration.
- Thanks to [Nico Albers](https://github.com/nicoa) for actionable browser UI
    availability diagnostics and published release-asset verification.

______________________________________________________________________

## 0.65.0

<small>2026-08-16</small>

**New features**

- You can now manage reviews in a full browser workspace. Run
    `roborev ui [job-id]` to browse and filter jobs, inspect panels, read
    rendered reviews, comment, open logs and prompts, and act on jobs. The
    analytics view shows volume, outcomes, failures, latency, agent attempts,
    estimated cost, and pricing coverage. Local access starts automatically;
    remote HTTPS deployments use a browser session without exposing the private
    CLI listener. See [Browser UI](/docs/web-ui/).
- Wide terminals now show the review queue and the selected review side by side,
    so you can triage without repeatedly opening and closing detail views. The
    layout activates at 140 columns by 36 rows, updates while jobs run, and can
    be toggled with `L`. Smaller terminals keep the existing stacked view. See
    [Split-Screen Review](/docs/integrations/tui/#split-screen-review).
- You can now ask supported agents for an exact reasoning effort: `low`,
    `medium`, `high`, `xhigh`, or `max`. Roborev forwards the value unchanged,
    while the existing `fast`, `standard`, `thorough`, and `maximum` presets
    remain compatible. See
    [Reasoning Levels](/docs/configuration/#reasoning-levels).
- Pi users can now supply global launch arguments through
    `[agent.pi] launch_args`. This makes extension-provided model services
    available to isolated classifier jobs without weakening Roborev's agent
    discovery isolation. See
    [Pi Classifier Options](/docs/configuration/#pi-classifier-options).
- Teams can now export the cost of each CI attempt, including retries that a
    final panel summary cannot show. `roborev export ci-costs` supports stable
    cursors, refresh windows, correct missing-versus-zero prices, and backfill
    for older data so accounting pipelines can update incrementally. See
    [Exporting CI Costs](/docs/commands/#exporting-ci-costs).

**Improvements**

- Daemon commands now tell you exactly where to open the browser application.
    Start, restart, and the new canonical `roborev daemon status` command print
    its URL or explain that it is unavailable. `roborev status` remains an
    equivalent shortcut, and JSON status now includes `web_url`.
- Active Agent Hook snoozes are now visible instead of silently suppressing
    reminders. `roborev status` shows the affected repository, worktree, branch,
    and expiry; an exactly filtered TUI view shows a matching badge. See
    [Snoozing Reminders](/docs/agent-hook/#snoozing-reminders).
- Restarting the daemon no longer cuts off active reviews after a fixed timeout.
    Roborev stops taking new work, waits for reviews, hooks, and final sync to
    finish, and tells you what it is waiting for.
- Branch reviews launched from a linked worktree now review that worktree, even
    when shared or stale Git configuration points at a sibling checkout. See
    [Git Worktrees](/docs/guides/repository-management/#git-worktrees).
- Agent Hook now uses one consistent workflow across Claude Code, Codex, Copilot
    CLI, Cursor, Factory Droid, Gemini CLI, Hermes, and Qwen, while preserving
    Roborev's Grok integration. Existing Codex, Claude, and Droid registrations
    upgrade in place. See [Agent Hook](/docs/agent-hook/).
- Homebrew updates now come directly from official Roborev releases. The tap
    owns its formula updates, removing a duplicate publishing path and its
    cross-repository credential. See
    [Homebrew installation](/docs/installation/#homebrew-macos).
- Building Roborev from source now requires Go 1.26.6. Go, JavaScript,
    documentation, and GitHub Actions dependencies were also refreshed,
    including fixes for known Go toolchain and `go-git` vulnerabilities.

**Bug fixes**

- Browser views no longer jump back to stale job state when a list refresh
    overlaps a live update. Cancellations and comments also appear in other open
    browser sessions without a manual refresh.
- Remote browser users can now cancel ordinary non-agentic reviews without
    gaining permission to rerun jobs. Logging out or letting the session expire
    also closes its live event streams.
- A failed rerun no longer displays output from an older attempt. Roborev shows
    saved output only when it belongs to the current attempt.
- Sandboxed clients no longer start a competing daemon just because they cannot
    access the usual loopback address or socket. Roborev preserves the
    permission error and can use the daemon's private Unix-socket fallback. See
    [Daemon & Hooks](/docs/commands/#daemon-hooks).
- New agent sessions now briefly retry delayed usage indexing before falling
    back to job-log token counts. This reduces missing cost estimates without
    making reviews wait indefinitely. See
    [Token Usage](/docs/commands/#token-usage).
- The Codex `maximum` preset now reaches the actual `max` tier for explicit
    GPT-5.6 `sol`, `terra`, and `luna` models. Older, default, and unknown
    models keep the compatible `xhigh` mapping, and an explicit `xhigh` remains
    distinct.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the native browser
    application, job-level CI cost export, linked-worktree review fix,
    usage-indexing retry, and release updates.
- Thanks to [Graham Wheeler](https://github.com/gramster) for the TUI
    split-screen review workspace.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for exact
    reasoning-effort tiers across supported agents.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for unified
    Agent Hook profiles, sandbox-safe daemon discovery, visible snooze status,
    graceful daemon restarts, Pi launch arguments, and the Go 1.26.6 security
    upgrade.

______________________________________________________________________

## 0.64.0

<small>2026-08-06</small>

**New features**

- GitLab users can now run Roborev directly in GitLab CI. `roborev ci review`
    finds the merge request's change range and creates or updates its review
    note. It supports GitLab.com, self-managed hosts, and explicit project,
    host, and merge request selection. See
    [GitLab Integration](/docs/integrations/gitlab/).
- Reviews and fix workflows can now use [Grok Build](https://x.ai/cli) as a
    first-class agent. Select `--agent grok` or `grok-build` for streamed
    reviews, resumed sessions, structured classification, agentic jobs, bundled
    skills, and Agent Hook. Reviews remain read-only; agentic work still
    requires the unsafe-agent opt-in. See
    [Grok Build](/docs/agents/#grok-build).
- You can now configure several named Agent Client Protocol (ACP) agents at
    once, each with its own command, model, backup, CI work, and synthesis
    settings. Repository configuration replaces only the global agent with the
    same name. Move existing `[acp]` plus `name = "foo"` configuration to
    `[acp.foo]`; this is a breaking configuration change. The guide includes a
    complete Goose setup using ChatGPT Codex subscription authentication. See
    [Agent Client Protocol (ACP)](/docs/advanced/acp/).
- You can temporarily silence Agent Hook reminders without stopping reviews.
    `roborev snooze` affects only the current repository, linked worktree, and
    branch. The bundled Claude Code, Codex, and Factory Droid skills offer the
    same control. See
    [Snoozing Reminders](/docs/agent-hook/#snoozing-reminders).
- Bundled skills can now be installed where your agent actually looks for them,
    even when Roborev does not know that location. Use
    `roborev skills install --path <directory>` for agents such as Pi. See
    [Agent Skills](/docs/guides/agent-skills/).
- PostgreSQL sync credentials no longer have to appear directly in Roborev's
    configuration. A `${file:/absolute/path}` reference in `postgres_url` reads
    the password from a file, including when the daemon does not inherit your
    shell environment. See
    [Credential Expansion](/docs/advanced/postgres-sync/#credential-expansion).

**Improvements**

- Coding agents now return to the task they were doing after Agent Hook asks
    them to address findings. Multi-step work can continue from its existing
    specification, approval, or implementation checkpoint.
- Repositories can now keep review instructions in a root-level `REVIEW.md`
    instead of repeating them in configuration. Explicit `review_guidelines`
    still take precedence. Commit and range reviews read `REVIEW.md` from the
    default branch so a change cannot rewrite the policy used to review itself.
    See [Review Guidelines](/docs/configuration/#review-guidelines).
- `roborev check-agents` now tests the same configured wrapper or binary that
    review jobs will use, making a successful check meaningful for custom agent
    commands.
- Several post-commit hooks firing at once no longer queue duplicate automatic
    reviews of the same target. Explicit review commands still always create
    fresh work. See
    [Post-Commit Reviews](/docs/automation/post-commit-reviews/).
- CI panels that explicitly conclude there are no problems now report a passing
    verdict. Structured findings with failing severity still take precedence.
- Large job lists now use much less response data and temporary memory because
    completed prompts and review text are loaded only when callers need them.
    The TUI can still access prompts for active jobs.
- Reviewers now ask for tests that exercise behavior and failure boundaries, not
    tests that merely search source files or repeat implementation constants.

**Bug fixes**

- New reviews now retry briefly when usage indexing is a little late, reducing
    jobs that permanently show tokens but no cost.
- Commit ranges now look like ranges in CLI output: two shortened references
    separated by `..`, rather than one misleading truncated value.
- You can inspect a queued or running job's stored prompt with
    `roborev show --prompt <job_id>` instead of waiting for it to finish.
- Detached-HEAD reviews now show `(detached @ <shortsha>)` in the TUI instead of
    an unexplained blank Branch column.
- Cost backfill and displays now work with agentsview v0.39.0's
    `cost.microdollars` data while remaining compatible with the older
    `cost_usd` field.
- An empty Antigravity run now triggers retry or backup-agent handling instead
    of appearing as a successful review with no useful content. See
    [Gemini: Antigravity vs Legacy CLI](/docs/agents/#gemini-antigravity-vs-legacy-cli).

**Acknowledgements**

- Thanks to [Nico Albers](https://github.com/nicoa) for GitLab merge request
    support in `roborev ci review`.
- Thanks to [Enzo Tironi](https://github.com/EnzoTironi) for first-class Grok
    Build support.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for named
    ACP agents and Goose, workspace-scoped snoozing, custom skill paths,
    config-aware agent checks, post-commit deduplication, and slimmer job
    listings.
- Thanks to [TechnoPhobe01](https://github.com/Technophobe01) for file-backed
    PostgreSQL password references.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for Stop-hook task
    continuation and stronger test-recommendation guidance.
- Thanks to [Sam Odio](https://github.com/srosro) for the repository-root
    `REVIEW.md` fallback.
- Thanks to [Wes McKinney](https://github.com/wesm) for recognizing passing CI
    synthesis summaries.
- Thanks to [Nat Torkington](https://github.com/njt) for accurate commit-range
    display.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for queued-job prompt
    access, detached-HEAD TUI labels, and agentsview cost compatibility.
- Thanks to [Graham Taylor](https://github.com/gwtaylor) for failing empty
    Antigravity reviews so retries and backup agents can run.

______________________________________________________________________

## 0.63.0

<small>2026-07-16</small>

**New features**

- Teams can now reduce review noise during a recurring part of the day without
    turning CI reviews off completely. Configure `[ci.quiet_hours]` with a start
    time, end time, timezone, and per-pull-request `throttle_interval`. This
    extra limit applies by default even to authors who bypass the normal CI
    throttle. See [Quiet Hours](/docs/integrations/github/#quiet-hours).
- Selected authors can bypass only the quiet-hours limit through
    `[ci.quiet_hours].bypass_users`. Add an author to
    `[ci].throttle_bypass_users` as well if they should bypass both limits. See
    [Quiet Hours Options](/docs/integrations/github/#quiet-hours-options).
- Automation can now tell whether `roborev run` launched work or skipped it
    without parsing terminal prose. Add `--json` to receive a stable receipt
    with the job identifiers, Git reference, and status, or a structured reason
    for a policy skip. See
    [Custom Tasks & Agentic Mode](/docs/advanced/custom-tasks/).

**Improvements**

- Pasting a log, transcript, quotation, or old finding that mentions a Roborev
    skill no longer starts that workflow by accident. The bundled `roborev-fix`
    skills act only on a current request or a direct Agent Hook instruction. See
    [Agent Skills](/docs/guides/agent-skills/#usage).

**Bug fixes**

- Reviews from tooling-managed detached-HEAD worktrees now regain their branch
    context when exactly one local branch contains the target commit. TUI
    grouping, fix and refine discovery, and hook matching work as they do in a
    normal checkout. Ambiguous commits remain branchless, and inferred branches
    still honor `excluded_branches`. See
    [Detached HEAD Worktrees](/docs/guides/repository-management/#detached-head-worktrees).

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for CI quiet-hours
    throttling and bypass controls, machine-readable task launch receipts, safer
    `roborev-fix` trigger boundaries, and detached-HEAD branch inference.

______________________________________________________________________

## 0.62.1

<small>2026-07-13</small>

**New features**

- Teams can now export reliable CI panel history for reporting and analysis.
    Roborev saves the final outcome, retry timing, and synthesis agent and model
    when a panel finishes. `roborev export ci-metrics` includes member and
    synthesis timing, resumable cursors, database-reset detection, and optional
    backfill for older pre-panel history. See
    [Exporting CI Metrics](/docs/commands/#exporting-ci-metrics).
- Scripts can now read the installed tool name and build version without parsing
    human output. Use `roborev version --json` for a stable machine-readable
    response. See
    [Version JSON Contract](/docs/commands/#version-json-contract).

**Improvements**

- Long agent commands are now readable in the TUI Prompt view because they wrap
    by default. The Log view stays compact. Press `i` in either view to change
    that view independently. See
    [Prompt View](/docs/integrations/tui/#prompt-view).
- Agent Hook can still start the Codex `roborev-fix` loop it explicitly asks
    for, while every other bundled Codex skill requires a user's direct
    invocation. See [Agent Skills](/docs/guides/agent-skills/#usage).
- Nix users get the same supported outputs with one fewer transitive flake
    input; Roborev no longer depends on `flake-utils`.

**Bug fixes**

- An ACP backup agent no longer fails because it inherited a model meant for a
    different agent. Roborev ignores the mismatched model and keeps the ACP
    agent's own `[acp].model`. See
    [Backup Agents](/docs/configuration/#backup-agents).

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for persistent CI panel
    metrics and export, wrapped TUI prompt commands, and Codex Agent Hook skill
    invocation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    stable JSON version contract.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for ACP backup-model
    pairing safeguards and expanded Gemini ACP documentation.
- Thanks to [Luis Quiñones](https://github.com/luisnquin) for simplifying the
    Nix flake dependencies.

______________________________________________________________________

## 0.62.0

<small>2026-07-11</small>

**New features**

- You can now stop one queued or running job from the command line with
    `roborev cancel <job_id>`. Jobs that already finished cannot be canceled.
    See [Canceling a Job](/docs/commands/#canceling-a-job).

**Improvements**

- Codex and Claude Code no longer start bundled Roborev workflows merely because
    a request resembles one. You must select the skill directly through the
    agent's supported skill, command, or menu interface; ordinary review and fix
    requests stay in the agent's native workflow. See
    [Agent Skills](/docs/guides/agent-skills/#usage).
- Custom Claude Code and Codex configuration directories now work across skill
    installation, status checks, updates, and Agent Hook installation. Roborev
    honors `CLAUDE_CONFIG_DIR` and `CODEX_HOME`, with the usual home-directory
    locations as fallbacks. See
    [Agent Skills](/docs/guides/agent-skills/#how-it-works).
- The ACP guide now shows how to choose Gemini models through an Antigravity SDK
    bridge, including thinking-level suffixes, daemon environment setup, and
    agent and model troubleshooting. See
    [Model-Selectable Gemini via a Bridge](/docs/advanced/acp/#example-model-selectable-gemini-via-a-bridge).

**Bug fixes**

- Selecting an ACP agent no longer pairs it with a workflow model intended for
    another agent. The ACP agent keeps its configured model unless you pass
    `--model` or configure a model for that same agent.
- Antigravity reviews now use the prompt method supported by the installed `agy`
    version, fixing launches across versions through 1.1.0 and from 1.1.1
    onward.
- Committing no longer lets the pre-commit lint hook rewrite files unexpectedly.
    Hooks use the check-only `make lint-ci` target; `make lint` remains the
    deliberate command for applying fixes.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for `roborev cancel`,
    the model-selectable Gemini ACP documentation, and ACP model-pairing fixes.
- Thanks to [Yo Iida](https://github.com/y011d4) for honoring custom Claude Code
    and Codex configuration directories during skill installation.
- Thanks to [Graham Taylor](https://github.com/gwtaylor) for Antigravity version
    compatibility.
- Thanks to [Wes McKinney](https://github.com/wesm) for explicit-only Codex and
    Claude Code skills and non-mutating pre-commit lint checks.

______________________________________________________________________

## 0.61.2

<small>2026-07-04</small>

**New features**

- Collapsed TUI panel rows now show how long the whole review took, from the
    first reviewer starting through synthesis finishing, instead of showing only
    the final synthesis time.

**Improvements**

- Callers that only need job status can now leave prompts and diffs out of job
    listings. This makes daemon and Agent Hook responses smaller and avoids
    exposing review inputs where they are not needed.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for TUI panel wall-clock
    elapsed time.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for slimmer
    metadata-only job listings that omit prompt payloads.

______________________________________________________________________

## 0.61.1

<small>2026-07-02</small>

**New features**

- Data pipelines can now fetch only reviews completed since their previous
    export. `roborev export reviews` returns a stable database identifier and an
    opaque next cursor; pass that cursor back with `--cursor` to resume without
    rereading old rows. See
    [Exporting Reviews](/docs/commands/#exporting-reviews).

**Improvements**

- Agents and other tools can now read the documentation as source Markdown.
    Deployments publish `/changelog.md`, `/index.md`, and the sources for pages
    listed in the navigation alongside their rendered HTML.
- CI review comments now use simple numbered reviewer labels and one combined
    status footer. Internal panel identifiers no longer clutter pull requests or
    confuse later fix workflows.
- The refine guide now directs users to Agent Hook when they want an active
    Codex or Claude Code session to pick up review fixes automatically. See
    [Auto-Fix with Refine](/docs/guides/agent-skills/#refine-a-branch).

**Bug fixes**

- CI reviews delayed by a provider outage or quota limit can resume immediately
    after a daemon restart instead of waiting for an obsolete in-memory retry
    timer.
- Hook-triggered reviews now collect repository metadata more reliably and with
    less process overhead, especially on Windows. Unsupported repository formats
    still fall back to Git subprocesses.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for incremental review
    export cursors, public Markdown source publishing, CI review comment
    metadata improvements, and CI startup retry recovery.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    refine documentation update and more reliable review enqueue metadata
    collection.

______________________________________________________________________

## 0.61.0

<small>2026-06-30</small>

**New features**

- You can now export completed review history as JSON for reporting, analysis,
    or archival. `roborev export reviews` offers content or metadata profiles
    and filters for date, repository, project, closed state, and count. Panel
    results appear once, with their completed member reviews nested below. See
    [Exporting Reviews](/docs/commands/#exporting-reviews).
- Time-series projects can now ask for a review dedicated to accidental use of
    future data. Run `roborev review --type lookahead` to check for look-ahead
    bias, future-data leakage, incorrect point-in-time joins, temporal split
    mistakes, and related defects. See
    [Review Types](/docs/guides/reviewing-code/#review-types).
- Factory Droid users can now use Agent Hook and Roborev's bundled review, fix,
    refine, response, design-review, and lookahead skills, including branch
    variants. Install the user-scoped hook with
    `roborev agent-hook install --agent droid`. See
    [Agent Hook](/docs/agent-hook/).
- Each analysis workflow can now choose the agent, model, and reasoning effort
    best suited to it. Configure `[analyze.<type>]` so refactoring and other
    analyses do not have to share the general review defaults. See
    [Workflow-Specific Agent and Model](/docs/configuration/#workflow-specific-agent-and-model).
- CI review failures can now alert a Discord channel. Set
    `[ci] discord_webhook_url` to enable best-effort notifications; Roborev
    masks the sensitive URL in configuration output. See
    [CI Options Reference](/docs/integrations/github/#ci-options-reference).

**Improvements**

- Slow repositories and Windows checkouts can now give the post-commit hook more
    time to reach the daemon. Set `hook_timeout_seconds`; Windows defaults to 30
    seconds and other platforms to 3. Reading repository configuration no longer
    adds a Git subprocess to the hook.
- Updates now tolerate slower release downloads and repair registered
    Roborev-managed Git hooks afterward, so managed installations keep invoking
    the new binary.
- The documentation now shows how `[analyze.<type>]` applies to analysis types
    such as `lookahead` that have no extra fields.

**Bug fixes**

- PostgreSQL synchronization no longer fails when prompts, diffs, errors, or
    other job text contain invalid UTF-8 or NUL bytes. Roborev cleans those
    values before writing them to Postgres.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for completed review export,
    lookahead reviews, Factory Droid support, CI Discord notifications, update
    download resilience, PostgreSQL text hardening, and release/doc maintenance.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    per-analysis agent configuration, configurable post-commit hook timeouts,
    `[analyze.<type>]` documentation, and release maintenance improvements.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for managed hook repair
    after roborev updates.

______________________________________________________________________

## 0.60.0

<small>2026-06-25</small>

**New features**

- `roborev quickstart` now provides guided setup and automation onboarding for
    repository setup, review tuning, and post-commit review workflows.
- Codex jobs now support explicit `-c` config passthrough overrides through
    `[agent.codex.config]`, so teams can opt into custom Codex providers without
    loading the full user config. See
    [Custom Codex Config](/docs/configuration/#custom-codex-config-model-providers).

**Improvements**

- Onboarding docs now center automation-first workflows, including post-commit
    reviews, agent hooks, review tuning, and agent-oriented setup guidance.
- Git hook and agent hook installers now prefer managed `roborev` shims when
    available, keeping generated hook commands stable across version-manager
    upgrades.

**Bug fixes**

- `roborev refine` now rejects dirty or changed submodule state before applying
    agent output, avoiding accidental overwrite of local submodule edits.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for `roborev quickstart`,
    the automation-first docs revamp, and safer submodule handling in
    `roborev refine`.
- Thanks to [Matt Topol](https://github.com/zeroshade) for Codex config
    passthrough overrides.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for managed
    shim preference in hook installation.

______________________________________________________________________

## 0.59.2

<small>2026-06-24</small>

**New features**

- Copilot review output now prefers structured JSON when the installed CLI
    supports it, so roborev can store complete assistant findings instead of
    truncated process output.
- `roborev fix` now includes completed `analyze` jobs when discovering open
    findings, so queued analysis results can be fixed without passing each job
    ID explicitly. See
    [Applying Fixes from Analysis](/docs/guides/assisted-refactoring/#applying-fixes-from-analysis).

**Improvements**

- Homebrew tap updates now open pull requests against `kenn-io/homebrew-tap`
    instead of pushing directly to the protected tap branch.
- Workflow-configured reviews, fixes, panels, CI members, and synthesis now use
    only the preferred agent or an explicitly configured backup. See
    [Backup Agents](/docs/configuration/#backup-agents).
- `roborev analyze` agent invocation is more stable across local setups,
    including Gemini/Antigravity selection, capability probes from deleted
    worktrees, and Codex stored-prompt jobs.

**Bug fixes**

- Quota-only or provider-unavailable panel runs no longer store misleading
    failed synthesis reviews when every member was skipped for availability
    reasons.

______________________________________________________________________

## 0.59.1

<small>2026-06-22</small>

**New features**

- Configurable fix commit metadata. Set `fix_commit_author` and
    `fix_commit_co_authored_by` globally or per repo to control author metadata
    for `roborev refine` commits, background fix commits applied from the TUI,
    and prompt instructions for foreground `roborev fix` and
    `roborev analyze --fix` commits. See
    [Fix Commit Metadata](/docs/configuration/#fix-commit-metadata).
- Tolerated panel member failures. Mark a panel subagent with
    `allow_failure = true` when that reviewer is useful but flaky, so a
    transient failure or cancellation does not fail an otherwise usable panel
    result. See [Subagents](/docs/advanced/subagent-review-panels/#subagents).

**Improvements**

- Pi job logs now render trace-style message and tool output instead of exposing
    raw event JSON, making Pi review sessions easier to inspect in CLI and TUI
    logs.
- Panel parent rows and CI comment footers now surface known member costs even
    when some panel work is still pending or unpriced, with partial coverage
    clearly marked where comments include costs.
- Expanded documentation for configuration, GitHub integration, review
    workflows, auto-fix/refine workflows, and subagent review panels.

______________________________________________________________________

## 0.59.0

<small>2026-06-22</small>

**New features**

- Repository-hosted documentation. The roborev.io docs now live in this
    repository, with guides, command reference, integration docs,
    troubleshooting, and a local Zensical build/check workflow. See
    [Docs Maintainer Guide](/docs/development/#documentation).
- Global review guidelines. Set `review_guidelines` in `~/.roborev/config.toml`
    to apply shared reviewer instructions across repositories. Repo-level
    `review_guidelines` are appended after the global text by default; set
    `review_guidelines_supersede_global = true` in `.roborev.toml` when a repo
    should replace the global guidance. See
    [Review Guidelines](/docs/configuration/#review-guidelines).
- Hook-only auto-design routing. `[auto_design_review] hook_enabled = true` runs
    the design-review router for post-commit hook reviews without also enabling
    it for manual reviews or CI. See
    [Auto Design Review](/docs/configuration/#auto-design-review).

**Improvements**

- `roborev status` is more responsive because it no longer performs slow
    repository config probes while rendering status.
- CLI startup is faster because terminal capability probing is no longer
    imported during startup.
- CI review retries keep using the agents configured for the PR instead of being
    derailed by daemon quota cooldowns.
- Agent quota cooldowns can now be capped with `agent_quota_cooldown`, a global
    Go-duration config value that defaults to `30m`.
- CI review worktrees are grouped under repo-named parent directories, making
    daemon clone/worktree storage easier to inspect.
- Security review prompts are stricter about reporting only concrete,
    exploitable issues and avoiding generic low-signal findings.
- Agent-hook continuation prompts now tell the agent to fix roborev issues and
    then continue the interrupted task, reducing session derailment.
- Self-update and install release discovery are more resilient when GitHub API
    rate limits are hit.

**Bug fixes**

- Hidden Windows console windows for daemon, git, and agent child processes.
- Fixed Windows summary filtering behavior.
- Fixed Codex token usage backfill and reporting.
- Fixed `check-agents` availability checks so configured command overrides such
    as `codex_cmd` and `claude_code_cmd` are honored.
- Improved `roborev fix` discovery so it targets failing reviews and follows
    hook lineage correctly, including branchless and detached-head flows.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for repository-hosted docs,
    faster `status`, lighter CLI startup, capped quota cooldowns, CI
    retry/worktree improvements, self-update resilience, Windows summary and
    Codex token fixes, and release/doc maintenance.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for global
    review guidelines, clearer agent-hook continuation prompts, tighter security
    review prompts, `roborev fix` discovery improvements, and Windows
    child-process hardening in git and agent paths.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for hook-only
    auto-design routing.
- Thanks to [Ewan Dawson](https://github.com/EwanDawson) for fixing
    `check-agents` availability checks with resolved agent commands.
- Thanks to [Christophe Dervieux](https://github.com/cderv) for suppressing
    extra daemon child-process console windows on Windows.

______________________________________________________________________

## 0.58

<small>2026-06-11</small>

**New features**

- Kata integration. Local reviews can include task context from a repo's bound
    Kata project, either from the Kata issues referenced in reviewed commit
    messages or from the open Kata backlog. Review hooks can also file failed
    reviews and review findings back into Kata. See
    [Kata Integration](/docs/configuration/#kata-integration) and
    [Built-in: Kata Integration](/docs/guides/hooks/#built-in-kata-integration).
- Branch filtering for review hooks. Add `branches = ["main", "release/*"]` to a
    `[[hooks]]` entry to run it only for matching branches. Local reviews match
    the job branch; CI PR reviews match the PR base branch so protected-branch
    workflows can target `main` or release branches. See
    [Branch Filtering](/docs/guides/hooks/#branch-filtering).
- Queue pause and resume controls. `roborev pause`, `roborev unpause`, and the
    TUI `P` shortcut pause queue processing without canceling running jobs.
    Queued jobs remain queued until the queue is resumed. See
    [Queue Pause](/docs/integrations/tui/#queue-pause).
- Aggregate review cost tracking. `roborev cost` shows approximate all-time or
    scoped agent spend, and `roborev summary` now includes windowed cost
    coverage. See [Aggregate Cost](/docs/commands/#aggregate-cost).
- Public daemon Go client. External integrations can import
    `go.kenn.io/roborev/pkg/client` for a typed client generated from the daemon
    OpenAPI contract, with raw helpers for streaming/log endpoints. See
    [Public Go Client](/docs/advanced/streaming/#public-go-client).
- Binary overrides for agent hooks. `roborev agent-hook install --binary <path>`
    bakes a stable roborev shim or explicit binary path into Codex and Claude
    Code hook configs, mirroring the git-hook `roborev init --binary` workflow.
    See [Agent Hook installation](/docs/agent-hook/#install).

**Improvements**

- Preserve user `safe.directory` Git config when running with Git config
    isolation.
- TUI queue and status displays now surface paused queues with a persistent
    `[PAUSED]` marker and show approximate aggregate cost for the active filter
    scope.
- CI panel synthesis now defers and retries on quota or transient synthesis
    failures instead of posting degraded raw member output.
- Pi classifier setup guidance now explicitly points users at the JSON schema
    extension install step. See
    [Pi Structured Output](/docs/agents/#pi-structured-output).

**Bug fixes**

- Fixed Windows daemon restart failures.
- Prevented unwanted Windows console pop-ups when starting daemon and
    process-management commands.
- Improved Windows daemon/process cleanup behavior.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for queue
    pause controls, the generated public daemon client, agent-hook binary
    overrides, preserving user `safe.directory` config, Windows daemon/process
    fixes, and clearer Pi classifier extension setup guidance.

______________________________________________________________________

## 0.57.1

<small>2026-06-08</small>

**New features**

- Ship Windows releases as both `.zip` and `.tar.gz` archives.
- Add a daemon route for agentsview token backfill.

**Improvements**

- Improve TUI queue rendering performance.
- Speed up TUI queue startup by reducing repeated display-name lookups.
- Reduce git command overhead on Windows ARM systems.

**Bug fixes**

- Fix PowerShell 5.x install failures on Windows when handling redirects.
- Fix TUI freezes when using multi-repo filters.
- Allow agentsview usage without version-gating.

______________________________________________________________________

## 0.57

<small>2026-06-05</small>

**New features**

- Agent hook integration. The new `roborev agent-hook` command plugs into Codex
    and Claude Code harness hooks and prompts the agent to run `$roborev-fix`
    once review work piles up, so reviews get fixed inside the agent session.
    See [Agent Hook](/docs/agent-hook/).
- Subagent review panels for CI and manual daemon reviews. A panel fans one
    review target out to named reviewer specs, then produces one synthesis
    parent review that is the actionable row for `show`, `list`, `wait`, fix
    workflows, and the TUI. CI now uses the same panel system; existing
    `agents`, `review_types`, and `[ci.reviews]` configs become an implicit
    panel when `[ci] panel` is not set. See
    [Subagent Review Panels](/docs/advanced/subagent-review-panels/) and
    [Named CI Panels](/docs/integrations/github/#named-ci-panels).
- Safer CI review retries. The CI poller now tracks retry state per PR HEAD,
    defers transient provider outages without posting misleading comments,
    retries genuine member failures up to a bounded cap, and rechecks PR open
    state, HEAD SHA, and repo identity before retrying or posting. See
    [Safe CI Retries](/docs/integrations/github/#safe-ci-retries).
- Anonymous daemon telemetry. roborev sends limited anonymous daemon lifecycle
    telemetry on startup and once every 24 hours while running, with repo and
    review counts plus high-level feature flags. It does not send repo names,
    paths, remotes, prompts, review output, provider tokens, usernames, or IP
    geolocation. Disable with `ROBOREV_TELEMETRY_ENABLED=0` or
    `TELEMETRY_ENABLED=0`. See [Telemetry](/docs/configuration/#telemetry).
- DEB and RPM release artifacts. Linux releases now include `.deb` and `.rpm`
    packages for `amd64` and `arm64`, including user-level systemd units. See
    [Linux Packages](/docs/installation/#linux-packages-deb-and-rpm).

**Improvements**

- TUI review and queue panel refinements, plus a new `i` toggle in log and
    prompt views that expands or collapses the full command line used for a job.
    See [Terminal UI](/docs/integrations/tui/#log-view).
- `compact` now requires the consolidated review to repeat each remaining
    finding with actionable detail (severity, file/line, description). Outputs
    that report findings only as counts or summaries are rejected instead of
    stored, so a compacted review cannot claim findings it never lists. Clean
    verifications are unaffected. See
    [Consolidating Reviews](/docs/commands/#consolidating-reviews).
- Cost lookup can be routed through a configurable HTTP usage endpoint instead
    of the local `agentsview` CLI. See
    [Cost Usage Endpoint](/docs/configuration/#cost-usage-endpoint).
- Update discovery now uses GitHub's HTML redirect endpoint for latest release
    checks, avoiding GitHub API rate limits.
- Raised the default CI `batch_timeout` from 3 minutes to 15 minutes. Set
    `batch_timeout = "0"` to disable. See
    [CI Options Reference](/docs/integrations/github/#ci-options-reference).
- Improved dependency metadata filtering to reduce false-positive findings.
- Default review prompts now put `No issues found.` on its own line for cleaner
    pass output.
- Improved classifier support, including Pi schema-based classifier output
    through the configured JSON schema extension. See
    [Pi Classifier Options](/docs/configuration/#pi-classifier-options).

**Bug fixes**

- Fixed CI reviews using stale checkouts.
- Fixed worktrees finding `.roborev.toml` when it is gitignored in the main
    repo.
- Fixed review retry log handling and retained classifier job logs.
- Fixed Claude classifier structured output parsing.
- Fixed hook binary resolution for managed installs.
- Fixed the OpenCode install source. See
    [Supported Agents](/docs/agents/#supported-agents).
- Fixed Copilot streaming behavior when the agent supports disabling streaming.
- Grounded reviewer version checks in the project toolchain.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    anonymous daemon telemetry, kit daemon lifecycle and git helper adoption,
    hook binary resolution fixes, Pi classifier schema support, Copilot
    streaming handling, and the OpenCode install source fix.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for Nix vendorHash
    handling on Dependabot PRs, safer review retry logging, classifier log
    retention, configurable cost lookup, CI poller test isolation, Claude
    classifier parsing fixes, the daemon repo resolve endpoint, shared
    self-update integration, DEB and RPM artifacts, the TUI full-command-line
    toggle, and reviewer version checks grounded in the project toolchain.
- Thanks to [Chris K Wensel](https://github.com/cwensel) for falling back to the
    main repo when `.roborev.toml` is gitignored in a worktree.

______________________________________________________________________

## 0.56

<small>2026-05-24</small>

**New features**

- Per-job cost estimate in the TUI queue. A new default-visible "Cost" column
    shows the agentsview-provided cost estimate alongside the existing token
    counts; the review detail header appends `· ~$0.42` to the usage summary.
    Cost data requires agentsview 0.30.0 or newer (which adds
    `agentsview session usage <id> --format json` with `cost_usd`/`has_cost`
    fields); on older versions the column stays blank and token counts are
    unaffected. Run `roborev backfill-tokens` to refresh existing jobs once
    agentsview is upgraded. See [Token Usage](/docs/commands/#token-usage).
- Agent plugin manifests for Claude Code and Codex. The repository now ships
    `.claude-plugin/marketplace.json`, `.claude-plugin/plugin.json`, and
    `.codex-plugin/plugin.json` pointing at the same Claude and Codex skill
    trees that `roborev skills install` uses. This lets users install roborev
    skills through each agent's plugin distribution channel in addition to the
    existing CLI installer.
- Repo-local oversized-diff snapshots. The default snapshot root moves from OS
    temp space to `.roborev/` under the repo, set per-repo via a new
    `snapshot_dir` field in `.roborev.toml`. `roborev init` ensures the
    configured directory is ignored in `.gitignore`; snapshot creation also
    writes a local `.git/info/exclude` fallback for repos whose ignore setup is
    stale. `snapshot_dir` must be a relative path under the repo root and may
    not be inside `.git`. See
    [Prompt Size Budget](/docs/configuration/#prompt-size-budget).

**Improvements**

- Prefer the Antigravity `agy` CLI for the Gemini agent. Google has deprecated
    the legacy `gemini` CLI; roborev now picks `agy` first when both are
    installed and falls back to `gemini` otherwise. Antigravity runs in
    `--print` mode with prompts piped over stdin and maps review/agentic
    permissions to `--sandbox` and `--dangerously-skip-permissions`. Antigravity
    does not yet accept a `--model` flag, so model overrides automatically
    reroute to `gemini` if it is installed; when only `agy` is available, an
    explicit `--model` returns a clear error instead of being silently ignored.
    See [Supported Agents](/docs/agents/#supported-agents).
- Design review prompt gains an "Internal contradictions" check as the new
    top-priority item. This flags places where two parts of a spec, PRD, or task
    list conflict even when each part is individually clear, so downstream
    agents do not resolve the conflict differently and produce inconsistent
    implementations. The original five-bullet rubric (completeness, feasibility,
    task scoping, missing considerations, clarity) is preserved as items 2
    through 6.
- CLI errors no longer dump the full usage block on runtime failures. The usage
    block now prints for invocation errors only (unknown flags, mutually
    exclusive flags, bad enum values, unknown subcommands, invalid `--server`);
    runtime errors (daemon down, invalid git ref, network failure) print just
    `Error: ...`. Caller-controlled exits (`review --wait` with a Fail verdict,
    `wait` with multiple jobs) remain silent with the correct exit code.
    `--quiet` continues to silence the verdict output but still surfaces runtime
    error messages, matching CLI convention.
- The `/roborev-fix` skills for Claude Code and Codex now require closing each
    addressed review before handling any post-fix auto-reviews, and add explicit
    per-job `closed=true` audit guidance so the skill cannot leave reviews open
    after applying fixes.

**Bug fixes**

- Retry backoff is now enforced per job rather than per worker. A new
    `retry_not_before` column on `review_jobs` (added by a SQLite migration and
    the postgres v13 schema) stamps the earliest claim time when a job is
    retried, and `ClaimJob` filters on it across the entire worker pool. The
    previous in-worker `time.Sleep` only paused the worker that failed; with
    `--max-workers > 1`, other workers would claim the retry immediately and
    inherit the same broken state. Failover clears the column so a fresh agent
    is not held by the prior gate. Default backoff is 2s.
- The CI batch poller no longer unclaims batches that were finalized by a racing
    event path. Stale-claim recovery now checks the batch's terminal state
    before reverting it. Permanent GitHub access errors on moved or deleted
    repositories finalize the batch instead of retrying forever.
- `roborev init` works in worktrees backed by `git clone --bare`. The git helper
    now detects linked worktrees whose common git directory is bare and resolves
    them to the checkout root, so Middleman-style bare-backed worktrees can be
    registered. Behavior for normal linked worktrees and submodule worktrees is
    unchanged.

**Acknowledgements**

- Thanks to [Lev Konstantinovskiy](https://github.com/tmylk) for adding the
    internal-contradictions check to the design review prompt.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    preferring Antigravity for Gemini, supporting bare-backed worktrees, adding
    agent plugin manifests, writing oversized-diff snapshots under repo-local
    storage, and fixing Codex resume arguments.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for daemon retry backoff
    via `retry_not_before`, enabling `errorlint`, and improving CLI usage/error
    output behavior.

______________________________________________________________________

## 0.55

<small>2026-05-15</small>

**New features**

- `security` analyze type runs `roborev analyze security <files>` with a
    security-focused prompt covering authn/authz, trust boundaries, injection,
    file/secret handling, cryptography, and dependency risks. Jobs are tagged
    `review_type = security` so `security_agent` and `security_model` config
    (and the per-reasoning-level variants) apply automatically. See
    [Code Analysis](/docs/commands/#code-analysis).
- `roborev status --json` emits structured daemon and queue status, including
    the active daemon endpoint as `network`, `address`, and `port` fields so
    scripts and integrations can discover the listening transport without
    reading runtime files.

**Improvements**

- Review templates for Claude Code, Codex, and Gemini drop the "diff and static
    analysis only" framing and explicitly permit reading other repo files to
    verify claims. Agents are still prohibited from building, running tests, or
    executing code; the change reduces false-negative findings (e.g. "this
    package doesn't exist") on PRs that reference code outside the diff.
    Non-templated agents (Copilot, OpenCode, Cursor, Kiro, Kilo, Droid, Pi) use
    the fallback prompt and are unchanged.
- The TUI queue hides auto-design-router classifier jobs (`job_type = classify`)
    and skipped design rows (`status = skipped`, scoped to
    `source = auto_design`) by default to reduce per-commit routing noise. A new
    `show_classify_jobs` global config (with nullable per-repo override) and an
    `s` TUI hotkey toggle visibility; the queue footer and `?` help screen
    reflect the current state. Pressing `l` on a hidden classifier or skipped
    row shows the classifier verdict and `skip_reason` above the streamed log.
    The daemon status endpoint's skipped/triggered counters are unchanged. See
    [Auto Design Review](/docs/configuration/#auto-design-review).
- Codex review jobs default to `skills.include_instructions=false` and
    `--ignore-user-config`, so review prompts run without skill instructions or
    user-level Codex config. Two global toggles under `[agent.codex]` control
    this (`disable_review_skills`, `ignore_review_user_config`); both default to
    `true`. Fix jobs are not affected. See
    [Codex Review Options](/docs/configuration/#codex-review-options).

**Bug fixes**

- Gemini-based reviews can now read external diff snapshots. The Gemini agent
    receives the per-snapshot temp directory in its allowed-paths list (matching
    the Codex `--add-dir` behavior introduced in 0.54), restoring access to the
    expected context for large diffs.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    disabling Codex review skill context by default, adding security analyze
    mode, and exposing the daemon endpoint in JSON status output.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for allowing review
    agents to read repo files when verifying diffs, exposing Gemini diff
    snapshot directories, and hiding auto-design-router noise from the queue by
    default.

______________________________________________________________________

## 0.54

<small>2026-05-07</small>

**New features**

- `--batch-size N` flag on `roborev fix` to pack up to N reviews into a single
    agent invocation, still bounded by the configured `max_prompt_size`. This
    sits between the default one-fix-per-prompt mode and `--batch` (everything
    in one prompt): you get coordinated multi-finding fixes per call without
    exceeding the prompt budget. Mutually exclusive with `--batch` and `--list`.
    See [Fixing Reviews](/docs/commands/#fixing-reviews).
- `--resume` flag on `roborev fix` to reuse the agent's session ID across calls
    within a single fix run, so chained fixes build on prior context instead of
    starting fresh each call. Defaults to off.

**Improvements**

- Large diff prompts are kept in external snapshot files instead of being
    expanded back into agent prompts. roborev now applies an agent-agnostic
    final prompt-size gate before submission and treats context-window failures
    as non-retryable failover candidates rather than retrying the same oversized
    prompt. Snapshots are written to per-snapshot temp directories that are
    readable by all agents.
- Review prompts now instruct agents to separate multiple findings with `---` on
    its own line so findings render as distinct entries instead of running
    together. Applies across the default, dirty, range, and security templates
    as well as the Claude Code, Codex, and Gemini variants.
- The README header logo uses a dark-background variant on GitHub dark mode (via
    a `<picture>` element with `prefers-color-scheme`), so the dark-text logo no
    longer becomes unreadable on dark backgrounds.

**Bug fixes**

- The foreground `roborev fix` loop now classifies agent errors and aborts
    cleanly when it detects a quota or session limit, instead of demoting these
    failures to per-job warnings during discovery mode. A new `internal/agent`
    rate-limit classifier (`LimitKind`, `LimitClassification`,
    `ParseResetDuration`, `ParseResetTime`) is shared between the daemon worker
    and the CLI fix loop, so cooldown behavior is consistent across both paths
    and unmatched agent errors are logged with a truncated preview instead of
    being silent.
- Codex large-diff snapshots are written to per-snapshot subdirectories, and
    Codex receives the snapshot directory via `--add-dir` instead of full `/tmp`
    access. This restores Codex's ability to read external diff snapshots while
    avoiding exposure of unrelated `/tmp` contents. Snapshot-shaped paths in
    prompts are ignored unless they resolve to existing files inside a private
    roborev snapshot directory.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for exposing
    Codex diff snapshot directories and keeping large diff prompts external.

______________________________________________________________________

## 0.53.1

<small>2026-05-04</small>

**Improvements**

- ACP session validation: the first ACP session update is validated against the
    agent's configured session ID before being stored. Mismatches are logged but
    no longer return errors, avoiding connection breaks during normal operation.
- ACP model resolution: `ModelForSelectedAgent` falls back to the model
    configured in the `[acp]` section when no workflow-specific model is set,
    giving consistent model selection across review, analyze, fix, refine, and
    daemon paths.
- Clearer error messages for invalid ACP configuration and model settings, with
    improved permission handling during session setup.

**Bug fixes**

- `review --branch`, `analyze --branch`, and `refine` correctly auto-detect the
    branch base when the upstream is configured as a raw URL (e.g.
    `https://example.com/fork.git`) rather than a registered remote name.
    URL-shaped values previously produced invalid refs like
    `refs/remotes/https://.../main` that failed to resolve, breaking branch-base
    detection for affected repos. roborev now detects URL-shaped remote values
    via prefix and `://` checks, after first confirming the value is not a
    registered remote name, and falls through to the next detection step.
- Per-branch `branch.<name>.base` overrides are now consulted by review, refine,
    and analyze flows. The override was already documented as a per-branch base
    override but was being skipped in favor of upstream-tracking detection.

**Acknowledgements**

- Thanks to [Veit Sanner](https://github.com/VeitSanner) for improving ACP
    session validation and model resolution.

______________________________________________________________________

## 0.53

<small>2026-04-30</small>

**New features**

- Opt-in automatic design-review router. roborev can now decide per commit
    whether to dispatch a `--type design` review, using cheap heuristics first
    (path globs, diff size, file count, commit-subject regexes) and a
    schema-constrained classifier as a fallback for ambiguous cases. Off by
    default; turn it on globally with `[auto_design_review] enabled = true` in
    `~/.roborev/config.toml` or per repo in `.roborev.toml`. The post-commit,
    `roborev review`, range, and dirty paths and the CI poller all consult the
    router; design jobs are emitted only when the router says yes, otherwise a
    skipped row is recorded with the deciding reason and rendered dimmed in the
    TUI. Classifier behavior is tunable via `classify_agent`, `classify_model`,
    `classify_reasoning`, `classify_backup_agent`, and `classify_backup_model`.
    The classifier requires a `SchemaAgent`-capable backend (Claude Code,
    Codex); other agents are rejected at config-resolve time. See
    [Auto Design Review](/docs/configuration/#auto-design-review).

**Improvements**

- Daemon HTTP API consolidated under [Huma](https://huma.rocks/). Routes,
    request and response types, and handlers move to a single Huma-backed
    registration in `internal/daemon/routes.go`, and the OpenAPI spec served at
    `/openapi.json` is now available in both 3.1 (default) and 3.0 (downgraded)
    flavors. The TUI talks to the daemon through a generated OpenAPI client
    (`internal/daemon_client`) for normal JSON calls; streaming endpoints
    continue to use plain handlers. This is internal plumbing; existing CLI and
    TUI behavior is unchanged.
- The CI poller runs the auto design-review router on the PR head SHA when
    `design` is not already in the configured review matrix. Heuristic-input
    failures (missing diff, changed-files, or commit message) degrade to the
    classifier instead of being silently skipped, so misconfigured repos surface
    a real outcome.
- Shell completion for `roborev review --type` suggests `security` and `design`,
    matching the existing pattern for `--agent` and `--reasoning`. Tab-complete
    the value directly without typing it out.
- New `roborev repo move <name-or-path> <new-path>` subcommand updates a tracked
    repository's stored root path after a directory rename or move on disk, so
    existing jobs and reviews stay attached to the same repo entry. See
    [Repository Management](/docs/guides/repository-management/#moving-or-renaming-a-repository).

**Bug fixes**

- `roborev fix` now discovers reviews when run from a detached HEAD. Open-job
    filtering walks the commit chain back to the first reachable branch tip and
    matches jobs against the detached commits and review ranges that end on
    them. `dirty` jobs and unrelated refs remain excluded.
- The TUI's `auto_filter_repo` startup filter now reconciles renamed and moved
    repos through their stored display name and identity, so renamed
    repositories still surface their existing reviews instead of appearing
    empty.
- `review --branch`, `analyze --branch`, `refine`, and the post-commit
    branch-review path now resolve the merge-base against the current branch's
    `@{upstream}` (e.g. `upstream/main` in fork workflows), falling back to the
    configured default branch only when no upstream is set. The previous
    behavior pulled in commits already merged upstream when the local
    `origin/main` was behind. The `currentBranch == LocalBranchName(base)`
    guardrail is replaced by `git.IsOnBaseBranch`, which generalizes the
    `origin/` shortcut, handles non-origin remotes, and stops misclassifying
    local branches whose names contain slashes (e.g. `feature/foo`).
- Tab-completing `roborev review --type <TAB>` no longer falls through to
    filename completion when no value has been typed yet. The completion now
    returns just `security` and `design` and disables filename fallback.
- Claude Code's durable scheduled-task files (`.claude/scheduled_tasks.json`,
    `.claude/scheduled_tasks.lock`) are added to `.gitignore` so the harness's
    local cron state does not get accidentally tracked.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for fixing
    detached-HEAD review discovery, migrating the daemon API to Huma, and
    completing review type flag support.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for ignoring Claude Code
    scheduled task files, adding the automatic design-review router, and fixing
    branch upstream resolution for branch reviews.

______________________________________________________________________

## 0.52

<small>2026-04-19</small>

**New features**

- Route Claude Code through an OpenAI- or Anthropic-compatible proxy (Ollama,
    LiteLLM, LM Studio, etc.) via a `<model>@<base_url>` model spec. When a
    proxy URL is present, roborev pins all Claude Code tier aliases
    (Opus/Sonnet/Haiku/subagent) to the specified model and points the agent at
    the given endpoint, making it possible to use local models for reviews and
    fixes. See
    [Routing Claude Code to a proxy](/docs/agents/#routing-claude-code-to-a-proxy).

**Improvements**

- Review prompts are more consistent across agents, with reduced low-value noise
    in review output.
- Streamed tool-call names and input fields are normalized across agents for
    cleaner agent output in the TUI and daemon logs.
- OpenCode output shows tool calls and drops migration noise from `stderr`.

**Bug fixes**

- TUI clipboard copy works over SSH by falling back to OSC52 escape sequences
    when a local clipboard is unavailable.
- `j`, `k`, and `q` can be typed normally while editing TUI filter searches,
    instead of being captured as navigation/quit shortcuts.
- Gemini severity threshold parsing no longer fails when marker strings include
    internal whitespace.

!!! warning

    Breaking change: when the `claude-code` agent runs, roborev now strips inherited
    `ANTHROPIC_API_KEY`, `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`,
    `ANTHROPIC_DEFAULT_{OPUS,SONNET,HAIKU}_MODEL`, and `CLAUDE_CODE_SUBAGENT_MODEL`
    from the child environment. If you were routing Claude Code by exporting these
    variables in your shell, switch to the `<model>@<base_url>` spec or configure
    `anthropic_api_key` in `~/.roborev/config.toml`.

**Acknowledgements**

- Thanks to [Luis Gonzalez](https://github.com/lgonzalezsa) for clipboard
    support over SSH with OSC52.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    hardening review prompts and refactoring prompt construction around shared
    templates and golden snapshots.
- Thanks to [graycoldknight](https://github.com/graycoldknight) for allowing
    internal whitespace in Gemini severity threshold markers.
- Thanks to [Chris K Wensel](https://github.com/cwensel) for routing Claude Code
    through a proxy with the `<model>@<base_url>` model spec.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for stream formatting
    cleanup and improved OpenCode tool-call output.

______________________________________________________________________

## 0.51

<small>2026-04-08</small>

**New features**

- OpenAPI spec for the daemon REST API, served at `/openapi.json` (OpenAPI 3.1.0
    via Huma). The spec covers the primary query and mutation endpoints used by
    integrations (jobs, reviews, comments, repos, branches, status, summary,
    cancel, rerun, close). Internal endpoints used by the CLI, TUI, and daemon
    subsystems (enqueue, streaming, sync, fix orchestration) are not part of the
    OpenAPI surface. See
    [Streaming & Daemon API](/docs/advanced/streaming/#daemon-api).
- Cascading `review_min_severity` setting and `--min-severity` flag on
    `roborev review` to filter review findings by severity. The setting cascades
    from CLI flag to per-repo `.roborev.toml` to global `config.toml`, matching
    the existing pattern for `fix_min_severity` and `refine_min_severity`.
    Global defaults for all three (`review_min_severity`, `fix_min_severity`,
    `refine_min_severity`) are now supported in global config. See
    [Configuration](/docs/configuration/#per-repository-options).

**Improvements**

- Branch review prompts include per-commit review context. When reviewing a
    commit range, the prompt includes summaries and verdicts from individual
    per-commit reviews, with instructions to focus on cross-commit interactions
    instead of re-raising known issues.
- Fix prompts include user comments and prior tool attempts. Developer comments
    and previous automated fix attempts are separated and included in the
    prompt, giving the fix agent more context about what has already been tried
    and what the developer flagged.
- Global reasoning defaults are honored consistently across review, fix, refine,
    and related workflows. Resolution order: explicit CLI flag > per-repo config
    \> global config > default.
- The TUI lets you inspect the full prompt while a job is still queued, before
    it starts running. Press `p` on any queued job that has a stored prompt
    (task, fix, compact, insights).

**Bug fixes**

- `roborev fix` correctly discovers open jobs on the current branch. Previously,
    it could include jobs from unrelated branches or miss jobs when run from
    `main` due to unreachable SHAs from squashed or amended commits.
- Codex sandbox compatibility improvements. A new `disable_codex_sandbox` config
    option bypasses `bwrap` sandboxing on systems where it is unavailable.
    Read-only sandboxed reviews fall back to inline diff snapshots when `.git/`
    is inaccessible to the agent. See
    [Configuration](/docs/configuration/#global-options).
- Codex review jobs now store and display the actual command line used, fixing
    incorrect command reporting in the TUI.
- CI repo matching resolves ambiguous repositories (multiple repos sharing the
    same git identity) by preferring auto-cloned repos instead of failing.
- GitHub Actions release checksums use the expected `SHA256SUMS` filename.

**Acknowledgements**

- Thanks to [Phillip Cloud](https://github.com/cpcloud) for min-severity
    cascading, review-level filtering, config/worktree/CI reasoning fixes, and
    global reasoning default handling.
- Thanks to [Stephan Hoyer](https://github.com/shoyer) for including per-commit
    reviews in branch review prompts and adding user comments and tool attempts
    to fix prompts.
- Thanks to [Ben Sedat](https://github.com/bsedat) for switching GitHub Action
    artifacts to `SHA256SUMS`.
- Thanks to [Axon](https://github.com/axonstone) for resolving ambiguous
    repository matches in CI.

______________________________________________________________________

## 0.50

<small>2026-03-31</small>

**New features**

- `auto_close_passing_reviews` config option to automatically close reviews that
    pass with no findings. When enabled, pass reviews are closed immediately
    instead of staying open in the queue. See
    [Configuration](/docs/configuration/#auto-close-passing-reviews).
- Bundled `roborev-refine` skills for Claude Code and Codex to run iterative
    review-fix-review loops from within an agent session. The skill performs the
    full refine workflow inline (review, fix, commit, re-review) rather than
    shelling out to the CLI. See
    [Agent Skills](/docs/guides/agent-skills/#refine-a-branch).
- Bundled systemd service and socket unit files for Linux daemon deployments.
    The service uses `Type=notify` for readiness signaling. Socket activation is
    supported for on-demand daemon startup. See
    [Persistent Daemon](/docs/configuration/#persistent-daemon).

**Improvements**

- The TUI updates instantly by subscribing to the daemon event stream (SSE)
    instead of polling on a timer. Polling is retained as a 15-second fallback.
- CI review prompts now include human PR discussion (issue comments, review
    summaries, and inline review comments) from trusted collaborators with
    maintain or admin access. Discussion is treated as untrusted context with
    safety guardrails.
- The daemon socket path prefers `$XDG_RUNTIME_DIR/roborev/daemon.sock` when the
    variable is set and points to an existing absolute directory. Falls back to
    the platform temp directory otherwise. See
    [Configuration](/docs/configuration/#unix-domain-socket).

**Bug fixes**

- Preserve the requested model when rerunning reviews. Previously, rerunning a
    review could resolve a different model from config defaults instead of
    preserving the model specified in the original request. A separate
    `requested_model` field now tracks explicit user intent.
- Enforce a `batch_timeout` (default: 3 minutes) on CI PR comment batches to
    prevent indefinite hangs when some jobs in a multi-agent batch get stuck.
    When the timeout expires, available results are posted and remaining jobs
    are canceled. See
    [CI Options Reference](/docs/integrations/github/#ci-options-reference).

**Acknowledgements**

- Thanks to [Aaron Jacobs](https://github.com/atheriel) for downstream systemd
    unit files, `$XDG_RUNTIME_DIR` daemon socket handling, and systemd socket
    activation support.
- Thanks to [Stephan Hoyer](https://github.com/shoyer) for adding the iterative
    `roborev-refine` skill.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for adding
    human PR discussion to review prompts, preserving TUI selections and model
    provenance, and refactoring shared daemon polling, workflow resolution,
    clone, runtime argument, repo-root, HTTP loader, and config precedence
    helpers.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for preventing stale TUI
    status/fix-job updates, adding `auto_close_passing_reviews`, and subscribing
    the TUI to the daemon event stream.

______________________________________________________________________

## 0.49

<small>2026-03-24</small>

**New features**

- `roborev insights` command analyzes failing code reviews to identify recurring
    patterns, hotspot areas, noise candidates, and guideline gaps. Outputs
    actionable suggestions for improving `review_guidelines` in `.roborev.toml`.
    Runs as a daemon-backed job, queued and tracked like reviews. See
    [Commands](/docs/commands/#insights).
- Unix domain socket support for CLI-to-daemon communication on Unix systems.
    Set `server_addr = "unix://"` in `~/.roborev/config.toml` to listen on
    `/tmp/roborev-{UID}/daemon.sock` instead of TCP loopback. Socket permissions
    (`0600`) enforce per-user access control. See
    [Configuration](/docs/configuration/#unix-domain-socket).
- `ROBOREV_COLOR_MODE` environment variable to force `auto`, `dark`, `light`, or
    `none` color output across all TUI screens and CLI rendering. See
    [Configuration](/docs/configuration/#color-mode).

**Improvements**

- Skill installation and status reporting use a shared multi-agent catalog.
    `roborev skills` now shows per-agent status (installed, outdated, not
    installed, no agent) for both Claude Code and Codex. Adding future agents
    requires a single catalog entry.
- Large Codex reviews are more reliable. Prompt budgeting is now configurable
    via `max_prompt_size` (per repo) and `default_max_prompt_size` (global),
    with smart fallback instructions that guide Codex to read diffs locally when
    they exceed the prompt budget. Diffs are read in bounded chunks with
    UTF-8-safe truncation.
- Pre-commit auto-fixes and lint hook management now use
    [prek](https://prek.j178.dev/) instead of a custom shell script (roborev
    development workflow only).

**Bug fixes**

- `NO_COLOR` is honored on TUI review and prompt detail screens. Previously,
    glamour markdown rendering defaulted to TrueColor regardless of `NO_COLOR`.
- `roborev refine` branch reviews now use the configured review agent instead of
    the fix agent.
- Reviews and hooks for commits made in git worktrees now run in the correct
    worktree directory. A `worktree_path` field is persisted per job so agents
    and hooks operate on the right branch.
- Copilot reviews no longer fail with permission denials in non-interactive
    (daemon) mode. The agent now uses `--allow-all-tools` with a deny-list for
    destructive operations in review mode.

**Acknowledgements**

- Thanks to [Sergey Trofimovsky](https://github.com/strofimovsky) for fixing
    `NO_COLOR` on TUI detail screens and adding `ROBOREV_COLOR_MODE`.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for making
    insights a daemon-owned job type, refactoring the shared multi-agent catalog
    and ACP/CLI runner flows, adopting `prek` for lint hooks, and cleaning up
    storage, verdict parsing, testenv, stream formatting, update, test helper,
    and version build-info internals.
- Thanks to [Ryan Mahoney](https://github.com/ryan-mahoney) for fixing
    review-agent and hook working directories for worktree commits.
- Thanks to [Thomas Maloney](https://github.com/tlmaloney) for fixing refine
    branch reviews that used the wrong agent.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for adding Unix domain
    socket daemon transport.

______________________________________________________________________

## 0.48

<small>2026-03-18</small>

**Improvements**

- Review agents now run in a read-only sandbox. Codex review jobs use
    `--sandbox read-only` instead of `--full-auto`, matching Claude Code's
    existing read-only tool restrictions. Agentic mode (fix, refine,
    `--agentic`) is unchanged. All agent subprocesses set `GIT_OPTIONAL_LOCKS=0`
    to avoid contending with the user's own git operations.
- `--open` and `--unaddressed` flags on `roborev fix` are deprecated. Open job
    discovery is now the default behavior when no positional job IDs are
    provided. The flags are hidden and silently ignored for backwards
    compatibility.
- `--branch <name>` flag added to `roborev fix` for cross-branch fixing without
    switching branches.
- Skip update notifications in development builds.

**Bug fixes**

- Avoid `.git/index.lock` contention during reviews by setting
    `GIT_OPTIONAL_LOCKS=0` in agent subprocess environments, reducing conflicts
    with concurrent git operations.
- Fix `--all-branches` and `--branch` filtering when running `roborev fix` from
    a git worktree. The branch override was not being threaded through to
    `filterReachableJobs`, causing it to filter by the worktree's branch instead
    of the requested branch.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    refactoring worktree helper flows.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for skipping update
    notifications on dev builds and speeding up the test suite.

______________________________________________________________________

## 0.47

<small>2026-03-17</small>

**New features**

- `roborev summary` command shows aggregate review statistics: pass/fail trends,
    per-agent effectiveness, review duration percentiles, fix resolution rates,
    and per-repo breakdowns. Scopes to the current repo by default; use `--all`
    for cross-repo summary. Supports `--since`, `--branch`, `--repo`, and
    `--json` flags. See [Commands](/docs/commands/#review-statistics).
- TUI control socket for programmatic interaction with running TUI instances.
    External tools can query state and trigger mutations (filter, select, close,
    cancel, rerun, quit) over a Unix domain socket using a newline-delimited
    JSON protocol. Runtime metadata is written to `~/.roborev/tui.{PID}.json`
    for discoverability. See
    [TUI Control Socket](/docs/integrations/tui/#control-socket).
- `--no-quit` flag on `roborev tui` suppresses keyboard quit (`q`) in queue and
    tasks views, allowing external controllers to manage the TUI lifecycle. The
    `quit` control command still works regardless.
- Token usage tracking: agent token consumption (peak context tokens and total
    output tokens) is automatically recorded after each job completes and
    displayed in the TUI review header and `roborev show` output. Requires
    `agentsview` to be installed. `roborev backfill-tokens` retroactively
    fetches token data for completed jobs that have session IDs but no stored
    usage.
- `opencode_cmd` config key to override the OpenCode executable path, matching
    the existing pattern for other `*_cmd` overrides.

**Improvements**

- Common lockfiles and generated files (package-lock.json, yarn.lock, go.sum,
    Cargo.lock, uv.lock, and others) are excluded from review diffs by default.
    Add custom patterns via `exclude_patterns` in global or per-repo config.
    Security reviews skip repo-level exclude patterns to prevent suppression of
    sensitive files. See [Configuration](/docs/configuration/#exclude-patterns).
- `maximum` reasoning level (aliases: `max`, `xhigh`) maps to Codex's xhigh
    reasoning effort. For agents without an xhigh equivalent, it maps to
    thorough. See [Reasoning Levels](/docs/configuration/#reasoning-levels).
- Session ID column in the TUI queue view.
- Column checkboxes in the TUI options menu respond to mouse clicks.
- Long comment text word-wraps in the TUI review pane.
- The TUI elapsed timer updates every second instead of only on data refreshes.
- Skill names switched from colon syntax (`roborev:fix`) to hyphenated syntax
    (`roborev-fix`) for compatibility with GitHub Copilot CLI. Run
    `roborev skills update` to apply the new names. Both Claude Code and Codex
    skills are updated.

**Bug fixes**

- Fix `GetCurrentBranch` returning a `heads/`-prefixed branch name when git refs
    are ambiguous.
- Update Gemini defaults and fall back cleanly when the configured model is
    unavailable.

**Acknowledgements**

- Thanks to [Phillip Cloud](https://github.com/cpcloud) for isolating tests from
    global git config, fixing a session-stream test agent leak, adding the TUI
    elapsed-time tick, and ignoring `.claude/worktrees`.
- Thanks to [Sergey Trofimovsky](https://github.com/strofimovsky) for adding the
    `opencode_cmd` executable override.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for issue
    478 refactors, maximum Codex reasoning support, TUI session-id and
    column-option improvements, and Copilot-compatible skill names.

______________________________________________________________________

## 0.46

<small>2026-03-11</small>

**Improvements**

- Agent availability checks now honor `*_cmd` config overrides
    (`claude_code_cmd`, `codex_cmd`, `cursor_cmd`, `pi_cmd`). Previously, custom
    agent commands were ignored during availability detection, so an agent could
    appear unavailable even when the configured binary was in PATH. See
    [Agent Command Overrides](/docs/configuration/#agent-command-overrides).
- The TUI review screen now displays the branch name stored with the review
    instead of resolving it dynamically via `git name-rev`. In worktree setups
    where the same SHA is reachable from multiple refs, the old behavior could
    display the wrong branch.

**Bug fixes**

- Fix the post-commit hook sending the worktree path instead of the main
    repository root to the daemon when running inside a linked git worktree.
    This caused commits to be registered under a phantom repo entry.
- Fix `roborev fix --open`, `--list`, and `--batch` discovering reviews from
    other worktrees. Jobs are now filtered to only those reachable from the
    current worktree's HEAD or matching its branch name.
- Fix the post-commit hook not firing in linked git worktrees when
    `core.hooksPath` is set to a relative path. Relative paths are now resolved
    against the main repository root instead of the worktree root. `init`,
    `install-hook`, and `uninstall-hook` also normalize the hooks path and fail
    early if it cannot be resolved.
- Add JSONL post-commit hook logging to `~/.roborev/post-commit.log` so that
    silent hook failures leave an audit trail with timestamps, repo paths, and
    failure reasons. See
    [Troubleshooting](/docs/guides/troubleshooting/#post-commit-hook-log).

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for fixing
    post-commit hooks in git worktrees and migrating tests to testify.

______________________________________________________________________

## 0.45

<small>2026-03-08</small>

**New features**

- `--min-severity` flag for `roborev fix` and `roborev refine` to limit fixes to
    findings at or above a chosen severity (`low`, `medium`, `high`,
    `critical`). Also configurable per repo via `fix_min_severity` and
    `refine_min_severity` in `.roborev.toml`. When all findings in a review fall
    below the threshold, `refine` automatically closes the review instead of
    treating it as a fix failure.
- Experimental: `reuse_review_session` config option (global and per repo) to
    resume prior agent sessions on the same branch, reducing token usage and
    review latency on active branches. See
    [Session Reuse](/docs/guides/reviewing-code/#session-reuse).

**Improvements**

- `roborev show` now displays comments after the review output, matching the TUI
    review detail view.
- Copied reviews (TUI `y` key) now include review comments, giving the fix agent
    more context when you paste into an agent session.
- Agent tool-call narration (text the agent emits before tool calls) is stripped
    from persisted review output across all agents.
- Daemon status details are hidden from the review detail view in the TUI; the
    queue view is unchanged.
- Review prompts now instruct agents not to build projects, run tests, or
    execute code during review.
- `roborev config set` and `roborev init` now produce commented TOML output with
    inline descriptions for each field.

**Bug fixes**

- Fix `roborev compact` using the wrong branch inside git worktrees. It was
    resolving the main checkout's branch instead of the worktree's branch.
- Fix workflow model fallback so it uses the selected agent's actual default
    model instead of the global default.
- Job log files are no longer permanently lost when the initial file open fails
    under resource pressure. The new log writer retries and buffers output until
    disk logging recovers.
- Timed-out review jobs now unwind reliably instead of appearing to run past the
    configured `job_timeout`. Timeout errors are recorded as
    `agent timeout after <duration>` for clearer reporting in the TUI and hooks.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    documenting auto-written TOML config files and safely reusing review
    sessions on the current branch.

______________________________________________________________________

## 0.44

<small>2026-03-07</small>

**New features**

- `mouse_enabled` global config flag (and TUI options menu toggle) to disable
    mouse interactions in the TUI.
- `roborev post-commit` command and `post_commit_review` repo config to control
    post-commit review behavior, including branch review workflows.
- Webhook review hooks (`type = "webhook"`) for external integrations.
- `excluded_commit_patterns` repo config for skipping reviews based on commit
    message substrings.
- `auto_filter_branch` global config to automatically filter the TUI to the
    current branch or worktree on startup.

**Improvements**

- Tighter review prompts and more consistent verdict parsing.
- Daemon/client mismatch warnings surfaced through daemon status output.

**Bug fixes**

- Retry `fix` daemon calls automatically after a daemon restart.
- Fix daemon startup restart loops.
- Fix Enter key handling in the TUI inside embedded terminals.
- Fix cases where the TUI fails to close cleanly.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    mouse-disable config flag, webhook review hook support, and job session ID
    capture.
- Thanks to [Darren Haas](https://github.com/darrenhaas) for adding the
    post-commit command and branch review hook configuration.

______________________________________________________________________

## 0.43

<small>2026-03-06</small>

**New features**

- `default_backup_model` config option to control the fallback model used by
    agent workflows when the primary model is unavailable.
- `advanced.tasks_enabled` config flag to opt in to the TUI background tasks
    workflow (fix jobs, patch application, and rebasing). This workflow was
    previously enabled by default and has been moved behind a flag to avoid
    confusion about the primary review workflow.

**Improvements**

- `Ctrl-D` quits the TUI as an additional shortcut alongside `q`.
- Improved built-in agent skill definitions for more reliable matching, and
    expanded agent configuration documentation.

**Bug fixes**

- Agent resolution for `review`, `analyze`, `fix`, and `refine` commands now
    selects the intended agent more reliably.
- CLI `--agent` overrides no longer inherit the wrong `default_model` from
    configuration.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for Ctrl-D
    TUI quit handling and gating the advanced TUI tasks workflow behind
    configuration.

______________________________________________________________________

## 0.42

<small>2026-03-05</small>

**New features**

- Multi-repo workspace support: `roborev list` looks in immediate child
    subfolders for repos, and `roborev review` suggests repo-level review
    commands.
- Cursor agent support.
- Pi coding agent support.
- Save generated patch files to disk from the TUI Tasks view.

**Improvements**

- Skip review throttling when a new push supersedes an in-progress review. The
    old review is canceled and the new one starts immediately.
- Validate configured agent names and reject unknown agents earlier.

**Bug fixes**

- Improve Claude review failure reporting so agent errors are captured and
    surfaced correctly.

**Acknowledgements**

- Thanks to [Miki Tebeka](https://github.com/tebeka) for saving patch files from
    the TUI.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for adding
    Pi coding agent support.
- Thanks to [Darren Haas](https://github.com/darrenhaas) for multi-repo
    workspace support.

______________________________________________________________________

## 0.41

<small>2026-03-04</small>

**Bug fixes**

- Restore a separate `P/F` verdict column in the TUI queue so review outcomes
    are easier to scan.

______________________________________________________________________

## 0.40

<small>2026-03-03</small>

**New features**

- ACP (Agent Client Protocol) support: run reviews through any ACP-compatible
    agent via the `[acp]` config section.
- Kiro agent integration via `kiro-cli`.
- Configurable PR comment upsert: update existing roborev PR comments instead of
    posting duplicates (`ci.upsert_comments`).

**Improvements**

- Renamed review status terminology to `closed`/`open` across CLI, TUI, and API.
    `roborev close` and `roborev fix --open` replace the legacy command/flag
    aliases (which are still accepted).
- Combined the separate Status and P/F columns in the TUI queue into a single
    Status column with color-coded states (Queued, Running, Pass, Fail, Error,
    Canceled).
- Column customization in the TUI: press `o` to reorder or toggle column
    visibility. New `column_borders`, `column_order`, and `task_column_order`
    config options.
- Mouse copy/paste in TUI content views; long stderr lines wrap in log views.
- Visual polish across TUI queue, review, and task screens: tighter column
    spacing, box-drawing separators, right-aligned elapsed column.
- Deprecated the `/roborev:address` skill in favor of `/roborev:fix`.

**Bug fixes**

- Fixed UTF-8 truncation when composing PR comments.
- Fixed command/footer parsing by trimming trailing blank lines and enforcing
    `--` separators.

**Acknowledgements**

- Thanks to [Danny Steenman](https://github.com/dannysteenman) for configurable
    PR comment upserts and UTF-8 truncation fixes.
- Thanks to [Veit Sanner](https://github.com/VeitSanner) for Agent Client
    Protocol support.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for TUI
    mouse copy/paste support, log stderr word wrapping, and spacing polish.

______________________________________________________________________

## 0.39

<small>2026-02-28</small>

**New features**

- Compact mode for better usability on short terminal windows.
- Distraction-free toggle in the TUI for a cleaner review experience.

**Bug fixes**

- Custom fix instructions now include full review context during fix generation.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for compact
    mode on short terminals, the distraction-free toggle, and review context for
    custom fix instructions.

______________________________________________________________________

## 0.38

<small>2026-02-26</small>

**New features**

- Kilo agent support via the `kilo` CLI.
- `roborev wait` accepts multiple job IDs in a single command.

**Improvements**

- TUI task view supports mouse interactions (click to select, double-click to
    view).
- `roborev update` manages the daemon lifecycle for smoother upgrades.

**Bug fixes**

- Use `ANTHROPIC_API_KEY` for the OpenCode agent in GitHub Actions workflows.
- `roborev fix` skips reviews that already have a `PASS` verdict.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for multiple
    job IDs in `roborev wait`, mouse improvements for TUI tasks, and Kilo agent
    support.

______________________________________________________________________

## 0.37

<small>2026-02-25</small>

**Improvements**

- TUI help bar restyled with two-tone key hints and aligned columns for easier
    shortcut scanning.
- Unified stream output formatting across CLI and TUI views for more consistent
    display.

**Bug fixes**

- Show the correct `roborev` version when installed via `go install`.

**Acknowledgements**

- Thanks to [Miki Tebeka](https://github.com/tebeka) for reporting the correct
    version when roborev is installed with `go install`.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    restyling the TUI help bar with aligned two-tone keys.

______________________________________________________________________

## 0.36

<small>2026-02-24</small>

**New features**

- `roborev tui --repo` and `--branch` flags to launch the TUI pre-filtered to a
    specific repository or branch. Without a value, each flag resolves to the
    current repo/branch. With `=` syntax (e.g. `--repo=/path/to/repo`,
    `--branch=feature-x`), the value is used directly. When set via flags, the
    filter is locked and cannot be changed in the TUI.
- Inline fix panel in the TUI review view: press `F` while viewing a review to
    open a fix prompt at the bottom of the screen instead of a full-screen
    modal. `Tab` toggles focus between the review content and the fix input.
    `Enter` submits, `Esc` cancels.
- Shell completions for `--agent` and `--reasoning` flags across all commands
    that accept them (`init`, `review`, `run`, `fix`, `analyze`, `refine`).
- OpenCode JSON stream support: the OpenCode agent now uses `--format json` for
    structured JSONL output, integrated into the unified stream formatter for
    consistent progress rendering.
- CI repository matching with wildcard patterns and exclusion lists. `ci.repos`
    entries now support glob patterns (e.g. `"myorg/*"`, `"myorg/api-*"`) using
    `path.Match` syntax. New `exclude_repos` field filters out matching repos,
    and `max_repos` (default: 100) caps the total expanded count. Wildcard
    results are cached for one hour.

**Improvements**

- TUI help bar uses table-based rendering for consistent column alignment across
    all views.

**Bug fixes**

- `--all-branches` now implies `--open` on `roborev fix` and `roborev refine`,
    removing the need to pass both flags.
- Patch application in git worktrees resolves the correct worktree path via
    `git worktree list`, fixing failures when the branch is checked out in a
    non-default worktree location.
- Temporary command execution uses explicit file sync and retry with exponential
    backoff to prevent intermittent `text file busy` (ETXTBSY) races on Linux.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for TUI
    repo/branch flags, help bar alignment, temp-command race fixes, shell
    completions, worktree patch-path handling, and the inline fix panel.
- Thanks to [Danny Steenman](https://github.com/dannysteenman) for CI repo
    wildcard patterns and exclusion lists.

______________________________________________________________________

## 0.35

<small>2026-02-23</small>

**New features**

- Shell completion for `roborev analyze` command types: tab-complete analysis
    type names (e.g. `roborev analyze <TAB>` suggests `refactor`, `complexity`,
    etc.).
- Persistent job logs: agent output is written to `~/.roborev/logs/jobs/` as
    NDJSON so review activity survives daemon restarts.
- Unified log viewer: `roborev log <job-id>` renders stored job output on the
    CLI, and pressing `l` in the TUI opens a scrollable log viewer with live
    polling for running jobs. `roborev log clean` removes old log files.

**Improvements**

- Test and production runtime data are isolated so `go test` runs do not pollute
    `~/.roborev/` logs or interfere with the production daemon.
- CLI and TUI streaming output uses gutter-grouped tool calls, markdown text
    wrapping, and Codex reasoning item rendering for clearer review progress.

**Bug fixes**

- Handle empty Git refs when fixing compact review jobs to prevent fix-flow
    failures. The server resolves a usable ref from the parent job's branch or
    falls back to HEAD, and the TUI shows a confirmation modal when no ref is
    available.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for analyze
    command shell completions and compact-review fix handling for empty git
    refs.

______________________________________________________________________

## 0.34

<small>2026-02-22</small>

**New features**

- `roborev ci review`: daemon-free batch reviews for CI pipelines with
    auto-detection of GitHub Actions environment variables (`GITHUB_REPOSITORY`,
    `GITHUB_REF`, `GITHUB_EVENT_PATH`).
- `roborev init gh-action`: generates a GitHub Actions workflow file with
    SHA256-verified roborev installation and agent setup.
- TUI fix jobs: press `F` on a completed review to launch a background fix in an
    isolated worktree. New Tasks view (`T`) for managing fix jobs and applying
    patches.
- CI poller auto-clone: repos in `ci.repos` no longer require a local
    `roborev init` checkout. The poller clones them automatically to
    `~/.roborev/clones/`.
- Quota-aware agent cooldown: agents that hit hard quota limits enter a timed
    cooldown (default 30 min) with automatic failover to backup agents. CI
    comments show "skipped (quota)" instead of "failed".
- Daemon activity logging for better operational visibility.

**Improvements**

- Review verdicts are stored for reuse in later review workflows.

**Bug fixes**

- Fix jobs now create worktrees at the reviewed commit instead of HEAD,
    preventing patches against the wrong revision.
- Database migration no longer crashes on databases with quoted table names from
    prior ALTER TABLE migrations.
- Missing git origin remote treated as confirmed mismatch for auto-clone instead
    of a transient error.
- Fixed a data race between `WorkerPool.Start` and `WorkerPool.Stop`.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for storing verdicts for
    later use.
- Thanks to [Alejandro Saucedo](https://github.com/axsaucedo) for adding
    `roborev ci review` and the `init gh-action` workflow generator.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    TUI-triggered fixes through background worktrees.

______________________________________________________________________

## 0.33

<small>2026-02-17</small>

**New features**

- `roborev compact` command to verify and consolidate open review findings,
    reducing false positives and merging related findings from multiple reviews
    into a single consolidated review.
- Backup-agent failover: automatically retry failed jobs with a secondary agent
    when the primary fails (e.g. fall back to Claude Code when Codex
    rate-limits).
- GitHub commit status checks: the CI poller posts pending/success/failure
    statuses on PR commits when GitHub App auth is configured.
- Ref-aware configuration: the CI poller reads `.roborev.toml` from the PR
    branch's git ref, so configuration can vary by branch.
- `--label` flag on `roborev run` for custom labels displayed in the TUI.

**Improvements**

- Consolidated review guidelines for more consistent review output across
    commands.
- Hardened CI and hook workflows for more reliable automated runs.

**Bug fixes**

- Post-rewrite hook preserves review history across rebases by remapping commit
    SHAs when patch content is unchanged.
- Skip hook upgrade checks in CI mode to avoid CI interruptions.

**Acknowledgements**

- Thanks to [Nick Strayer](https://github.com/nstrayer) for backup agent
    failover for review jobs.
- Thanks to [Hugh Brown](https://github.com/hughdbrown) for the `compact`
    command for verifying and consolidating reviews.

______________________________________________________________________

## 0.32

<small>2026-02-16</small>

**New features**

- `roborev wait` command to block until a review job completes, improving
    scripting and CI flows.
- Refine targeting flags so you can run `roborev refine` against specific
    findings.
- Unified TUI tree filter with lazy branch loading, search, and
    current-directory prioritization.

**Improvements**

- Improved TUI hint bar to make available actions clearer.
- Removed the hardcoded OpenCode model so model selection follows your
    configuration.

**Bug fixes**

- Fixed TUI Cursor cancel behavior and corrected closed/open stats display.
- Fixed agent prompt handling on Windows to avoid the 32KB command-line limit.
- Fixed refine loops so git hook failures no longer break execution.
- Stripped `CLAUDECODE` when spawning the `claude-code` agent to prevent
    environment leakage.

**Acknowledgements**

- Thanks to [Jeremy Jordan](https://github.com/jeremyjordan) for adding
    `roborev wait`.
- Thanks to [Nick Strayer](https://github.com/nstrayer) for the unified tree
    filter with lazy branch loading, search, and cwd prioritization.

______________________________________________________________________

## 0.31

<small>2026-02-11</small>

**New features**

- `roborev config` subcommands (`get`, `set`, `list`) for viewing and managing
    configuration from the CLI.
- `--branch <name>` flag on `roborev analyze` and explicit branch names in
    `roborev review --branch`.

**Improvements**

- Refreshed built-in Claude and Codex skill guides for review/refine/respond/fix
    workflows.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for skill tuneups.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    `roborev config` get/set/list subcommand.

______________________________________________________________________

## 0.30

<small>2026-02-11</small>

**New features**

- TUI renders Markdown in review output for clearer formatting.

**Improvements**

- TUI output is sanitized and escaped to prevent control sequences from breaking
    terminal rendering.

______________________________________________________________________

## 0.29

<small>2026-02-10</small>

**New features**

- `review` and `review-branch` skills for Codex and Claude to run code reviews
    from agent skills.
- `design-review-branch` skills for Codex and Claude.

**Improvements**

- Normalized skill invocation patterns for more consistent matching.
- Improved Codex stream handling with stronger merge guarding.

**Bug fixes**

- Fixed cases where the Codex agent produces no visible CLI output.
- Fixed range reviews that fail when the start point is the repository root
    commit.

______________________________________________________________________

## 0.28

<small>2026-02-10</small>

**New features**

- Server-side filtering for review/job lists.
- Automatic TUI filtering to narrow visible reviews and jobs.
- Filter metrics to show what filtering matches.

**Improvements**

- Clearer TUI command display and improved prompt navigation.

**Bug fixes**

- Prevented the daemon from inheriting `GIT_DIR` from Git hook environments.

______________________________________________________________________

## 0.27

<small>2026-02-09</small>

**New features**

- `--type` flag for `design` and `security` reviews from the CLI.
- Jump-to-top shortcut (`g`) in the TUI.
- Built-in design review skill templates for Codex and Claude.

**Bug fixes**

- Fixed review-type consistency so selected modes are applied reliably across
    commands.

**Acknowledgements**

- Thanks to [Benn Stancil](https://github.com/bstancil) for the TUI jump-to-top
    shortcut.
- Thanks to [Hugh Brown](https://github.com/hughdbrown) for the `--type` flag
    for design and security review types.

______________________________________________________________________

## 0.26

<small>2026-02-08</small>

**New features**

- CI poller that detects GitHub pull requests and queues reviews automatically.
- GitHub App integration for authenticated PR review workflows.
- Persistent CI review tracking that survives daemon restarts.
- `hide_closed_by_default` config option for the TUI.

**Improvements**

- Expanded configuration to support CI polling and GitHub App settings.
- Default Gemini model set so Gemini works without explicit model configuration.
- Hardened agent integrations for improved reliability.

**Acknowledgements**

- Thanks to [Aseem Bansal](https://github.com/anshbansal) for
    `hide_addressed_by_default`, the Gemini default model, and agent/test
    hardening.

______________________________________________________________________

## 0.25

<small>2026-02-04</small>

**New features**

- `roborev list` command for viewing stored reviews.
- `--json` flag on `roborev show` for machine-readable output.
- Color-coded Closed column in the TUI.

**Improvements**

- TUI queue view displays `JobID` instead of `ID` for clearer identification.

**Bug fixes**

- Fixed verdict detection for `Severity: Level` format.
- Fixed hook v1 to v2 upgrade by stripping `&` and documenting
    `install-hook --force`.

______________________________________________________________________

## 0.24

<small>2026-02-03</small>

**Improvements**

- Show available fixes in the `roborev fix` list.
- Fail fast when task jobs are missing a prompt.

**Bug fixes**

- Prevented wrong agent selection and duplicate reviews from the post-commit
    hook.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for the fix-list
    fixes-available feature and adding `bin/` to `.gitignore`.

______________________________________________________________________

## 0.23

<small>2026-02-02</small>

**New features**

- `/roborev:fix` skill to address multiple review findings in one pass.
- `{findings}` template variable for hook commands.

**Improvements**

- Show skill status in `roborev skills` output.
- Upgrade post-commit hook on init to keep tooling up to date.

**Bug fixes**

- Fixed post-commit hook backgrounding to avoid blocking or hangups.

**Acknowledgements**

- Thanks to [John Zila](https://github.com/jzila) for the `{findings}` hook
    command template variable.

______________________________________________________________________

## 0.22

<small>2026-01-31</small>

**New features**

- Review hooks system to run shell commands when reviews complete or fail.
- `--batch` flag on `roborev fix` for batch operation.

**Improvements**

- Rewritten README documenting the coding agent workflow.

**Bug fixes**

- Fixed hook tests for portability across environments.

______________________________________________________________________

## 0.21

<small>2026-01-30</small>

**New features**

- Cursor agent support.
- `check-agents` command to list and smoke-test available agents.
- `--open` flag on `fix` for batch fixing.
- `show --prompt` to display the prompt sent to the agent.

**Improvements**

- Improved daemon resilience and overall UX.
- Include current UTC date in review prompts for temporal context.

**Bug fixes**

- Fixed shell wildcard expansion in `analyze` when run from subdirectories.
- Prevented duplicate review jobs when enqueueing.
- Fixed branchless jobs not included when running fix.

______________________________________________________________________

## 0.20

<small>2026-01-29</small>

**New features**

- `roborev analyze` for built-in code analysis workflows.
- `roborev fix` to apply guided fixes from analysis results.

**Bug fixes**

- Fixed cosmetic issues in repo stats display.
- Fixed zero "Created" date in `roborev repo show`.

______________________________________________________________________

## 0.19

<small>2026-01-27</small>

**New features**

- Workflow-specific configuration keys and `--fast` shorthand flag.
- Branch column in the TUI with filtering support.
- `--local` flag to run reviews without starting the daemon.

**Improvements**

- Improved TUI row selection styling.

**Bug fixes**

- Fixed branch filter returning no results when fetch is limited.
- Fixed false negative verdicts when severity labels are present.
- Fixed `make install` to avoid using `go install`.

______________________________________________________________________

## 0.18

<small>2026-01-26</small>

**New features**

- `tail` command to view streaming agent output.
- Support for multiple clones running concurrently.
- Automatic terminal color adaptation for light/dark themes.

**Improvements**

- Show model name and reorganized Review screen layout.

**Bug fixes**

- Fixed `address` API and CLI to use `job_id` correctly.

______________________________________________________________________

## 0.17

<small>2026-01-25</small>

**New features**

- Configurable model selection for all agents.
- Gemini-specific preamble support for run tasks.
- TUI commit viewer, help modal, and clearer navigation feedback.

______________________________________________________________________

## 0.16

<small>2026-01-24</small>

**New features**

- Layered Escape key behavior to clear filters one level at a time.
- Gemini-specific review template with upfront summary requirement.

**Improvements**

- Renamed `prompt` command to `run` for clearer CLI usage.
- Improved daemon lifecycle management for safer start/stop.

**Bug fixes**

- Fixed TUI flickering when the queue is empty with filters applied.
- Fixed edge cases in daemon shutdown.

______________________________________________________________________

## 0.15

<small>2026-01-23</small>

**New features**

- Config hot-reload for the daemon.
- Factory Droid agent support.
- `y` hotkey to copy review content to the clipboard.
- Review metadata header in clipboard yank content.
- PowerShell installer and ARM64 builds for Windows.

**Improvements**

- Flash notifications for incomplete jobs in the TUI.
- Homebrew tap integration for easier installation.

**Bug fixes**

- Fixed multi-byte character handling in TUI text input.
- Fixed Codex agent stdin handling on Windows.

**Acknowledgements**

- Thanks to [Arthur Gerigk](https://github.com/gerigk) for Factory Droid agent
    support.

______________________________________________________________________

## 0.14

<small>2026-01-21</small>

**New features**

- TUI respond modal to capture review responses and include them in future
    prompts.

**Bug fixes**

- Fixed TUI rendering artifacts when scrolling with page up/down.

______________________________________________________________________

## 0.13

<small>2026-01-20</small>

**New features**

- PostgreSQL sync to share reviews across multiple machines.

**Improvements**

- Simplified `install.sh` and moved docs screenshots to the documentation site.
- Instruct reviewers to skip commit message review.

**Bug fixes**

- Fixed race condition that caused closed items to briefly reappear.
- Fixed markdown formatting in verdict parsing.
- Fixed `sync now` to connect automatically when the daemon is not yet
    connected.

______________________________________________________________________

## 0.12

<small>2026-01-19</small>

**New features**

- `--since` option on `roborev review` to scope reviews to recent changes.
- Gemini support for `roborev refine`.
- Copilot and OpenCode agent support.

**Improvements**

- Default `allow_unsafe_agents` to true for refine when using Claude.
- Improved TUI rendering and presentation.

**Bug fixes**

- Fixed TUI rendering glitches and layout issues.

______________________________________________________________________

## 0.11

<small>2026-01-18</small>

**New features**

- `roborev prompt` command for custom agent tasks.
- `roborev repo` command for managing tracked repositories.
- Nix flake app entry for roborev.

**Improvements**

- Claude Code compatibility for `roborev refine`.
- Expanded daemon API to support repo and prompt operations.

**Acknowledgements**

- Thanks to [Hussain Sultan](https://github.com/hussainsultan) for adding the
    Nix roborev app.

______________________________________________________________________

## 0.10

<small>2026-01-16</small>

**New features**

- `roborev skills install` command to install bundled agent skills.
- Bundled skills for Claude Code and Codex (address/respond workflows).

______________________________________________________________________

## 0.9

<small>2026-01-14</small>

**New features**

- `refine` command for automated review fixing.

**Improvements**

- Allow `roborev refine` on main with `--since`, waiting for in-progress
    reviews.
- Use configured `display_name` in the filter modal.

**Bug fixes**

- Fixed queue cursor behavior when hide-closed is active and closing from the
    review screen.

______________________________________________________________________

## 0.8

<small>2026-01-13</small>

**New features**

- Renamed `enqueue` to `review` with a cleaner CLI interface.
- `--dirty` flag to review uncommitted changes.
- `--wait` flag to keep the CLI open until review completes.

______________________________________________________________________

## 0.7

<small>2026-01-11</small>

**New features**

- `r` hotkey to rerun failed/canceled jobs or start a new review.
- `roborev stream` command for JSONL event streaming.
- `excluded_branches` and `display_name` config options.
- Nix flake for building and development.

**Improvements**

- Full commit message bodies included in review prompts.
- Clearer new release notifications.

**Bug fixes**

- Fixed git worktrees being treated as separate repositories.
- Fixed false positive "failed" reviews.

**Acknowledgements**

- Thanks to [John Zila](https://github.com/jzila) for JSONL event streaming, git
    worktree repository detection fixes, and the Nix flake.

______________________________________________________________________

## 0.6

<small>2026-01-10</small>

**New features**

- `h` hotkey to hide closed reviews.
- Branch display in the TUI review view.
- Distinct `[CLOSED]` color styling in review view.

**Improvements**

- Improved verdict parsing.
- Improved TUI height sizing and review ID display.

**Bug fixes**

- Fixed TUI height sizing display issues.

______________________________________________________________________

## 0.5

<small>2026-01-09</small>

**New features**

- Filter-by-repo modal in the TUI.
- `ROBOREV_DATA_DIR` env var to override the data directory.
- Configurable job timeout.
- TUI pagination for large review lists.
- Keyboard navigation between reviews without returning to the list.
- P/F (Pass/Fail) verdict column in the TUI queue.

**Improvements**

- TUI views fit terminal width dynamically.
- More robust executable path handling for hooks.

**Acknowledgements**

- Thanks to [Andy Hadjigeorgiou](https://github.com/andyxhadji) for configurable
    job timeouts and responsive TUI widths.

______________________________________________________________________

## 0.4

<small>2026-01-08</small>

**New features**

- `roborev update` command to check for and install updates.
- TUI notification when a new version is available.
- Husky git hook manager support.

**Improvements**

- Automatic `.git/hooks` directory creation.
- Respect `core.hooksPath` for git operations.
- Refactored post-commit hook for improved security and silent operation.
- Detect rebase state and skip reviews during rebase.

**Bug fixes**

- Fixed version comparison for dev builds.
- Fixed Windows path detection for hook locations.

**Acknowledgements**

- Thanks to [Tenzin Wangdhen](https://github.com/sinzin91) for Husky git hook
    manager support and automatic `.git/hooks` directory creation.

______________________________________________________________________

## 0.3

<small>2026-01-07</small>

**New features**

- Job cancellation with `x` key in the TUI (terminates agent subprocess).
- `uninstall-hook` command.

**Bug fixes**

- Fixed TUI selection highlight to cover the full line.
- Fixed job cancellation persistence and race conditions.
- Fixed migration handling for foreign keys and ALTER TABLE ordering.

______________________________________________________________________

## 0.2

<small>2026-01-06</small>

**New features**

- Project-specific review guidelines in `.roborev.toml`.
- Closed status tracking with a dedicated closed column and toggle.
- Prompt inspection in the TUI.
- Page up/down navigation in the TUI.
- Daemon version tracking with auto-restart on upgrade.
- Gemini CLI and Copilot CLI agent support.
- OpenCode agent support.
- Automatic retry for failed reviews (up to 3 attempts).

**Improvements**

- Optimistic updates for close toggle.
- Compact timestamp format in the TUI queue.
- Daemon version displayed in the TUI and CLI.

**Bug fixes**

- Fixed TUI queue edge cases for empty queues and navigation.
- Fixed daemon stop behavior and restart reliability.
- Fixed SQLite datetime parsing for TUI timestamps.
- Fixed retry job atomicity.

**Acknowledgements**

- Thanks to [Jonathan](https://github.com/etothexipi) for OpenCode agent
    support.

______________________________________________________________________

## 0.1

<small>2026-01-05</small>

Initial release.

- Pure-Go SQLite driver for static binaries.
- `--addr` normalization to add `http://` prefix if missing.
