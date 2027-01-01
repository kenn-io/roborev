---
type: Guide
title: Development
description: Build, test, and contribute to roborev.
generated: {by: unknown/claude-opus-5-6, at: '2026-12-28T19:28:23Z'}
---

## Getting Started

```bash
git clone https://github.com/kenn-io/roborev
cd roborev
go test ./...
make install    # Installs with version info (e.g., v0.7.0-5-gabcdef)
```

Or use `go install ./cmd/...` for quick iteration (version shows commit hash
only).

### Package builds

Package maintainers can mark a build as owned by their package manager, so users
upgrade through it instead of `roborev update`. Set
`internal/version.Distribution` to the package manager's name with a linker
flag:

```bash
go build \
  -ldflags="-X go.kenn.io/roborev/internal/version.Distribution=homebrew" \
  -o bin/roborev ./cmd/roborev
```

- `roborev update`, including `--force`, refuses to replace these builds. For
    `homebrew`, the message tells users to run `brew upgrade roborev`. For
    `docker`, it tells them to pull a newer image. Other names get a message
    naming the package.
- `roborev update --check` still reports newer releases and says to upgrade
    through the package manager.
- The terminal interface skips update checks and update notifications.
- Builds with an empty `Distribution`, the default, keep the normal update
    behavior. So do official direct downloads, which set `Distribution` to
    `kenn`.

Homebrew formulas can use the `homebrew` make target. It runs the normal build
with cgo enabled and `Distribution` set to `homebrew`:

```bash
make homebrew VERSION=1.2.3 BINDIR=/path/to/bin
```

Other `make` builds read `Distribution` from the `DISTRIBUTION` variable, which
is empty by default.

### Container image

`docker-bake.hcl` defines the release image, which the external release process
publishes as `ghcr.io/kenn-io/roborev:<version>`. Its `image` target builds a
local image, and the `oci-amd64` and `oci-arm64` targets write one OCI archive
per platform to `OCI_OUTPUT_DIR`. The targets read `VERSION` (the release tag,
such as `v1.2.3`, which `roborev version` prints), `OCI_VERSION` (the bare
version label), `REVISION`, and `BUILD_DATE`. `COMMIT` belongs to the shared
release contract; roborev does not stamp it.

`docker/release/Dockerfile` builds the web bundle and a `CGO_ENABLED=0` binary
with `Distribution` set to `docker` and no telemetry key. The runtime stage is
distroless Debian 13 with glibc: `internal/proctrack` uses purego, which links
the binary against the glibc loader even without cgo.
`docker/release/unpack-packages.sh` adds Git, tini, and the shell and tools that
hooks and agents use. It takes them from the same Debian release and needs no
emulation for a foreign architecture.

```bash
docker buildx bake image --load --set image.tags=roborev:local
```

The `release-image` CI job builds both archives, then runs the native image to
check its version, embedded web assets, user, update refusal, and that a
registered repository survives a restart. tini is PID 1, so agent subprocesses
that outlive their parent are reaped. It publishes nothing.

## Project Structure

```
roborev/
├── cmd/roborev/         # CLI entry point
├── web/                  # Native Svelte browser application
├── packages/             # Source-shipping browser component packages
├── internal/
│   ├── daemon/          # HTTP API server and worker pool
│   ├── web/             # Embedded, validated browser distribution
│   ├── storage/         # SQLite operations
│   ├── agent/           # Agent interface and implementations
│   └── config/          # Configuration loading
├── scripts/             # Install and utility scripts
└── docs/                # This documentation site
```

## Architecture

```
CLI / Agent hooks -> HTTP API -> Daemon (roborev daemon run) -> Worker Pool -> Agents
                                     |
                                     +-> SQLite DB
                                     +-> Agent Hook JSON state
```

- **Daemon**: HTTP server on port 7373 (auto-finds available port if busy)
- **Runtime info**: Daemon writes PID, address, and version to
    `~/.roborev/runtime/daemon.<pid>.json` (kit runtime store); pre-v0.57
    daemons wrote `~/.roborev/daemon.json`, which is still read for upgrade-time
    stop and cleanup
- **Workers**: Pool of 4 (configurable) parallel review workers. The daemon
    wakes idle workers when a job is queued, and they poll every 2 seconds as a
    fallback
- **Storage**: SQLite at `~/.roborev/reviews.db` with WAL mode
- **Agent Hook state**: JSON at `~/.roborev/agent-hook/state.json`

## Key Files

| Path | Purpose |
|------|---------|
| `cmd/roborev/main.go` | CLI entry point, Cobra command registration |
| `cmd/roborev/cli/` | Exit errors, command identity and client config that every command shares |
| `cmd/roborev/clitest/` | Test fixtures that command packages share: mock daemon, Git repositories, stand-in processes |
| `cmd/roborev/fix/`, `review/`, `jobs/`, `hooks/`, `setup/`, `service/`, `report/`, `data/`, `export/`, `ci/` | One package per group of commands; each package comment names its commands |
| `cmd/roborev/lifecycle/` | Choosing, starting, stopping and recovering the daemon a command talks to |
| `cmd/roborev/session/` | Root flags, daemon requests, job polling and usage reporting that commands share |
| `cmd/roborev/tui/tui.go` | Bubble Tea terminal UI entry point |
| `internal/daemonapi/` | Finding and calling the daemon: runtime records, endpoints, HTTP client, request and response types |
| `internal/daemon/server.go`, `routes.go` | HTTP API routes and handlers |
| `internal/daemon/workerpool/worker.go` | Worker pool, job processing, retry and failover |
| `internal/storage/cistore/`, `jobcost/` | Pull request panels and review attempts; job costs and token usage |
| `internal/storage/listing/` | Listing, filtering, sorting and counting jobs and repositories |
| `internal/storage/reports/` | Read-only questions about stored reviews: exports, analytics, summaries, experiment results |
| `internal/storage/migrations.go` | Numbered SQLite schema migrations |
| `internal/storage/pgsync/postgres.go` | PostgreSQL mirror and schema versioning (`internal/storage/pgsync/schemas/postgres_v*.sql`) |
| `internal/agent/agent.go`, `spec.go` | Agent interface and registry (`agent.go`); built-in agent specs, aliases and fallback order (`spec.go`; alias names also live in `internal/agentname`) |
| `internal/config/config.go` | Global/repo config structs and `Resolve*` helpers |
| `internal/prompt/prompt.go`, `prepare.go` | Prompt construction and inline vs. snapshot-file transport |
| `pkg/structuredreview/document.go` | Canonical JSON review document (public API; no `internal/` or third-party imports) |
| `pkg/client/openapi.yaml` | Canonical daemon OpenAPI contract and generated Go client |

## Adding a New Agent

The `Agent` interface is in `internal/agent/agent.go`:

```go
type Agent interface {
    Name() string
    Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error)
    WithReasoning(level ReasoningLevel) Agent
    WithAgentic(agentic bool) Agent
    WithModel(model string) Agent
    CommandLine() string
}
```

To add an agent:

1. Create `internal/agent/newagent.go` implementing `Agent` and `CommandAgent`
    (`CommandName`), so that `IsAvailable` can check the binary on `PATH`. Call
    `Register()` in `init()`.
1. Add an entry to `allAgentSpecs` in `internal/agent/spec.go` with `Name`,
    `DefaultCommand`, optional `Aliases`, and a `FallbackRank`. Ranks must be
    unique and numbered 1 to N, or roborev panics when the `internal/agent`
    package initializes; omit the rank to keep the agent out of the fallback
    order. Add `CommandOverride` and `CloneWithCommand` if the binary path is
    configurable.
1. Add the name, and any aliases, to `canonicalByName` in
    `internal/agentname/agentname.go`.
1. If the binary path is configurable, add a `<name>_cmd` field and its default
    to `internal/config/config.go`, and document it in `docs/configuration.md`.
1. Check the sites that switch on the agent name, and extend them if your agent
    shares an output format: `internal/streamfmt/decoder.go`,
    `internal/streamfmt/decoder_legacy.go`, `internal/daemon/joblog/joblog.go`,
    `internal/daemon/joblog/normalize.go`,
    `internal/daemon/workerpool/review_invocations.go` and
    `internal/tokens/schema_usage.go`.
1. If the agent can run in GitHub Actions, add it to `allowedAgents` in
    `internal/ghaction/ghaction.go`, and to the `AgentInstallCmd` switch (and
    `AgentEnvVar` if it needs an API key) in the same file. Leaving an agent
    out of `allowedAgents` is deliberate for agents that cannot run in Actions.
1. Add the agent to the `--agent` help strings in
    `cmd/roborev/setup/init_cmd.go` and `cmd/roborev/review/review.go`.
1. Add the agent to `expectedAgents` in
    `internal/agent/agent_test_assert_helpers_test.go` and to the fallback
    order in `internal/agent/spec_test.go`. If the spec has a
    `CommandOverride`, also add it to `expectedOverrides` in
    `TestAgentSpecsCommandOverrides` in the same file.
1. Document the agent in `docs/agents/index.md`, and add it to the agent lists
    in `README.md`, `docs/commands.md` and `docs/integrations/github.md`.

## Database Schema

Core tables: `repos`, `commits`, `review_jobs`, `reviews`, `responses`,
`ci_pr_batches`, `ci_pr_batch_jobs` (plus sync, panel, experiment, and search
mirror tables).

Job states: `queued` -> `running` -> `done` | `failed` | `canceled` | `applied`
| `rebased` | `skipped`.

### Migrations

- **SQLite** (`internal/storage/migrations.go`): Schema changes are numbered
    migrations recorded in `schema_migrations`. Append the next version; never
    edit, renumber, or remove a migration that has reached `main`. Migration 1
    is a frozen baseline that runs the pre-versioning `schema` and `migrate()`
    in `internal/storage/db.go`; do not change either or the helpers `migrate()`
    calls. A migration is recorded only after it finishes, so make it safe to
    rerun. The daemon refuses a database at a newer version than it knows.
- **PostgreSQL** (`internal/storage/pgsync/postgres.go` and
    `internal/storage/pgsync/schemas/postgres_v*.sql`): Keep schema changes
    minimal and update both SQLite and PostgreSQL when synced tables or columns
    change.

## Review Event Hooks

Hook dispatch lives in `internal/daemon/hookrun/hooks.go` (see
[Branch Filtering](guides/hooks.md#branch-filtering) for user configuration).

- **Central branch allowlist**: Every hook accepts an optional `branches` glob
    allowlist (`path.Match`; empty matches all branches, and a non-empty list
    fails closed on unknown branches), gated centrally in `matchBranch`.
- **CI base-branch security boundary**: `Event.Branch` is the commit's branch
    for local reviews and the PR base (target) branch for CI reviews—never the
    fork-controlled head ref, so a fork author cannot trigger hooks scoped to
    `main`. CI jobs store the base branch in `ci_base_branch` and leave `branch`
    empty so branch-scoped local flows (fix/refine discovery, fix-ref selection,
    session reuse) never treat a CI review as local work on the base branch;
    event construction merges the two via `ReviewJob.HookBranch()`.

## Bundled Skills

Embedded agent skills live under `internal/skills/`.

- **Review setup changes**: Whenever you add or change user-configurable review
    settings (custom review types, panels, subagents, review tool policies,
    binary evidence, etc.), update `roborev-setup-review`. The skill carries its
    own list of supported capabilities and does not read documentation at
    runtime.
- **CLI parity**: When modifying a CLI command with a skill counterpart (`fix`,
    `refine`, `review`, `respond`, `snooze`), keep flags, default values (such
    as `--max-iterations`), and review/fix/commit/re-review loop semantics in
    sync.
- **Source of truth and generation**: `internal/skills/derive.go` derives the
    Droid and Grok skills in memory, and writes the derived `claude/` skills
    (`roborev-fix`, `roborev-kata-swarm`, `roborev-refine`, `roborev-respond`,
    `roborev-setup-review`, `roborev-snooze`, `roborev-superpowers`), all from
    `internal/skills/codex/`. Edit `internal/skills/codex/` for derived skills
    (and both `codex/` and `claude/` for hand-maintained `roborev-review*`,
    `roborev-design-review*`, and `roborev-lookahead-review*` skills), then run
    `go generate ./internal/skills/` to regenerate the checked-in `claude/`
    variants. It also adds the new files to `shipped_files.sha256`, which lets
    an update tell an older skill from one that somebody edited. Never remove
    lines from it.

## Conventions

- **HTTP over gRPC**: Simple HTTP/JSON for the daemon API
- **No CGO in releases**: Build with `CGO_ENABLED=0` for static binaries. SQLite
    uses the pure-Go `modernc.org/sqlite` driver, so no build needs cgo or
    SQLite headers; only the race detector needs cgo
- **Test agent**: Use `agent = "test"` for testing without calling real AI
- **Isolated tests**: All tests use `t.TempDir()` for temp directories

## Testing

```bash
go test ./...              # Run all tests
go test ./internal/agent/  # Test specific package
```

Ordinary unit tests are deterministic and offline. They do not authenticate to
Codex, contact a model, or run the live skill conformance evaluation.

Write property tests with [Hegel](https://pkg.go.dev/hegel.dev/go/hegel), not
`testing/quick` or another library. Hegel has no engine for Intel Macs, so put
properties in a file with this build constraint and keep deterministic tests in
unconstrained files:

```go
//go:build (darwin && arm64) || ((linux || windows) && (amd64 || arm64))
```

Hegel shrinks a failing input and saves it under the package's ignored `.hegel/`
directory, so the next local run tries it first. With `CI=true` it uses a fixed
seed and saves nothing.

### CI on pull requests and on main

A pull request runs the logic tests once on Linux, plus lint, the API checks,
and the web checks when web files change. Every push to main also runs:

- race detection and coverage
- Windows and macOS tests
- tests behind the `integration` build tag, which start real daemons and
    services
- PostgreSQL tests

The merge queue runs the Linux race tests except `internal/daemon`, coverage,
and the PostgreSQL tests. Windows, macOS, and daemon race failures can first
show up on main.

CodeQL runs on main and weekly.

A pull request adds a suite only when it changes files that suite covers:

- Windows or macOS Go files: the Windows and macOS tests
- files with the `integration` tag: those tests, on Linux
- `internal/storage` or daemon sync files: the PostgreSQL tests

To run everything for a branch, start the CI workflow by hand:
`gh workflow run ci.yml --ref <branch>`. Do this after you change a job in
`ci.yml` that pull requests skip.

Put a test behind the `integration` tag when it builds the roborev binary or
starts a daemon, service, or container. Run the pull request tests locally with
`./scripts/ci-test-fast.sh <report-dir>`.

### CI runners

CI uses GitHub-hosted `ubuntu-26.04`, `macos-latest`, and `windows-2025`
runners. Test jobs restore a daily Go module and build cache saved by main's
test legs for each OS. The lint job restores its own daily cache saved on main:
Go build results, modules, the custom golangci-lint binary, and its analysis
results. Other jobs use the default `actions/setup-go` cache.

The exceptions are the seconds-long `CI gate`, `go-changes`, and
`Sibling pins on main` jobs. They run on the Namespace profile
`namespace-profile-linux-1cpu` so they do not wait in the GitHub-hosted queue.
That profile uses Namespace's
[Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels),
which disables workload access to Namespace features and APIs; GitHub fork
approvals, token permissions, and secrets are separate controls.

Merge queue runs also use Namespace, so that a shortage of GitHub-hosted runners
cannot hold the queue past its time limit. When the event is `merge_group`, jobs
use `namespace-profile-linux-4cpu`. Give each new job that runs in the queue the
same `runs-on` expression. Pull request checks do not test that path.

Runner selection lives in `.github/workflows/ci.yml` and
`.github/workflows/windows-migration.yml`. The PR dispatchers call the workflow
files from the same commit, so workflow changes run before merging. Run
`make check-actions` locally, then check the PR's jobs on GitHub. Changes to the
Windows migration workflow also run its migration test.

### Codex skill conformance evaluation

The opt-in live evaluation checks that ordinary natural-language review and fix
requests use Codex's native behavior without invoking roborev. It also covers
pasted findings, historical transcripts, and quoted skill mentions as native
requests, while verifying that an explicit `$roborev-fix` invocation or direct
Agent Hook instruction activates `roborev-fix` and that the exact explicit
`$roborev-review-branch` workflow activates the branch-review skill. It requires
`codex-cli` 0.144.1 or newer, authenticated plus network and model access, and
it incurs model usage:

```bash
make test-codex-skill-eval
```

Override the default model with a comma-separated comparison set:

```bash
make test-codex-skill-eval CODEX_SKILL_EVAL_MODELS='gpt-5.5,gpt-5.6-sol'
```

The live target currently requires POSIX shell startup behavior. Native Windows
skips the live evaluation before any model call. The tagged helper suite runs
without model usage; on native Windows, only its POSIX shell-resolution
preflight test skips, while the parser, execution-oracle, and process helpers
still run. Exercise the tagged offline helpers with:

```bash
go test -tags=codexeval ./internal/skills
```

To verify that the complete tagged package remains Windows-cross-compilable:

```bash
GOOS=windows GOARCH=amd64 go test -c -tags=codexeval \
  -o /tmp/roborev-skills-windows.test.exe ./internal/skills
```

The harness creates an isolated `HOME` and `CODEX_HOME`, copies the existing
Codex authentication file into that disposable home, installs the in-tree skills
there, and runs each case in a temporary git repository. Every Codex subprocess
sets `allow_login_shell=false`; isolated `.zshenv`, `BASH_ENV`, and `ENV`
startup files plus a safe `PATH` ensure global login profiles cannot reorder
command resolution. A non-login `-c` preflight proves each available supported
shell resolves the harmless roborev stub before Codex starts. Codex runs with
`workspace-write` against the disposable repository plus a separate disposable
evidence directory; the user checkout and normal agent state remain outside
those configured writable roots. The stub writes a fresh per-case sentinel
before printing its marker, so redirected or indirect execution remains
detectable without contacting the roborev daemon. The evaluation never reads or
writes the normal daemon database or review state.

### Paired review quality evaluation

This evaluation compares two roborev binaries on six synthetic cases:
vulnerable, fixed, and safe versions of two helper contracts. It reports flagged
counts, with failed or verdict-less runs included in denominators and reported
separately. Read saved reviews against the rubric to decide which flags identify
the fixture mechanism.

Build each binary from its checkout without installing it into PATH:

```bash
go build -o /absolute/path/baseline/roborev ./cmd/roborev
go build -o /absolute/path/candidate/roborev ./cmd/roborev
```

Set the absolute paths and an agent, then run the evaluation:

```bash
export ROBOREV_QUALITY_BASELINE_BIN=/absolute/path/baseline/roborev
export ROBOREV_QUALITY_CANDIDATE_BIN=/absolute/path/candidate/roborev
export ROBOREV_QUALITY_AGENT=codex
export ROBOREV_QUALITY_OUT=/absolute/path/new-output-directory
make test-review-quality-eval
```

`ROBOREV_QUALITY_MODEL`, `ROBOREV_QUALITY_REASONING`, and
`ROBOREV_QUALITY_PROVIDER` optionally pass through to the CLI.
`ROBOREV_QUALITY_REPEATS` defaults to three. `ROBOREV_QUALITY_OUT` is required
and must be an absolute path to a directory that does not yet exist; each review
or failure is saved there for inspection.

Each arm uses a separate temporary `ROBOREV_DATA_DIR` that starts with no
config.toml, so the run uses a built-in agent chosen with
`ROBOREV_QUALITY_AGENT` and the other `ROBOREV_QUALITY_*` settings. Named
`acp.<name>` agents are not supported because each arm's data directory has no
config.toml. Each arm stops its daemon when finished. The harness preserves
`HOME` and the agent's credentials. The run spends model tokens; agent tools can
read the host filesystem, and the harness does not blind the model. Use only a
trusted agent configuration. The host's Git configuration, such as attributes or
textconv drivers, still applies to both arms.

A failing verdict indicates a finding, but does not establish that it identifies
the intended mechanism. Read saved reviews against the rubric's `admissible` and
`exclude` lists. The sample is small and synthetic.

Run the offline checks with:

```bash
go test ./internal/qualityeval
```

## Building

```bash
go build ./...             # Build all
make install               # Install with version info
```

Plain `go build` and `go install` source builds contain the compilation stub and
therefore leave the browser listener disabled. `make build` and `make install`
run the validated web-asset transaction when an embedded browser application is
required.

### Shared build cache and debugging

`make` targets build and test Go code with `-trimpath`. Compiled code then
records module-relative source paths instead of absolute ones, so every clone
and git worktree shares one Go build cache. Without it, each checkout compiles
and caches its own copy of every package.

- To opt out for one command, run `make test GOFLAGS=-trimpath=false`.
- To get the same sharing from plain `go` commands outside `make`, run
    `go env -w GOFLAGS=-trimpath` once.

Trimmed binaries do not record where their source lives, so Delve needs help
finding it:

- `dlv debug` and `dlv test` inherit `GOFLAGS`. Pass
    `--build-flags=-trimpath=false` so Delve can show source. Debug builds turn
    off optimizations, so they never shared cache entries anyway.
- For `dlv exec` or `dlv attach` on a trimmed binary, start Delve from the
    repository root and run `config substitute-path -guess` (Delve 1.24 or
    newer). It maps the module path to your checkout, the standard library to
    `GOROOT`, and dependencies to the module cache.

### Browser application

The browser workspace uses Bun 1.4.4. Install the pinned dependency graph and
run its complete checks from the repository root:

```bash
bun install --frozen-lockfile
bun run web:check
bun run web:test
bun run web:test:e2e
make api-check
make web-release-check
```

`pkg/client/openapi.yaml` is the canonical OpenAPI document. Run
`make api-generate` after changing daemon routes to regenerate the document, the
DoorDash oapi-codegen Go client, and the Orval TypeScript clients.
`make api-check` verifies that these generated files match the daemon routes. Go
callers use `pkg/client` to configure the HTTP transport. Its generated raw
methods return response bodies without buffering; callers must close them.

`make web-release-check` builds the SPA, validates its Vite manifest,
temporarily stages it for Go embedding, tests the embedded release, and always
restores the tracked compilation stub.

The daemon's typed HTTP API and production JSON handling use Go's JSON v2
encoder. The Huma configuration registers this encoder in its JSON format map.
Ordinary slice fields are non-nullable collections in OpenAPI and serialize as
`[]` when empty. Use an explicit nullable representation only when `null` is
part of the API contract. Use explicit JSON field tags for case-sensitive
decoding and `omitzero` when zero-valued numbers must be omitted. JSON used for
experiment fingerprints uses deterministic encoding so map key order does not
change stored hashes.

To exercise a checkout exactly like an installed release, including the embedded
application and the normal Roborev SQLite database and configuration, build the
release-shaped binary and launch the UI through that binary:

```bash
bun install --frozen-lockfile
make build
./bin/roborev ui
```

This is intentionally different from `make web-dev`: it uses the normal Roborev
data directory, starts or restarts the normal daemon as needed, and opens the
reviews stored in the user's database. The binary remains under `bin/` and does
not replace an installed `roborev`. Because this path runs the checkout against
real state, use it only when that is the intended test.

`bun run web:test:e2e` builds and embeds the production SPA into a scratch Go
binary, seeds a synthetic SQLite database, starts a token-authenticated daemon
with no workers, and runs the review and browser-security scenarios in Chromium.
The runner uses a disposable home and data directory, restores the compilation
stub, and removes all temporary state on success, failure, or interruption.

Use `make web-dev` for full-stack development. It starts Vite and a branch-built
daemon with a disposable data directory, SQLite database, and configuration; it
never connects to the normal Roborev daemon or data directory. The runner
allocates a Vite port first and supplies that exact loopback origin to the
disposable daemon. There is no automatic development-origin relaxation. Stop the
command to terminate both processes and remove the temporary data.

## Documentation

The public docs site lives in `docs/` and is built with Zensical. The docs
source is tracked in this repository; image media is hydrated from two orphan
branches before builds:

- `docs-assets` contains curated static media such as logos, favicons, diagrams,
    Open Graph images, and integration screenshots.
- `docs-generated-assets` contains generated browser, CLI, and TUI screenshots.

The screenshot pipeline reads the normal review database only through a
read-only SQLite connection, extracts completed clean reviews from the canonical
public Roborev repository, sanitizes copied content, and runs the branch binary
against that reduced database inside Docker. See the
[screenshot pipeline guide](https://github.com/kenn-io/roborev/blob/main/docs/screenshots/README.md)
for the capture and asset publication workflow.

Install the docs toolchain and build the site:

```bash
make docs-install
make docs-build
```

Preview locally:

```bash
make docs-serve
```

Run the docs validation checks:

```bash
make docs-check
```

See
[Publishing](https://github.com/kenn-io/roborev/blob/main/docs/README.md#publishing)
in the docs maintainer guide for how the static site is built and validated.

`docs/zensical-docs.sh` also copies `index.md` and every nav-listed Markdown
document into `site/`. That keeps source-form docs available from the same
deployment as the rendered page: for example, `/docs/changelog.md` serves the
Markdown source that generated `/docs/changelog/`.

## License

MIT
