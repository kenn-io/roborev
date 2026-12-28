---
type: Guide
title: The roborev guide
description: Follow ten steps from installation through a shared automated review loop.
generated: {by: unknown/claude-opus-5-5, at: '2026-12-14T13:10:11Z'}
---

# The roborev guide: a ten-step tour of the review loop

Set up the review loop once, then let it run. Ten steps from your first
repository to a team running the same reviewers on every commit and pull
request. Each step links to the [documentation](https://roborev.io/docs/) for
exact commands and settings.

## 01 / Install once, initialize per repo

roborev ships as a single Go binary. `roborev init` installs a post-commit hook,
starts the daemon if needed, and registers the repository. It detects hook
managers like Husky through `core.hooksPath` and leaves your source code
untouched. Point your coding agent at `roborev quickstart` to inspect the repo
and finish setup.

Install via [Homebrew](https://roborev.io/docs/installation/#homebrew-macos) on
macOS, the [install script](https://roborev.io/docs/installation/#install-script)
or [DEB/RPM packages](https://roborev.io/docs/installation/#linux-packages-deb-and-rpm)
on Linux, or prebuilt wheels on [PyPI](https://pypi.org/project/roborev/)
(`uv tool install roborev` or `pip install roborev`) across macOS, Linux, and
Windows.

```sh
brew install roborev      # or: uv tool install roborev
cd your-repo
roborev init
roborev quickstart --json
```

→ [Quick start](https://roborev.io/docs/quickstart/),
[Installation](https://roborev.io/docs/installation/)

## 02 / Commit and keep going; the review runs in the background

Each commit queues a background review and returns immediately. Neither you nor
your coding agent waits on it. The first installed agent reads the diff, commit
message, your guidelines, and recent review history, then returns a verdict with
findings, severity levels, and file locations. Duplicate hook triggers for the
same commit are merged automatically. Use `post_commit_batch_size` or
`post_commit_quiet_period` to group bursts of small commits into one range
review.

```sh
git commit -m "Add retry to payment webhook"
roborev daemon status                     # daemon, queue depth, running jobs
roborev job show HEAD                     # the rendered review for the latest commit
roborev review --branch --type security   # or ask for one explicitly
```

→ [Post-commit reviews](https://roborev.io/docs/automation/post-commit-reviews/),
[Reviewing code](https://roborev.io/docs/guides/reviewing-code/)

## 03 / Every review in one queue

Every review stays in a persistent queue with its verdict, findings, exact
prompt, and agent log. `roborev tui` shows the queue in your terminal with vim
keys; `roborev ui` opens the browser workspace served by the same daemon. Both
read the same local SQLite database. Nits and unlikely findings fold out of the
way by default (press `e` in the TUI or pass `--all` on the CLI to expand them).
Each review stays open until you or an agent closes it.

→ [Terminal UI](https://roborev.io/docs/integrations/tui/),
[Browser UI](https://roborev.io/docs/web-ui/)

## 04 / Send the finding back to your agent

Press `y` in the TUI to copy a review and paste it into your coding session.
Inside Claude Code or Codex, `/roborev-fix` pulls every open failing review on
the branch, fixes valid findings, explains invalid ones, runs your tests, and
closes each review. Without an open chat session, `roborev fix` hands the
findings to an agent that applies changes and commits them; that new commit gets
reviewed automatically.

→ [Agent skills](https://roborev.io/docs/guides/agent-skills/),
[Responding to reviews](https://roborev.io/docs/guides/responding-to-reviews/)

## 05 / Let the session fix its own reviews

Run `roborev agent setup` to wire Claude Code and Codex with hooks, skills, and
optional `--mcp` support. For Copilot CLI, Cursor, Factory Droid, Gemini CLI,
Grok Build, Hermes, omp, Pi, Qwen, or ZCode, run `roborev agent hook install`. The daemon
counts turns, commits, and failed reviews per session; once a threshold is
reached, it tells the active agent which open review IDs to fix. Reminders never
run `roborev fix` on their own, and `roborev agent hook snooze` pauses reminders
when you need quiet.

```toml
# ~/.roborev/config.toml
[agent_hook]
turn_threshold = 3
failed_review_threshold = 1
```

→ [Agent Hook](https://roborev.io/docs/agent-hook/)

## 06 / Refine the branch before opening a pull request

`roborev refine` picks the oldest failed review on your branch, fixes it in an
isolated worktree, commits the fix, waits for re-review, and repeats. Once every
commit passes, it runs a whole-branch review and loops until everything passes
or `--max-iterations` is reached. You can run the same cycle inside an agent
session with `/roborev-refine`.

```sh
roborev refine --max-iterations 5 --min-severity high
roborev refine --list                # preview, change nothing
roborev refine --since HEAD~3        # only the last three commits
```

→ [Auto-fix with refine](https://roborev.io/docs/guides/auto-fixing/)

## 07 / Pick the reviewer per repo and per workflow

A committed `.roborev.toml` sets the agent, model, and reasoning level for each
workflow, names a backup agent for quota errors, and holds review guidelines for
every reviewer. Global defaults live in `~/.roborev/config.toml`; the repo file
overrides them key by key.

```toml
agent = "codex"
review_agent_fast = "gemini"
security_agent = "claude-code"
security_model = "opus"
backup_agent = "claude-code"
post_commit_batch_size = 3

review_guidelines = """
Flag any network call without a timeout.
Migrations must be reversible.
"""
```

→ [Configuration](https://roborev.io/docs/configuration/),
[Supported agents](https://roborev.io/docs/agents/)

## 08 / Add reviewers when a change needs closer inspection

A review panel sends one change to several named reviewers, each with its own
agent, review type, instructions, and timeout, then merges their output into one
review. Built-in `security`, `design`, `lookahead`, and `test-value` types swap
the rubric, and custom types wrap your own Go template in the same structured
verdict. To audit code you already have, `roborev analyze` runs duplication,
complexity, dead-code, refactoring, API-design, architecture, security, and
test-fixture checks on demand or on a schedule, and `roborev job compact`
re-checks open findings against the current code.

```toml
[review.subagents.bug]
agent = "codex"
review_type = "default"

[review.subagents.security]
agent = "claude-code"
review_type = "security"
reasoning = "thorough"

[review.subagents.design]
agent = "codex"
review_type = "design"

[review.panels.branch_final]
members = ["bug", "security", "design"]
synthesis_agent = "codex"
```

```sh
roborev review --branch --panel branch_final
roborev analyze dead-code ./... --fix
roborev job compact
```

→ [Review panels](https://roborev.io/docs/advanced/subagent-review-panels/),
[Custom review types](https://roborev.io/docs/advanced/custom-review-types/),
[Code analysis](https://roborev.io/docs/guides/assisted-refactoring/)

## 09 / Run the same panel on every pull request

Enable the CI poller and the daemon watches GitHub for open pull requests, runs
one panel on each new head commit, and posts a single combined comment with nits
and unlikely findings folded out of the way. Enable
`review_default_branch = true` to review commits landing on your default branch
too. For GitLab merge requests, run `roborev ci review` in a GitLab CI job.
Labels in `skip_labels` exempt drafts and automated updates. Authenticate as a
GitHub App for a bot with repository-scoped permissions, or use your `gh` login.

```toml
[ci]
enabled = true
repos = ["acme/payments", "acme/ledger"]
poll_interval = "5m"
panel = "branch_final"
skip_labels = ["draft", "dependencies"]
```

→ [GitHub integration](https://roborev.io/docs/integrations/github/),
[GitLab integration](https://roborev.io/docs/integrations/gitlab/)

## 10 / Share history across a team without giving up local speed

Every daemon keeps its own local SQLite database. Turn on `[sync]` and each
machine pushes and pulls review history through a shared PostgreSQL database
without duplicating records. Review event hooks send notifications to Slack,
your desktop, or a kata or beads issue tracker. Browser Analytics and JSON
exports show review cost, latency, and catch rate, and configuration experiments
let you compare two setups on real branches before rolling one out.

→ [PostgreSQL sync](https://roborev.io/docs/advanced/postgres-sync/),
[Review event hooks](https://roborev.io/docs/guides/hooks/),
[Analytics](https://roborev.io/docs/web-ui/#analytics)

## After the tour

Run `roborev init`, make a commit, and open `roborev tui` or `roborev ui`. Add
`roborev agent setup` when you want your coding agent to pick up findings
automatically.

→ [Start in five minutes](https://roborev.io/docs/quickstart/)
