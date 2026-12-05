---
title: Development
description: Contributing to roborev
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
    `homebrew`, the message tells users to run `brew upgrade roborev`. Other
    names get a message naming the package.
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

Other `make` and GoReleaser builds read `Distribution` from the `DISTRIBUTION`
variable, which is empty by default.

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
- **Workers**: Pool of 4 (configurable) parallel review workers. The daemon
    wakes idle workers when a job is queued, and they poll every 2 seconds as a
    fallback
- **Storage**: SQLite at `~/.roborev/reviews.db` with WAL mode
- **Agent Hook state**: JSON at `~/.roborev/agent-hook/state.json`

## Key Files

| Path | Purpose |
|------|---------|
| `cmd/roborev/main.go` | CLI entry point, all commands |
| `internal/daemon/server.go` | HTTP API handlers |
| `internal/daemon/worker.go` | Worker pool, job processing |
| `internal/storage/` | SQLite operations |
| `internal/agent/` | Agent interface + implementations |
| `internal/config/config.go` | Config loading, agent resolution |

## Adding a New Agent

1. Create `internal/agent/newagent.go`
1. Implement the `Agent` interface:

```go
type Agent interface {
    Name() string
    Review(ctx context.Context, repoPath, commitSHA, prompt string) (string, error)
}
```

1. Call `Register()` in `init()`

## Database Schema

Tables: `repos`, `commits`, `review_jobs`, `reviews`, `responses`

Job states: `queued` -> `running` -> `done`/`failed`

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

Run `make test-search-mirror-growth` for the `growth`-tagged mirror and feed
checks, which use the release SQLite driver without race instrumentation.

Ordinary unit tests are deterministic and offline. They do not authenticate to
Codex, contact a model, or run the live skill conformance evaluation.

### CI runners

CI uses GitHub-hosted `ubuntu-latest`, `macos-latest`, and `windows-2025`
runners. Test jobs restore a daily Go module and build cache saved by main's
test legs for each OS. Other jobs use the default `actions/setup-go` cache. The
lint job also restores main's custom golangci-lint binary and analysis cache.

The exceptions are the seconds-long `CI gate`, `go-changes`, and
`Sibling pins on main` jobs. They run on the Namespace profile
`namespace-profile-linux-1cpu` so they do not wait in the GitHub-hosted queue.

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

The opt-in Go harness in `internal/review/quality_eval*_test.go` exercises
`prompt.Builder`, `RunAgentReview`, and `RunSynthesisAgent`. It uses two
synthetic Go mechanisms: cross-tenant invoice access and an exclusive cursor
that repeats its boundary record. Each has vulnerable, fixed, and safe
implementations. Offline behavior checks execute those exact fixture bytes.
Compact controls are measured separately; a missing finding is not proof of a
compact disposition.

Ordinary tests make no model calls. Run the offline fixture, scoring, and
transport checks with `make test-review-quality-offline`. It runs the tagged
`^TestQuality` tests and clears live and adjudication inputs:

```bash
GOMAXPROCS=2 GOFLAGS=-p=2 make test-review-quality-offline
```

Model-visible checkout paths use opaque identifiers and the review prompts do
not include case labels. Pi's read-only tools are not filesystem-sandboxed: the
harness and the output directory remain readable, and the latter contains
case-labelled prompts and streams. Run only in an environment appropriate for
the selected agent and provider.

Freeze a harness commit and its rubric before observing output. Each arm builds
from a Git export of its recorded product head, with harness files and fixture
bytes from the frozen harness head. Uncommitted changes are ignored. The export
uses the product's `go.mod` and `go.sum` and the local module cache; the harness
does not defend against a modified cache. The manifest records both heads,
harness, module-file, fixture and rubric hashes, Go build settings, model
settings, and limitations. `run.json` also records each invocation's effective
prompt and fixture hashes, results, timing and available usage. Raw streams,
complete prompts and settled documents are saved alongside it.

A live arm runs six reviews and two synthesis controls per repeat. Consolidation
is measured through `RunSynthesisAgent`, not the `compact` job. Three repeats
plan 24 invocations per arm. This incurs model usage. The initial adapter is Pi
with `zai/glm-5.3-flash` and `max` reasoning. Select a schema extension and Pi
authentication file explicitly. Only its `zai` entry is copied into a disposable
home; inherited agent account overrides and unrelated credentials are excluded.
Live runs require direct network access and default trust: proxy, CA override,
and locale environment variables are not forwarded.

Run from the committed harness checkout. Set `ROBOREV_QUALITY_HARNESS_DIR` and
`ROBOREV_QUALITY_PRODUCT_DIR` to absolute checkout paths, and set their
respective `ROBOREV_QUALITY_HARNESS_HEAD` and `ROBOREV_QUALITY_PRODUCT_HEAD` to
full commit IDs. Select an absolute, new `ROBOREV_QUALITY_OUT` directory and
explicit `ROBOREV_QUALITY_PI_AUTH` and `ROBOREV_QUALITY_PI_EXTENSION` paths.
Then run `make test-review-quality-eval`. For a baseline/candidate comparison,
repeat with a different product directory and head, keeping the harness head,
model, reasoning and repeat count fixed. Both product heads must remain
API-compatible with the selected harness commit's `internal/review` imports.
Compare fixture and prompt hashes and declare the candidate change. The harness
records failures rather than omitting them.

Every run requires a new output directory. Interrupted runs retain planned and
failed rows, cannot resume, and a new run spends its calls again. There are no
harness retries. Missing provider usage or cost remains unknown.

The frozen rubric defines scoring. Location alone never earns credit. Each
externally adjudicated finding can match at most one mechanism; repeated reports
of a known fixture mechanism count as duplicates. Unrelated legitimate extras
and false positives are counted per finding, without grouping. Unmatched or
ambiguous findings remain unjudged. Record the adjudicator and method honestly.
The harness never starts a semantic judge.

Adjudication is offline. Supply JSON with `Actor`, `Method`, and `Entries` keyed
by invocation ID. Each entry needs the exact saved `OutputHash` and `Judgments`
referring to 1-based settled finding positions:

```json
{
  "Actor": "independent-reviewer",
  "Method": "external source adjudication under the frozen rubric",
  "Entries": {
    "invoice-vulnerable-1": {
      "OutputHash": "copy the hash from run.json",
      "Judgments": [
        {
          "Finding": 1,
          "Mechanisms": ["invoice"],
          "Reason": "The finding identifies the unchecked cross-tenant read."
        }
      ]
    }
  }
}
```

Alternatively use `Category` with `legitimate_extra`, `other_false_positive`, or
`unjudged` and a source-grounded `Reason`. `Mechanisms` and `Category` are
mutually exclusive. More than one proposed mechanism remains ambiguous and earns
no credit. An invalid judgment rejects the entire file with a row-specific
error; correct it before scoring. Optional `Clarity` notes can record trigger,
actual, expected, preservation, and unsupported execution claims. They are
retained verbatim in the adjudication file, not validated or aggregated, and
never affect correctness.

```bash
ROBOREV_QUALITY_RESULTS=/tmp/quality-live/run.json \
  ROBOREV_QUALITY_JUDGMENTS=/tmp/quality-judgments.json \
  GOMAXPROCS=2 GOFLAGS=-p=2 go test -tags=qualityeval ./internal/review \
  -run '^TestReviewQualityAdjudication$' -count=1 -v
```

`run.json` must match the plan named by its manifest. The saved
`adjudicated-v4-<judgment-hash>.json` records the hash of that run and binds
judgments to the saved document bytes. Repeating an identical adjudication
reuses the result; a different result for the same judgment file is rejected.
The summary reports review misses, fixed and safe mechanism false positives
separately, review duplicates, synthesis duplicates, synthesis loss, legitimate
extras, other false positives, and unjudged counts. Failed and pending runs stay
in planned denominators. Unknowns widen point bounds and 95% Wilson intervals.
These intervals describe variability conditional on two synthetic mechanisms;
repeats may be correlated. This small suite does not establish universal review
precision or prove an unexecuted reproduction.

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

Deploying needs a Vercel link in the `docs/` directory, because the deploy
uploads that directory:

```bash
vercel link --cwd docs
```

`docs/vercel.json` supplies the build settings. See
[Publishing](https://github.com/kenn-io/roborev/blob/main/docs/README.md#publishing)
in the docs maintainer guide for the project setup.

The build wrapper also copies `index.md` and every nav-listed Markdown document
into `site/`. That keeps source-form docs available from the same deployment as
the rendered page: for example, `/changelog.md` serves the Markdown source that
generated `/changelog/`.

Deploy committed docs changes with:

```bash
scripts/update-docs.sh
```

The helper updates and pushes `docs-generated-assets`, hydrates both asset
branches, builds the docs, runs `make docs-check`, and deploys through Vercel.
For the direct Vercel deploy step only, use:

```bash
make docs-deploy
```

`make docs-deploy` runs `vercel deploy docs --prod`.

## License

MIT
