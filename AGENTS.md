# AGENTS.md

## Purpose

This repo hosts roborev, a local daemon + CLI for AI-assisted code review. Use this guide to
navigate the codebase quickly, understand subsystem boundaries, and avoid missing adjacent
changes when working in a growing Go project.

## Start Here

- Product behavior and user-facing workflows: `README.md`
- CLI entry point and command registration: `cmd/roborev/main.go`
- Command discovery: `rg '^func .*Cmd\(' cmd/roborev`
- Daemon HTTP API and route wiring: `internal/daemon/server.go`
- Worker pool and job execution: `internal/daemon/worker.go`
- SQLite schema migrations: `internal/storage/migrations.go`
- Config loading and resolution: `internal/config/config.go`
- Prompt construction: `internal/prompt/prompt.go`
- TUI entry point: `cmd/roborev/tui/tui.go`
- Release documentation workflow: `docs/README.md`

## Documentation Style

- Write documentation for humans and agents in plain language: name who does
  what, use short sentences, and explain unfamiliar terms. Prefer bullets for
  independent facts, numbered steps for sequences, and paragraphs for rationale.
- Living architecture describes the system, not the history of implementing it.
  Separate implemented behavior, approved-but-unbuilt work, proposals, and
  historical decisions. Do not turn every document into a mandatory template.
- Organize around reader questions: purpose, what works today, responsibilities,
  how it works, rules and failure behavior, and open decisions. Use only the
  sections the topic needs. Keep detailed protocol definitions below the
  overview or in focused linked documents.
- Make the opening useful on its own. State the purpose briefly and list current
  capabilities and gaps separately; do not pack status, ownership, restrictions,
  and future work into one paragraph.
- Give each bullet one main idea. Use a small table for repeated comparisons and
  a diagram when it clarifies a relationship or sequence. Neither is required
  decoration, and a long paragraph does not become readable by adding a bullet.
- State rules directly, then explain non-obvious reasons. Preserve exact field
  names, authorization checks, failure conditions, and protocol requirements;
  simpler wording must not weaken the contract.
- Update the relevant section instead of appending a narration of the latest
  change. Give each fact one owning document and link to it elsewhere. Indexes
  should route readers, not duplicate detailed implementation status.
- Keep superseded designs outside the normal reading path in clearly marked
  historical sections or linked documents. Preserve decision rationale,
  approvals, and active exceptions, including their removal conditions.

## Architecture At A Glance

```text
CLI (roborev) -> HTTP API -> Daemon -> Worker Pool -> Agent adapters
                      |            |
                      |            -> Hooks / Activity log / CI poller
                      |
                      -> SQLite DB <-> Sync worker <-> PostgreSQL (optional)
```

- The daemon exclusively owns the local SQLite database and runs its migrations.
- Production CLI subcommands must use the generated RoboRev API client for
  database operations. Direct database opens are allowed only inside `daemon run`;
  tests may open isolated fixtures. Hold the daemon database ownership lock
  before opening SQLite until the database is closed.
- Background daemon work must not edit tracked source files in the user's checked-out working tree or apply agent changes there. Repo metadata is different: `roborev init` may update the usually tracked `.gitignore` so the configured `snapshot_dir` (default `.roborev/`) is ignored, and daemon review work may create disposable ignored snapshot artifacts there so sandboxed agents can read oversized prompts and diffs, or committed copies of changed binary files for reviews that enable `binary_evidence`, including through shared configuration. Runtime snapshot creation may also add a local `.git/info/exclude` fallback when an existing checkout is missing the ignore rule.
- Foreground agentic flows such as `roborev fix` and `roborev refine` may modify code.
- Isolated background fix work uses temporary git worktrees and stores patches in the DB.

## Package Map

| Path | Purpose | Start with |
|------|---------|------------|
| `cmd/roborev/` | Cobra CLI commands and daemon-facing client logic | `main.go`, `review.go`, `fix.go`, `refine.go`, `analyze.go`, `daemon_cmd.go` |
| `cmd/roborev/tui/` | Bubble Tea terminal UI | `tui.go`, `api.go`, `fetch.go`, `handlers.go`, `render_*.go` |
| `internal/daemon/` | HTTP server, handlers, worker pool, SSE, hooks, runtime, CI poller | `server.go`, `worker.go`, `client.go`, `runtime.go`, `ci_poller.go` |
| `internal/storage/` | SQLite models/queries/migrations, sync logic, PostgreSQL mirror | `db.go`, `models.go`, `jobs.go`, `reviews.go`, `sync.go`, `postgres.go` |
| `internal/agent/` | Agent interface, registry, command-backed implementations, ACP support | `agent.go`, `codex.go`, `claude.go`, `acp.go`, `test_agent.go` |
| `internal/sandbox/` | nono command wrapping, policy self-checks, and process cleanup | `sandbox.go`, `check.go` |
| `internal/config/` | Global config, repo config, validation, key metadata, resolve helpers | `config.go`, `keyval.go` |
| `internal/prompt/` | Review prompt builder and template loading | `prompt.go`, `templates.go`, `prompt/analyze/` |
| `internal/review/` | Daemon-free batch review, synthesis, comment sizing/formatting | `batch.go`, `synthesis.go`, `result.go` |
| `pkg/structuredreview/` | Canonical JSON review document: schema, decoding, verdict rules, and the Markdown writer. Public API that other Go modules import; keep it free of `internal/` and third-party imports | `document.go` |
| `internal/git/` | Shared git helpers for refs, diffs, branch logic, repo discovery | `git.go` |
| `internal/worktree/` | Temporary worktree creation, patch capture/apply/check | `worktree.go` |
| `internal/skills/` | Embedded Codex/Claude skill files and installer logic | `skills.go`, `internal/skills/claude/`, `internal/skills/codex/` |
| `internal/mcpserver/` | MCP tools for reading reviews and updating review and hook state; no review creation | `server.go`, `tools.go`, `backend.go`, `httpbackend.go` |
| `internal/streamfmt/` | Formatting streamed agent output for CLI and TUI | `streamfmt.go`, `render.go` |
| `internal/githook/` | Hook install/upgrade logic | `githook.go` |
| `internal/github/` | GitHub REST helpers used by CI/comment flows | `comment.go` |
| `internal/ghaction/` | GitHub Actions integration | `ghaction.go` |
| `internal/update/` | Self-update logic and release fetches | `update.go` |
| `internal/testenv/` | Test environment setup helpers | `testenv.go` |
| `internal/testutil/` | Temp git repos and shared test helpers | `git.go`, `testutil.go` |
| `docs/plans/` | Design notes for larger features | open the matching date/topic file |
| `skills/` | Human-readable skill docs shipped to agents | `README.md` and `roborev-*.md` |

## Command Map

- Review queueing and results: `review.go`, `wait.go`, `status.go`, `list.go`, `show.go`, `comment.go`, `compact.go`
- Agentic fix flows: `fix.go`, `refine.go`, `run.go`, `analyze.go`
- Daemon lifecycle and transport: `daemon_cmd.go`, `daemon_client.go`, `stream.go`, `log_cmd.go`
- Repo/bootstrap/hooks: `init_cmd.go`, `hook.go`, `repo.go`, `remap.go`
- Configuration and maintenance: `config_cmd.go`, `skills.go`, `update.go`, `version.go`, `check_agents.go`
- Automation/integration: `ci.go`, `ghaction.go`, `sync.go`
- TUI entry command: `tui_cmd.go`

## Follow The Flow

### Review path

`roborev review` typically flows through:

1. CLI validation and repo/ref resolution in `cmd/roborev/review.go`
2. Daemon startup/runtime lookup in `cmd/roborev/daemon_cmd.go` and `cmd/roborev/daemon_client.go`
3. `POST /api/enqueue` handled by `internal/daemon/server.go`
4. Job persistence in `internal/storage/`
5. Prompt building in `internal/prompt/prompt.go`
6. Agent execution from `internal/agent/`
7. Review/result persistence plus broadcasts/hooks in `internal/daemon/`

### Fix path

- `roborev fix` runs agents synchronously in the foreground from `cmd/roborev/fix.go`.
- It often discovers candidate jobs through daemon APIs, but the actual code modification happens locally.
- When behavior changes, inspect both the CLI-side flow and the job state transitions in storage.

### Refine path

- `roborev refine` is the automated review-fix-review loop in `cmd/roborev/refine.go`.
- It uses `internal/worktree/` to keep agent work isolated before applying changes back.
- If you touch refine behavior, also inspect branch validation, worktree patching, and re-review polling.

### Analyze path

- `roborev analyze` uses prompt templates from `internal/prompt/analyze/`.
- It can enqueue analysis jobs, wait on them, and optionally pass results into a fix flow.
- Changes here usually need command tests plus prompt/template coverage.

### TUI path

- TUI state/model setup: `cmd/roborev/tui/tui.go`
- HTTP requests: `cmd/roborev/tui/api.go`
- Background fetch/update logic: `cmd/roborev/tui/fetch.go`
- Input handling: `cmd/roborev/tui/handlers*.go`
- Rendering: `cmd/roborev/tui/render_*.go`
- Filtering/search/tree state: `cmd/roborev/tui/filter*.go`

## Change Impact Guide

- CLI flag or output changes usually require updates in the command file, its tests, and sometimes `README.md`.
- Daemon API changes usually require updates in `internal/daemon/server.go`, `internal/daemon/client.go`, CLI callers, TUI callers, and API/integration tests.
- Worker/job lifecycle changes usually affect `internal/daemon/worker.go`, `internal/storage/jobs.go`, status/event broadcasting, cancellation, and rerun behavior.
- Storage schema changes must stay minimal and need both SQLite and PostgreSQL consideration.
- SQLite schema changes are numbered migrations in `internal/storage/migrations.go`, recorded in the `schema_migrations` table. Append the next version; never edit, renumber, or remove a migration that has reached `main`. Migration 1 is a frozen baseline that runs the pre-versioning `schema` and `migrate()` in `internal/storage/db.go`; do not change either or the helpers `migrate()` calls. A migration is recorded only after it finishes, so make it safe to rerun. The daemon refuses a database at a newer version than it knows.
- PostgreSQL schema/versioning lives in `internal/storage/postgres.go` plus `internal/storage/schemas/postgres_v*.sql`.
- Config key changes usually touch `internal/config/config.go`, `internal/config/keyval.go`, `cmd/roborev/config_cmd.go`, and related tests.
- Agent changes usually touch the adapter file, `internal/agent/agent.go` registry/fallback logic, and tests that use `test_agent.go`.
- TUI changes rarely live in one file; expect to touch fetch, handlers, render, and tests together.
- Hook behavior spans `cmd/roborev/init_cmd.go`, `internal/githook/`, and daemon hook execution in `internal/daemon/hooks.go`.
- Review setup changes also update the `roborev-setup-review` skill. This covers custom review types, panels, subagents, review tool policies, binary evidence, and other review settings a user would configure. The skill carries its own list of what roborev supports and never reads the docs, so a feature it does not list is a feature it will not propose. Edit `internal/skills/claude/` and `internal/skills/codex/`, then run `go generate ./internal/skills/` to regenerate the other variants.
- CI/sync work often crosses daemon, storage, and config packages. Do not patch only one side.

## Runtime And Config Notes

- Daemon default address: `127.0.0.1:7373` and auto-increments if busy.
- Runtime info: `~/.roborev/daemon.json`
- SQLite DB: `~/.roborev/reviews.db` using WAL mode
- Data dir override: `ROBOREV_DATA_DIR`
- Color mode: `ROBOREV_COLOR_MODE` env var (`auto`, `dark`, `light`, `none`); `NO_COLOR=1` also supported
- Global config: `~/.roborev/config.toml`
- Repo config: `.roborev.toml` at repo root
- Config precedence is generally: CLI flags -> repo config -> global config -> defaults
- Reasoning defaults: review = `thorough`, fix = `standard`, refine = `standard`
- Repo config can include `review_guidelines`; prompt building pulls these into reviews, falling back to a repo-root `REVIEW.md` when it is unset
- `roborev init` installs or upgrades git hooks; daemon startup warns about stale hooks
- `roborev refine` is agentic and may run with unsafe capabilities depending on flags/config; use only on trusted code

## Testing

Use `testify` (`github.com/stretchr/testify`) for all test assertions. Use `require.*` for fatal preconditions and `assert.*` for non-fatal checks. Do not use raw `if`/`t.Errorf`/`t.Fatalf` patterns.

- Focused test pass: `go test ./internal/<pkg>/ -run <Name>`. CI runs the full suite (`go test -tags integration ./...`); the pre-push hooks run only the git-isolation test.
- Integration tests: `go test -tags=integration ./...`
- PostgreSQL tests: `go test -tags=postgres -v ./internal/storage/... -run Integration`
- ACP smoke tests: use the `make test-acp-integration*` targets in `Makefile`
- On Windows, repo-wide and daemon/CLI package tests can take several minutes.
  Use command wrapper timeouts of at least 10 minutes for `go test ./...` and
  at least 5 minutes for `go test ./internal/daemon` or `go test ./cmd/roborev`.
- Git hooks in this repo are managed with `prek`; run `prek install` after cloning or `make install-hooks` as a wrapper. It installs pre-commit and pre-push hooks.
- Whole-repo checks (`make lint-ci`, `make test-git-isolation`, `make markdown-ci`, `bun run web:check`, `bun run web:test`) run as pre-push hooks, so commits stay fast. Pre-commit runs only the file-scoped Renovate and Actions checks.
- Format Zensical Markdown sources with `make markdown`; prose wraps at 80 columns while tables remain unchanged. The non-mutating `make markdown-ci` check runs in the `prek` pre-push hook and CI.
- Use `prek run --all-files --hook-stage pre-push` to execute the push hooks manually. Run `make lint` only when you explicitly want golangci-lint to apply fixes.
- Useful build/lint checks: `go build ./...`, `make lint`, `make lint-ci`, `prek run --all-files --hook-stage pre-push`

Test conventions:

- Prefer fast, isolated tests that use `t.TempDir()`.
- Never locate files from a path returned by `runtime.Caller` or a stack trace;
  builds use `-trimpath`, so those paths are module-relative. Tests run from
  their package directory, so use paths relative to it. Trimmed test binaries
  also cannot fall back to the Go installation's time zone database, so test
  files that load named zones blank-import `time/tzdata`.
- Use the shared database helpers (`testutil.OpenTestDB`,
  `testutil.OpenTestDBWithDir`, or storage's `openTestDB`) for ordinary tests.
  Build databases from scratch only for initialization or migration tests.
  Reuse fixtures across sequential table cases when their records are independent.
- Use the `test` agent path to avoid calling real AI agents.
- Integration tests use `//go:build integration`.
- PostgreSQL-only tests use `//go:build postgres`.
- ACP adapter integration tests use `//go:build integration && acp`.
- Shared helpers live in `internal/testenv/`, `internal/testutil/`, and package-local `*_test_helpers*.go`.
- In tests with more than three assertions, prefer `assert := assert.New(t)` to make grouped assertions cleaner.
- Test packages that run git or use git repo helpers from `internal/testutil`
  must define `TestMain` and call `testenv.RunIsolatedMain`; the
  `test-git-isolation` pre-push hook enforces this.
- `assert.True*` / `require.True*` / `assert.False*` / `require.False*` should only be used for actual boolean values (fields, return values); never use them as comparisons (e.g., `assert.True(t, x == y)` should be `assert.Equal(t, y, x)`).
- Do not use `assert.Fail`/`require.Fail` in tests.
- Prefer `assert.Equal` for explicit expectations.
- Convert redundant `if` wrappers around assertions into direct assertions (for example, `if err != nil { require.NoError(t, err) }` should become `require.NoError(t, err)`).
- Do not replace assertions with manual control-flow (`if`, `t.Fatal*`, `t.Error*`) when a direct testify check covers the same condition.
- Enforce a no-redundant-guards policy for assertions:
  - replace `if err != nil { require.NoError(t, err, ...) }` and `if err == nil { ... } else { ... }` with direct `require.Error`/`require.NoError`/`require.NotNil` statements.
  - avoid manual `if` prechecks such as `if got != want` or `if cfg != nil`; convert to direct `assert.Equal`/`assert.NotNil` assertions.
  - remove `assert`/`require` fail helpers and `t.Fatal`/`t.Fatalf`/`t.Error` usage when a direct assertion provides the same check.
- Shell script tests must exercise observable behavior by running the script
  against controlled inputs and asserting outputs, side effects, or exit
  codes. Do not add bash tests that grep shell scripts, workflows, config
  files, or docs for expected implementation text; those checks are usually
  tautological and should be replaced with real execution, parser/tool-native
  validation, or a documented manual release check.

## Context Use

- A function that runs git or another process, calls GitHub, the daemon API
  or PostgreSQL, waits on a timer or channel, or polls takes
  `ctx context.Context` as its first parameter. Pass the nearest caller's
  context: `cmd.Context()` in Cobra commands, the handler's `ctx` or
  `r.Context()` in the daemon, and the job context in workers.
- When a caller has a context, use the helper variant that takes it, such as
  `git.GetDiffCtx` or `db.GetJobByIDContext`, not the wrapper that starts
  its own.
- Most SQLite storage methods take no context yet. Give new storage methods a
  context parameter; `noctx` skips `database/sql` calls in `internal/storage`
  only until that API is converted.
- Detach on purpose and say why in a comment. Use `context.WithoutCancel` for
  cleanup that must finish after cancellation, such as worktree removal, job
  finalization, rollbacks and canceling an abandoned review job. Hooks and
  the detached daemon process outlive the code that starts them. Start a
  `context.Background()` root only in `main`, in helper processes that tests
  launch, and where no caller context exists yet; name the gap.
- Tests use `t.Context()`. It is already canceled when `t.Cleanup` functions
  run, so cleanups use `context.WithoutCancel(t.Context())`.
- golangci-lint enforces the rest through `noctx`, `usetesting`,
  `containedctx`, `fatcontext` and govet's `lostcancel`. A stored context
  needs a `//nolint:containedctx` comment that names the lifetime it owns.

## Daemon Startup And Readiness

- Keep synchronous startup before readiness bounded. Only config validation,
  database ownership locking, structural SQLite schema invariants required for
  live queries (`schemaMigrations`, required tables such as `legacy_reviews`,
  and `AUTOINCREMENT` job-ID invariants), pre-worker snapshots, HTTP bind,
  `WriteRuntime`, and `SdNotifyReady` belong before readiness is published.
- Place data backfills, non-structural index widening or rebuilds, search
  sidecar opens and integrity checks, filesystem or git cleanup sweeps,
  telemetry queries, and remote network calls in tracked, cancellable
  background work started after readiness (`DB.RunStartupMaintenance`,
  `Server.startBackgroundStartupTasks`, `searchindex.Reconciler.Run`,
  `SyncWorker`, or `CIPoller.run`), and join them on shutdown.
- Bound git and external subprocesses invoked during background startup or sync
  with an explicit context timeout, and retry or skip cleanly on timeout so one
  stalled repository never blocks other work or shutdown.
- Keep `/api/health` `ready` scoped to whether the daemon can accept and run
  work (database ping, workers, review agents, and active CI polling without
  discovery or repository polling errors). Pending initial CI polls,
  disconnected or migrating sync, initializing search sidecars, and missing
  cost usage sources report through `healthy` and component status while
  leaving `ready` true.

## Search Shortcuts

- Commands: `rg '^func .*Cmd\(' cmd/roborev`
- Daemon handlers: `rg 'handle[A-Z]' internal/daemon`
- Job state usage: `rg 'JobStatus|job_type|review_type' internal cmd/roborev`
- Build tags: `rg '^//go:build' .`
- Config resolution: `rg 'Resolve[A-Z]|LoadRepoConfig|LoadGlobal' internal/config`
- Agent capability methods: `rg 'WithReasoning|WithAgentic|WithModel' internal/agent`
- TUI view logic: `rg 'view[A-Z]|currentView|handle.*Key' cmd/roborev/tui`

## Development Preferences

- Before adding or tightening a size, count, memory, or time limit, cite the
  actual constraint: upstream source at a pinned revision, an authoritative
  protocol requirement, or a measured failure on a representative workload.
  State the value, units, affected operation, and why that evidence requires
  that limit in the code and PR rationale. A review recommendation, a round
  number, or speculative hardening is not evidence. Do not invent limits.
- Preserve complete requested data. Memory use alone is not a defect. Reuse
  existing prompt sizing and file handoff for oversized inputs, including
  synthesis reviews. Enforce proven provider limits at the provider boundary
  without silently discarding data.
- Assemble complete prompt content before sizing it. Use the shared
  `prompt.Builder.Prepare` method for inline versus file transport; ordinary
  reviews, dirty reviews, stored prompts, and synthesis must not implement
  separate clipping, rejection, or snapshot policies.
- Use `testing/synctest` for Go timeout and retry tests. Assert behavior under
  virtual time rather than sleeps or wall-clock completion thresholds.
- Keep wall-clock `Eventually` and `Never` waits only for external work that
  `testing/synctest` cannot observe, and name that work in a comment at the
  call site. Examples include subprocesses, sockets, file locks, SQLite locks,
  PostgreSQL, and fsnotify.
- Keep changes simple; avoid over-engineering.
- Prefer Go stdlib over new dependencies.
- No emojis in code or output (commit messages are fine).
- Do not include private review data or infrastructure details in tests,
  fixtures, commit messages, PR descriptions, PR comments, issue comments, or
  public docs unless the user explicitly asks for that disclosure. This includes
  real hostnames, usernames, local paths, daemon/service names, job IDs, review
  IDs, PR numbers from private queues, database rows, log excerpts, timestamps
  tied to incidents, config contents, auth state, and machine-specific behavior.
  Use synthetic identifiers, generic provider messages, and behavior-focused
  descriptions instead.
- Never amend commits; fixes should be new commits.
- Never push/pull unless explicitly asked.
- NEVER merge pull requests.
- NEVER change git branches without explicit user confirmation. Always ask before switching, creating, or checking out branches.
- NEVER run `make install`, `go install ./cmd/roborev`, or any build/install command that writes a `roborev` binary into a user PATH without explicit user permission. Installing a development build can replace the production local daemon binary, trigger schema migrations against `~/.roborev/reviews.db`, and damage the user's live review environment.
- Release builds use `CGO_ENABLED=0`.
- Release workflow testing must not publish anything. Do not run any
  command, workflow mode, or release tool path that creates public
  releases, uploads release assets, publishes package repositories,
  updates taps, signs release artifacts for distribution, pushes tags,
  or writes to any external release channel. Use local, non-publishing
  validation that proves artifact names, checksums, and package contents.
  If a release tool cannot validate without publishing, stop and ask the
  user instead of approximating with a live publish.

## Workflow + Commits

CI uses GitHub-hosted runners. See [Development](docs/development.md#ci-runners)
for runner selection, caching, and workflow validation.

The `CI gate` job runs on a Namespace profile that uses Namespace's
[Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels),
which disables workload access to Namespace features and APIs. GitHub fork
approvals, token permissions, and secrets are separate controls.

- For multi-step tasks (for example: implement + commit + PR), complete the full requested sequence without stopping partway.
- Commit after completing each piece of work; do not wait to be asked.
- When committing, stage ALL modified files related to the work (including formatting-only and ancillary updates).
- Before committing, run `git diff` and `git status` to verify nothing is unintentionally left unstaged.
- When creating PRs, write a clean GitHub-facing summary with relevant context and links.
- End every commit message with a `Co-authored-by:` trailer naming the agent that wrote the change.
- End the pull request description with a `Model used:` line naming the model, such as `Model used: Opus 5.5` or `Model used: GPT-6.1 Sol`. Squash-merge keeps only the description, so put the `Co-authored-by:` trailer there too.
- Before opening a PR: update the zensical docs under `docs/` for any user-facing behavior or config changes, and remove superpowers working documents (`docs/superpowers/` plans/specs) from the branch — unless the user explicitly asks to retain them.
- Do not add navel-gazing PR sections for validation, testing, checks run, or
  lists of changes made. Keep PR bodies focused on reviewer-facing context,
  rationale, behavior changes, risk, and useful links; rely on the diff and
  CI/status checks for routine mechanics and validation evidence unless the
  user explicitly asks for those details.

## Before opening a pull request

- Build for a use you have. Run the change on your own repos and reviews, and
  say in the body what it did there. If nothing you use needs it yet, don't
  open it.
- Make it useful if nothing after it merges. Don't add code that works only
  once a later PR lands, or a guard for something `main` can't do yet.
- Start from what the repo already does. Find the closest command, importer,
  query, or library it already uses, extend it, and name it in the body. If it
  can't be extended, say why.
- Add only what the change uses now. Leave out options, states, paging, flags,
  and API surface until something calls them.
- Review your diff as a maintainer would: cut what `main` already does and
  anything without a caller.
- When review findings keep landing in the same code, rethink the design there
  instead of patching each one.
- Before each push, check that your schema, API, and protocol version numbers
  are still the next ones free on `main`.

## Pull requests from a fork

This section applies only to PRs opened from a fork. PRs from branches in this
repository are not limited by it.

- Keep one unreviewed PR per stack. Open the next only after a maintainer has
  reviewed the one below, even if you were asked to open the whole plan.
  Review usually reshapes a PR, and everything built on it then has to be
  rebuilt.
- Keep at most 10 PRs open. Each one waits for a maintainer, and the ones
  nobody gets to go stale. At 10, hold the next PR and tell the user. Leave
  open PRs as they are.

## Commit Messages

Commit subjects must use the Conventional Commits format. Pull requests are
squash-merged: the PR title becomes the commit subject and the PR description
becomes the commit body, so PR titles use the same format.

```text
type(scope): summary
```

The scope is optional and names the part of the project the change touches.
Use one of these types:

- `feat`: a new capability users can see or use.
- `fix`: a bug fix users can notice.
- `perf`: faster or lighter behavior users can notice.
- `refactor`, `test`, `docs`, `build`, `ci`, or `chore`: a change that leaves
  product behavior as it was.

Mark a breaking change with `!` before the colon, as in
`feat(api)!: remove the v1 endpoints`, and describe the break in a
`BREAKING CHANGE:` footer at the end of the commit body or PR description.

This format is required. Releases and release notes are generated from these
messages: the type decides whether a change appears in the notes and under
which heading, and the version bump follows the largest change since the last
release, from a breaking change to `feat` to `fix`.

## Review / Refine Guidance

- Never invoke the `roborev review` CLI command in any form unless the user
  explicitly asks for it. Use all other `roborev` CLI commands normally when
  they are appropriate for interacting with roborev. Never invoke a roborev
  skill (including `roborev-fix` or `roborev-design-review-branch`) unless the
  user explicitly asks for that skill.

When reviewing or fixing issues:

- Focus on correctness, concurrency safety, and error handling in daemon/worker code.
- For storage changes, keep migrations minimal and validate schema and queries.
- For API changes, preserve HTTP/JSON conventions.
- For daemon changes, preserve the rule that background jobs must not edit tracked source files in the checked-out working tree or apply agent changes there. The repo metadata exception is snapshot ignore setup: `.gitignore` may be updated by `roborev init`, and daemon snapshot writes may add a local `.git/info/exclude` fallback. Ignored repo-local snapshot artifacts are allowed only for oversized prompt or diff handoff and committed binary evidence, and must stay under the configured `snapshot_dir`, remain gitignored, and be cleaned up best-effort.
- When addressing review feedback, update tests if behavior changes.
- If the user pastes review findings or review text directly into the prompt, treat that as direct fix input and work from the pasted content.
- Do not invoke review-fetching skills for pasted review text unless the user explicitly asks for that skill or provides only a review/job ID that must be fetched first.
- If diffs are large or truncated, inspect with `git show <sha>`.
## Landing the Plane (Session Completion)

**When ending a work session**, you MUST complete ALL steps below. Work is NOT complete until `git push` succeeds.

**MANDATORY WORKFLOW:**

1. **File issues for remaining work** - Create issues for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **PUSH TO REMOTE** - This is MANDATORY:
   ```bash
   git pull --rebase
   git push
   git status  # MUST show "up to date with origin"
   ```
5. **Clean up** - Clear stashes, prune remote branches
6. **Verify** - All changes committed AND pushed
7. **Hand off** - Provide context for next session

**CRITICAL RULES:**
- Work is NOT complete until `git push` succeeds
- NEVER stop before pushing - that leaves work stranded locally
- NEVER say "ready to push when you are" - YOU must push
- If push fails, resolve and retry until it succeeds
