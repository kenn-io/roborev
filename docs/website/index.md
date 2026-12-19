# roborev: continuous local code review for coding agents

Catch bugs as you commit, before they reach a pull request. roborev runs on
your machine, reviews every commit in the background with the coding agents you
already use, and sends findings back while the context is fresh.

```text
$ roborev init
Ready! Every commit will now be automatically reviewed.
$ git commit -m "Add retry to payment webhook"
$ roborev job show HEAD                   # later, whenever you want it
Review for 8f2c1a0 (job 214, by codex)
------------------------------------------------------------
## Review Findings

- **Severity**: High
- **Location**: `internal/webhook/retry.go:41`
- **Problem**: A timeout after the POST was delivered retries it, so the
  webhook can be charged twice. Nothing makes the request idempotent.
```

Single binary, MIT licensed. Available via Homebrew, install scripts, DEB/RPM,
and [PyPI](https://pypi.org/project/roborev/). Install commands are under
10 / Start.

## 01 / The gap: agents commit faster than anyone reads

A coding agent can make dozens of commits in an hour. Traditional review waits
until you open a pull request, long after the agent has moved on and lost the
context behind the change. By then, every bug is a manual interruption for you.
roborev reviews each commit in the background on your machine and hands findings
back to the agent while the code is still in front of it.

- **Trigger: commit.** A git post-commit hook queues the review and exits right
  away. Nothing blocks your terminal or waits for CI.
- **Agents: 13.** Works with Codex, Claude Code, Gemini, Copilot, OpenCode,
  Cursor, Kiro, Kilo, Droid, Pi, Grok Build, Muse Code, and omp, detected
  automatically.
- **Hosted services: 0.** Runs through the agent CLIs already installed on your
  machine, using the subscriptions and API keys you already have.
- **Binary: 1.** One binary includes the background daemon, CLI, terminal UI,
  and browser UI, backed by a local SQLite database.
- **Closed by: you.** Every review stays open in your queue until you or an
  agent fixes it or records why it does not apply.

## 02 / The loop: reviews run while you work

Start with post-commit reviews, then add session hooks when you want agents to
fix their own bugs. The git hook reviews every commit from any editor or agent.
The agent hook watches active coding sessions and passes open review IDs to
`/roborev-fix` once findings accumulate. Neither hook edits your files on its
own.

- **Step 1, post-commit.** `roborev init` installs the git hook, starts the
  background daemon, and registers the repo. Each commit gets a pass or fail
  verdict with severity levels and file locations. Use `post_commit_batch_size`
  or `post_commit_quiet_period` to combine rapid commits into one review.
- **Step 2, agent hook.** `roborev agent setup` wires Claude Code and Codex in
  one command, and `roborev agent hook install` adds Copilot CLI, Cursor,
  Factory Droid, Gemini CLI, Grok Build, Hermes, omp, Pi, Qwen, and ZCode. Once turns,
  commits, or failed reviews hit your threshold, the daemon hands open review
  IDs back to the session to fix and close.
- **Skills.** Run `/roborev-fix` inside your agent to pull every open failing
  review on the branch, fix valid issues, explain false positives, and close
  each review. Run `/roborev-refine` to review, fix, commit, and re-review the
  whole branch until every check passes.
- **Headless.** `roborev fix` hands open findings to an agent that edits the
  code and commits the fix. `roborev refine` repeats that fix-and-re-review
  cycle in an isolated git worktree, bounded by `--max-iterations` and
  `--min-severity`.

## 03 / The queue: open findings stay tracked

Chat-window reviews scroll away and get forgotten. roborev stores every review
in a local SQLite database along with its verdict, findings, exact prompt, and
agent log. Nits and unlikely findings fold out of the way by default while real
issues stay open in `roborev tui` (terminal UI) and `roborev ui` (browser
workspace) until someone fixes them or leaves a comment explaining why not.

## 04 / Agents: use the coding agents you already have

roborev runs the agent CLIs already installed on your machine. Use a different
vendor to review than the one writing code, pick a faster model for routine
commits, or point at a local model behind a proxy. Configure agents per repo and
per workflow, and set a backup for quota limits.

- **Routing.** Settings like `review_agent_fast`, `fix_model_thorough`, and
  `security_backup_agent` let you pick a specific agent, model, and reasoning
  level for reviews, fixes, security checks, and design checks.
- **Failover.** Transient errors retry automatically. If retries run out or a
  provider hits a quota limit, roborev switches to your backup agent and pauses
  the rate-limited agent until its reset window passes.
- **Guidelines.** Add `review_guidelines` to `.roborev.toml` or drop a
  `REVIEW.md` in the repo root. Global rules layer underneath, and repos using
  kata automatically pull task context into the prompt.
- **Local and custom.** Route Claude Code through Ollama or LiteLLM using a
  `model@base_url` spec, or register any Agent Client Protocol (ACP) adapter as
  a named agent.

## 05 / Deeper checks: combine multiple reviewers into one verdict

- **Panels.** Define reusable reviewers under `[review.subagents.*]`, group them
  into a panel such as `[review.panels.branch_final]`, and run
  `roborev review --branch --panel branch_final`. A synthesis agent merges their
  findings into one review; mark members optional so a flaky provider does not
  block the verdict.
- **Review types.** Switch focus with `--type security`, `design`, `lookahead`,
  or `test-value`. For domain-specific checks or document reviews, write a
  custom review type backed by a Go template with the same structured findings
  and verdict.
- **Analysis.** Run `roborev analyze` on existing files for `duplication`,
  `complexity`, `dead-code`, `refactor`, `api-design`, `architecture`,
  `security`, or `test-fixtures`, or enable `[schedule]` to scan tracked files
  automatically. Findings land in the same queue, and `--fix` applies them.
- **Verification.** `roborev job compact` re-checks open findings against the
  current code, drops issues that have already been fixed or no longer apply,
  and combines the rest into one review.

## 06 / Pull requests: run the same panel on every PR

The daemon watches GitHub for open pull requests, runs your review panel on each
new head commit, and posts one combined comment with nits and unlikely findings
folded out of the way. It can also review commits as they land on your default
branch. For GitLab merge requests, run `roborev ci review` inside a GitLab CI
job.

- **GitHub.** Connect a GitHub App so comments and commit checks come from a
  dedicated bot with repository-scoped permissions, or use your `gh` CLI login
  for personal repos.
- **GitLab.** Run `roborev ci review` in a GitLab CI job to post a combined
  review as a merge request note, with quick-action escaping built in. The
  daemon poller does not watch GitLab yet; see
  [GitLab integration](https://roborev.io/docs/integrations/gitlab/).
- **Control.** Use `[ci].skip_labels` to skip drafts or dependency bumps with a
  clean skipped check. A repository's `.roborev.toml` can override the panel,
  agents, and reasoning level for that repo alone.
- **Self-hosted.** The CI poller is the same roborev daemon running under
  systemd or launchd on your own machine. No per-seat pricing, and your code
  stays on your own infrastructure.

## 07 / Visibility: track review cost, speed, and catch rate

- **Analytics.** Filter by project, source, agent, model, or time range in the
  browser UI, with filters saved in the URL so views are easy to share. Get the
  same breakdown from the terminal with `roborev report cost`, `summary`,
  `insights`, and `experiment`.
- **Exports.** `roborev export reviews`, `ci-metrics`, and `ci-costs` output
  cursor-paginated JSON with pinned schema versions for turnaround times, CI
  outcomes, and job-level spend. Use `--profile metadata` to omit review text
  when you only need metrics.
- **Experiments.** Split branches between a default and experimental setup so
  roborev keeps each branch consistent across local and CI reviews. Compare arms
  and evaluate an optional success bar with `roborev report experiment`, and run
  `roborev config validate` to verify the setup before starting.
- **Events.** Configure `[[hooks]]` to run shell commands, desktop
  notifications, or Slack webhooks when reviews finish. Built-in kata and beads
  hooks file failing reviews directly as tracked issues.

## 08 / Ownership: local by default, shared when your team needs it

The daemon runs locally, reads your repositories, and stores history in SQLite
under `~/.roborev`. Enable PostgreSQL sync to merge review history across
machines while every laptop keeps its own fast local database. Interfaces: CLI,
TUI, browser UI, HTTP API with SSE streaming, bundled agent skills, and a
built-in MCP server.

## 09 / Boundary: catch issues before the pull request

Hosted PR bots read your code in someone else's cloud, once, after you open a
pull request. Human review remains the final decision. roborev works before that
point on every local commit, using the agents you already pay for, so bugs get
fixed before a teammate ever opens the diff.

## 10 / Start

- macOS (Homebrew): `brew install roborev`
- Linux (install script): `curl -fsSL https://roborev.io/install.sh | bash`
- Windows: `powershell -ExecutionPolicy ByPass -c "irm https://roborev.io/install.ps1 | iex"`
- PyPI (macOS, Linux, Windows): `uv tool install roborev` or `pip install roborev` ([PyPI](https://pypi.org/project/roborev/))

See [all install options](https://roborev.io/docs/installation/).

- [The guide](https://roborev.io/guide.md): ten steps from `roborev init` to
  CI panels and team-wide history.
- [Documentation](https://roborev.io/docs/index.md): install, quickstart, and
  the documentation map. Every docs page is also served as Markdown at
  `/docs/<page>.md`; [llms.txt](https://roborev.io/llms.txt) indexes them.
- [GitHub](https://github.com/kenn-io/roborev): source, issues, releases. MIT.
