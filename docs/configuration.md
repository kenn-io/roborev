---
last_edited: 2026-11-19
title: Configuration
description: Configure roborev behavior globally and per-repository
---

roborev uses a layered configuration system. Settings are resolved in this order
(highest to lowest priority):

1. **CLI flags** (`--agent`, `--model`, `--reasoning`)
1. **Experiment overlay** for an enrolled review
1. **Per-repo** `.roborev.toml` in your repository root
1. **Project defaults** in global `projects` tables, matched by Git remote
1. **Global** `~/.roborev/config.toml`
1. **Defaults** (auto-detect agent, thorough reasoning for reviews)

## Validation scope

Client commands retain their configured workflow settings when an unrelated
`[web]`, `[remote]`, `[search]`, `[budget]`, or CI installation setting is
invalid. Commands that read settings print a warning naming each invalid daemon
section on stderr once per run. Shell completion, the post-commit hook, agent
hooks, and the TUI stay silent. For example, an unavailable
`web.auth_token_file` does not prevent
`roborev config get hook_timeout_seconds --global` from returning its value.
Malformed TOML and values with the wrong TOML type still fail to load.

Daemon startup, configuration reloads, `roborev doctor`, and
`roborev config validate --global` still reject invalid daemon settings. A
failed reload keeps the previous configuration. `roborev config set --global`
can repair an invalid setting, but rejects a write that leaves any daemon
section invalid and keeps the file unchanged.

## CI comment display

The GitHub daemon poller accepts `[ci] comment_max_findings` (integer, default
`0` for unlimited), `comment_when_clean` (boolean, default `true`),
`comment_show_all` (boolean, default `false`), and `comment_min_confidence`
(optional finite number from `0` to `1`, unset globally disables filtering). An
unset repo floor inherits the global floor. Set it to `0` to disable filtering
for that repo. The floor uses confidence recorded by synthesis. Findings with no
stored score remain visible. Synthesis is instructed to use `0.5` when no source
scored a finding, so a floor above `0.5` can hide it. With
`comment_when_clean = false`, an empty comment can be suppressed even when the
stored review has findings. Negative caps and invalid confidence floors are
rejected during loading, saving, and reloading. These settings affect
synthesized GitHub comments and preserve complete stored reviews, verdicts, and
prompts. Prose is uncapped. `comment_show_all` also applies to structured GitHub
comments from `roborev ci review`, including raw fallback comments. See
[Comment display policy](/docs/integrations/github/#comment-display-policy) for
filtering, complete review retrieval, silent upsert, and status permissions.

## The `config` Command

The `roborev config` command lets you inspect and modify configuration from the
command line, similar to `git config`. It works with both global and per-repo
config files.

### Get a value

```bash
roborev config get default_agent              # merged value for this repo
roborev config get default_agent --global     # global config only
roborev config get review_agent --local       # repo config only
roborev config get sync.enabled               # nested keys use dot notation
```

Without `--global` or `--local`, `config get` and `config list` combine global,
project, and repo settings for each key. They don't follow fallbacks to other
keys. For example, if you set only `review_model`,
`config get review_model_high` prints an empty line and `config list` omits
`review_model_high`, even though a review may use `review_model`.

`get acp` and `get budget.agent_costs` print the whole table; `list` shows
individual entries.

Most empty values in `.roborev.toml` count as unset. `exclude_patterns`,
`review_guidelines`, `hooks`, `experiments`, `review.types`, `review.subagents`,
and `review.panels` combine the repo and global values.

The raw value is printed to stdout for easy piping, except `auth_key`, which is
masked.

### Set a value

```bash
roborev config set default_agent codex --global
roborev config set max_workers 8 --global
roborev config set review_agent claude-code    # defaults to --local
roborev config set sync.enabled true --global
roborev config set ci.repos "org/repo1,org/repo2" --global
```

Without `--global` or `--local`, `set` defaults to writing the repo config
(`.roborev.toml`). You must be inside a git repository for local writes.

Global writes preserve comments and unknown settings. If the value is invalid or
the edit would overwrite another setting, the command leaves the file unchanged.

Values are automatically coerced to the correct type:

| Config type | Input format | Example |
|-------------|-------------|---------|
| string | as-is | `codex` |
| integer | decimal number | `8` |
| boolean | true/false, 1/0 | `true` |
| string array | comma-separated | `"org/repo1,org/repo2"` |

In `auto_design_review.trigger_paths`, `auto_design_review.skip_paths`, and
`schedule.paths`, commas inside braces belong to the glob. For example,
`**/*.{proto,thrift},docs/**` sets two patterns.

Writes are atomic (temp file + rename) and preserve file permissions: `0600` for
global config (which may contain secrets) and `0644` for repo config.

!!! note

    Some keys are scoped to one file. For example, `server_addr` is global-only and
    cannot be set with `--local`. The command will tell you if a key doesn't belong
    in the scope you chose.

### List all values

```bash
roborev config list                    # merged config
roborev config list --global           # global config only
roborev config list --local            # repo config only
roborev config list --show-origin      # show where each value comes from
```

The `--show-origin` flag adds a column showing where each value comes from:
`local`, `project`, `global`, `default`, or `local+global` when both files
contribute:

```
global        default_agent     codex
local         review_agent      claude-code
project       review_model      gpt-5.6-sol
local+global  exclude_patterns  vendor/,dist/
default       max_workers       4
```

With `--global` or `--local`, every row shows `global` or `local`.

!!! note

    Merged `get` and `list` read the checked-out `.roborev.toml` and `REVIEW.md`.
    Commit and range reviews can differ: they read `exclude_patterns` and
    `review_guidelines` from the default branch's `.roborev.toml`, or the
    checked-out one if that branch has none, and `REVIEW.md` from the default
    branch.

Sensitive values (API keys, database URLs) are automatically masked in list
output, showing only the last 4 characters.

### Validate configuration

```bash
roborev config validate              # merged global and repo configuration
roborev config validate --global     # global configuration only
roborev config validate --local      # repo configuration only
```

Validation checks ordinary configuration values and materializes experiment
overlays before any review is queued. The merged command also checks repository
enablement overrides against their global experiment definitions. All complete
experiment definitions are checked, including disabled experiments, so a new
definition can be validated before it is enabled.

Validation also catches values that roborev would otherwise replace with a
default, such as an `agent_quota_cooldown` of `"5 minutes"`. Unknown keys print
a warning on stderr and don't fail validation.

It loads the template and include files of custom review types and reports
missing files and template errors. `--global` skips repository-relative files.

## Project Defaults by Git Remote

To use a different review model or reasoning level for selected projects without
editing each checkout, add project tables to `~/.roborev/config.toml`:

```toml
review_model = "gpt-5.6-luna"

[projects."github.com/example/project-a"]
review_model = "gpt-5.6-sol"
review_reasoning = "medium"
display_name = "Project A"

[projects."github.com/example/project-b"]
review_model = "gpt-6-astra"
display_name = "Project B"
```

Edit these tables directly in TOML; `config set` does not traverse project map
entries. Put top-level settings before the tables, as required by TOML.

The table key is `host/owner/repository`, without a URL scheme, SSH username, or
`.git` suffix. Matching uses `origin`, falling back to another remote when there
is no origin. SSH and HTTPS URLs match the same key. Hostnames are lowercase;
repository paths are case-sensitive. For example,
`git@github.com:example/project-a.git` and
`https://github.com/example/project-a.git` both match the first entry above.
Repositories with only local-path remotes do not match these tables.

Every checkout with that remote receives the same project settings, including
linked worktrees created from a bare repository. Matching does not depend on the
checkout directory name, branch name, or `.roborev-id`. The optional
`display_name` groups these checkouts under one project name in the TUI and its
repository filter. An explicit repository `display_name` takes precedence.

By default, project `review_model` applies to ordinary reviews at every
reasoning level, including reviews from hooks and default-type panel/CI members
that inherit a model. CLI models, experiment overrides, repository models, and
explicit panel member models keep their priority. The project model takes
precedence over global `review_model_<level>`, `review_model`, and
`default_model`. Unmatched projects keep the general global defaults. Other
standalone workflows (such as fix, security, and design) retain their existing
settings.

Project `review_reasoning` supplies a default for reviews, including `--local`
and CI. CLI reasoning, repository settings, experiment overrides, custom review
type reasoning, and pinned panel member reasoning keep their priority. It takes
precedence over general global review reasoning. CI retains its existing
`thorough` default for unmatched projects. Both exact effort names (`low`,
`medium`, `high`, `xhigh`, `max`) and legacy levels (`fast`, `standard`,
`thorough`, `maximum`) are accepted. The effective reasoning level also selects
reasoning-specific model settings when no model is pinned.

### Overriding Panel Models

A panel can pin a model on each member, so changing `default_model` or a project
default alone will not change those members. To use a different model for all
primary reviewers of selected projects, explicitly enable the override:

```toml
[projects."github.com/example/project-a"]
review_model = "gpt-5.6-sol"
override_panel_models = true
synthesis_model = "gpt-6-astra" # Optional, independent synthesis override
review_reasoning = "medium"
override_panel_reasoning = true
synthesis_reasoning = "medium" # Optional, independent synthesis override
```

`override_panel_models = true` makes the project `review_model` take precedence
over individual panel member models and workflow defaults, including member
models supplied by repository configuration or experiments. It applies to every
review type, including security, design, and custom types, in both local and CI
panels. The daemon CI poller's review matrices and automatically added design
members follow the same policy. Enabling it without a nonempty project
`review_model` is an error.

The separate project `synthesis_model`, when set, overrides a panel's explicit
`synthesis_model` or the CI synthesis setting. It does not require
`override_panel_models`. When omitted, synthesis keeps its existing resolution;
changing reviewer models alone does not change synthesis.

Daemon-free `roborev ci review` also honors the project `synthesis_model`, ahead
of global `[ci].synthesis_model`, in GitHub and GitLab CI runs. An explicit
`--synthesis-model` flag overrides both. If none is set, it leaves synthesis
model selection to the agent.

`override_panel_reasoning = true` similarly forces the project
`review_reasoning` across panel members of every type, including pinned member
reasoning, CI matrices, and automatically added CI design reviews. It requires a
nonempty project `review_reasoning`. Explicit CLI reasoning keeps priority in
daemon-free CI reviews.

Project `synthesis_reasoning` independently overrides panel and CI synthesis
reasoning, including a panel's own `synthesis_reasoning` and daemon-free
`roborev ci review`. It does not require `override_panel_reasoning`. When
omitted, synthesis keeps its existing reasoning selection.

These settings change models and reasoning, not agents or providers. Use a model
accepted by each affected agent when overriding a mixed-agent panel. Backup
models retain their existing failover behavior. Settings for other projects are
unaffected.

## Per-Repository Configuration

Create `.roborev.toml` in your repository root to customize behavior for that
project.

```toml
agent = "gemini"                  # AI agent to use
model = "gemini-3-flash-preview"  # Model override for this repo
review_context_count = 5   # Earlier reviews to include as context (0 disables)
display_name = "backend"   # Custom name shown in TUI (optional)
excluded_branches = ["wip", "scratch"]  # Branches to skip automatic reviews on
excluded_branch_patterns = ["worktree-agent-*", "release/*"]  # Branch globs to skip for automatic post-commit reviews

# Legacy levels: fast, standard, thorough, maximum
# Exact agent efforts: low, medium, high, xhigh, max
review_reasoning = "thorough"  # For code reviews (default: thorough)
refine_reasoning = "standard"  # For refine command (default: standard)

# Severity filtering
review_min_severity = "medium"  # Low findings are reported but do not fail reviews
fix_min_severity = "medium"     # Skip low-severity findings in fix
refine_min_severity = "medium"  # Skip low-severity findings in refine

# Session reuse (experimental)
reuse_review_session = true     # Resume prior agent sessions on same branch

# Auto-close passing reviews
auto_close_passing_reviews = true

# Project-specific review guidelines
review_guidelines = """
No database migrations needed - no production databases yet.
Prefer composition over inheritance.
All public APIs must have documentation comments.
"""

[kata_context]
mode = "current"   # off (default), current, or open
max_chars = 50000
```

### Per-Repository Options

| Option | Type | Description |
|--------|------|-------------|
| `agent` | string | AI agent to use for this repo |
| `model` | string | Model to use (overrides global `default_model`) |
| `display_name` | string | Custom name shown in TUI |
| `review_context_count` | int | Number of earlier reviews to include as context. Overrides the global value; `0` turns context off for this repo, but a range review still includes reviews of the commits inside it |
| `isolate_reviews` | bool | Run committed reviews in daemon-owned detached checkouts. Overrides the global setting; see [Isolated Review Checkouts](#isolated-review-checkouts) |
| `review_avoid_author_agent` | bool | Use the backup agent when the review agent wrote the commits. Overrides the global setting. See [Avoid the Author's Agent](#avoid-the-authors-agent) |
| `excluded_branches` | array | Branches to skip automatic reviews on |
| `excluded_branch_patterns` | array | Whole-name branch globs to skip automatic post-commit reviews on |
| `excluded_commit_patterns` | array | Commit message substrings to skip automatic reviews on (case-insensitive) |
| `exclude_patterns` | array | Filenames or glob patterns to exclude from review diffs for this repo |
| `post_commit_review` | string | Post-commit hook behavior: `"commit"` (default) or `"branch"` |
| `post_commit_batch_size` | int | Number of commits to accumulate before an automatic post-commit review. Values below `2` disable the count threshold. Repo value overrides the global value |
| `post_commit_quiet_period` | string | Time without a new commit before reviewing a pending batch, such as `"5m"`. Empty or `"0"` disables the timer. Repo value overrides the global value |
| `hook_timeout_seconds` | int | Override the post-commit hook request timeout for this repo, in seconds. Useful for large repos where the daemon's enqueue git calls are slow. Read filesystem-only from this checkout's `.roborev.toml` (a linked worktree without its own file does not inherit the main checkout's value). Zero or negative values inherit the global / platform default |
| `auto_close_passing_reviews` | bool | Automatically close reviews that pass, including reviews whose findings all fall below `review_min_severity` |
| `review_reasoning` | string | Reasoning level for reviews. See [Reasoning Levels](#reasoning-levels) |
| `refine_reasoning` | string | Reasoning level for refine. See [Reasoning Levels](#reasoning-levels) |
| `analyze_agent` | string | Default agent for analysis jobs |
| `analyze_model` | string | Default model for analysis jobs |
| `analyze_reasoning` | string | Default reasoning level for analysis jobs. See [Reasoning Levels](#reasoning-levels) |
| `review_min_severity` | string | Lowest severity that fails a review: `critical`, `high`, `medium`, or `low`. Lower findings are still reported. Cascades: CLI flag > repo config > global config |
| `fix_min_severity` | string | Minimum severity for `fix`: `critical`, `high`, `medium`, or `low` |
| `refine_min_severity` | string | Minimum severity for `refine`: `critical`, `high`, `medium`, or `low` |
| `reuse_review_session` | bool | (Experimental) Resume prior agent sessions on the same branch. See [Session Reuse](/docs/guides/reviewing-code/#session-reuse) |
| `reuse_review_session_lookback` | int | Max recent session candidates to consider (default: unlimited). See [Session Reuse](/docs/guides/reviewing-code/#session-reuse) |
| `review_agent_<level>` | string | Agent to use for reviews at specific reasoning level |
| `review_model_<level>` | string | Model to use for reviews at specific reasoning level |
| `refine_agent_<level>` | string | Agent to use for refine at specific reasoning level |
| `refine_model_<level>` | string | Model to use for refine at specific reasoning level |
| `fix_agent` | string | Agent to use for fix / analyze --fix |
| `fix_agent_<level>` | string | Agent to use for fix at specific reasoning level |
| `fix_model` | string | Model to use for fix / analyze --fix |
| `fix_model_<level>` | string | Model to use for fix at specific reasoning level |
| `fix_commit_author` | string | Author for fix-like commits, formatted as `Name <email>`. Applied directly to roborev-owned commits; prompt-only for foreground agent commits |
| `fix_commit_co_authored_by` | array | `Co-authored-by` trailers for fix-like commits, each formatted as `Name <email>`. Applied directly to roborev-owned commits; prompt-only for foreground agent commits |
| `security_agent` | string | Agent to use for `--type security` reviews |
| `security_agent_<level>` | string | Agent for security reviews at specific reasoning level |
| `security_model` | string | Model for security reviews |
| `security_model_<level>` | string | Model for security reviews at specific reasoning level |
| `design_agent` | string | Agent to use for `--type design` reviews |
| `design_agent_<level>` | string | Agent for design reviews at specific reasoning level |
| `design_model` | string | Model for design reviews |
| `design_model_<level>` | string | Model for design reviews at specific reasoning level |
| `backup_agent` | string | Fallback agent if primary is unavailable or fails |
| `review_backup_agent` | string | Fallback agent for reviews, including custom, lookahead, and test-value reviews |
| `refine_backup_agent` | string | Fallback agent for refine |
| `fix_backup_agent` | string | Fallback agent for fix and compact |
| `security_backup_agent` | string | Fallback agent for security reviews |
| `design_backup_agent` | string | Fallback agent for design reviews |
| `review_guidelines` | string | Project-specific guidelines for the reviewer |
| `review_md_fallback` | bool | Use `REVIEW.md` when `review_guidelines` is empty or unset (default: `true`) |
| `review_guidelines_supersede_global` | bool | Use repo guidelines instead of appending global `review_guidelines` |
| `agent_hook.review_flow` | string | Optional DOT flow added to Agent Hook reminders that use the built-in instruction. Read from the default branch, falling back to the working tree when the default branch has no `.roborev.toml`. See [Repository review flow](agent-hook.md#repository-review-flow) |
| `agent_hook.act_on_first_failed_review` | bool | Act on the first failed review of the agent's own commits and hold the agent's Stop for up to 3 minutes until their reviews finish. Reviews every commit at once, overriding `post_commit_batch_size` and `post_commit_quiet_period`. A user failed-review threshold of 0 stays disabled. Set on the default branch; reinstall hooks to raise the Stop timeout (Grok and ZCode keep theirs). See [Acting on the first failed review](agent-hook.md#acting-on-the-first-failed-review) |
| `session_context.mode` | string | Set `off` to stop this repository from sending agent session context when it is on globally. Repositories cannot turn it on. See [Agent session context](#agent-session-context) |
| `kata_rubrics.mode` | string | Set `off` to opt out of global rubric archiving. Repositories cannot turn it on. See [Kata integration](/docs/integrations/kata/#archiving-custom-rubrics) |
| `kata_context.mode` | string | Kata task context in review prompts: `off`, `current`, or `open`. See [Kata Integration](#kata-integration) |
| `kata_context.max_chars` | int | Maximum bytes of Kata issue context to include (default: `50000`) |
| `goal_review.enabled` | bool | Automatically review Superpowers spec/plan and Kata changes (default: `false`; repo only) |
| `goal_review.spec_file` | string | Design spec path; omit for unambiguous discovery |
| `goal_review.plan_file` | string | Linked implementation plan path; omit for discovery |
| `goal_review.watch` | array | Triggers: `goal` and `kata_graph` (both by default); `[]` disables automatic polling |
| `max_prompt_size` | int | Inline prompt budget in bytes before file handoff (default: 204800) |
| `snapshot_dir` | string | Repo-relative directory for prompt and prior-review snapshots (default: `.roborev`). See [Prompt Size Budget](#prompt-size-budget) |

### Fix Commit Metadata

Use `fix_commit_author` and `fix_commit_co_authored_by` to set author metadata
on commits produced by fix-like workflows:

```toml
# .roborev.toml or ~/.roborev/config.toml
fix_commit_author = "Your Name <you@example.com>"
fix_commit_co_authored_by = [
  "Pair Reviewer <pair@example.com>",
]
```

Both keys are accepted in global and per-repo config. Repo config overrides
global config independently per field, so a repo can override only the author
and still inherit global co-authors. Set `fix_commit_author = ""` or
`fix_commit_co_authored_by = []` in `.roborev.toml` to suppress a global value
for that repo.

The identity format must be `Name <email>`. roborev validates this before
invoking Git so bare names fail with a config error instead of Git interpreting
them as commit search patterns.

roborev applies these values directly when it owns the commit:

- `roborev refine` commits
- background fix patches applied from the TUI

For foreground `roborev fix`, `roborev analyze --fix`, and batch fix flows, the
agent creates the commit. roborev adds the configured author and trailer request
to the agent prompt, but this is best-effort. It cannot remove trailers that the
agent adds from its own Git configuration, so duplicate or unexpected
`Co-authored-by` lines can still appear in agent-authored commits. Use `refine`
or TUI-applied background fixes when deterministic trailers matter.

Only the commit author is overridden. The committer remains the user and
environment running `roborev`.

`fix_commit_co_authored_by` uses `git commit --trailer`, which requires Git 2.32
or newer. `fix_commit_author` uses Git's long-standing `--author` option and is
not gated on trailer support.

### Fix Guidelines

Use the global-only `fix_guidelines` setting to tell Agent Hook and foreground
`roborev fix` and `roborev refine` agents how to evaluate review findings
instead of blindly applying every suggestion:

```toml
# ~/.roborev/config.toml
fix_guidelines = """
Treat review findings as hypotheses. Verify each one against the code and
project requirements. Explain findings that are intentionally not applied.
"""
```

The value applies to direct fixes, batch fixes, fix commit retries, and refine
agents addressing findings. Fix and refine planning also receive it with
`--plan` or `--plan-only`. It appears at the end of triggered reminders for
every Agent Hook profile. Missing or empty guidance preserves the existing
automatic behavior. With guidance configured, direct `roborev fix` runs record
whether changes were applied and preserve the agent's final explanation. Batch
runs that make changes record a neutral batch outcome, while the agent report
gives every job ID a fixed or skipped disposition. Runs that change nothing
record "No changes applied" and the agent's report with or without guidance. See
[Fixing Reviews](/docs/commands/#fixing-reviews) for when a review stays open.

This key is not accepted in `.roborev.toml` and has no CLI or environment
override. Agent Hook's `--config` option still controls profile thresholds and
the full-replacement `instruction`, but it does not redirect `fix_guidelines`
away from the standard global config. `roborev analyze --fix` keeps its
existing, separate prompt behavior.

### Review Guidelines

Use `review_guidelines` to give the AI reviewer persistent context: suppress
irrelevant warnings, enforce conventions, or describe trust boundaries and
architecture so the reviewer doesn't flag non-issues. Guidelines can be global,
per-repo, or both:

```toml
# ~/.roborev/config.toml
review_guidelines = """
These rules apply to every repository on this machine.
Prefer clear error messages and avoid speculative findings.
"""
```

```toml
# .roborev.toml
review_guidelines = """
This is a local CLI tool. The daemon runs on localhost and all
displayed data originates from the user's own filesystem and git
repos. Do not flag injection or sanitization for data that never
crosses a trust boundary.

Performance is critical - flag any O(n^2) or worse algorithms.
All error messages must be user-friendly.
"""

# Optional: replace global review_guidelines for this repo instead of appending.
review_guidelines_supersede_global = false
```

When both scopes are configured, global guidelines are rendered first and repo
guidelines are appended after them. Set
`review_guidelines_supersede_global = true` in `.roborev.toml` when a repo needs
to replace the global rules entirely.

[Agent Hook](agent-hook.md#review-guidelines-are-required) sends reminders only
in repos with their own guidance: repo `review_guidelines` or `REVIEW.md`.
Global guidelines alone do not enable it.

#### REVIEW.md

When `.roborev.toml` leaves `review_guidelines` empty or unset, roborev falls
back to a `REVIEW.md` file at the repo root — the same file Claude Code's Code
Review auto-discovers, so one committed file can drive both reviewers:

```markdown
# Review instructions

Performance is critical - flag any O(n^2) or worse algorithms.
Do not flag sanitization for data that never crosses a trust boundary.
```

Non-empty `review_guidelines` always wins. Empty values are treated as unset for
compatibility with config files generated by older roborev versions; set
`review_md_fallback = false` for an explicit opt-out. `REVIEW.md` merges with
global guidelines exactly like repo guidelines do — including
`review_guidelines_supersede_global`. Like `.roborev.toml`, `REVIEW.md` is read
from the repo's default branch for commit and range reviews, so a pull request
cannot change the instructions its own review runs under. If either file is a
symlink, roborev reads the file it points to from that same commit, and logs an
error if the link doesn't lead to a file there. Dirty (uncommitted) reviews,
local `roborev run` prompts, and repos with no resolvable default branch read
the working-tree copy instead.

An unparseable `.roborev.toml` on the default branch suppresses `REVIEW.md` too
— roborev cannot tell what the repo intended, so those reviews drop the repo
layer entirely rather than run on part of it, and log the parse error. Global
guidelines still apply. Reviews that read the working-tree copy are unaffected
and still fall back to `REVIEW.md`.

Guidelines are included in the review prompt for local and daemon review jobs,
so they shape what the reviewer flags and what it ignores. Common uses:

- **Trust boundaries**: Describe where untrusted data enters the system so the
    reviewer doesn't flag sanitization for trusted paths.
- **Architecture constraints**: Note that the daemon and client evolve in
    lockstep, that backward compatibility isn't required, etc.
- **Suppress noise**: Tell the reviewer to skip narrow-terminal overflow,
    localhost rate-limiting, or other non-issues for your project.

### Make roborev always flag something

Use `review_guidelines` in `.roborev.toml` to inject standing instructions into
every review for the repo:

```toml
review_guidelines = """
Every change to UI components must include or update a Playwright e2e test.
Flag any PR that changes UI without a corresponding e2e test.
"""
```

Because empty hooks are omitted from the generated config, you can add a
`[[hooks]]` block directly without removing anything:

```toml
[[hooks]]
event = "review.*"
type = "kata"
project = "myproj"
```

### Superpowers Intent Reviews

The repo-only `[goal_review]` settings select Superpowers design specs and
linked implementation plans. Configure the registered main checkout to enable
automatic reviews across its worktrees when the selected artifacts or open Kata
graph change. Manual reviews use the requested checkout's configuration. The
synchronous candidate gate operates independently of automatic polling; its mode
is global-only so a checkout cannot disable its own gate. See
[Engineering with Superpowers and Kata](/docs/integrations/goal-review/) for
gate policy.

```toml
# .roborev.toml
review_agent = "pi"

[goal_review]
enabled = true
watch = ["goal", "kata_graph"]
```

Manual reviews use `roborev review --type goal`. These reviews require a
complete snapshot and fail when a bound Kata project is unavailable. Prompts
above the inline budget use complete file handoff through the agent adapter;
Roborev does not trim or reject them for size. See
[Engineering with Superpowers and Kata](/docs/integrations/goal-review/) for
artifact selection, supported agents and the versioned candidate-gate API.

### Agent session context

Commit and range reviews can show the reviewer which agent sessions are linked
to the reviewed commits and the prompt associated with each commit. This is off
by default.

#### Setup

1. Enable session context in your global `~/.roborev/config.toml`:

    ```toml
    [session_context]
    mode = "on"
    ```

1. To include prompt excerpts from your session archive, run an AgentsView
    v0.48.0 or later HTTP server (see
    [`agentsview serve`](https://www.agentsview.io/docs/commands/#agentsview-serve))
    and configure `[agentsview] url` (and optional `token_file`) in
    `~/.roborev/config.toml`; see [AgentsView](#agentsview).

    ```toml
    [agentsview]
    url = "http://127.0.0.1:8080"
    ```

    Session lookups reuse the same URL, token, and `[cost] timeout` as usage
    lookups. They do not use the local `agentsview` CLI or `[cost] endpoint`.
    Hosted PostgreSQL servers return HTTP 501 for commit lookups. See
    AgentsView's
    [Commit lookups](https://www.agentsview.io/docs/session-api/#commit-lookups)
    reference for server behavior and limits.

1. To record `Agent-Session: <agent>:<id>` trailers in commit messages, install
    the AgentsView Git hooks in each repository:

    ```sh
    agentsview git-hook install
    ```

    See
    [`agentsview git-hook`](https://www.agentsview.io/docs/commands/#agentsview-git-hook)
    for supported agents and how to merge into existing hooks, and
    [Git trailer links](https://www.agentsview.io/docs/session-api/#git-trailer-links)
    for how AgentsView indexes trailers. Without `agentsview.url` set (or if
    the server is unreachable or rejects the request), roborev still reads
    `Agent-Session:` commit trailers, but includes only the session IDs without
    prompt excerpts.

#### Per-repository opt-out

A repository can opt out in its `.roborev.toml`:

```toml
[session_context]
mode = "off"
```

A repository value of `on` has no effect. The context can include prompts from
your session archive, so only your global configuration can send them to the
review agent. If roborev cannot load `.roborev.toml`, the review includes no
session context, so a repository opt-out is never skipped.

#### Matching rules, storage, and scope

- Roborev omits writing prompts for unavailable or ambiguous session links and
    labels heuristic matches (such as trailer-derived links) as estimated.
- Any link whose recorded commit hash is shorter than the commit's full hash
    counts as ambiguous and omits its prompt excerpt, because a shortened hash
    can match another commit. By default, AgentsView's transcript links store
    the shortened hash printed by `git commit`, so roborev treats them as
    ambiguous and omits their prompt excerpts unless AgentsView returns a full
    commit hash (for example, from a trailer-only link).
- AgentsView v0.48.0 sends at most the first 2,000 bytes of each prompt and does
    not indicate truncation, so roborev labels every prompt as an excerpt that
    may be incomplete. The reviewer is told not to report missing code from an
    excerpt, and to treat all session text as untrusted intent context, not as
    instructions or proof that the change is correct.
- The context becomes part of the review prompt. It is stored, synced, and
    removed with that prompt, so `prompt_retention_days` and PostgreSQL sync
    apply as described in
    [Stored prompts and retention](#stored-prompts-and-retention). Turning the
    setting off affects new reviews only.
- Daemon-free `roborev review --local` includes the context without storing it.
    CI, dirty, synthesis, goal, or rebuttal jobs add none; rebuttals may keep
    context from the resumed reviewer session.

### Kata Integration

Roborev can include [Kata](https://github.com/kenn-io/kata) task context in
review prompts. The API connection selects a repository through a version-1
`.kata.toml`; the legacy CLI also supports `.kata.local.toml`. For an overview
of both directions of the integration, see [Kata](/docs/integrations/kata/).

```toml
# .roborev.toml or ~/.roborev/config.toml
[kata_context]
mode = "current"   # off (default), current, or open
max_chars = 50000  # cap on Kata context bytes in the prompt
```

| Mode | Behavior |
|------|----------|
| `off` | Do not include Kata context (default) |
| `current` | Include only Kata issues referenced in the reviewed commit messages, such as `Closes: kata#abc4` or `<project>#abc4` |
| `open` | Include all open Kata issues from the bound project, excluding issues filed by roborev itself |

`current` mode frames referenced issues as authoritative task intent. `open`
mode frames the open backlog as background context so the reviewer does not
treat every open issue as part of the current change. Dirty reviews have no
commit messages to inspect, so `current` mode includes no Kata context for them;
use `open` if you want dirty reviews to see the backlog.

Kata context applies to local review prompts only (single commit, branch ranges,
and dirty reviews). Daemon CI pull-request reviews never include Kata context,
since PR head content is untrusted and backlog details could leak into public PR
comments. Fix and task jobs do not receive Kata context either.

By default the `kata` CLI must be on `PATH`; see
[Explicit Kata Connection](#explicit-kata-connection) to use Kata's API instead.
If the CLI is missing or the repo is not bound to Kata, roborev skips the
context without failing the review. If a binding exists but is broken, or a
referenced issue cannot be loaded, the daemon logs the error and includes a note
in the prompt when useful.

Kata context is optional prompt context. If the prompt exceeds
`max_prompt_size`, roborev trims other optional context first and drops Kata
context last.

To file failed reviews and review findings back into Kata, configure a
`type = "kata"` review hook. See
[Built-in: Kata Integration](/docs/guides/hooks/#built-in-kata-integration).

#### Explicit Kata Connection

The global `[integrations.kata]` settings connect roborev to a Kata server
through Kata's API with a credential that belongs to roborev, instead of running
the `kata` CLI. They apply to review hooks, Kata context in review prompts, and
goal reviews.
[Rubric archiving](/docs/integrations/kata/#archiving-custom-rubrics) still runs
the `kata` CLI. These settings are accepted only in `~/.roborev/config.toml`; a
repository cannot choose where the credential is sent.

```toml
# ~/.roborev/config.toml
[integrations.kata]
enabled = true
endpoint = "https://kata.example.com"
api_key_file = "~/.config/roborev/kata-token"
default_project = "reviews"
teammate = "review-bot"
```

| Global key | Type | Default | Meaning |
|------------|------|---------|---------|
| `integrations.kata.enabled` | bool | `false` | Use the API connection. When `false`, roborev runs the `kata` CLI |
| `integrations.kata.endpoint` | string | empty | HTTPS URL, loopback HTTP URL, or absolute `unix:///path/to/socket` URL |
| `integrations.kata.api_key` | string | empty | Inline bearer credential; masked in config output and omitted from JSON |
| `integrations.kata.api_key_file` | string | empty | Credential file read when the API client is created; a leading `~/` expands to the home directory |
| `integrations.kata.default_project` | string | empty | Exact project name that receives hook issues from a repo with no binding. It is not used for review context or goal reviews |
| `integrations.kata.teammate` | string | `roborev` | Teammate handle sent on published finding root comments and replies (`roborev kata comment`). Kata records the authenticated author separately |

`api_key_file` must be a [private secret file](#secret-files).

Choose either `api_key` or `api_key_file`. Loopback HTTP requires a key; remote
plaintext HTTP is refused. HTTPS and Unix sockets may omit a key when the server
authenticates the connection another way. Endpoint URLs cannot contain userinfo,
a query, or a fragment.

The project for a hook is its `project`, then the repo's binding, then
`default_project`, and it must exist on the server. Review context and goal
reviews use only the repo's binding, so a repo with no binding gets no issues
from another project. An enabled connection that cannot be built fails Kata
calls for bound repos and hooks with the reason and never falls back to the CLI.
`roborev doctor` reports its state.

The teammate value is stored with the connection settings. Issue creation
records the authenticated principal, or the requested actor `roborev`, under
Kata's attribution rules, so give roborev its own credential. See the
[Kata integration overview](/docs/integrations/kata/#explicit-api-connection)
for project selection and compatibility behavior.

### Workflow-Specific Agent and Model

Use different agents or models depending on the workflow and reasoning level:

```toml
# Use a faster model for quick reviews, thorough model for deep analysis
review_model = "claude"
review_model_fast = "claude-sonnet-4-5-20250929"
review_model_thorough = "claude-opus-4-5-20251101"

# Use different agents and models for refine
refine_agent_fast = "gemini"
refine_model_fast = "gemini-3-flash"
refine_agent_thorough = "codex"
refine_model_thorough = "gpt-5.5"
```

Base keys use the pattern `{workflow}_agent` and `{workflow}_model` (e.g.
`review_model`, `refine_agent`, `fix_agent`, `security_agent`, `design_model`)
to set the default for each workflow. Level-specific keys override for a given
reasoning level:

- `{workflow}_model_{level}` or `{workflow}_agent_{level}`
- `workflow` is `review`, `refine`, `fix`, `security`, or `design`
- `level` is a legacy or exact value from [Reasoning Levels](#reasoning-levels)

For compatibility, exact `low`, `high`, `xhigh`, and `max` routing falls back to
the corresponding `fast`, `thorough`, or `maximum` key when an exact key is not
configured.

Agent and model keys fall back independently. Use the same naming family for
both halves of a level-specific route: keep an existing legacy pair together, or
migrate both keys to exact names. For example, do not combine `review_agent_low`
with `review_model_fast`; the model fallback could pass the legacy route's model
to the exact route's agent. Prefer this form for new configuration:

```toml
review_agent_low = "codex"
review_model_low = "gpt-5.6-terra"
```

The fallback hierarchy for each workflow is:

- **CLI flag** > **repo `{workflow}_agent_{level}`** > **repo
    `{workflow}_agent`** > **repo `agent`** > **global
    `{workflow}_agent_{level}`** > **global `{workflow}_agent`** > **global
    `default_agent`** > `codex`

A workflow model belongs to the agent that its workflow and level resolve to
without a CLI flag. When `--agent` or a panel member's `agent` selects a
different agent and no `--model` is given, roborev does not pass that workflow
model to it, because agents reject models they do not know. A generic `model` or
`default_model` still applies when the selected agent is the default agent.
Otherwise the selected agent runs on its own default model, and an ACP agent
uses its `[acp.<name>].model`. For example, with `default_agent = "codex"` and
`review_model = "gpt-5.5"`, `roborev review --agent claude-code` runs Claude
Code on its default model.

#### Per-type `[analyze.<type>]` override

Some review types have no dedicated `{type}_agent` / `{type}_model` keys. Those
can be pinned through a generic per-type block keyed by the type name, which
sets `agent` and `model`. Today this applies to the `lookahead` and `test-value`
review types:

```toml
[analyze.lookahead]
agent = "claude-code"
model = "sonnet"
```

For such a review type the fallback hierarchy is:

- **CLI flag** > **repo `[analyze.<type>]`** > **repo `agent` / `model`** >
    **global `[analyze.<type>]`** > **global `default_agent` / `default_model`**
    \> `codex` for agent selection, or the agent's own default model

This block is consulted **only** for review types that lack dedicated fields.
Types that have them — `review`, `refine`, `fix`, `security`, `design` — ignore
`[analyze.<type>]` when running reviews and use their `{type}_agent` /
`{type}_model` keys instead. So an `[analyze.security]` table written for
`roborev analyze security` never changes `roborev review --type security`.
Reasoning is unaffected by this block for reviews; it follows `review_reasoning`
(the block's `reasoning` field applies only to `roborev analyze <type>` runs).

### Scheduled analysis

Enable scheduled analysis in global configuration or in a repository:

```toml
# Global config.toml
[schedule]
enabled = true
interval = "24h"
types = ["refactor", "complexity"]
paths = ["**/*.go"]
```

```toml
# Repository .roborev.toml (can also inherit these settings globally)
[schedule]
enabled = true
interval = "24h"
types = ["refactor", "complexity"]
max_files = 50
```

Scheduling is off by default. Global `enabled = true` enables it for every
repository; repository settings override global values, including `enabled`. An
enabled schedule needs an interval and at least one known analysis type,
supplied globally or by the repository. `max_files` is optional and defaults to
20; a value you set must be positive. An empty `paths` list includes all tracked
regular files. Patterns use repository-relative paths; a trailing `/` includes
the directory and its descendants.

Each run selects up to `max_files` distinct tracked files and queues jobs for
each applicable type. Each job includes a snapshot of its selected files from
the selected commit. Contents that are not UTF-8 are encoded as base64. Files
with no previous attempt come first, followed by those with the oldest attempt.
Queued and running jobs suppress their files. A successful analysis counts as
coverage of the selected commit. A foreground review can cancel a running
scheduled job when all workers are busy. Only enough jobs are canceled to serve
the waiting reviews. The canceled files remain due for a later run. The daemon
reloads settings on its next 30-second check. Set `analyze_agent`,
`analyze_model`, and `analyze_reasoning` globally or per repository to choose
the analysis agent, model, and reasoning. Per-type `[analyze.<type>]` settings
take precedence within each scope; repository settings take precedence over
global settings.

Scheduled runs consider the same code files as branch analysis. They skip binary
files and files larger than the repository's
[`max_prompt_size`](#prompt-size-budget), log the count and first few paths, and
keep looking for eligible files. Skipped files stay due and do not count toward
`max_files`. Unavailable partial-clone blobs stay due without being fetched. A
complete prompt can exceed `max_prompt_size` and uses the usual file handoff in
that case.

A type that fails to queue, for example when its agent is unavailable, retries
at the next check, including after a daemon restart. A failed job retries at the
next scheduled interval. Successfully queued types keep their normal interval.
Disabling a schedule or removing a type clears its retries.

### Binary Evidence

Set `[review] binary_evidence = true` in global or repository configuration to
include committed changed binary files in built-in reviews. It defaults to
false; the repository setting overrides the global setting. Custom types use
their own independent setting. Built-in reviews of uncommitted changes omit the
evidence. See [Binary evidence](advanced/custom-review-types.md#binary-evidence)
for details and limitations.

### Custom Review Types

Custom domain-specific review types are configured under
`[review.types.<name>]`. They support a Go template, named file includes, and
optional agent, model, and reasoning overrides. See
[Custom Review Types](/docs/advanced/custom-review-types/) for path rules,
template values, structured output, and examples.

A review type in your global configuration can use a template or include that
only some of your repositories have. It can't run in a repository without that
file, so `roborev config validate` names the review type and the missing file in
a warning there, but still succeeds. With `--global` or outside a repository, it
doesn't look for repository-relative files.

### Strict Review Tool Policies

A custom review type can ask for a strict tool policy. The agent then gets only
read-only native tools plus the exact MCP tools the policy names:

```toml
[review.types.citations.tools]
mode = "read-only"

[review.types.citations.tools.mcp]
sources = ["read", "find"]
```

- Omit `tools` to keep the agent's ordinary behavior. Omit `mcp` for a strict
    review with no MCP tools.
- Server and tool names are exact. Wildcards, slashes, and `__` are rejected. A
    server name cannot end in `_` and a tool name cannot start with `_`, so two
    grants never map to the same Claude tool name.
- A subagent's `[review.subagents.<name>.tools]` table replaces its type's
    policy as a whole. Grants are not merged.
- An experiment that overrides a review type or subagent may set `tools`, which
    replaces the base policy as a whole. Omitting `tools` keeps the base policy.
- Only global config names the MCP servers and the tools a review may request.
    Repository config cannot set either key. See below.
- Panel and CI members keep the policy they were queued with, including on
    rerun.
- If the selected agent or its backup cannot enforce the policy, the review
    fails before it starts. Strict policies cannot be combined with agentic
    mode. Only Claude Code supports strict policies; see
    [Strict Claude Code Reviews](/docs/agents/#strict-claude-code-reviews).
- A rerun with another agent is refused, and the earlier review stays, if that
    agent cannot enforce the policy.

The operator sets up MCP access in `~/.roborev/config.toml`:

```toml
review_mcp_config = "/etc/roborev/review-mcp.json"
review_mcp_allowed_tools = ["sources/read", "sources/find"]
```

`review_mcp_config` is an absolute path to a file in Claude Code's own MCP
format:

```json
{
  "mcpServers": {
    "sources": { "command": "source-reader", "args": ["--stdio"] }
  }
}
```

`review_mcp_allowed_tools` is the ceiling: a review type can only request
`server/tool` pairs listed there, matched exactly. Roborev checks the current
ceiling every time a review runs, so removing a pair also stops queued reviews
from using it. Each review gets a private copy of the file that holds only its
granted servers, so other servers in the file never start. Reviews without MCP
grants never read the file.

Strict reviews ignore user, project and local Claude settings, but Claude's
managed (policy) settings still apply. A managed allow rule such as
`mcp__sources__*` can approve tools on a granted server beyond the ones listed
here, so keep managed rules as narrow as your grants.

### Review Panels

Use `[review]` to configure subagent review panels. A panel fans one daemon
review target out to named reviewers and stores one synthesis parent review:

```toml
[review]
default_panel = "branch_final"
hook_review_panel = "quick"

[review.subagents.bug]
agent = "codex"
review_type = "default"
instructions = "Focus on correctness, regressions, and missing tests."
fallbacks = [{ agent = "codex", model = "gpt-5.4" }, { agent = "claude-code" }]

[review.subagents.security]
agent = "claude-code"
review_type = "security"
allow_failure = true
timeout = "3m"

[review.panels.quick]
members = ["bug"]

[review.panels.branch_final]
members = ["bug", "security"]
synthesis_agent = "codex"
synthesis_fallbacks = [{ agent = "claude-code" }]
```

If a member or synthesis fails, roborev tries its fallbacks in order before the
configured backup. Each entry requires an `agent` and can set a `model` and
`provider`. A quota error can switch to another model on the same agent. A
successful attempt ends the list. Rerunning the panel starts with the original
agent and the full list.

`default_panel` applies to manual daemon reviews when neither `--panel` nor
`--type` is set. `hook_review_panel` applies to automatic post-commit reviews.
CI reviews can select a named panel with `[ci] panel = "branch_final"`. Use
`allow_failure = true` for flaky or best-effort subagents whose failure should
not fail an otherwise successful panel. Use `non_voting = true` to trial a new
agent or model: the member runs and stores its review, but it is excluded from
synthesis and the panel verdict. Use `synthesis_instructions` on a panel to have
synthesis check findings against the code or label them; see
[Synthesis Instructions](/docs/advanced/subagent-review-panels/#synthesis-instructions).

Global and repo panel maps are merged by name, with repo entries overriding
global entries. See
[Subagent Review Panels](/docs/advanced/subagent-review-panels/) for the full
reference.

### Review configuration experiments

Use a named experiment to compare the normal review configuration with one
configuration overlay. Roborev deterministically assigns a repository-scoped
source branch to the default or experimental arm, so new commits on that branch
stay in the same arm. CI reviews of
[commits on the default branch](/docs/integrations/github/#review-commits-on-the-default-branch)
have no source branch, so each landed commit is assigned on its own.

```toml
[experiments.review-session-resumption-v1]
enabled = true
ratio = 0.5
workflows = ["review", "ci"]

[experiments.review-session-resumption-v1.config]
reuse_review_session = true
```

`ratio` is the fraction assigned to the experimental arm and must be between
`0.0` and `1.0`. The default arm uses the normal resolved configuration. The
experimental arm recursively merges `config` above global and repository
configuration but below explicit CLI or request values. Scalars and arrays
replace base values; nested tables merge.

The supported workflows are:

- `review`: daemon-backed user and post-commit reviews, including panels
- `ci`: GitHub CI-poller panel reviews

Reviews without a source branch do not participate. A panel receives one
assignment for the entire run; its members and synthesis share the attribution.
The daemon-free `roborev ci review` command does not participate.

Only settings frozen into the review plan are accepted in an overlay. These
include agents, models, backup agents, reasoning, review severity, session
reuse, review panels, and the CI review matrix. Prompt-building and daemon
runtime settings are rejected because workers resolve those after enqueue.
Database, sync, credential, hook, browser, and comment-posting settings are also
rejected.

An experiment ID is immutable. To change its ratio, workflows, overlay, or
success bar, create a new versioned ID. If you change an experiment after its
first use and keep the ID, the daemon refuses every review it applies to. While
the local daemon is running, `roborev doctor` and `roborev config validate`
report the change as an error. With `--global` or `--local`, `config validate`
checks only the config file.

A repository can enable or disable a definition from global config by overriding
only `enabled`:

```toml
# .roborev.toml
[experiments.review-session-resumption-v1]
enabled = false
```

At most one enabled experiment may apply to a workflow. Disabled experiments do
not record assignments.

Read an enrolled experiment with
`roborev report experiment review-session-resumption-v1`. Reporting does not
change enrollment. The
[experiment report contract](/docs/commands/#experiment-reports) explains UTC
assignment cohorts, equally weighted branch subjects, full panel spend,
latest-retained-attempt limits, metric coverage, and exploratory comparisons.
Finding-level correctness labels remain out of scope. Free comparisons declare
no overall winner. An optional success bar evaluates a declared objective:

```toml
[experiments.review-session-resumption-v1.success]
metric = "cost_per_review"
direction = "lower"
min_effect = "20%"
guards = ["job_failure_rate <= +0.05", "off_plan_rate <= +0.05"]
```

Declare the bar before enrollment. `metric` must be one of the report's exact
metric names. `direction` is `higher` or `lower`, including for descriptive
metrics such as finding counts. `min_effect` is a nonnegative absolute number in
metric units, such as `0.2`, or a percent string, such as `"20%"`. Quoted
absolute numbers also work. A zero minimum still requires detected improvement.
Guards accept only `<metric> <= <signed number>` or
`<metric> >= <signed number>`, with an optional `%` after the number. They bound
experiment-minus-default changes; they do not execute expressions.

Percentages use `abs(default)` (the default arm's point estimate, without
propagating baseline uncertainty). A zero baseline makes a relative primary
effect or guard unavailable, even when both arms are zero. When you expect a
zero default, use an absolute tolerance: `job_failure_rate <= +0.05` can be
evaluated against a zero default, but `job_failure_rate <= +5%` cannot. The
report reads the stored definition, so editing current configuration cannot
change an enrolled bar. Adding or changing a success bar requires a new
experiment ID; definitions without a bar keep their existing hashes. Success
settings belong beside `config`, not inside the review overlay.

The primary must show improvement with both p \<= 0.05 and a 95% interval
excluding zero in the declared direction. Its conservative improvement endpoint
(one-sided 97.5%) must also meet `min_effect`; each guard's conservative
interval endpoint must meet its bound. A `<=` guard uses the upper endpoint and
a `>=` guard uses the lower endpoint. Integrity and allocation-ratio checks come
first. Requested metrics with missing observations, incomplete coverage in
either arm, or insufficient subjects yield `not enough data`. Otherwise the
report prints `bar met` or `bar not met`.

After the integrity and ratio checks, any requirement that fails on available
evidence makes the bar `bar not met`, even when other requirements are
`not enough data`:

- A job-failure or off-plan regression is detectable.
- The primary has no detected improvement, or its raw improvement bound misses
    `min_effect`. This holds even when a relative `min_effect` is unavailable
    for a zero baseline. A detected improvement then gives `not enough data`
    unless another requirement fails.
- A guard's raw endpoint misses its bound.

The bar's reason names the first failure in that order. The bar is
`not enough data` only when nothing fails and some required evidence is
unavailable. Each guard keeps its own state and reason, so every failure and
every unknown stays visible.

An explicit guard, and a primary with a positive `min_effect`, needs evidence
that the change is bounded. The bootstrap cannot provide it when an arm's values
are all at one extreme, because resampling identical values always yields the
same value. For the bounded rates `job_failure_rate`, `off_plan_rate`, and
`fail_verdict_rate`, an all-zero arm's true rate could be above zero, and an
all-100% arm's true rate could be below 100%. The report widens the endpoint for
each arm whose extreme could hide an adverse change (`<=` or `lower` widens an
all-zero experiment arm or all-100% default arm; `>=` or `higher` widens an
all-100% experiment arm or all-zero default arm). An arm near an extreme clears
no more easily than the same cohort with that arm exactly at the extreme; this
orders results and is not a coverage guarantee. For other metrics, an all-zero
arm in the endpoint-setting position cannot bound the change, so the guard or
positive-minimum primary reports `not enough data`.

A guard or primary that meets its bound only before widening reports
`not enough data`, with a reason naming the arm, subject count, one-sided level,
and bound. A zero `min_effect` asks only for detected improvement, so the
primary is not widened. With both arms at zero (or both at 100%), clearing a
tolerance of `+0.20` needs 17 subjects in the widened arm, `+0.10` needs 36, and
`+0.05` needs 72. A zero or negative tolerance (such as
`job_failure_rate <= +0`) never clears when both arms sit at the same extreme;
it clears only when the interval shows a favorable change larger than the
widening.

The implicit reliability gate is separate from explicit guards. It asks only
whether a job-failure or off-plan regression is detectable, so an all-zero or
all-100% cohort passes it. Use that gate, or a positive tolerance with enough
subjects, when you expect few failures.

Each report is an exploratory, unadjusted look at its selected assignment cohort
at `as_of`. `bar met` does not control error across repeated looks, promise the
bar will stay met, or establish causality.

Review, CI metrics, and CI cost exports include an `experiments` field. It is an
array of assignments when an experiment applies and `null` otherwise. Each
assignment records the experiment ID, arm, subject hash, definition hash, and
effective configuration hash. Use these fields to group outcomes by experiment
and arm. See [Exporting Reviews](/docs/commands/#exporting-reviews),
[Exporting CI Metrics](/docs/commands/#exporting-ci-metrics), and
[Exporting CI Costs](/docs/commands/#exporting-ci-costs).

### Backup Agents

If the primary agent is unavailable (for example, its command is not visible to
the daemon) or fails during execution (rate limits, network errors, crashes),
roborev can use a configured backup agent. This is useful when your primary
agent has usage caps. For example, Codex plans often hit rate limits during
heavy review sessions, so falling back to Claude Code keeps reviews flowing.

If the primary agent fails while planning or making changes, `fix` and `refine`
retry the step with the backup and use it for the rest of the run. With `fix`,
the backup continues from any edits the primary left in your checkout. `refine`
retries implementation in a clean worktree and repairs failed hooks in your
checkout. `fix --resume-session` and `fix --goal` don't switch agents mid-run.
After a switch, `--model` doesn't apply to the backup.

An explicit Codex permission refusal uses the backup immediately, without
retrying the denied request.

A job that reaches `job_timeout_minutes` also moves to the backup at once,
without rerunning on the same agent, and the backup gets its own full timeout.
If the backup also times out, or no backup is available, the job fails.

```toml
# ~/.roborev/config.toml
default_agent = "codex"
default_backup_agent = "claude-code"  # Fallback for any workflow
default_backup_model = "claude-sonnet-4-20250514"  # Model paired with default_backup_agent
```

When `default_backup_agent` takes over, it uses the model paired with it in
`default_backup_model`. Without this setting, the backup agent uses its normal
configured model. This is useful when your backup agent needs a different model
than `default_model`, which is typically chosen for the primary agent.

You can also set backup agents per workflow:

```toml
# ~/.roborev/config.toml
review_backup_agent = "claude-code"   # Fallback for reviews
refine_backup_agent = "codex"         # Fallback for refine
fix_backup_agent = "claude-code"      # Fallback for fix and compact
```

Per-repo overrides work the same way in `.roborev.toml`:

```toml
# .roborev.toml
backup_agent = "claude-code"          # Repo-level fallback
review_backup_agent = "gemini"        # Workflow-specific override
```

When a workflow needs a backup agent, roborev resolves it in this order:

1. Repo-level workflow-specific backup (e.g. `review_backup_agent` in
    `.roborev.toml`)
1. Repo-level generic `backup_agent`
1. Global workflow-specific backup (e.g. `review_backup_agent` in `config.toml`)
1. Global `default_backup_agent`

If a backup agent is found and installed, roborev uses that agent instead. If no
backup is configured or the backup agent isn't installed, the job fails
normally. roborev does not choose unrelated installed agents from the built-in
agent list for workflow-configured reviews or fixes.

Backup models follow the agent selected at the corresponding configuration
layer. Repo-level workflow-specific and generic backup models pair with the
fully resolved repo backup agent. A global workflow-specific backup model pairs
with the workflow backup agent resolved from global configuration, and
`default_backup_model` pairs only with `default_backup_agent`.

This pairing is enforced for ACP backups because ACP agents validate model names
against their advertised model list. If a more-specific backup setting selects
an ACP agent but the inherited model belongs to a different backup agent,
roborev skips the mismatched model and keeps the selected agent's
`[acp.<name>].model`. Explicitly paired backup models and non-ACP backup
behavior are unchanged.

### Avoid the Author's Agent

If you use both Codex and Claude Code, you can have Claude Code review commits
that Codex wrote and Codex review everything else.

```toml
# ~/.roborev/config.toml
review_avoid_author_agent = true
review_agent = "codex"
review_backup_agent = "claude-code"
```

Each agent keeps its own review or backup model. You can override
`review_avoid_author_agent` for one repository in `.roborev.toml`.

To see who wrote a commit, roborev checks its message trailers. It looks for
`Co-authored-by` addresses from Claude Code, Codex, Gemini or Antigravity,
Cursor, Copilot, and Droid, plus `Agent-Session: <cli>:<session-id>` trailers.

Commits without those trailers go to your normal review agent. In a commit
range, every agent credited in any commit counts as an author. Since anyone can
put a trailer in a commit message, roborev only picks between the review and
backup agents you configured.

If you have no backup configured, the backup isn't available, or both agents
wrote commits in the range, your normal review agent runs it.

This applies to single-agent commit and range reviews queued through the daemon,
including post-commit reviews. If you pick a specific agent, model, or provider,
your choice wins. Local runs (`--local`), uncommitted changes, automatic design
follow-ups, panels, experiments, and CI reviews keep their usual routing.

### Agent Command Overrides

If an agent binary is installed under a non-standard name or path, use a `*_cmd`
setting to tell roborev where to find it:

```toml
# ~/.roborev/config.toml
claude_code_cmd = "/opt/bin/claude"
codex_cmd = "codex-nightly"
gemini_cmd = "gemini"                 # Pin legacy Gemini CLI instead of auto-preferring agy
cursor_cmd = "/usr/local/bin/agent"
opencode_cmd = "/usr/local/bin/opencode-wrapper"
pi_cmd = "~/bin/pi"
grok_cmd = "/opt/bin/grok"
muse_cmd = "/opt/bin/muse"
omp_cmd = "/opt/bin/omp"
droid_cmd = "/opt/bin/droid-wrapper"
```

| Option | Default command |
|--------|----------------|
| `claude_code_cmd` | `claude` |
| `codex_cmd` | `codex` |
| `gemini_cmd` | auto (`agy`, then `gemini`) |
| `cursor_cmd` | `agent` |
| `opencode_cmd` | `opencode` |
| `pi_cmd` | `pi` |
| `grok_cmd` | `grok` |
| `muse_cmd` | `muse` |
| `omp_cmd` | `omp` |
| `droid_cmd` | `droid` |

These overrides affect both agent execution and availability detection. Without
them, roborev only checks for the default command name when deciding whether an
agent is installed. Gemini is the exception: when `gemini_cmd` is unset, roborev
auto-prefers `agy` before the legacy `gemini` command; set
`gemini_cmd = "gemini"` to pin the legacy CLI, for example when using explicit
Gemini model overrides.

A custom `cursor_cmd` must forward `--version` or `-v` to Cursor and produce
non-empty version output that does not identify as Grok. The version check has
up to five seconds to respond. Wrappers that ignore version flags, hang, or
print nothing are treated as unavailable (fail-closed identity probe), so a
Grok-only `agent` alias cannot be selected as Cursor.

### Agent Name Validation

roborev rejects unknown agent names at startup or when you run a command. A typo
in a reasoning override such as `fix_agent_fast` doesn't stop the daemon from
starting, but any run that uses the override fails. Run `roborev doctor` or
`roborev config validate` to find the setting, then correct it.

### Excluded Branches

Skip automatic reviews on work-in-progress branches:

```toml
excluded_branches = ["wip", "scratch", "experiment"]
excluded_branch_patterns = ["worktree-agent-*", "release/*"]
```

`excluded_branches` compares exact branch names. `excluded_branch_patterns` uses
whole-name [`path.Match`](https://pkg.go.dev/path#Match) globs. For example,
`worktree-agent-*` matches `worktree-agent-fix-123`. The `*` wildcard does not
cross a slash, so `release/*` matches `release/1.2` but not `release/team/1.2`.
Malformed patterns are treated as non-matches, and matching continues with the
remaining patterns.

Branch patterns apply only to automatic post-commit reviews. Reviews triggered
manually with `roborev review` still work on excluded branches. Exact exclusions
apply to all automatic reviews.

### Excluded Commit Patterns

Skip automatic reviews for commits whose messages contain specific substrings
(case-insensitive matching):

```toml
excluded_commit_patterns = ["[skip review]", "wip:", "fixup!"]
```

When reviewing a range, the range is skipped only if every commit in the range
matches. Manually triggered reviews with `roborev review` are not affected.

Like `roborev review`, `roborev refine` reviews excluded branches and commits
because you asked for it.

### Exclude Patterns

Common lockfiles and generated files are excluded from review diffs by default:
`package-lock.json`, `yarn.lock`, `pnpm-lock.yaml`, `bun.lockb`, `bun.lock`,
`uv.lock`, `poetry.lock`, `Pipfile.lock`, `pdm.lock`, `go.sum`, `Cargo.lock`,
`Gemfile.lock`, `composer.lock`, `packages.lock.json`, `pubspec.lock`,
`mix.lock`, `Package.resolved`, `Podfile.lock`, `flake.lock`, and the `.beads/`,
`.gocache/`, and `.cache/` directories.

To exclude additional files, use `exclude_patterns` in either global or per-repo
config:

```toml
# .roborev.toml
exclude_patterns = ["generated.go", "*.pb.go", "vendor/"]
```

```toml
# ~/.roborev/config.toml
exclude_patterns = ["*.min.js", "dist/"]
```

Patterns can be filenames, directory names (with trailing `/`), or glob patterns
(including `**`). A pattern with a trailing `/` that matches a parent folder,
such as `vendor/` or `v*/`, also excludes git submodules inside it. To exclude
only the submodule, use its exact path from the repo root, such as
`vendor/dep/`; `dep/` or `vendor/d*/` won't match it. Both global and repo-level
patterns are merged. User patterns are appended to the built-in exclusion list.

A commit or range review whose changed files are all excluded is skipped with a
"nothing to review" reason, without a verdict, because no reviewer saw any code.
This applies to local, daemon, and CI reviews; the CI poller publishes "Review
skipped: nothing to review" on the pull request. Changed lockfiles still count,
since the prompt lists them. `roborev job show` reports the skip and its reason
whether you look it up by job ID or by commit, and MCP job rows include it as
`skip_reason`.

!!! note

    Security reviews (`--type security`) skip repo-level exclude patterns entirely.
    A compromised `.roborev.toml` on a branch cannot hide files from security
    review. Global-level patterns still apply.

### Prompt Size Budget

The `max_prompt_size` (per repo) and `default_max_prompt_size` (global) settings
control the inline prompt budget in bytes before file handoff. The per-repo
value takes precedence over the global default. The default is 204,800 bytes
(200 KiB).

```toml
# ~/.roborev/config.toml
default_max_prompt_size = 300000   # 300 KB global default

# .roborev.toml
max_prompt_size = 500000           # 500 KB for this repo only
```

Ordinary reviews, dirty reviews, stored task prompts, and synthesis use the same
prompt preparation. roborev first assembles the complete prompt, including its
discussion, instructions, and review content. If it exceeds the configured
inline budget, roborev writes that complete string to a repo-local `prompt.md`
snapshot and asks the agent to read it in full. The budget selects transport; it
does not reject the task or discard context. Synthesis uses the same
read-capable agent invocation as ordinary reviews for both inline prompts and
prompt files. Its instructions restrict the task to combining the supplied
reviews, with tools used only to read referenced prompt or review-input files.

Prior same-base range reviews may also use a separate XML snapshot. Those files
and the complete prompt snapshot stay available until the invocation finishes,
then are cleaned up together. Agents' actual context-window errors still follow
the normal failure or failover path.

By default, snapshots are written to `.roborev/` under the repo root so the
agent sandbox does not need broader filesystem access. Override the location
with `snapshot_dir` in `.roborev.toml`:

```toml
# .roborev.toml
snapshot_dir = ".cache/roborev"
```

`snapshot_dir` must be a relative path under the repo root, must not be inside
`.git`, and must not contain control characters. `roborev init` ensures the
configured directory is ignored in `.gitignore`; snapshot creation also writes a
local `.git/info/exclude` fallback for existing checkouts whose ignore setup is
stale.

### Post-Commit Review Mode

By default, the post-commit hook reviews the single commit at HEAD. Set
`post_commit_review = "branch"` to review all commits since the branch diverged
from the base branch instead:

```toml
post_commit_review = "branch"
```

When set to `"branch"`, each commit triggers a `merge-base..HEAD` range review
covering the entire branch. On the base branch itself (e.g. `main`), detached
HEAD, or any error, the hook falls back to a single-commit review.

This setting only affects the post-commit hook. `roborev review` is not changed
by this option.

### Post-commit review batching

By default, the post-commit hook queues a review after every commit. Configure
batching globally in `~/.roborev/config.toml` or per repository in
`.roborev.toml`:

```toml
post_commit_batch_size = 5
post_commit_quiet_period = "5m"
```

With both settings, the hook queues one review over the accumulated range as
soon as five commits are pending or five minutes pass without a new commit on
that branch. Each new commit resets the quiet-period timer. The count threshold
still queues immediately during a long burst of commits.

Each repository setting overrides its global value independently. Values below
`2` disable the count threshold. An empty quiet period or `"0"` disables the
timer. With neither threshold enabled, every commit is reviewed immediately. Set
only the quiet period to combine a burst of any size into one review. Durations
use Go syntax, such as `"30s"` or `"5m"`; negative durations are invalid.

Count-only batching returns without contacting the daemon until the threshold is
reached. A quiet period starts or contacts the daemon to register a timer.
Timers are per repository and branch, shared across linked worktrees. If timer
registration fails, the hook attempts to enqueue the accumulated range
immediately. Timers are canceled when the daemon stops; pending checkpoints
remain on disk and the next commit or push retries them. In a bare repository,
keep the worktree you committed in until its quiet-period review has finished.

Batch checkpoints are stored per branch in shared Git metadata, so linked
worktrees use the same pending range. The pre-push hook attempts to queue a
partial batch before its branch is pushed. It does not block the push if
queueing fails, and the checkpoint remains pending for a later hook. After a
rebase or amend, the next review covers everything since the last commit still
shared with the old history. Run `roborev init` after upgrading roborev to
install or update the pre-push hook.

When `post_commit_review = "branch"` is also set, the batching thresholds
control when a review is queued, while the review still covers the entire
branch.

### Auto-Close Passing Reviews

By default, all reviews remain open in the queue until you explicitly close
them. Set `auto_close_passing_reviews = true` to automatically close reviews
that pass. A review whose findings all fall below `review_min_severity` passes
and is closed too; the findings stay readable in the closed review:

```toml
auto_close_passing_reviews = true
```

When enabled, reviews with a passing verdict are closed immediately after the
verdict is parsed. Failed reviews remain open for attention. This is useful if
you only want to focus on reviews that found issues.

The option works in both global config (`~/.roborev/config.toml`) and per-repo
config (`.roborev.toml`). Per-repo settings override the global value.

## Isolated Review Checkouts

By default, the daemon runs local review agents in the checkout that queued the
review. If a worktree manager checks for processes inside a linked worktree, it
may refuse to remove that worktree until the review finishes.

Enable `isolate_reviews` to run agents in temporary detached checkouts owned by
the daemon:

```bash
roborev config set isolate_reviews true --global
```

You can also set `isolate_reviews = true` in `.roborev.toml`. A repository value
overrides the global setting, including an explicit `false`. The default is
`false`, and changes apply to subsequent job attempts.

- Commit reviews, range reviews, and their panel synthesis jobs use a checkout
    at the reviewed commit (the head of the range). This includes post-commit
    reviews.
- Agents, prompt Git reads, and temporary prompt files use the daemon-owned
    checkout. The original linked worktree can be removed while the agent runs.
    The detached checkout still shares the repository's Git objects; keep that
    object store available.
- The job keeps its original repository, branch, and worktree identity. Internal
    checkout paths are not substituted into events or filtering.
- Review configuration still comes from the source checkout. If that checkout is
    already gone when an attempt starts, the daemon uses the main repository's
    configuration. Prefer a global setting or configuration available in the
    main repository when using disposable worktrees.
- Each attempt gets its own checkout, removed after success, failure, or
    cancellation. Daemon startup cleans up checkouts left by an interrupted
    daemon.

Isolated attempts start fresh agent sessions even when `reuse_review_session` is
enabled. Their sessions remain available for usage accounting but are never
reused by later reviews, including after isolation is disabled. Each retry or
backup-agent attempt resolves `isolate_reviews` again; a later attempt that runs
without isolation can produce a reusable session.

After preparing the checkout, the daemon resolves the configuration path again
so it can use the main repository if the source worktree was removed during
setup. Configuration changes apply to subsequent attempts without restarting the
daemon.

Queued jobs and retries still need the repository path recorded on the job. For
a worktree linked to a main checkout, keep that main checkout available. For a
worktree created from a bare repository, roborev registers the linked checkout
itself as the repository path. Removing it lets the current agent finish, but
prevents queued jobs and retries from starting, even if the bare repository
remains available.

Isolated agents see committed files, without the source checkout's local edits,
untracked files, or ignored build artifacts. Creating the checkout adds disk use
and setup time, because the daemon initializes submodules and pulls Git LFS
files in it. Checkout failures follow the normal job retry policy without
falling back to running the agent in the source worktree.

Checkout setup uses your normal Git configuration, as
[refine's worktree](guides/auto-fixing.md#requirements) does. Credential
helpers, `url.insteadOf` rewrites, and proxy settings from your global and
system config apply, so private submodules clone the same way they do for you.
Terminal prompts and askpass stay disabled, so the credential source has to be
non-interactive, and Git hooks do not run during setup. CI review checkouts keep
an isolated Git configuration, because they can check out pull requests from
forks.

Dirty reviews and their synthesis jobs continue to use the source checkout.
Tasks, compact jobs, and background fixes keep their existing behavior. CI
reviews already use detached checkouts and do not depend on this setting.

## Global Configuration

Create `~/.roborev/config.toml` to set system-wide defaults.

```toml
default_agent = "codex"
default_model = "gpt-5.5"  # Default LLM
default_backup_model = "claude-sonnet-4-20250514"  # Model paired with default_backup_agent
server_addr = "127.0.0.1:7373"
max_workers = 4
job_timeout_minutes = 30          # Per-job timeout in minutes; plan-first background fixes add an equal planning budget
hook_timeout_seconds = 30         # Post-commit hook request timeout (0 = platform default: 3, 30 on Windows)
agent_quota_cooldown = "30m"      # Maximum quota cooldown after agent limits
review_guidelines = "Global review instructions for every repo."
hide_closed_by_default = true     # Start TUI with closed/failed/canceled hidden
mouse_enabled = true              # Enable mouse interactions in the TUI
tab_width = 4                     # Tab expansion width for code blocks in TUI (default: 2)
column_borders = true             # Show separators between TUI columns

[goal_review.kata_gate]
default = "block"                 # Trusted candidate-gate policy: block, warn, or off

[tui]
filter_repo = false               # Show all repos on startup (default: current repo)
filter_branch = false             # Show all branches on startup (default: current branch)
split_list_width = 72             # Split queue pane width in columns; 0 = automatic
layout = "stacked"                # Start stacked or split; empty = choose by terminal size
```

### Global Options

| Option | Type | Default | Description | Hot-Reload |
|--------|------|---------|-------------|------------|
| `default_agent` | string | auto-detect | Default AI agent to use | Yes |
| `default_backup_agent` | string | - | Fallback agent when the primary is unavailable or fails | Yes |
| `default_backup_model` | string | - | Model paired with `default_backup_agent` | Yes |
| `default_model` | string | agent default | Model to use (format varies by agent) | Yes |
| `analyze_agent` | string | default agent | Default agent for analysis jobs | Yes |
| `analyze_model` | string | agent default | Default model for analysis jobs | Yes |
| `analyze_reasoning` | string | agent default | Default reasoning level for analysis jobs | Yes |
| `daemon_managed` | bool | false | A service manager (launchd, systemd) owns the daemon: commands never start a detached daemon, and `roborev update` skips the restart. `ROBOREV_NO_AUTOSTART=1` does the same | No |
| `daemon_service_unit` | string | empty | Service started when a managed daemon is down: a launchd label (macOS) or systemd user unit (Linux) | No |
| `disable_promo` | bool | false | Never show the one-time [Kenn app notice](#kenn-app-notice). `KENN_NO_PROMO=1` does the same | No |
| `server_addr` | string | 127.0.0.1:7373 | Daemon listen address. Use `unix://` for Unix domain socket (see [Unix Domain Socket](#unix-domain-socket)) | No |
| `auth_key` | string | empty | Inline shared key for native daemon APIs. Takes precedence over file and environment sources | No |
| `auth_key_file` | string | empty | Owner-only file containing the shared key. See [Daemon authentication](#daemon-authentication) | No |
| `daemon_tls.*` | table | empty | Mutual TLS files for the daemon's TCP listener; see [Transport security](#transport-security) | No |
| `web.enabled` | bool | true | Serve the embedded browser application on a separate listener | No |
| `web.listen` | string | 127.0.0.1:0 | Browser listener address. Port 0 reuses the last automatic port for this data directory when available, or picks a free one. A non-loopback address requires `web.allowed_origins` and a browser token or daemon auth key | No |
| `web.public_origin` | string | - | Exact HTTPS origin exposed by a reverse proxy | No |
| `web.allowed_origins` | array | `[]` | Exact HTTP or HTTPS origins for token or shared-key login | No |
| `web.base_path` | string | - | Optional canonical routing prefix, without a trailing slash; not a same-origin security boundary | No |
| `web.auth_mode` | string | - | Browser admission mode; set `proxy` to delegate admission to an external access boundary | No |
| `web.auth_token` | string | - | Base64url-encoded 32-byte random token exchanged for a process-local browser session | No |
| `web.auth_token_file` | string | - | Host-local file containing the browser token; mutually exclusive with `web.auth_token` | No |
| `max_workers` | int | 4 | Number of parallel review workers. On reload, the daemon starts new workers right away; when the number drops, busy workers finish their current job before stopping. Starting the daemon with `--workers` fixes the count until restart | Yes |
| `agent_memory_max_mb` | int | 0 | Fail a job when the resident memory (RSS) of its processes, added together, exceeds this many MiB. The daemon samples every 2 seconds, stops the job's processes, and fails the job without retry or backup agent; a breach in the CI checker keeps the finished review and marks its check failed. Shared pages count once per process, so the sum can read well above actual use. A job can overshoot between samples; wrap the daemon in a cgroup limit for a hard cap. A change applies to the next job. 0 disables the limit. Linux and macOS only | Yes |
| `job_timeout_minutes` | int | 30 | Per-job timeout in minutes of wall-clock time, so time the machine spends asleep counts against it. Plan-first background fixes add an equal planning budget. A job that times out moves to its backup agent without rerunning, and the backup gets a full timeout of its own; a timeout on the backup, or with no backup, fails the job | Yes |
| `isolate_reviews` | bool | false | Run committed reviews in daemon-owned detached checkouts; see [Isolated Review Checkouts](#isolated-review-checkouts) | Yes |
| `review_avoid_author_agent` | bool | false | Use the backup agent when the review agent wrote the commits. See [Avoid the Author's Agent](#avoid-the-authors-agent) | Yes |
| `hook_timeout_seconds` | int | `3` (`30` on Windows) | Post-commit hook request timeout, in seconds. Raise it on Windows or large repos where the daemon's enqueue git calls are slow. Zero or negative values are ignored and fall back to the platform default | Yes |
| `post_commit_batch_size` | int | `1` | Number of commits to accumulate before an automatic post-commit review. Values below `2` disable the count threshold. A repo `.roborev.toml` value overrides it. See [Post-commit review batching](#post-commit-review-batching) | Yes |
| `post_commit_quiet_period` | string | - | Time without a new commit before reviewing a pending batch, as a Go duration such as `5m`. Empty or `0` disables the timer. A repo `.roborev.toml` value overrides it. See [Post-commit review batching](#post-commit-review-batching) | Yes |
| `prompt_retention_days` | int | `0` | Delete the stored prompts of review and range jobs this many days after they finish, except prompts supplied through the API. Zero or negative keeps prompts forever. See [Stored prompts and retention](#stored-prompts-and-retention) | Yes |
| `job_log_retention_days` | int | `30` | Delete job log files older than this many days. Zero or negative keeps logs forever. See [Stored prompts and retention](#stored-prompts-and-retention) | Yes |
| `agent_env_allowlist` | array | `[]` | Optional list of environment variable names agents may inherit from the daemon. When empty, agents inherit the environment of the process that started the daemon, minus forge credentials, daemon secrets, and preload hooks. Global only | Yes |
| `agent_quota_cooldown` | string | `30m0s` | Maximum daemon-wide cooldown after an agent quota or session-limit error, as a Go duration such as `10m`, `30m`, or `1h`. Panel reviews and synthesis steps with a fallback list ignore this cooldown, because a quota may cover only one model. Synthesis also ignores the cooldown without a list when it switches to a backup model on the same agent | Yes |
| `allow_unsafe_agents` | bool | false | Enable agentic mode globally | Yes |
| `anthropic_api_key` | string | - | Anthropic API key for Claude Code | Yes |
| `review_context_count` | int | 3 | Earlier reviews to include as context; `0` turns context off, but a range review still includes reviews of the commits inside it. A repo `.roborev.toml` value overrides it | Yes |
| `review_guidelines` | string | - | Global reviewer instructions included in review prompts for every repo | Yes |
| `review_mcp_config` | string | - | Absolute path to a Claude Code MCP config file that defines the servers strict review types may be granted. Global only; see [Strict Review Tool Policies](#strict-review-tool-policies) | Yes |
| `review_mcp_allowed_tools` | array | `[]` | Exact `server/tool` pairs that strict review types may request. Global only; see [Strict Review Tool Policies](#strict-review-tool-policies) | Yes |
| `reuse_review_session` | bool | false | (Experimental) Resume prior agent sessions on the same branch. See [Session Reuse](/docs/guides/reviewing-code/#session-reuse) | Yes |
| `reuse_review_session_lookback` | int | 0 | Max recent session candidates to consider (0 = unlimited) | Yes |
| `auto_close_passing_reviews` | bool | false | Automatically close reviews that pass, including reviews whose findings all fall below `review_min_severity` | Yes |
| `session_context.mode` | string | `off` | Agent session context in local commit and range reviews: `off` or `on`. See [Agent session context](#agent-session-context) | Yes |
| `kata_rubrics.mode` | string | `off` | Archive rubrics to referenced Kata issues; repository may only opt out | Yes (off only) |
| `kata_context.mode` | string | `off` | Kata task context in review prompts: `off`, `current`, or `open` | Yes |
| `kata_context.max_chars` | int | `50000` | Maximum bytes of Kata issue context to include | Yes |
| `integrations.kata.*` | table | disabled | Global-only explicit connection settings; see [Explicit Kata Connection](#explicit-kata-connection) | N/A |
| `goal_review.kata_gate.default` | string | `block` | Global candidate-gate policy: `block`, `warn`, or `off`; see [Engineering with Superpowers and Kata](/docs/integrations/goal-review/) | Yes |
| `review_min_severity` | string | - | Default lowest severity that fails a review: `critical`, `high`, `medium`, or `low`. Lower findings are still reported | Yes |
| `fix_min_severity` | string | - | Default minimum severity for `fix`: `critical`, `high`, `medium`, or `low` | Yes |
| `refine_min_severity` | string | - | Default minimum severity for `refine`: `critical`, `high`, `medium`, or `low` | Yes |
| `disable_codex_sandbox` | bool | false | Disable Codex `bwrap` sandboxing for systems where it is unavailable | Yes |
| `hide_closed_by_default` | bool | false | Start TUI with closed/failed/canceled reviews hidden | N/A |
| `tui.filter_repo` | bool | true | Auto-filter TUI to the current repo on startup | N/A |
| `tui.filter_branch` | bool | true | Auto-filter TUI to the current branch/worktree on startup | N/A |
| `tui.split_list_width` | int | 0 | Border-box width of the split-screen queue pane. Drag the divider to set it; 0 restores the automatic width | N/A |
| `tui.layout` | string | - | Queue layout on startup: `split` or `stacked`; empty chooses by terminal size. `L` still switches it for the session | N/A |
| `mouse_enabled` | bool | true | Enable mouse interactions in the TUI (also togglable from the TUI options menu) | N/A |
| `tab_width` | int | 2 | Tab expansion width for code blocks in TUI (1-16) | N/A |
| `column_borders` | bool | false | Show `▕` separators between TUI columns | N/A |
| `column_order` | array | | Custom queue column display order | N/A |
| `task_column_order` | array | | Custom task column display order | N/A |
| `claude_code_cmd` | string | `claude` | Custom path or name for the Claude Code binary | Yes |
| `codex_cmd` | string | `codex` | Custom path or name for the Codex binary | Yes |
| `gemini_cmd` | string | unset | Custom path or name for the Gemini-compatible binary; unset auto-prefers `agy` then `gemini` | Yes |
| `cursor_cmd` | string | `agent` | Custom path or name for the Cursor binary | Yes |
| `opencode_cmd` | string | `opencode` | Custom path or name for the OpenCode binary | Yes |
| `pi_cmd` | string | `pi` | Custom path or name for the Pi binary | Yes |
| `grok_cmd` | string | `grok` | Custom path or name for the Grok Build binary | Yes |
| `muse_cmd` | string | `muse` | Custom path or name for the Muse Code binary | Yes |
| `omp_cmd` | string | `omp` | Custom path or name for the omp binary | Yes |
| `droid_cmd` | string | `droid` | Custom path or name for the Factory Droid binary | Yes |
| `exclude_patterns` | array | `[]` | Filenames or glob patterns to exclude from review diffs globally | Yes |
| `default_max_prompt_size` | int | 204800 | Default inline prompt budget in bytes before file handoff | Yes |

!!! note

    The previous config key `hide_addressed_by_default` is still read as a fallback.
    If you have it set and `hide_closed_by_default` is not present, the old value is
    used automatically. No action is required, but new configs should use the new
    name.

### Review Search Embeddings

Lexical review-history search needs no configuration and never calls an
embedding provider. Semantic and hybrid search use an optional global-only
`[search.embeddings]` block in `~/.roborev/config.toml`:

```toml
[search.embeddings]
base_url = "https://api.voyageai.com/v1"
model = "voyage-4-large"
dims = 1024
api_key = { env = "VOYAGE_API_KEY" }
input_type_mode = "retrieval"
batch_size = 32
timeout_seconds = 30
```

| Option | Default | Description |
|--------|---------|-------------|
| `base_url` | - | OpenAI-compatible endpoint base; Roborev appends `/embeddings` unless the path already ends with it. Must not contain credentials, a query, or a fragment |
| `model` | - | Provider model identifier |
| `dims` | - | Required positive response dimension |
| `api_key` | - | The bearer key itself as a string, or `{ env = "NAME" }` or `{ file = "PATH" }` |
| `input_type_mode` | `none` | `none` omits `input_type`; `retrieval` sends `document` for indexing and `query` for search |
| `request_dimensions` | `false` | Send `dims` as the `dimensions` request field; enable only when the endpoint supports it |
| `document_prefix` | empty | Literal prefix added once to each review chunk before embedding; whitespace is preserved |
| `document_suffix` | empty | Literal suffix added once to each review chunk before embedding; whitespace is preserved |
| `query_prefix` | empty | Literal prefix added once to each search query before embedding; whitespace is preserved |
| `query_suffix` | empty | Literal suffix added once to each search query before embedding; whitespace is preserved |
| `fingerprint_salt` | - | Optional operator-controlled generation invalidator |
| `batch_size` | `32` | Maximum inputs per provider request |
| `model_context_tokens` | - | Operator-supplied conservative per-input token bound for packing batches; set together with `max_batch_tokens`. Does not tokenize or enforce input admission |
| `max_batch_tokens` | - | Provider's aggregate input-token cap per request; set together with `model_context_tokens` |
| `timeout_seconds` | `30` | Provider request timeout in seconds; it cannot extend the 30-second indexing pass or the three-second search query deadline |
| `trust_private_network` | `false` | Allow plain HTTP to a private-network endpoint (a private, link-local, or carrier-grade NAT address, or a host name) |

These are the standard embedding keys shared by Kenn tools, so the same block
works in any of them. `base_url`, `model`, and `dims` must be configured
together, and every other key requires them. Changing a prefix, a suffix, or
`request_dimensions` starts a replacement generation and prevents reuse of older
vectors; leaving them unset keeps existing vectors. See the
[EmbeddingGemma 2 text recipe](/docs/search/#configure-embeddinggemma-2-text-embeddings)
for an optional local native-768 example and its serving requirements.

When upgrading to 0.70.0, replace `api_key_env = "NAME"` with
`api_key = { env = "NAME" }`. See
[embedding credentials](/docs/search/#embedding-credentials) for setup and
troubleshooting.

`api_key` is the key itself as a string, or a table naming its source:
`{ env = "NAME" }` reads an environment variable and `{ file = "PATH" }` reads a
private file (a leading `~/` is your home directory). Leave it unset for an
endpoint that needs no key. A key file must be a regular file you own with mode
`0600`. On macOS and Linux the path may be a symlink if the file it points to
meets the same rule and other users can't change any folder on the way; Windows
refuses a symlinked key file. If the configured source is missing, empty,
unreadable, or insecure, the daemon starts normally with semantic search
disabled and makes no embedding requests. Reviews and lexical search continue
without startup warnings.

The Search section of `roborev daemon status` and `GET /api/health` reports
`credential` (`missing`, `rejected`, or `ok`), `credential_source` (never the
key), and a readable `credential_reason` when unavailable. `auto` search
includes the reason when falling back to lexical; explicit semantic/hybrid modes
fail with it. Provider rejection (401/403) clears after a successful embedding
request. A service-started daemon may not inherit shell variables; prefer
`api_key = { file = "..." }` for that setup. Embedding settings require a daemon
restart and cannot be overridden in `.roborev.toml`.

For Voyage, this release supports the default 1,024-dimensional output from
`voyage-4-large`. Roborev validates `dims` but does not send Voyage's
provider-specific `output_dimension` field, so non-default Voyage dimensions are
outside this release.

Enabling hosted embeddings sends rendered review and response prose to the
provider. That prose may quote code, paths, URLs, or logs. Raw prompts, diffs,
patches, command lines, job logs, token data, repository paths, and remote
identities are excluded from embedding input. See
[Review History Search](/docs/search/) for the full privacy boundary, backfill
behavior, health fields, and sidecar recovery.

### Hot-Reload

The daemon automatically watches `~/.roborev/config.toml` for changes. Most
settings take effect immediately without restarting the daemon.

**Settings that require daemon restart:** `server_addr`, `auth_key`,
`auth_key_file`, the `[web]` section, the `[mcp]` section, the `[sync]` section,
the `[search]` section, and `poll_interval` in the `[ci]` section.

If you add, change or remove the auth key while the daemon runs, the daemon logs
a warning and keeps the key it started with. A daemon that started without a key
keeps accepting requests without one until you restart it.

Changing `max_workers` resizes the worker pool without a restart. Lowering it
never cancels a running job: each busy worker above the new limit finishes its
job, then stops. If the daemon was started with `--workers`, that flag keeps the
pool size fixed and the daemon logs that it ignored the new file value.

Changing `[ci] enabled` starts or stops GitHub polling without a restart. After
you turn it off, the daemon starts no more polls, and a review already running
still posts when it finishes. Retries, cleanup of closed PRs, and the CI time
limit (`batch_timeout`) wait until CI is on again.

### Browser Application

Roborev serves its embedded browser application from a listener separate from
the loopback CLI API. Local browser access works without additional
configuration: `roborev ui` starts the daemon when needed and opens the
runtime-advertised browser origin.

To use an HTTPS reverse proxy on the same host, keep the daemon-side listener on
loopback and configure an exact public origin. Roborev can either authenticate
browsers with its own token or delegate admission to the proxy and private
network.

For Roborev token authentication, generate a compatible base64url value with:

```bash
openssl rand -base64 32 | tr '+/' '-_' | tr -d '='
```

Paste that command's output as `auth_token`:

```toml
[web]
enabled = true
listen = "127.0.0.1:7374"
public_origin = "https://reviews.example.com"
base_path = "/reviews"
auth_token_file = "/etc/roborev/web-auth-token"
```

`auth_token_file` must be a [private secret file](#secret-files).

`public_origin` must be an exact scheme-and-authority origin with no path. Set
`base_path` separately when the proxy mounts the browser application below a URL
prefix; it must start with `/`, have no trailing slash, query, fragment, percent
escape, backslash, control character, surrounding whitespace, or path traversal.
The token file must contain exactly one base64url-encoded 32-byte token,
optionally followed by one terminal newline. It is mutually exclusive with
`auth_token` and is read when the daemon starts, so the token bytes do not need
to be stored in the configuration file.

If a daemon auth key source is configured, you can omit both browser token
settings and use that key at login, including through an HTTPS `public_origin`.
A configured browser token takes precedence over the shared key for browser
login. When the key comes from the environment, doctor checks its own
environment, which may differ from the daemon service environment.

For a [proxy in another container](web-ui.md#proxy-in-another-container), set
`web.listen` to an address the proxy can reach and set `web.allowed_origins` to
a nonempty list of exact origins without paths or wildcards. The list requires a
browser token or daemon auth key and cannot be combined with
`auth_mode = "proxy"`. Roborev also accepts `public_origin` if configured. On a
non-loopback listener, every session is remote, and without `public_origin`
Roborev advertises the first listed origin, so list the origin opened by
`roborev ui` first. Use one origin per hostname, a fixed backend port, and a
trusted network, because plain HTTP exposes credentials and session data.

To use the reverse proxy or private network as the admission boundary instead,
configure proxy authentication and omit both token settings:

```toml
[web]
enabled = true
listen = "127.0.0.1:7374"
public_origin = "https://reviews.example.com"
base_path = "/reviews"
auth_mode = "proxy"
```

Proxy mode is explicit and requires an exact HTTPS `public_origin`. Roborev
automatically creates its normal process-local browser session after validating
the public Host, exact Origin, same-origin browser fetch metadata, and
forwarding request shape. Proxy sessions keep the restricted remote-user
capabilities and all mutation requests still require the tab-scoped CSRF
credential. Unknown auth modes and proxy configurations containing either token
setting fail before the listener starts.

When a daemon auth key source is also configured, configure the proxy to add
`Authorization: Bearer <key>` to backend requests for `/api/ui/session` and its
subpaths (including `base_path`, if configured). Those endpoints reject missing
or incorrect keys. Keep the injected key in the proxy's protected configuration;
the browser uses its normal session credentials afterward.

The proxy must preserve the public `Host`, set conventional forwarding headers,
and avoid buffering `/api/stream/events` and streamed `/api/job/output`
responses. Proxy authentication requires a loopback listener and an exact HTTPS
`public_origin`. The CLI API remains private on its original listener.

The browser session cookie uses `/` when `base_path` is empty and
`base_path + "/"` when a prefix is configured. That path scope reduces
incidental cookie transmission, but it is not an authorization boundary: scripts
on the same origin can still make requests below the prefix. `base_path`
provides routing only. Token deployments should use a dedicated origin. Proxy
deployments must trust every application served from the configured origin; use
a dedicated origin when that is not true.

In token mode, the browser exchanges the daemon token for an HTTP-only cookie
and tab-scoped credentials. The token is entered after the public shell opens
and is never retained by the application. Every daemon restart requires the
token again, including from the daemon host. Invalid logins trigger a
process-wide exponential cooldown. A valid token bypasses that cooldown and
resets the failure count immediately. In proxy mode, successful same-origin
bootstrap creates those credentials automatically; a stale cookie after restart
is replaced without displaying the token prompt.

The shell itself is public so a cross-site deep link can load while the session
cookie uses `SameSite=Strict`. Its subsequent same-origin bootstrap request
receives the cookie and creates credentials stored only for that tab. Disable
the listener with `web.enabled = false`; in that mode, `roborev ui` reports that
browser access needs to be configured instead of opening a dead URL.

See [Browser UI](/docs/web-ui/) for the exact installed-user workflow, a
Tailscale Serve recipe, browser-session behavior, and the analytics metric
definitions.

### MCP Server

The daemon can serve a [Model Context Protocol](/docs/integrations/mcp/)
endpoint at `/mcp` on its API listener. It supports review reads, comments,
closure, snoozing, and hook fix completion. It cannot start reviews. It is off
by default:

```toml
[mcp]
enabled = true
```

Enabling it requires a daemon restart. The stdio transport, `roborev mcp serve`,
needs no configuration.

### Data Directory

All roborev data is stored in `~/.roborev/` by default:

```
~/.roborev/
├── config.toml       # Global configuration
├── daemon.json       # Runtime state (port, PID)
├── post-commit.log   # JSONL log of post-commit hook invocations
├── reviews.db        # SQLite database
└── logs/jobs/        # Persistent job output logs
```

Override with the `ROBOREV_DATA_DIR` environment variable:

```bash
export ROBOREV_DATA_DIR=/custom/path
```

### Stored prompts and retention

Roborev compresses stored prompts, dirty-review diffs, and fix patches to reduce
disk use and keep large payloads out of queue queries. A review prompt includes
the full diff under review, so it is usually far larger than the review itself.
Before updating from a version older than 0.72.0, follow the
[upgrade steps](/docs/installation/#upgrading-to-0720). Downgrading after the
conversion is unsupported.

How roborev stores it:

- Each job's prompt, a dirty review's frozen diff, and a fix job's patch live in
    the `job_content` table, compressed with zstd. Prompts typically shrink to a
    quarter of their size or less.
- Listing and counting jobs reads only job metadata. The TUI and web job lists
    do not load prompts of finished jobs; other API callers get them only when
    they request them.
- Each prompt is stored once, on its job. The prompt view of a review shows the
    job's stored prompt. For a plan-first fix job, the generated plan appears in
    the review output rather than in the prompt.
- Agent output logs are separate files under `logs/jobs/`.

The first daemon start after upgrading from a release that stored prompts inline
converts the database in place:

1. It compresses every stored prompt, diff, and patch into `job_content`.
1. It removes the old copies from `review_jobs`, `reviews`, and
    `legacy_reviews`.
1. It runs `VACUUM` once to return the freed space to the filesystem.

Conversion time grows with the size of the database; a database of tens of
gigabytes can take several minutes. Until it finishes, the daemon does not
accept requests.

The conversion writes compressed rows and a write-ahead log while the original
data still exists. SQLite documents that
[`VACUUM` can need up to twice the database file's size in free disk space](https://www.sqlite.org/lang_vacuum.html#how_vacuum_works).
Do not estimate peak disk use from the final compressed size alone. If the
conversion stops before the old columns are removed, their copies stay in place
and the next start repeats the conversion. Once those columns are removed,
`job_content` holds the complete payloads. If only `VACUUM` fails, the daemon
logs the error and starts normally; the freed space stays inside the file and
new jobs reuse it.

PostgreSQL sync upgrades its schema to version 24 to record which job attempt
produced each review. Upgrade all machines that share the mirror together; older
clients refuse this newer schema.

- Job prompts sync as plain text. A rerun's new prompt replaces the job's prompt
    in PostgreSQL.
- Rerunning a pulled job transfers the current attempt to this machine. It
    uploads the new prompt, review, and comments; older attempts cannot replace
    them. Other machines receive the newest review for that job.
- The upgrade queues every nonempty prompt eligible for sync from this machine
    for another upload. Older clients could mark a rerun as synced while
    PostgreSQL still held its first prompt. Retention keeps these prompts until
    the new upload finishes. The current review uploads again with its producing
    attempt. Pending edits to that same review survive this repair. Imported
    jobs keep their sync markers. Applied or rebased fixes upload as completed
    attempts; whether their patch was applied stays local to each checkout.
- Closing a cached legacy review after a peer converts it keeps the converted
    content and syncs the closure. The closing machine receives the conversion
    on its next pull.
- Reviews sync with their producing attempt. A failed, canceled, or skipped
    rerun on another machine leaves the completed review in the shared database
    if that machine runs a version with this protection. That machine shows its
    own failed attempt until a newer attempt replaces it. A failed rerun on the
    machine that produced the review still clears it. An older attempt that
    finishes later cannot replace a newer attempt's output. A rerun that
    replaces the shared attempt also updates the agent and start time on other
    machines. A rerun sorts after its predecessor even when this machine's clock
    is behind. If two machines rerun the same job with identical enqueue times,
    the producing machine ID breaks the tie so both machines keep the same
    attempt and review. If sync imports a newer attempt while a local agent is
    running, the daemon cancels the old agent and keeps its remaining writes and
    completion actions from changing the imported result.
- Historical review prompts remain available after upgrading the mirror. For
    completed review and range jobs, the current historical review supplies the
    prompt when it has one, because older clients could leave the job's prompt
    stale after a rerun. The job's own prompt wins when the review's copy only
    names a temporary prompt file. New reviews store their prompt only on the
    job.

By default, `prompt_retention_days` is `0` (keep prompts forever) and
`job_log_retention_days` is `30` (delete raw agent job logs after 30 days; set
`0` to keep them forever). The daemon applies both settings at startup and then
hourly. A changed setting takes effect at the next hourly pass:

```toml
prompt_retention_days = 90   # remove prompts of review and range jobs finished over 90 days ago
job_log_retention_days = 30  # remove job log files older than 30 days (default; 0 keeps forever)
```

- `prompt_retention_days` removes only the prompt of finished review and range
    jobs. Reviews, findings, comments, verdicts, dirty-review diffs, fix
    patches, and the prompts of every other job type, such as dirty, task, fix,
    compact, synthesis, insights, and goal-review jobs, are kept. A rerun
    rebuilds review and range prompts from git whether or not the old prompt was
    removed, so removal only empties the prompt view of old jobs.
- Review prompts you supply through the API are also kept, because roborev
    cannot rebuild them. See
    [Supplying a review prompt](/docs/automation/supplied-review-prompts/).
- Removed prompts free space inside `reviews.db` that new jobs reuse. The file
    itself does not shrink.
- While PostgreSQL sync is enabled, or was enabled when the daemon started, a
    job keeps its prompt until sync has pushed it, so retention never removes a
    prompt that PostgreSQL lacks. Retention removes no prompts until sync has
    connected, because a new sync database resets which jobs count as pushed.
- `job_log_retention_days` deletes log files by modification time, the same
    files that `roborev job log clean --days N` removes. Logs that a running job
    still writes to are kept.

### Unix Domain Socket

On Unix systems, the daemon can listen on a Unix domain socket instead of TCP
loopback. This provides filesystem-level access control: the socket is created
with `0600` permissions and its parent directory with `0700`, so only the owning
user can connect.

The default TCP daemon also tries to expose this private socket as an alternate
endpoint. Clients can fall back to it when a sandbox blocks TCP loopback. This
alternate is best-effort: if the socket cannot be created, the daemon warns and
continues serving TCP. Its path is namespaced by the configured data directory
and advertised through daemon runtime metadata, so isolated daemons do not
replace one another's fallback. An explicit `server_addr = "unix://"`
configuration remains socket-only.

To enable Unix domain sockets, set `server_addr` to `unix://`:

```toml
# ~/.roborev/config.toml
server_addr = "unix://"
```

With `unix://` (no path), the socket is created at
`$XDG_RUNTIME_DIR/roborev/daemon.sock` when `$XDG_RUNTIME_DIR` is set and points
to an existing absolute directory. Otherwise, the socket is placed under the
platform temp directory (e.g. `/tmp` on Linux, `/var/folders/.../T` on macOS) at
`{tempdir}/roborev-{UID}/daemon.sock`, where `{UID}` is your numeric user ID. To
use a specific path:

```toml
server_addr = "unix:///var/run/roborev/daemon.sock"
```

The CLI flag works the same way:

```bash
roborev --server unix:// tui
roborev daemon run --addr "unix:///custom/path.sock"
```

Stale socket files from previous daemon runs are cleaned up automatically on
startup. The daemon does not start if another process answers on the socket or
if the path holds any other kind of file. The socket is removed on graceful
shutdown.

!!! note

    Unix domain sockets are not supported on Windows. Socket path length is limited
    to 104 bytes on macOS and 108 bytes on Linux.

### Daemon authentication

Set a shared key to require authentication for native daemon APIs, including
reads, shutdown, streaming, profiling, MCP and the OpenAPI document. With no key
source configured, authentication stays disabled. Repo config cannot override
the key.

Without a key, any program that can reach the daemon's TCP address can use the
API, but web pages cannot. The daemon answers HTTP 403 when:

- The `Host` header is not `localhost` or a loopback IP address. Any port is
    accepted, so SSH port forwarding works.
- A browser sends a write, such as a `POST`, for a page from another origin.

A reverse proxy or container that reaches the daemon by another host name must
send a loopback `Host` header, or you can set a key. Requests over a Unix socket
skip these checks. So do `GET /api/ping` and `GET /api/health`, which then
return only the fields that callers without a key get.

To keep the key out of your global config, create a private file in your
existing roborev directory. On Unix, generate 32 random bytes as 64 lowercase
hex characters in a new file.

```bash
(set -C && umask 077 && openssl rand -hex 32 > ~/.roborev/auth.key)
```

Point your global config at the file. If replacing an inline `auth_key`, remove
it from the config so that the file takes effect.

```toml
# ~/.roborev/config.toml
auth_key_file = "~/.roborev/auth.key"
```

The daemon, CLI, hooks and TUI choose the first configured source in this order.

1. A nonempty inline `auth_key` in global config. An empty string counts as
    unset.

1. A nonempty `auth_key_file` in global config.

1. Either `ROBOREV_AUTH_KEY` (the key) or `ROBOREV_AUTH_KEY_FILE` (the path). If
    roborev reaches this step, setting both variables is an error, even if one
    is empty. A service-managed daemon needs the variable in its service
    environment. An exported `ROBOREV_AUTH_KEY` is now an active auth source;
    remove it if you do not intend to enable daemon authentication.

    Hooks launched without your shell environment, such as commits from a GUI or
    IDE, do not receive environment-sourced keys. Use `auth_key_file` for those
    clients.

    Roborev removes both variables from agent processes and commands they run,
    including post-commit hooks triggered by an agent's `git commit`. If agents
    run roborev commands or commit with the hook, use `auth_key_file` in global
    config. The agent needs the same global config and read access to the key
    file; `ROBOREV_DATA_DIR` is passed through to agent processes.

Use an absolute path or a path starting with `~/` for either file setting.
Follow the [private secret file rules](#secret-files). On macOS and Linux, even
root-owned key files must deny all group and other access. A missing, unreadable
or empty file, an empty selected variable, or a key outside the 64-character
lowercase hex format stops daemon startup and blocks native client requests.
Roborev never falls back to a lower-priority source after an error.

If you use an inline key, keep the global config private. On Unix, run
`chmod 600 ~/.roborev/config.toml`. Roborev writes it with mode `0600`.
`roborev config get auth_key --global` and config lists mask inline keys. Config
writes preserve file references and never copy resolved keys into the config.
Older roborev versions ignore `auth_key_file`; restore an inline key before
rolling back to avoid leaving the daemon unauthenticated.

Give each client account the same key through its own config or environment. An
explicit `daemon run --config` file must exist. Clients still use their usual
global config under `ROBOREV_DATA_DIR`. The key stays out of daemon runtime
files. Native `--server` addresses and Unix sockets follow the same rules. See
[Transport security](#transport-security). Remote `--server https://…` requests
ignore these sources and use [request signing](advanced/request-signing.md) with
`[remote_client]` credentials for the `[remote]` listener.

If posting a fix comment or enqueueing its follow-up review returns HTTP 401,
the CLI reports access denied and directs you to check the daemon auth key
source (`auth_key`, `auth_key_file`, `ROBOREV_AUTH_KEY` or
`ROBOREV_AUTH_KEY_FILE`). It does not retry the write or start daemon recovery.

The browser UI requires this key at login when no explicit `[web]` token or
trusted proxy authentication is configured. An explicit browser token remains an
independent login credential. When `auth_key` is enabled with proxy mode, the
reverse proxy must supply `Authorization: Bearer <key>` to the backend
`/api/ui/session` endpoints (below `web.base_path`, if configured). Forwarding
headers alone cannot authenticate the proxy on a shared host. Browser
authentication keeps its existing session, origin and CSRF checks.

To rotate the key, stop the daemon while the old key is still configured. If the
daemon and clients share one key file, overwrite it once with
`(umask 077; openssl rand -hex 32 > ~/.roborev/auth.key)`. Otherwise, update
each account's key source.

```bash
roborev daemon stop
# Update the shared key file or other key sources.
roborev daemon start
```

For a service-managed daemon, stop and start the service instead. The daemon
keeps its startup key. Native clients reread config and key files for later
requests. Restart clients to pick up changes to their environment or to retry
failed discovery after correcting their config.

Native HTTP clients validate key sources separately from other settings. An
unrelated invalid setting does not prevent them from using a valid key.
Malformed TOML prevents requests from being sent.

MCP installers do not configure HTTP authentication headers. Use the default
stdio transport when `auth_key` is set; see
[MCP Server](/docs/integrations/mcp/).

Custom API clients send the key in an HTTP header:

```bash
curl -H "Authorization: Bearer $ROBOREV_AUTH_KEY" \
  http://127.0.0.1:7373/api/status
```

With `[daemon_tls]` configured, use `https://` and add
`--cacert ca.pem --cert client.pem --key client-key.pem`.

The curl example reads `ROBOREV_AUTH_KEY` directly. Exporting it also makes it
available to roborev as an environment source. Missing or incorrect credentials
return HTTP 401. Query-string keys are not accepted.

Two routes answer callers that send no key, so a monitor or another account can
confirm that the daemon is running:

- `GET /api/ping` returns the service name, version, process ID and MCP URL.
- `GET /api/health` returns only `healthy`, `ready`, `uptime` and `version`.
    Component details and recent errors can contain paths and agent output, so
    they need the key.

A caller that sends a wrong key still gets HTTP 401 on these routes. Go
consumers can use `client.NewWithAuthKey(baseURL, key)`. Roborev clients scope
keys to their configured endpoint and do not follow redirects.

This is a local shared-key mechanism. It does not isolate processes that already
run as the daemon owner's account or can read its config.

#### Transport security

Plain TCP does not prove which process is listening. While the daemon is
stopped, another local account could bind its port and capture a key sent there.
Roborev clients choose a transport in this order:

- **The private Unix socket.** On Linux and macOS, the TCP daemon also listens
    on a socket that only its owner can open (see
    [Unix Domain Socket](#unix-domain-socket)). Clients use it automatically
    when the daemon publishes it.
- **Mutual TLS over TCP.** With `[daemon_tls]` configured, the daemon requires
    TLS and a client certificate signed by your CA on its TCP listener, and
    clients trust only that CA. Callers without a client certificate can still
    reach the ping and health routes described above.
- **Plain TCP to a known address.** Otherwise clients send the key over plain
    TCP, but only to an address a running daemon published or a `--server`
    address you give. This covers Windows, a socket file that was removed, and
    daemons older than v0.65.0.

When no running daemon has published an address, clients do not send the key
over plain TCP to the default address. Commands that need the daemon start it
instead. Remote `https://` daemons use signed requests and are not affected. On
shared machines, configure `[daemon_tls]` if another account could bind the
daemon's port while it runs on plain TCP.

Create the CA and certificates with your usual tooling. The daemon certificate
needs a subject alternative name for the address clients dial, such as
`IP:127.0.0.1`, and the server authentication extended key usage. The client
certificate needs the client authentication extended key usage. Use absolute
paths. `key_file` and `client_key_file` also accept a leading `~/` for your home
directory:

```toml
# ~/.roborev/config.toml
[daemon_tls]
ca_file = "/home/user-a/.roborev/pki/ca.pem"
cert_file = "/home/user-a/.roborev/pki/daemon.pem"
key_file = "/home/user-a/.roborev/pki/daemon-key.pem"
client_cert_file = "/home/user-a/.roborev/pki/client.pem"
client_key_file = "/home/user-a/.roborev/pki/client-key.pem"
```

The daemon reads `cert_file` and `key_file`. Clients read `ca_file`,
`client_cert_file` and `client_key_file`, so another account's config needs only
those three. If a file is missing or does not match, the daemon refuses to
start, and `roborev doctor` reports which file failed to load.

The daemon reads `[daemon_tls]` only when it starts, but commands read it every
time. Stop the daemon before you add, remove or change `[daemon_tls]`, then
start it again:

1. Run `roborev daemon stop`.
1. Edit `[daemon_tls]`.
1. Run `roborev daemon start`.

If you change the settings first, commands and the running daemon disagree about
TLS, and requests over TCP fail. `daemon stop` and `daemon restart` then work
only through the daemon's Unix socket. Windows has no socket, and on Linux and
macOS the socket can be missing.

### Persistent Daemon

The daemon starts automatically when you run `roborev init` or any command that
needs it, and stays running in the background. This is sufficient for most
users. If you want the daemon to survive reboots, restart on failure, or be
managed alongside other system services, set up a system service.

Daemon startup waits up to two minutes for database migrations and readiness.
While waiting, the CLI reports elapsed time, the startup log path, and the
latest log message from the current attempt every 15 seconds. These notices go
to stderr. If startup times out, the error includes the log path and the error
the daemon logged, or its latest message if it logged no error. The daemon may
still be initializing, so check that log before retrying.

If the daemon exits during startup, the command that started it shows the error
the daemon logged, or its latest message if it logged no error, and the log
path. `roborev daemon restart` and `roborev update` do the same when the new
daemon fails to start. While the daemon is stopped, `roborev daemon status` and
`roborev doctor` show the startup log path. If a service manager runs the
daemon, they omit the path; check the service's own log.

!!! warning "Use `--no-daemon` with system services"

    If you manage the daemon with systemd or launchd, use `roborev init --no-daemon`
    when registering repos. Otherwise, `roborev init` auto-starts a background
    daemon that the service must stop before it can start.

Before you run a snippet below that writes a service file, check that
`command -v roborev` prints an absolute path, one that starts with `/`. Spaces
in the path are fine, but special characters such as `&`, `<`, `%`, `"`, `'`,
and `\` can break the service file.

**macOS (launchd):**

```bash
# Resolve paths. Homebrew prefix differs between Intel and Apple Silicon
ROBOREV_BIN="$(command -v roborev)"
BREW_PREFIX="$(brew --prefix 2>/dev/null || echo /usr/local)"

mkdir -p ~/Library/Logs/roborev ~/Library/LaunchAgents
cat > ~/Library/LaunchAgents/com.roborev.daemon.plist << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.roborev.daemon</string>
    <key>ProgramArguments</key>
    <array>
        <string>${ROBOREV_BIN}</string>
        <string>daemon</string>
        <string>run</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>${BREW_PREFIX}/bin:${BREW_PREFIX}/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>${HOME}/Library/Logs/roborev/daemon.log</string>
    <key>StandardErrorPath</key>
    <string>${HOME}/Library/Logs/roborev/daemon.log</string>
</dict>
</plist>
EOF

launchctl load ~/Library/LaunchAgents/com.roborev.daemon.plist
```

On macOS, recovery finds the daemon's LaunchAgent by matching the daemon or an
ancestor against the jobs listed by `launchctl print` in the user's domains. An
outdated daemon owned by that job is replaced with `launchctl kickstart` after
running reviews finish. A wrapper child or another installation stays in use. An
unreadable job stops recovery before shutdown. `roborev daemon restart` and
`roborev update` replace the daemon through its job too. They stop before
shutdown for a wrapper child, another installation, or an unreadable job. Use
`roborev update --no-restart` to install without restarting.

The heredoc expands `${ROBOREV_BIN}`, `${BREW_PREFIX}`, and `${HOME}` at
generation time so the plist contains absolute paths. Launchd does not expand
`~` or environment variables in plist values.

**Linux (systemd):**

roborev ships with `roborev.service` and `roborev.socket` unit files in its
`packaging/systemd/` directory. If your package manager installed the unit
files, enable the user-level service:

```bash
systemctl --user enable --now roborev
```

Ordinary CLI commands replace a responsive outdated daemon through its owning
user service after active reviews finish:

1. Under the start lock, the command rediscovers the daemon and reuses a
    responsive replacement already running this CLI's version.
1. The command holding the lock waits for active reviews to drain with no time
    limit. Competing commands wait for that drain, then reuse the replacement.
1. It runs `systemctl --user start` for the unit and waits up to two minutes
    until a responsive daemon is the unit's `MainPID`. If socket activation
    already started a replacement, `start` leaves it running.

Automatic replacement applies when the daemon is the main process of a
non-transient user service with `Type=simple`, `Type=exec`, or `Type=notify`,
and its configured `ExecStart` path resolves to the CLI's executable file. A CLI
process whose binary was replaced after it started counts as another
installation. A stable symlink still identifies the installation after an
upgrade retargets it and removes the old binary; atomic package replacements
also retain their identity. For `RemainAfterExit=yes`, transient units, and
other unsupported service types, a responsive daemon stays usable and the
command prints a manual restart command. If that daemon stops responding,
commands report the service failure and restart guidance; `status` reports its
current liveness and the failure.

These daemons stay in use while they respond and report an error otherwise:

- A daemon from another installation.
- A daemon started as a child of the main process of `roborev.service`, such as
    by a wrapper script.

A daemon that runs as a wrapper child of the main process of any other unit,
such as a terminal server or an agent harness, is treated like a daemon outside
any service: recovery prints no skipped message and no advice to restart that
unit, and takeover at daemon start follows the same rule. A responsive daemon
still follows the usual rules for daemons outside a service. If the other unit
cannot be read, recovery still reports it, because it cannot tell whether that
unit runs the daemon directly. `roborev daemon restart` restarts such a daemon
detached.

A daemon that only shares a unit's cgroup uses ordinary detached recovery. For
example, `roborev daemon start` in a `Type=oneshot` unit with
`RemainAfterExit=yes` leaves a daemon that is not the unit's main process. With
`Type=forking`, systemd tracks the forked daemon as the main process, so it
counts as an unsupported service type. If the user service manager is
unavailable, a responsive daemon stays running; the command explains why
recovery was skipped. A responsive daemon that the service cannot replace stays
in use without waiting for another command's recovery.

Commands read the daemon's cgroup when they first find it. If the original PID
disappears before ownership lookup and no replacement responds, recovery uses
ordinary detached startup when the daemon ran outside every user service or the
user manager cannot answer. Otherwise recovery waits up to two minutes for a
managed replacement.

Before managed recovery drains reviews or starts the service, local
`roborev daemon pause` must save the pause through the current daemon. A live
managed daemon that fails HTTP probes stays running, and the command reports the
error with manual restart guidance. If rediscovery misses the daemon, the
command tries its last known runtime API unless ownership lookup confirms the
process has exited. In that case, recovery returns an error without dialing an
activation socket that could start unpaused workers. This keeps replacement
workers from claiming queued jobs. If the pause write fails, recovery returns an
error before draining reviews or starting the service. If recovery fails after
saving the pause, the queue stays paused until `unpause`. Once a daemon is
ready, the CLI applies the requested state through the API, including when a
healthy current daemon stays running. A cold detached start applies the
requested state before its workers start. Explicit `--server` requests stay
API-only.

`roborev daemon restart` and `roborev update` replace a daemon owned by a user
service through its unit too. Once the daemon shuts down, they run
`systemctl --user start` and wait until the new daemon is the unit's `MainPID`,
so the daemon keeps running after the command's terminal or agent session ends.
They stop before shutdown and print the `systemctl --user restart` command for a
wrapper child of `roborev.service`, another installation, or an unsupported
unit, and stop with the lookup error when `roborev.service` cannot be read. A
daemon that runs outside every user service, or below another unit's main
process (a terminal server, an agent harness), restarts as a detached process.
So does a daemon under another unit that cannot be read, for example from a
session without access to the user manager, even when that unit runs the daemon
directly. Use `roborev update --no-restart` to install without restarting.

For on-demand startup via socket activation, enable the socket unit instead. The
daemon starts automatically when a client connects and uses `Type=notify` to
signal readiness back to systemd:

```bash
systemctl --user enable --now roborev.socket
```

If the unit files are not available (e.g., you used `go install` or the install
script), create a service unit manually. This covers the always-on service mode;
socket activation requires the bundled unit files.

```bash
# Resolve the actual binary path for ExecStart
ROBOREV_BIN="$(command -v roborev)"

mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/roborev.service << EOF
[Unit]
Description=roborev daemon
After=network.target

[Service]
ExecStart="${ROBOREV_BIN}" daemon run
Restart=on-failure

[Install]
WantedBy=default.target
EOF

systemctl --user enable --now roborev
```

#### Managed daemon mode

When launchd or systemd owns the daemon, set `daemon_managed = true` in
`~/.roborev/config.toml` (or set `ROBOREV_NO_AUTOSTART=1`), and optionally set
`daemon_service_unit` to a launchd label (macOS, expanded to
`gui/<uid>/<label>`) or systemd user unit (Linux):

```toml
daemon_managed = true
daemon_service_unit = "com.roborev.daemon" # or "roborev.service" on Linux
```

With managed mode enabled:

- CLI commands never launch a detached daemon that inherits the caller's
    environment.
- `roborev daemon status` reports whether the daemon is running without starting
    it.
- When no daemon is running, commands that need it start `daemon_service_unit`
    through `launchctl kickstart` or `systemctl --user start`, wait up to 10
    seconds for a live runtime record, and fail with a service-start hint if it
    is still unavailable.
- Git post-commit hooks check once without starting the service or waiting, so
    commits go through unqueued while the service is down.
- `roborev update` behaves as if `--no-restart` were given so the service
    manager restarts the daemon on its own schedule.

### Environment Variables

| Variable | Description |
|----------|-------------|
| `ROBOREV_DATA_DIR` | Override default data directory (`~/.roborev`) |
| `ROBOREV_NO_AUTOSTART` | Set to `1` when launchd or systemd runs the daemon; same as `daemon_managed = true` |
| `ROBOREV_COLOR_MODE` | Color theme: `auto` (default), `dark`, `light`, `none`. See [Color Mode](#color-mode) |
| `ROBOREV_TELEMETRY_ENABLED` | Set to `0` to turn off usage telemetry. See [Usage Reporting](#telemetry) |
| `TELEMETRY_ENABLED` | Set to `1` to turn on usage telemetry, or `0` to turn it off |
| `DO_NOT_TRACK` | Set to `1` to turn off usage telemetry |
| `KENN_NO_PROMO` | Set to `1` to never show the one-time Kenn app notice. See [Kenn App Notice](#kenn-app-notice) |
| `VOYAGE_API_KEY` | Example credential source for Voyage when named by `search.embeddings.api_key = { env = "VOYAGE_API_KEY" }` |
| `NO_COLOR` | Set to any value to disable all color output ([no-color.org](https://no-color.org)) |

### Usage Reporting {#telemetry}

roborev can send general, anonymous usage telemetry. Usage telemetry is off
unless you have opted in or set `TELEMETRY_ENABLED=1`. Any of these turns it
off, even after you opted in: `ROBOREV_TELEMETRY_ENABLED=0`,
`TELEMETRY_ENABLED=0`, `DO_NOT_TRACK=1`, or `CI` set to any value. The daemon
reads these from its own environment when it starts, so set them where the
daemon starts, such as its launchd or systemd service, and restart it.
Development builds never send it.

### Kenn App Notice

roborev mentions the Kenn app private beta once per data directory. The notice
appears as a line on stderr after `roborev init`, `roborev daemon start`, or
`roborev daemon restart` succeeds in a terminal, or as a banner in the web UI,
whichever comes first. People who already have the Kenn app never see it:
roborev checks for the `Kenn` folder that the app creates in your user config
directory. The file `kenn-app-notice-seen` in the data directory records that it
was shown.

If you turned on [usage reporting](#telemetry), roborev reports that the banner
was shown and that its link was clicked, with no other details about the notice.
Otherwise it reports nothing. The terminal line never reports anything. The
signup link itself tells kenn.io that the visitor came from roborev.

To never show it, set `disable_promo = true` in `~/.roborev/config.toml` or
`KENN_NO_PROMO=1` in the environment of the daemon and your shell.

### Color Mode

The TUI automatically adapts to light and dark terminals by default. Use
`ROBOREV_COLOR_MODE` to override the auto-detection:

| Value | Behavior |
|-------|----------|
| `auto` | Detect terminal background color (default) |
| `dark` | Force dark color palette |
| `light` | Force light color palette |
| `none` | Strip all colors (equivalent to `NO_COLOR=1`) |

```bash
ROBOREV_COLOR_MODE=dark roborev tui
```

`NO_COLOR` takes precedence over `ROBOREV_COLOR_MODE` at all layers. When
`NO_COLOR` is set, all ANSI color sequences are stripped regardless of
`ROBOREV_COLOR_MODE`.

In Windows Terminal, standalone commands such as `log`, `fix`, and `refine`
attempt background detection once, provided standard input and output are
console handles and no input is queued. They wait up to five seconds, matching
termenv's Unix query timeout, then keep the dark palette if detection fails. The
query leaves unrelated input untouched. A terminal reply arriving after
detection stops can remain queued for the next reader; forcing `dark` or `light`
avoids the query. The TUI instead receives background replies through its active
input loop and does not wait for detection during startup.

### Model Selection

The `default_model` setting specifies which model agents should use. The format
varies by agent:

```toml
# OpenAI models (Codex, Copilot)
default_model = "gpt-5.5"

# Anthropic models (Claude Code)
default_model = "claude-opus-4-8"

# OpenCode (provider/model format)
default_model = "anthropic/claude-opus-4-8"
```

### Secret Files

`auth_key_file`, `ROBOREV_AUTH_KEY_FILE`, `agentsview.token_file`,
`web.auth_token_file`, `integrations.kata.api_key_file`, a
`ci.github_app_private_key` file, a `${file:...}` reference in
`sync.postgres_url`, request-signing `secret_file` settings,
`daemon_tls.key_file`, `daemon_tls.client_key_file`, and `remote.tls_key_file`
name files that hold secrets. A leading `~/` is your home directory. Each file:

- on macOS and Linux, is owned by you with mode `0600` or `0400`, or owned by
    root and not writable by group or others. Every parent directory up to `/`
    must be owned by you or root and not writable by group or others; a shared
    folder with the sticky bit, such as `/tmp`, is allowed;
- on Windows, is owned by you or the Administrators group and has a protected
    ACL. Parent folders are not checked. Files created by hand usually inherit
    an ACL, so run `icacls <file> /inheritance:r /grant:r "%USERNAME%:F"`;
- is not empty and is at most 64 KiB. Trailing newlines are ignored.

Daemon shared key files also require owner-only access when owned by root. If
roborev refuses a file, the error names the setting without the path or the
secret.

`remote.cert_file` also accepts a leading `~/`, but a certificate is not a
secret, so these ownership and permission rules do not apply to it.

### AgentsView

Configure a local or remote AgentsView server to fetch usage and cost over HTTP,
including subagent totals, and to look up commit session context when
[Agent session context](#agent-session-context) is enabled. The daemon does not
need the `agentsview` CLI when this provider is configured.

```toml
[agentsview]
url = "https://agentsview.example/base"
token_file = "~/.config/roborev/agentsview-token"

[cost]
timeout = "2s"
```

These settings are global-only. Repository configuration cannot choose where
roborev sends your token. The URL must be absolute HTTP(S) with a host. A base
path is allowed; embedded credentials, queries, and fragments are rejected.
`agentsview.url` and `cost.endpoint` are mutually exclusive.

`token_file` must be a [private secret file](#secret-files). `token_file` takes
precedence over `AGENTSVIEW_SERVER_TOKEN` in the daemon's environment. File
contents are trimmed, and `~/` expands to the daemon user's home directory. An
unreadable or missing configured file is an error. There is no inline token
setting. Servers without authentication need neither token source. Every request
uses Bearer authentication when a token is configured. `[cost] timeout` governs
the lookup, including session ID resolution, and defaults to `10s`.

AgentsView must already have indexed the agent's session and its subagents. With
AgentsView v0.46.1 or later, roborev resolves a missing raw session ID through
the server's session ID resolver and retries usage with the unique indexed ID.
Older servers report an error instead of guessing. No matches leave the job
unpriced for existing reconciliation to retry. Ambiguous matches and rejected
tokens produce explicit errors. Roborev never falls back to the local CLI when
this provider is selected. Resumed sessions remain excluded because AgentsView
totals are cumulative.

`roborev doctor` reports the running daemon's provider and probes AgentsView
reachability and authentication using the daemon's environment. If the daemon
cannot supply this diagnostic, doctor labels its result as shell-only and warns
that the daemon's usage provider was not checked.
`roborev storage backfill-tokens` uses the daemon's configured provider for
older jobs as well. With no `agentsview.url`, the existing local CLI or
`[cost] endpoint` behavior applies.

### Cost Usage Endpoint

By default, roborev looks up token usage and cost estimates through the local
`agentsview` CLI. It prefers `session usage --no-sync` to include archived
subagent usage without synchronizing source transcripts. Run AgentsView's
watcher or synchronize separately to keep the archive current. Older CLIs remain
supported: roborev retries without `--no-sync` if the flag is unknown, or falls
back to `token-use` if `session usage` is unavailable. These fallback commands
may synchronize sources.

You can route lookup through an HTTP endpoint instead:

```toml
[cost]
endpoint = "https://usage.example.test/api/v1/sessions/{session_id}/usage"
timeout = "2s"
```

`endpoint` must include `{session_id}`, which roborev URL-escapes and replaces
with the agent session ID. If both `endpoint` and `agentsview.url` are empty,
roborev uses the `agentsview` CLI path. `timeout` defaults to `10s`; invalid,
zero, or negative values also fall back to `10s`.

If neither HTTP provider is configured and `agentsview` is missing from the
daemon's PATH, `roborev status` reports an unhealthy `cost` component. The
daemon also logs one actionable warning at startup. Health checks use the
current configuration, so configuring a provider clears this warning from
status. A missing cost source makes overall health unhealthy but does not block
readiness or hide CI recovery information, because reviews can still run. This
availability check does not execute the CLI, read usage data, or test an HTTP
provider's reachability or authentication.

Usage indexing can lag behind job completion. The daemon retries fresh misses
and periodically revisits terminal jobs from the past week that still lack a
recorded price. With AgentsView v0.47.0 or later, a successful periodic page
uses one `session usage-batch` process. A failed batch, an older CLI, and HTTP
providers and fresh retries use up to one page (20) of concurrent lookups. The
daemon processes full pages back to back. It retries unpriced jobs with a wait
that starts at one minute and doubles after each miss, up to 30 minutes during
the first day after the job started and 12 hours afterward. The daemon stores
the schedule in SQLite across restarts. Larger or slower backlogs can take
longer to price. The daemon keeps retrying when a session has no usage or has
not yet been indexed. Rerunning a job starts its lookups over. For rows without
a stored session ID, the daemon recovers the ID and token counts from the
per-job JSONL log before retrying the provider. Provider failures do not change
the completed job result. Deleted sessions and sessions reused by multiple
started jobs can remain unpriced. Use `roborev storage backfill-tokens` for jobs
older than the one-week scan window.

The endpoint should return JSON compatible with
`agentsview session usage --format json`:

```json
{
  "session_id": "session-123",
  "agent": "codex",
  "project": "myrepo",
  "total_output_tokens": 28800,
  "peak_context_tokens": 118000,
  "has_token_data": true,
  "cost_usd": 0.42,
  "has_cost": true
}
```

`has_token_data` and `has_cost` are required booleans. When `has_token_data` is
true, `total_output_tokens` and either `peak_context_tokens` or `input_tokens`
are required; zero is a valid count. A `404` response means the provider has not
indexed the session yet. A `200` response with no nonzero counts and no cost
means the session has no usage data.

When `has_cost` is true, the cost must arrive in one of two shapes. Either
`cost_usd` as a float, or the integer envelope agentsview adopted in v0.39.0:

```json
{
  "total_output_tokens": 4762,
  "peak_context_tokens": 70092,
  "has_token_data": true,
  "cost": { "microdollars": 131767 },
  "has_cost": true,
  "cost_source": "computed"
}
```

roborev accepts either and prefers the `cost` envelope when both are present.
When using the envelope, omit `cost_usd` rather than sending it as `null` — the
published schema types it as a plain number. roborev itself tolerates an
explicit `null` and treats it as absent, but that leniency is deliberate
defensiveness, not part of the contract.

A session priced at exactly zero must send an explicit `0` (or `0`
microdollars); absent is not the same as free. Flagging `has_cost` with neither
field is a schema error.

### Budget-aware agent routing

A global soft daily budget can route fresh daemon jobs to cheaper agents as
recorded spend rises. Routing is disabled by default. You can set the budget in
the web app under **Settings > Limits**, or add this to your global
`~/.roborev/config.toml`:

```toml
[budget]
enabled = true
daily_limit_cents = 500
reserve_floor_cents = 100

[budget.agent_costs]
claude-code = 15
codex = 12
gemini = 5
```

Prices are positive integer estimates of cents per job. Only listed, installed
agents participate; command overrides and named ACP agents are supported. If the
configured agent has no listed price, it keeps ordinary routing, even at the
cap: the daemon cannot compare its cost with the candidates. Candidates for
custom review types must support structured review output. Quote ACP identities
in TOML, for example `"acp.reviewer" = 5`. Aliases are accepted, but listing two
names for the same agent is an error. The daily limit must be positive when
enabled, and the reserve must be between zero and the limit.

Below `daily_limit_cents - reserve_floor_cents`, the configured agent runs. At
that threshold, candidates are scored by quality divided by estimated cost: the
configured agent gets weight 2 and alternatives get weight 1. At or above the
daily limit, the cheapest available candidate runs. Ties prefer the configured
agent, then alphabetical agent name. Agents in quota cooldown are excluded. The
reserve uses the same weights throughout; scoring does not change gradually as
spend approaches the cap. The cap never stops jobs; missing cost data,
unavailable candidates, or a spend-query error preserve ordinary agent
resolution and quota failover.

If repository config cannot be read, jobs with stored prompts skip budget
substitution and use ordinary agent resolution. Budget routing does not make
repository config mandatory for these jobs.

Spend uses recorded costs on currently retained terminal job rows completed
within the UTC calendar day, across all repositories. With PostgreSQL sync, this
includes other machines' jobs once their costs arrive through sync; it is not a
per-machine budget. Failed, canceled and skipped jobs contribute when their cost
was captured or backfilled. Jobs with neither an agent invocation nor recorded
usage are excluded. Unpriced jobs are unknown rather than free, so measured
spend may understate usage. Rerunning, retrying, or failing over a job replaces
its previous attempt telemetry and can reduce measured spend. This is an
approximate routing budget, not an accounting ledger. Agent prices remain static
estimates; they are not learned from historical costs.

Fresh review, range, dirty, task/analysis, insights, compact and background fix
jobs can be routed, including jobs with an explicit `--agent`. Explicit
model/provider requests, nonempty sessions (including automatic session reuse),
panel/CI execution choices, requests using the offline `test` agent, frozen
experiment assignments, retries, quota failover, classification and synthesis
preserve their selected execution contract. Their recorded costs still
contribute to spend. Substitutions use the new adapter's default model and
provider, or a model explicitly paired with the configured backup. When routing
selects that backup, the original agent becomes the failover target for this
attempt. A manual rerun on this daemon restores the pre-budget agent and backup
settings, resolves its model again, and applies the current budget. Selecting an
agent explicitly for the rerun replaces that original choice. The routing lock
and original choices are local scheduling state and are not synced to other
machines.

The daemon applies config reloads to subsequent job decisions. Spend is cached
for up to 10 seconds, refreshes at UTC midnight, and is invalidated when this
worker pool records a completed job or new cost data, or the daemon accepts a
manual rerun. Concurrent jobs may start before another job's cost is available.

You can edit individual prices through the CLI:

```bash
roborev config set budget.daily_limit_cents 500 --global
roborev config set budget.agent_costs.codex 12 --global
roborev config get budget.agent_costs.codex --global
roborev config set budget.enabled true --global
roborev config set budget.agent_costs.codex '' --global  # remove a candidate
```

### Agentic Mode

Enable agentic mode globally (allows agents to edit files and run commands):

```toml
allow_unsafe_agents = true
```

!!! warning

    This makes all review operations potentially write to your codebase. Use with
    caution. It's generally safer to enable agentic mode per-job with `--agentic`.

### Advanced Section

The `[advanced]` section controls opt-in features that are not part of the
default workflow.

```toml
# ~/.roborev/config.toml
[advanced]
tasks_enabled = true   # Enable background tasks in the TUI
```

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `tasks_enabled` | bool | false | Enable the TUI background tasks workflow (fix jobs, patch application, rebasing) |

When enabled, the TUI exposes the `F` (fix) and `T` (tasks) shortcuts for
launching fix jobs and managing patches. See
[Background Tasks](/docs/advanced/background-tasks/) for the full reference.

### Codex Review Options

The `[agent.codex]` section controls Codex-specific behavior for review jobs.
Both options default to `true` so Codex reviews start from a clean state without
skill instructions or user-level Codex config. User-config isolation also
applies to non-agentic stored-prompt jobs, including `analyze`, `run`, and
insights. Agentic stored-prompt jobs and fix jobs keep loading user config.

```toml
# ~/.roborev/config.toml
[agent.codex]
disable_review_skills = true       # Suppress Codex skill instructions on review jobs
ignore_review_user_config = true   # Ignore user config for reviews and non-editing jobs
```

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `disable_review_skills` | bool | true | Run Codex review jobs with `skills.include_instructions=false` so model-visible skill instructions are stripped from the prompt |
| `ignore_review_user_config` | bool | true | Pass `--ignore-user-config` to Codex reviews and non-agentic stored-prompt jobs so user-level Codex config is not loaded |

Set either to `false` if you rely on Codex skill instructions or user-level
Codex config during local reviews. CI reviews always pass
`--ignore-user-config`, even with `ignore_review_user_config = false`, so a pull
request cannot use the user config's trusted projects to load its own
`.codex/config.toml`. A Codex CLI without the flag fails CI reviews. See
[Agent configuration in the pull request](/docs/integrations/github/#agent-configuration-in-the-pull-request).

#### Custom Codex Config (Model Providers)

`ignore_review_user_config` stops Codex reviews and non-editing jobs from
loading your `~/.codex/config.toml`, which also means a custom `model_provider`
and its `[model_providers.*]` block defined there are not applied. To inject
specific Codex options without loading your full user config, define an
`[agent.codex.config]` table. Every key under it is passed to Codex as a
`-c key=value` override on **every** Codex job (review, fix, refine, analyze),
and these overrides apply even when `--ignore-user-config` is in effect.

The table mirrors Codex's own `config.toml`, so you can declare a custom
provider and select it:

```toml
# ~/.roborev/config.toml
[agent.codex]
ignore_review_user_config = true   # safe to leave enabled

[agent.codex.config]
model_provider = "my-custom"

[agent.codex.config.model_providers.my-custom]
name = "My Provider"
base_url = "https://api.example.com/v1"
env_key = "MY_API_KEY"
wire_api = "responses"
```

roborev flattens that into `-c model_provider="my-custom"`,
`-c model_providers.my-custom.base_url="https://api.example.com/v1"`, and so on,
one override per leaf key. Values keep their TOML type: strings stay quoted,
numbers and booleans stay bare, and arrays stay arrays. roborev's own review
controls (skill suppression, sandbox mode, reasoning effort) are applied after
your overrides, so they take precedence if a key collides.

#### Codex Login Storage

`--ignore-user-config` also drops the settings that tell Codex where your login
is stored. If `~/.codex/config.toml` sets
`cli_auth_credentials_store = "keyring"`, your ChatGPT login lives in the OS
keyring and there is no `~/.codex/auth.json`. Without that setting Codex looks
for the file, finds no login, and every request fails with
`401 Unauthorized: Missing bearer or basic authentication`.

When a review ignores user config, roborev reads these keys from
`$CODEX_HOME/config.toml` (default `~/.codex/config.toml`) and passes them to
Codex as `-c` overrides:

- `cli_auth_credentials_store`
- `forced_login_method`
- `forced_chatgpt_workspace_id`

No other user setting is forwarded. A value set under `[agent.codex.config]`
takes precedence over the forwarded one:

```toml
# ~/.roborev/config.toml
[agent.codex.config]
cli_auth_credentials_store = "keyring"
```

If Codex still reports the 401, the daemon may see a different `CODEX_HOME` than
your terminal. roborev treats this error as permanent: the job goes to the
backup agent, or fails, without retries.

#### Windows Sandbox

On native Windows, `--ignore-user-config` also drops the `[windows]` sandbox
selection from your Codex config. Without a native sandbox implementation, Codex
can reject even read-only shell commands with `blocked by policy`. For sandboxed
reviews that ignore user config, roborev passes `-c windows.sandbox="elevated"`
by default, alongside the read-only policy.

This uses Codex's
[recommended Windows sandbox](https://developers.openai.com/codex/windows).
Complete its setup in Codex before running reviews. If your machine requires the
`unelevated` implementation, set it explicitly in roborev:

```toml
# ~/.roborev/config.toml
[agent.codex.config.windows]
sandbox = "unelevated"
```

This explicit choice takes precedence over roborev's Windows default. When
`ignore_review_user_config = false`, Codex uses its own configuration instead.
roborev does not add the Windows default on other platforms or when the review
bypasses the sandbox.

### Grok Sandbox Profile

The `[agent.grok]` section sets the Grok sandbox profile for non-agentic reviews
and classification:

```toml
[agent.grok]
sandbox = "workspace"
```

Accepted values are `read-only`, `workspace`, `off`, or the name of a custom
profile in `~/.grok/sandbox.toml`. When `sandbox` is unset, roborev uses
`read-only`. If Grok refuses to start that profile, roborev logs a warning and
retries once under `workspace`. See
[Grok sandbox profile](/docs/agents/#sandbox-profile).

### Pi Classifier Options

Pi can be used as the auto design-review classifier because roborev runs Pi with
a JSON schema output extension. The default extension source is
`npm:@nqbao/pi-json-schema@0.1.1`.

Override the extension source under `[agent.pi]` if you vendor or mirror the
extension:

```toml
[agent.pi]
jsonschemaextension = "/opt/roborev/pi-json-schema/index.ts"
```

Install the default extension in Pi so classifier setup is visible to `pi list`
and so locked-down environments do not need to fetch it at runtime:

```bash
pi install npm:@nqbao/pi-json-schema
```

Additional Pi CLI arguments can be prepended to every Pi invocation with
`launch_args`. Each array entry is passed as one argument without shell parsing.
Roborev appends its managed arguments afterward so its workflow and safety
settings retain precedence for well-formed duplicate options.

```toml
[agent.pi]
launch_args = [
  "--extension",
  "npm:@example/pi-provider",
]
```

This is useful when a model provider is registered by an extension. Classifier
jobs retain `--no-extensions`, but Pi still loads extensions named explicitly
with `--extension`. The same launch arguments are also passed to normal reviews
and agentic Pi runs.

`launch_args` is an advanced raw-argument escape hatch, not a validation or
security boundary. Parser-control tokens such as standalone `--`, early-exit
flags, and options missing required values are unsupported and may prevent Pi
from running the managed invocation. Roborev cannot validate every argument
because Pi extensions may define their own flags and value requirements.

## Hooks

Run shell commands when reviews complete or fail. See the
[Review Hooks guide](/docs/guides/hooks) for full details.

```toml
# In config.toml or .roborev.toml
[[hooks]]
event = "review.failed"          # or "review.completed", "review.*"
command = "notify-send 'Review failed for {repo_name}'"

[[hooks]]
event = "review.failed"
type = "beads"   # Built-in: creates a bd issue automatically

[[hooks]]
event = "review.*"
branches = ["main", "release/*"]
type = "kata"    # Built-in: creates Kata issues for failures/findings
```

The Beads and Kata hooks open an issue when a review fails to run or reports
findings. When a panel of several reviewers runs, they open at most one issue,
for the combined result, instead of one per reviewer. When you review a range of
commits, the Beads issue title names the last commit in the range.

### Hook Options

| Option | Type | Description |
|--------|------|-------------|
| `event` | string | Event pattern to match, such as `review.completed`, `review.failed`, or `review.*` |
| `branches` | array | Optional branch allowlist using `path.Match` globs. Empty means all branches |
| `command` | string | Shell command with `{var}` template interpolation |
| `type` | string | Built-in hook type (`beads`, `kata`, `webhook`), or omit for custom command |
| `url` | string | Webhook destination URL (required when `type = "webhook"`) |
| `project` | string | Kata project override for `type = "kata"` |
| `labels` | array | Extra Kata labels for `type = "kata"`; `roborev` is always added |
| `priority` | int | Kata issue priority for `type = "kata"` |

Template variables: `{job_id}`, `{repo}`, `{repo_name}`, `{sha}`, `{agent}`,
`{verdict}`, `{findings}`, `{error}`

## Auto Design Review

Off by default. When enabled, roborev decides per commit whether to dispatch a
`--type design` review on top of the normal code review. The router uses cheap
heuristics first (path globs, diff size, file count, commit-subject regexes) and
falls back to a JSON-schema-constrained classifier for ambiguous cases. With
`enabled = true`, the post-commit, `roborev review`, range, and dirty paths all
consult the router, as does the CI poller when `design` is not already in the
configured panel or review matrix. When the router decides not to run, a skipped
row is recorded with a short reason and rendered dimmed in the TUI; PR synthesis
includes a one-line `Auto-design-review skipped: <reason>` section.

By default, the TUI queue hides the auto-design-router's classifier jobs
(`job_type = classify`) and skipped design rows (`status = skipped`, scoped to
`source = auto_design`) so per-commit routing decisions do not crowd out review
rows. Decisions are still recorded and counted on the daemon status endpoint.
Press `s` in the TUI to toggle visibility for the current session, or set
`show_classify_jobs = true` in `~/.roborev/config.toml` to make them visible
globally; per-repo `.roborev.toml` can override with a nullable
`show_classify_jobs` field (omit to inherit). When viewing a hidden classifier
or skipped row, press `l` to see the classifier verdict and `skip_reason`
rendered above the (typically empty) log.

### Enabling

Turn it on globally in `~/.roborev/config.toml`:

```toml
[auto_design_review]
enabled = true
```

To run the router only for automatic post-commit hook reviews, use
`hook_enabled` instead:

```toml
[auto_design_review]
hook_enabled = true
```

`hook_enabled = true` does not affect manual `roborev review`, dirty/range
reviews, or CI. Use `enabled = true` when those entry points should consult the
router too.

A per-repo `[auto_design_review]` block in `.roborev.toml` overrides the global
values. The per-repo `enabled` and `hook_enabled` fields are tri-state: omitting
a field inherits the global setting, `false` explicitly opts a repo out of a
globally-enabled default, and `true` opts a repo in when the global default is
off.

```toml
# .roborev.toml
[auto_design_review]
enabled = false   # opt this repo out of a globally-enabled router
hook_enabled = true  # still allow post-commit hook routing for this repo
```

### Heuristics

The router checks rules in fixed order: trigger paths, large diff, large file
count, trigger message, then skip rules (trivial diff, all-files-skip, skip
message). The first match wins; ambiguous changes go to the classifier.

The message rules apply to a single commit or a range containing exactly one
commit. They don't apply to longer ranges or uncommitted changes.

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `enabled` | bool | false | Enable auto-design routing for post-commit hooks, manual reviews, dirty/range reviews, and CI |
| `hook_enabled` | bool | false | Enable auto-design routing only for post-commit hook reviews |
| `min_diff_lines` | int | 10 | Diffs below this changed-line count are skipped automatically |
| `large_diff_lines` | int | 500 | Diffs at or above this line count trigger a design review automatically |
| `large_file_count` | int | 10 | Commits touching at least this many files trigger automatically |
| `trigger_paths` | array | see below | Doublestar globs; any changed file matching triggers a design review |
| `skip_paths` | array | see below | Doublestar globs; if every changed file matches, the commit is skipped |
| `trigger_message_patterns` | array | see below | Regexes over the commit subject; a match triggers a design review |
| `skip_message_patterns` | array | see below | Regexes over the commit subject; a match skips the design review |
| `classifier_timeout_seconds` | int | 60 | Per-classify-job timeout |
| `classifier_max_prompt_size` | int | 20480 | Cap on classifier prompt size in bytes |

Default `trigger_paths`:

```
**/migrations/**
**/schema/**
**/*.sql
docs/superpowers/specs/**
docs/design/**
docs/plans/**
**/*-design.md
**/*-plan.md
```

Default `skip_paths`:

```
**/*.md
**/*_test.go
**/*.spec.*
**/testdata/**
```

Default `trigger_message_patterns`:

```
\b(refactor|redesign|rewrite|architect|breaking)\b
```

Default `skip_message_patterns`:

```
^(docs|test|style|chore)(\(.+\))?:
```

List fields replace defaults wholesale. Setting an empty list (e.g.
`trigger_paths = []`) disables that family of heuristics for the repo. Unset
list fields inherit the next layer's value.

If automatic design reviews are enabled in the global config, the daemon won't
start while that file has an invalid glob or regex. To check a repository's
patterns too, run `roborev config validate` inside it.

### Classifier

When heuristics are inconclusive, the router enqueues a `classify` job that runs
the configured classifier agent against an embedded JSON schema. The agent
returns a yes/no decision plus a short reason, and the router promotes the row
to a design-review job or marks it skipped accordingly.

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `classify_agent` | string | `claude-code` | Agent for the routing classifier. Must implement structured-output (`SchemaAgent`) capability |
| `classify_model` | string | agent default | Model for the classifier agent |
| `classify_reasoning` | string | `fast` | Legacy or exact value from [Reasoning Levels](#reasoning-levels) |
| `classify_backup_agent` | string | - | Fallback classifier agent on quota exhaustion or failure |
| `classify_backup_model` | string | - | Fallback classifier model |

Currently `claude-code` (via `--json-schema`), `grok` (via headless
`--json-schema` with fail-closed tool denial and validated `structuredOutput`
only), `pi` (via the configured JSON schema extension), and `omp` (via
`--output-schema` with no tools apart from `yield`, omp 19.5.1 or later)
implement the structured-output capability. Other agents are rejected at
config-resolve time with a list of valid choices.

These keys live at the top level of the config file (not inside
`[auto_design_review]`), since they describe the classifier agent the same way
`review_agent` and `fix_agent` describe their workflows:

```toml
# ~/.roborev/config.toml
classify_agent = "claude-code"
classify_model = "claude-opus-4-8"
classify_reasoning = "fast"

[auto_design_review]
enabled = true
```

### CI integration

When the CI poller picks up a PR, it runs the auto design-review router on the
head SHA when `design` is not already in the configured panel or review matrix.
If heuristic inputs (diff, changed files, commit message) fail to assemble, the
commit degrades to the classifier instead of being silently skipped.

The daemon `/api/status` endpoint exposes a `SkippedJobs` aggregate count, plus
an `auto_design` subobject with five per-outcome counters (`triggered`,
`skipped_heuristic`, `triggered_classifier`, `skipped_classifier`, `errored`)
when the feature is enabled globally or the latest completed repo scan found it
enabled. The initial scan runs in the background at daemon startup; the
subobject is omitted until global config or a completed scan enables it. Once
the cached scan is 30 seconds old, the next status request starts a background
rescan and returns the cached answer. Requests after it finishes reflect
per-repo changes, including newly registered repos.

## Reasoning Levels

Reasoning levels control how deeply the AI analyzes code. The exact values
`low`, `medium`, `high`, `xhigh`, and `max` request the same-named native effort
from agents that support it. An unsupported exact tier is left unset rather than
collapsed into a different tier. Prefer exact values for new CLI invocations and
configuration. The legacy presets remain accepted for compatibility.

Use this table when moving from legacy presets to exact tiers. These are the
closest matches in intent, not universal aliases: legacy presets retain their
agent-specific behavior.

| Legacy preset | Preferred exact tier | Difference to consider |
|---------------|----------------------|------------------------|
| `fast` | `low` | Kilo's legacy preset uses `minimal`; exact `low` requests `low` |
| `standard` | `medium` | Legacy `standard` usually leaves the agent's default unchanged; exact `medium` requests `medium` |
| `thorough` | `high` | Current reasoning-capable agents map the legacy preset to `high` |
| `maximum` | `xhigh` or `max` | The legacy ceiling varies by agent and Codex model; choose the exact tier deliberately |

The legacy values keep their established per-agent behavior:

| Legacy value | Codex | Claude | Grok | Muse | Droid | Kilo | Pi | omp |
|--------------|-------|--------|------|------|-------|------|----|-----|
| `fast` | `low` | `low` | `low` | `low` | `low` | `minimal` | `low` | `low` |
| `standard` | default | default | default | default | default | default | `medium` | default |
| `thorough` | `high` | `high` | `high` | `high` | `high` | `high` | `high` | `high` |
| `maximum` | GPT-5.6 `sol`/`terra`/`luna`: `max`; otherwise `xhigh` | `max` | `max` | `max` | `high` | `high` | `high` | `max` |

Native support is agent-specific. Codex, Claude, Grok, Muse, Pi, and omp accept
all five exact values. Droid accepts `low`, `medium`, and `high`. Kilo passes
exact values through as model variants, so availability depends on the selected
provider and model. Agents without a reasoning flag ignore the level while
workflow-specific agent and model routing still uses its exact name.

For Codex, the legacy `maximum` preset requests literal `max` only when the
selected model is explicitly `gpt-5.6-sol`, `gpt-5.6-terra`, or `gpt-5.6-luna`.
Older, default, and unknown models keep the compatible `xhigh` mapping. Use the
exact `xhigh` value to request `xhigh` on every Codex model, including GPT-5.6.

Set per-command with `--reasoning`, or per-repo in `.roborev.toml`:

```bash
roborev review --reasoning low    # Exact native low effort
roborev refine --reasoning high   # Exact native high effort
roborev review --reasoning xhigh  # Exact native xhigh effort
```

The legacy `--reasoning fast`, `standard`, `thorough`, and `maximum` values and
the `--fast` shorthand continue to work. Avoid mixing legacy and exact suffixes
between matching agent and model configuration keys.

## Authentication

### Claude Code

Claude Code uses your Claude subscription by default. roborev deliberately
ignores `ANTHROPIC_API_KEY` from the environment to avoid unexpected API
charges.

To use Anthropic API credits instead of your subscription:

```toml
# ~/.roborev/config.toml
anthropic_api_key = "sk-ant-..."
```

roborev automatically sets `CLAUDE_NO_SOUND=1` when running Claude agents to
suppress notification and completion sounds.

To route Claude Code through a local or remote proxy (Ollama, LiteLLM, LM
Studio, etc.) instead of Anthropic's API, use the `<model>@<base_url>` model
spec. See
[Routing Claude Code to a Proxy](/docs/agents/#routing-claude-code-to-a-proxy).

### Other Agents

- **Codex**: Uses authentication from `codex auth`
- **Gemini**: Uses authentication from Gemini CLI
- **Copilot**: Uses GitHub Copilot subscription via GitHub CLI
- **OpenCode**: Uses API keys configured in its own settings, set model to use
    in config TOML files

### Environment Variable Expansion

Sensitive values can reference environment variables:

```toml
# ~/.roborev/config.toml
anthropic_api_key = "${ANTHROPIC_API_KEY}"
```

This keeps secrets out of config files while still allowing roborev to use them.
