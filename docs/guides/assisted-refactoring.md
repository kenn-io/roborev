---
title: Code Analysis and Assisted Refactoring
description: Run built-in code analysis and automatically apply fixes with roborev analyze
---

Use `roborev analyze` to run structured code analysis on your files. Add `--fix`
to apply the suggested changes right away, or apply them later from your coding
agent with the [`/roborev-fix` skill](/docs/guides/agent-skills/).

```bash
roborev analyze refactor 'src/handlers/*.go'                    # Analyze files for refactoring opportunities
roborev analyze complexity --fix internal/storage/            # Analyze and automatically fix
roborev analyze duplication --per-file --fix 'internal/*.go'    # Analyze and fix one file at a time
```

## Analysis Types

Eight built-in analysis types cover refactoring and security:

| Type | Description |
|------|-------------|
| `duplication` | Finds exact and structural code duplication across files and suggests consolidation opportunities. |
| `refactor` | Identifies code smells like long functions, complex conditionals, poor naming, and tight coupling. |
| `complexity` | Looks for complex functions, deep nesting, and large conditionals, then suggests simplifications. |
| `test-fixtures` | Finds repeated test setup, duplicated mocks, and similar assertion sequences across test files. |
| `api-design` | Reviews public API surface for naming consistency, parameter ordering, and error handling patterns. |
| `dead-code` | Finds unused exports, unreachable code paths, and stale commented-out code. |
| `architecture` | Evaluates package organization, dependency flow, separation of concerns, and layering violations. |
| `security` | Finds concrete security risks such as missing permission checks, injection, path traversal, and exposed secrets. |

List available types with `roborev analyze --list`, or preview a prompt template
with `roborev analyze --show-prompt <type>`. If you have shell completions
enabled, `roborev analyze <TAB>` will suggest analysis types with descriptions.

## Scheduled analysis

The daemon can run bundled analysis periodically on changed tracked files,
including binary files. Enable it globally or for a repository. See
[Scheduled analysis](../configuration.md#scheduled-analysis) for opt-in and
configuration.

## Basic Usage

Point `analyze` at an analysis type and one or more file paths, directories, or
glob patterns:

```bash
# Analyze test files for fixture opportunities
roborev analyze test-fixtures 'internal/storage/*_test.go'

# Find duplication across a package
roborev analyze duplication cmd/roborev/

# Review API design patterns
roborev analyze api-design 'pkg/api/*.go'

# Architecture review of a directory
roborev analyze architecture internal/storage/
```

In a Git repository, passing a directory, a quoted glob, or `./...` skips files
that Git ignores, unless you also name the file itself.

Results appear in the TUI as jobs labeled with their analysis type (e.g.
`test-fixtures`, `duplication`). Use `roborev job show <job_id>` or the TUI to
read findings. You can then run `/roborev-fix` in your coding agent to address
open findings, or name specific jobs with `/roborev-fix <job_id>`.

Analysis jobs use the agent's non-agentic permissions, including when large
inputs are passed as file paths. Claude Code loads only `Read`, `Glob`, and
`Grep` and blocks MCP tools. Codex uses its read-only sandbox and, by default,
ignores user-level Codex config. The global `allow_unsafe_agents` and
`codex_sandbox` overrides still apply. With `--fix`, a separate foreground agent
gets edit access after analysis finishes.

## Branch Mode

Use `--branch` to automatically analyze files changed on the current branch
since diverging from the base:

```bash
roborev analyze refactor --branch                  # Analyze current branch
roborev analyze complexity --branch --per-file     # Per-file analysis of branch changes
roborev analyze refactor --branch --base develop   # Compare against develop
```

To analyze a different branch without switching to it, specify the branch name
with `=`:

```bash
roborev analyze refactor --branch=feature-xyz
roborev analyze duplication --branch=feature-xyz --per-file
```

To use `--fix`, check out the named branch first.

Note: use `--branch=name` (with `=`), not `--branch name`. The space-separated
form treats `name` as a positional file argument.

Branch mode automatically discovers changed files and filters out non-code files
(`.md`, `.yml`, `.yaml`, `.json`, `.toml`, `.html`, `.css`, `.scss`). File
contents are read from the git tree, not the working directory, so uncommitted
edits are not included.

## Per-File Mode

By default, all files are bundled into a single analysis job. Use `--per-file`
to create a separate job for each file:

```bash
roborev analyze complexity --per-file 'internal/storage/*.go'
roborev analyze refactor --per-file --wait '*.go'
```

With `--wait`, and without `--fix` or `--json`, roborev waits for every job. It
exits with status 1 if any job fails, is canceled, or can't have its status or
result read, even with `--quiet`. Findings and skipped jobs don't cause a
nonzero exit.

Per-file mode is useful when:

- Total file content would be too large for a single prompt
- You want analysis jobs to run in parallel across the worker queue
- You plan to fix files one at a time

## Applying Fixes from Analysis

There are two ways to apply fixes from analysis results.

### Inline with `--fix`

Add `--fix` to run analysis and then immediately invoke an agent to apply the
suggested changes:

```bash
roborev analyze refactor --fix ./...
roborev analyze duplication --fix --fix-agent claude-code src/
```

If the agent leaves changes uncommitted without making any commit, roborev exits
nonzero and leaves the analysis job open. If the agent commits only part of a
fix, the job still closes, so check `git status` for the rest.

If roborev can't queue a review of the fix commit, it prints a warning, leaves
the analysis job open, and still exits zero.

When combined with `--per-file`, files are analyzed and fixed sequentially:

```bash
roborev analyze complexity --per-file --fix 'internal/storage/*.go'
```

If an analysis or fix fails, roborev continues with the remaining files and
exits nonzero, even with `--quiet`.

### Separately from your coding agent

Run analysis first, review the results, then fix specific jobs:

```bash
# Step 1: Analyze
roborev analyze test-fixtures 'internal/storage/*_test.go'
# => Job 42

# Step 2: Review findings in TUI or with roborev job show
roborev job show 42
```

Then invoke the skill in your coding agent:

```
/roborev-fix 42
```

Without a job ID, `/roborev-fix` addresses every open review and analysis on the
current branch, so you can queue several analyses first.

## Stream Output

When `analyze --fix` runs an agent, output is formatted as compact progress
lines showing tool calls grouped with a gutter prefix:

```
│ Read   internal/gmail/ratelimit_test.go
│ Edit   internal/gmail/ratelimit_test.go
│ Bash   go test ./internal/gmail/ -run TestRateLimiter
│ Edit   internal/gmail/ratelimit_test.go
│ Grep   TODO  internal/
```

Agent text between tool calls is rendered as wrapped Markdown, adapting to your
terminal width and light/dark background.

When piped (non-TTY), raw JSON is passed through for logging or scripting:

```bash
roborev analyze refactor --fix src/ | tee fix-log.json
```

## JSON Output

Use `--json` to get job IDs without waiting for results. In both combined and
per-file mode, omit `--wait` and `--fix`:

```bash
roborev analyze refactor --json 'cmd/*.go'
```

```json
{
  "jobs": [
    {"id": 1, "agent": "codex"}
  ],
  "analysis_type": "refactor",
  "files": ["main.go"]
}
```

In `--per-file` mode, each job includes a `file` field:

```json
{
  "jobs": [
    {"id": 1, "agent": "codex", "file": "a.go"},
    {"id": 2, "agent": "codex", "file": "b.go"}
  ],
  "analysis_type": "complexity",
  "files": ["a.go", "b.go"]
}
```

## Large File Handling

When the prompt exceeds the size limit (default 200 KB), roborev gives the agent
paths to the files you named. With `--branch`, it saves the prompt to a file so
the agent reads the selected commit's code even if you have another branch
checked out.

Configure the limit in `config.toml`:

```toml
default_max_prompt_size = 204800   # bytes (default: 200KB)
```

Or per-repository in `.roborev.toml`:

```toml
max_prompt_size = 204800
```

## `roborev analyze` Flags

| Flag | Description |
|------|-------------|
| `--agent <name>` | Agent to use for analysis (default: from config) |
| `--model <model>` | Model for analysis agent |
| `--reasoning <level>` | Legacy or exact reasoning level; see [Reasoning Levels](/docs/configuration/#reasoning-levels) |
| `--branch [name]` | Analyze files changed on branch (optionally specify branch name with `--branch=name`) |
| `--base <branch>` | Base branch for `--branch` comparison (default: auto-detect) |
| `--wait` | Wait for job to complete and show result |
| `--quiet` | Suppress output (just enqueue) |
| `--per-file` | Create one job per file |
| `--fix` | Run analysis then apply fixes automatically |
| `--fix-agent <name>` | Agent for fix step (default: same as `--agent`) |
| `--fix-model <model>` | Model for fix step (default: same as `--model`) |
| `--json` | Output job info as JSON |
| `--list` | List available analysis types |
| `--show-prompt <type>` | Show the prompt template for an analysis type |

## See Also

- [Custom Agent Tasks](/docs/advanced/custom-tasks/): Ad hoc analysis with
    `roborev run`
- [Agent Skills](/docs/guides/agent-skills/): Fix findings from your coding
    agent
- [Consolidating Reviews](/docs/commands/#consolidating-reviews): Verify and
    deduplicate findings before fixing
- [Terminal UI](/docs/integrations/tui/): Browse analysis results interactively
- [Configuration](/docs/configuration/): Prompt size and agent settings
