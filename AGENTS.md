# AGENTS.md

## Overview & Architecture

**roborev** provides continuous, local-first AI code review for developers and AI coding agents. Rather than waiting for pull-request review, roborev reviews commits asynchronously in the background as code is written so defects surface in seconds while context is fresh. Two automation layers close the loop: git post-commit hooks enqueue reviews without blocking commits, and agent hooks (`roborev agent setup`) surface open findings back into active coding-agent sessions. Users can also inspect reviews, panels, and history through the CLI, Bubble Tea TUI, embedded Svelte browser UI, or MCP server, and address findings via foreground `roborev fix`/`refine` or isolated background fix jobs.

```text
CLI / TUI / Browser UI / Agent Hooks / MCP
                    |
            HTTP/JSON API (pkg/client, OpenAPI)
                    v
         Daemon (roborev daemon run)
          |         |           |
          |         |           +-> Hooks, SSE events, CI poller (GitHub/GitLab)
          |         +-> Worker Pool -> Agent adapters (Codex, Claude, Gemini, ACP, ...)
          |                               └-> Isolated git worktrees (background fix jobs)
          +-> SQLite (~/.roborev/reviews.db) <-> Sync worker <-> PostgreSQL (optional)
```

- **Clients (`cmd/roborev/`, `cmd/roborev/tui/`, `web/`, `internal/mcpserver/`)** are thin HTTP/JSON consumers talking to the daemon through the OpenAPI-generated Go (`pkg/client/`) and TypeScript clients.
- **Daemon (`internal/daemon/`)** is the single local coordinator (loopback `127.0.0.1:7373` by default, publishing runtime info to `~/.roborev/runtime/daemon.<pid>.json`). It owns SQLite, dispatches a parallel worker pool, streams live agent output, runs review hooks, polls CI PRs, serves the embedded browser UI on a separate loopback listener, and optionally syncs history with PostgreSQL.
- **Prompts, agents, and structured reviews (`internal/prompt/`, `internal/agent/`, `internal/review/`, `pkg/structuredreview/`)** assemble full review context (diffs, repo `review_guidelines` or `REVIEW.md`, prior reviews, responses), run pluggable CLI/ACP agents (optionally sandboxed via `internal/sandbox/`), and normalize findings into the canonical `pkg/structuredreview` JSON document and Markdown rendering.

Keep changes minimal, rely on linters and hooks (`prek`, `make lint-ci`, `make markdown-ci`, `make docs-check`) for mechanical enforcement, and read the owning guide before editing a specialized area.

## Where to Read Next

| When touching... | Read first |
| --- | --- |
| Product behavior, CLI commands, configuration | [README.md](README.md), [Commands](docs/commands.md), [Configuration](docs/configuration.md) |
| Domain terminology (logical review, panel, experiment arm) | [CONTEXT.md](CONTEXT.md) |
| Repo layout, key files, adding an agent, OpenAPI (`make api-generate`), browser UI, CI runners | [Development guide](docs/development.md) |
| SQLite and PostgreSQL schema migrations | [Migrations](docs/development.md#migrations), `internal/storage/migrations.go` |
| Bundled skills (`roborev-setup-review`, CLI parity, `go generate ./internal/skills/`) | [Bundled Skills](docs/development.md#bundled-skills) |
| Docs writing style, site builds, screenshots, release docs, docs publishing | [docs/README.md](docs/README.md), [Writing and Style](docs/README.md#writing-and-style) |
| Trust model and opt-in authenticated surfaces (`auth_key`, `[daemon_tls]`, web UI, `[remote]`) | [.roborev.toml](.roborev.toml), [Request Signing](docs/advanced/request-signing.md) |

## Core Architectural & Safety Boundaries

- **Single daemon owns SQLite**: To avoid cross-process WAL/migration races, the daemon exclusively owns `~/.roborev/reviews.db` and holds its ownership lock (`cmd/roborev/daemon_database.go`) from before opening SQLite until close. Production CLI subcommands must talk to the daemon through `pkg/client/`; direct database opens are allowed only inside `daemon run` and isolated test fixtures.
- **Background daemon never mutates the user's working tree**: Because daemon reviews run asynchronously while developers and agents continue editing code, background jobs must not edit tracked source files or apply agent changes in the checked-out working tree. Only two repo-metadata exceptions exist:
  1. `roborev init` may update `.gitignore` for `snapshot_dir` (default `.roborev/`), and daemon reviews may write disposable ignored snapshot files there for oversized prompts/diffs or committed copies of changed binary files when `binary_evidence` is enabled (including via shared config), adding a `.git/info/exclude` fallback if missing and cleaning up best-effort.
  2. Daemon startup may repair roborev-managed git hooks in registered repos only when the hooks directory and managed symlink targets resolve inside the repo's git dir or common git dir (any other `core.hooksPath` is warn-only).
  Foreground `roborev fix`/`refine` may edit code directly; background `fix` jobs run in isolated temporary git worktrees (`internal/worktree/`) and store patches in SQLite until the user applies them.
- **Prompt completeness and evidence-backed limits**: Silent truncation hides real bugs from reviewers, and memory use alone is not a defect. Assemble complete prompt content first, then use `prompt.Builder.Prepare` for inline vs. snapshot-file transport across ordinary, dirty, stored-prompt, and synthesis reviews—no separate clipping, rejection, or snapshot policies. Enforce proven provider limits at the provider boundary without silently discarding data. Never add or tighten size, count, memory, or time limits without citing an upstream source at a pinned revision, protocol requirement, or measured failure (value, units, operation, rationale in code and PR).
- **MCP and public package boundaries**: `internal/mcpserver/` reads reviews and updates review/hook state only—it never creates reviews, keeping review scheduling under explicit CLI/hook/daemon control. `pkg/structuredreview/` is a public Go module API imported by external repositories, so keep it free of `internal/` and third-party imports.
- **Append-only storage migrations**: SQLite migrations in `internal/storage/migrations.go` are recorded only after completion, so write them to be safe to rerun. Never edit, renumber, or remove migrations on `main`; never alter Migration 1's frozen baseline (`schema`/`migrate()` in `internal/storage/db.go`); keep `internal/storage/schemas/postgres_v*.sql` aligned when synced schema changes.
- **TUI terminal safety**: Commit messages, PR content, and agent output are untrusted for terminal rendering; sanitize strings before display via `stripControlChars()` (table cells), `sanitizeForDisplay()` (multi-line), and `sanitizeEscapes()` (streaming lines).
- **Private data boundary**: Never include private review data or infrastructure details (real hostnames, usernames, local paths, service names, job/review IDs, private-queue PRs, DB rows, logs, incident timestamps, config/auth state, machine-specific behavior) in tests, fixtures, commits, PRs, issues, or public docs unless explicitly asked. Use synthetic data and behavior-focused descriptions.
- **No live installs or publishing**: Never run `make install`, `go install ./cmd/roborev`, or anything writing `roborev` into a user PATH without explicit permission—overwriting the live daemon binary can trigger irreversible migrations against the user's `~/.roborev/reviews.db`. Keep release validation local and non-publishing (never create releases, upload assets, publish packages/taps, sign distribution artifacts, or push tags; stop and ask if local validation is impossible).

## Build and Test

- **Toolchain & trimmed builds**: Go 1.27+ (`go.mod`); releases build with `CGO_ENABLED=0` using pure-Go `modernc.org/sqlite`. `make` sets `-trimpath` so clones and worktrees share one build cache: never locate files via `runtime.Caller`/stack traces (use package-relative paths), and blank-import `time/tzdata` in `_test.go` whenever a test loads a named time zone.
- **Go tests**: Run focused tests with `go test ./internal/<pkg>/ -run <Name>`. Use `agent = "test"`, `t.TempDir()`, and shared DB helpers (`testutil.OpenTestDB*` / storage's `openTestDB`); build DBs from scratch only for init/migration tests, and reuse fixtures across independent table cases. On Windows, allow ≥10m for `go test ./...` and ≥5m for `./internal/daemon` or `./cmd/roborev`.
- **Test cleanup order**: Stop a worker, watcher, or server and wait for it to exit in a `t.Cleanup` registered after the cleanups that remove its temp directory and close its database, so it runs before them. Remove that directory and close that database in a `t.Cleanup` too, since a `defer` runs before every cleanup.
- **Other suites**: `go test -tags=integration ./...`, `make test-postgres`, `make test-acp-integration*`; browser app (Bun 1.4.4): `bun run web:check`, `bun run web:test`, `bun run web:test:e2e`, `make web-release-check`.
- **API, lint, docs, hooks**:
  - `make api-generate` / `make api-check` after daemon route or schema changes.
  - `make lint-ci` (use `make lint` only when you want auto-fixes).
  - Follow [Kit’s OKF profile](https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md) for Markdown. Stage new files, then run `make frontmatter` to check changes against HEAD. Update `generated.by` and `generated.at` for meaningful edits.
  - `make markdown`, `make markdown-ci`, `make docs-check`, `make check-links`.
  - `prek` (`make install-hooks`): `prek run` (pre-commit) and `prek run --all-files --hook-stage pre-push` (`lint-ci`, `test-git-isolation`, `markdown-ci`, web checks).

## Code Conventions

- **Style**: Keep changes simple, prefer Go stdlib over new dependencies, and omit emojis from code and output (commit messages are fine).
- **Contexts**: Functions running git/subprocesses, calling GitHub/daemon API/PostgreSQL, or waiting/polling take `ctx context.Context` first and forward the nearest caller context (`cmd.Context()`, `r.Context()`, job context) via context-taking helpers (`git.GetDiffCtx`, `db.GetJobByIDContext`). Give new SQLite storage methods a `ctx` parameter. Detach with `context.WithoutCancel(ctx)` and a comment for post-cancel cleanup (worktree removal, finalization, rollbacks, `t.Cleanup`); start `context.Background()` only in `main`, test helper processes, or where no caller context exists yet (comment the gap).
- **Tests**: Use `testify` (`require.*` for fatal preconditions, `assert.*` for checks; `assert := assert.New(t)` when >3 assertions); avoid raw `if`/`t.Errorf`/`t.Fatalf` or `assert.Fail`/`require.Fail`. Git-using test packages must call `testenv.RunIsolatedMain` in `TestMain` (`make test-git-isolation`). Use `testing/synctest` for timeout/retry tests; keep wall-clock `Eventually`/`Never` only for external work `synctest` cannot observe (subprocesses, sockets, file/SQLite locks, PostgreSQL, fsnotify) and name it in a comment. Shell script tests must run the script on controlled inputs and assert observable behavior—never grep scripts, workflows, configs, or docs.
- **Bundled skills**: Update `roborev-setup-review` for user-configurable review settings (it carries its own capability list and never reads docs), keep CLI-counterpart skills aligned with CLI flags/defaults/loop order, edit canonical sources, and run `go generate ./internal/skills/` ([Bundled Skills](docs/development.md#bundled-skills)).

## Review / Refine Guardrails

- Never invoke `roborev review` in any form or any roborev skill (e.g., `roborev-fix`, `roborev-design-review-branch`) unless explicitly asked; other `roborev` CLI commands are fine.
- Treat review findings or review text pasted into the prompt as direct fix input; do not invoke review-fetching skills unless explicitly asked or given only a review/job ID to fetch.

## Git & PR Rules

1. Complete multi-step tasks (implement + commit + PR) in full without stopping partway.
2. Commit after each piece of work; stage all related changes (including formatting/generated files), check `git diff` and `git status`, and never amend commits.
3. Never push/pull unless explicitly asked (or needed to open a requested PR). **Never merge PRs.** **Never switch, create, or check out git branches without explicit confirmation.**
4. Run `prek run` before committing and `prek run --all-files --hook-stage pre-push` before pushing.
5. Use Conventional Commits (`type(scope): summary`; `feat`/`fix`/`perf` or non-product `refactor`/`test`/`docs`/`build`/`ci`/`chore`; `!` + `BREAKING CHANGE:` footer for breaks) for commits and PR titles (PRs squash-merge and drive releases).
6. End every commit with `Co-authored-by:` naming the agent; end every PR description with `Model used: <model>` and `Co-authored-by:`.
7. Keep PR bodies concise and reviewer-focused (context, rationale, behavior changes, risk, links); omit routine test/lint/validation checklists unless asked.
8. **Before opening a PR**: update `docs/` for user-facing changes; remove `docs/superpowers/` unless retained; verify schema/API/protocol versions against `main`; build for a real use (run on your repos/reviews and note what it did); make the PR useful standalone; extend existing commands/queries/libraries (or say why not); omit unused flags/options/API surface; cut dead code and rethink designs when review findings cluster.
9. **Fork PRs only**: at most 1 unreviewed PR per stack and 10 open PRs total; hold further PRs and tell the user.
