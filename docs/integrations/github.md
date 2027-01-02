---
title: GitHub Integration
description: Automatically review GitHub PRs and post results as bot comments
---

roborev can poll GitHub for open pull requests, run code reviews on each one,
and post the results as PR comments. In 0.57 and later, daemon CI reviews run
through the [subagent review panel](/docs/advanced/subagent-review-panels/)
system: each PR HEAD gets one panel run and one synthesis parent review.

## How It Works

The CI poller runs inside the roborev daemon. On each interval it:

1. Lists all open PRs for each configured repo through the GitHub API, following
    every page even when a repo has more than 100 open PRs
1. Skips PRs that have already been reviewed at their current HEAD SHA, subject
    to throttling and deferred retry state
1. Fetches the exact head commit the GitHub API reports, by SHA, so fork PRs
    work even when GitHub's `refs/pull/<N>/head` still points at an older
    commit. If that commit cannot be fetched, daemon health reports the PR as
    failed and the next poll tries again
1. Computes the frozen merge-base range (`base..head`) and includes human PR
    discussion from trusted collaborators in the review prompt. Changes to
    collaborator roles take effect on the next poll
1. Loads `.roborev.toml` from the repo's default branch, then resolves either
    `[ci] panel` or the compatible CI matrix (`agents`, `review_types`, or
    `[ci.reviews]`)
1. Enqueues panel member jobs plus one gated synthesis parent job
1. Posts the synthesized result as a PR comment after the parent finishes, but
    only after rechecking that the PR is still open, the HEAD SHA is unchanged,
    and the repo identity still matches

For multi-agent or multi-type configurations, member results are synthesized
into a single combined PR comment. When only one member produces output, roborev
can pass that output through without an extra synthesis agent call.

Workers load optional prior range review context when they execute a job. The
poller does not search that history before enqueueing jobs, so the lookup does
not delay other PRs or deferred retries. This context can include reviews that
completed while the job was queued.

## Monitor review load

Run `roborev report summary --all --since 7d` to inspect panel counts,
retirement reasons, runs per PR and each PR's busiest hour, posting turnaround,
and recorded cost with coverage. The
[CI run health summary](/docs/commands/#ci-run-health) explains the cohorts and
how unavailable pricing or timing data is displayed. Use `--all` to include CI
checkouts outside your current working repository.

## What to Expect

Before enabling the CI poller, understand the following:

- **The poller reviews every eligible open PR on first start.** It polls
    immediately on startup, not after the first interval. If you have 20
    eligible open PRs, all 20 will be enqueued for review right away. Later
    polls review eligible PR heads that have no review yet (tracked by HEAD SHA
    in the local database). A head can become eligible without a new commit, for
    example when a draft is marked ready or a skip label is removed.
- **The poller reviews drafts by default.** Set global `[ci] skip_drafts = true`
    to skip draft PRs, or configure `skip_labels` to skip PRs with matching
    labels. The author and branch filters still apply to eligible PRs.
- **CI settings are global by default, with per-repo overrides.** The `panel`,
    `agents`, `review_types`, and `model` in the global `[ci]` section apply to
    every repo unless overridden. Individual repos can override panels, agents,
    review types, and reasoning level via the `[ci]` section in their
    `.roborev.toml` (see [Per-Repo Overrides](#per-repo-overrides)).
- **Reviews run with `max_workers` concurrency** (default: 4). Jobs are enqueued
    immediately but executed up to 4 at a time. A panel consumes normal worker
    capacity as its members run. A 2 type x 2 agent matrix creates 4 members
    plus 1 synthesis parent.
- **PR comments include panel metadata.** Comments include a footer naming the
    finished reviewers, any unfinished reviewers with their status, the
    synthesis agent, runtimes, and optional costs. When only some panel jobs
    have reported cost, the footer marks the total as partial.
- **The daemon does not survive reboots.** Use `roborev daemon start` to run in
    the background, but you'll need a launchd agent (macOS) or systemd service
    (Linux) if you want it to start on boot.

!!! warning "First-run with many open PRs"

    If you're enabling the CI poller on a repo with many open PRs, consider
    temporarily setting `repos` to a test repo first, verifying it works, and then
    adding your real repos. This avoids an unexpected burst of review jobs and PR
    comments.

## Choose Your Authentication Method

roborev needs GitHub credentials to list PRs and post comments. There are two
options:

| | GitHub App (Recommended) | Personal (`gh` CLI) |
|---|---|---|
| **Comments appear as** | `your-app-name[bot]` | Your personal GitHub account |
| **Setup effort** | Create an app, generate keys, install on repos | Minimal: just `gh auth login` |
| **Best for** | Teams, shared repos, production use | Quick testing, personal projects |
| **Permissions** | Scoped to specific repos and permissions | Whatever your account has access to |

!!! tip "Which should I pick?"

    **GitHub App** is the recommended approach: dedicated bot identity, scoped
    permissions, and clean separation from your personal account. Use **personal
    auth** if you just want to try roborev quickly without creating an app.

## Prerequisites

Before enabling the CI poller, you need:

1. **`gh` CLI** installed (roborev shells out to `gh` for PR listing and comment
    posting):

    ```bash
    # Install: https://cli.github.com/
    gh --version   # verify it's installed
    ```

    If you're using **GitHub App auth**, `gh` does not need to be separately
    authenticated. The app token is injected automatically. If you're using
    **personal auth**, you also need to log in:

    ```bash
    gh auth login
    gh auth status   # verify it worked
    ```

    If your organization uses SSO with personal auth, make sure your token is
    authorized for SSO access. The daemon runs long-lived. If your `gh` token
    expires while the daemon is running, the poller will log errors and skip
    repos until you re-authenticate.

1. **A local checkout** of each repo you want to poll (optional for CI-only
    setups):

    ```bash
    cd /path/to/myrepo
    roborev init              # starts daemon automatically
    roborev init --no-daemon  # if using systemd/launchd to manage the daemon
    ```

    The poller matches GitHub repos to local checkouts by git remote URL. If no
    local checkout is found, the poller automatically clones the repo to
    `~/.roborev/clones/{owner}/{repo}` and uses that clone for reviews. A
    missing git origin remote is treated as a confirmed mismatch (triggering
    auto-clone) rather than a transient error.

    If you do provide a local checkout, it must use `origin` as its remote name
    (the default). The poller runs `git fetch origin` and
    `git fetch origin pull/<number>/head` to retrieve PR commits, including
    those from contributor forks.

1. **At least one AI agent** installed. The poller auto-detects installed agents
    in this order: `codex`, `claude-code`, `gemini`, `copilot`, `opencode`,
    `cursor`, `kiro`, `kilo`, `droid`, `pi`, `grok`, `muse`, `omp`. You can
    check what's available with:

    ```bash
    roborev agent check             # smoke-test all installed agents
    roborev agent check --agent codex  # test a specific agent
    ```

    Or set a specific agent in the `[ci]` config (see below).

## Setup with GitHub App (Recommended)

PR comments will appear as **`your-app-name[bot]`** with scoped permissions.

### 1. Create the GitHub App

Go to **GitHub Settings > Developer settings > GitHub Apps > New GitHub App**.

| Field | Value |
|-------|-------|
| **App name** | A globally unique name, e.g. `roborev-myorg` (this becomes the `[bot]` username) |
| **Homepage URL** | Your repo URL or any URL |
| **Webhook** | Uncheck "Active" (not needed -- roborev polls) |

Under **Repository permissions**, set:

- **Pull requests**: Read & write
- **Contents**: Read-only
- **Commit statuses**: Read & write
- **Checks**: Read & write

Leave everything else as "No access". Click **Create GitHub App**.

!!! important "If app permissions are currently empty"

    If you already created the app with empty permissions:

    1. Open app settings and go to **Permissions & events**.
    1. Set **Pull requests** to **Read and write**, **Contents** to **Read-only**,
        **Commit statuses** to **Read and write**, and **Checks** to **Read and
        write**.
    1. Save the app settings.
    1. For each existing installation, open installation settings and **accept the
        updated permissions**.

    Until each installation accepts the new permissions, roborev may fail to list PR
    data, post PR comments, or publish commit status checks.

!!! tip

    Set the app visibility to **Any account** if you want others to install it on
    their repos. This is under the app's **Advanced** settings after creation.

### 2. Note the App ID

After creation, the **App ID** is shown near the top of the app settings page.
You'll need this for `github_app_id`.

### 3. Generate a Private Key

On the app settings page, scroll to **Private keys** and click **Generate a
private key**. Your browser downloads a `.pem` file. Store it securely:

```bash
mkdir -p ~/.roborev
# The downloaded file will be named something like your-app-name.2026-02-08.private-key.pem
mv ~/Downloads/your-app-name.*.private-key.pem ~/.roborev/roborev.pem
chmod 600 ~/.roborev/roborev.pem
```

### 4. Install the App on Your Repos

From the app settings page, click **Install App** in the left sidebar. Choose
the account or organization that owns your repos, and select which repositories
to grant access to.

After installing, note the **installation ID** from the URL:

```
https://github.com/settings/installations/12345678
                                           ^^^^^^^^
                                           this is your installation ID
```

If you have repos across multiple organizations or user accounts, install the
app on each one. Each installation gets its own installation ID. You'll need
these for the [multi-installation config](#multiple-installations) below.

### 5. Add CI config

Add to `~/.roborev/config.toml`:

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/myrepo"]
agents = ["codex"]
review_types = ["security"]
skip_labels = ["skip-review"]
skip_drafts = true # Optional; defaults to false

# GitHub App authentication
github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"
github_app_installation_id = 12345678
```

To use a named panel for CI, define `[review.subagents]` and `[review.panels]`,
then replace `agents` and `review_types` with `panel = "ci"`. See
[Named CI Panels](#named-ci-panels).

A key file must be a [private secret file](../configuration.md#secret-files):
`chmod 600` on Unix, or `icacls <file> /inheritance:r /grant:r "%USERNAME%:F"`
on Windows, in a folder that group and others cannot write.

The `github_app_private_key` field accepts:

- A file path: `~/.roborev/roborev.pem` (tilde is expanded)
- An environment variable: `${ROBOREV_APP_KEY}` (expands to a path or inline PEM
    content)
- Inline PEM content (starting with `-----BEGIN`)

!!! warning "Avoid inline PEM in config files"

    Prefer a file path or `${ENV_VAR}` reference over inline PEM content. Inline
    keys are easy to commit to version control accidentally. Make sure your config
    file is excluded from VCS (the global config at `~/.roborev/config.toml` is
    outside your repo by default).

App auth requires `github_app_id`, `github_app_private_key`, and at least one
installation ID (either `github_app_installation_id` or entries in
`github_app_installations`). If none are configured, the poller falls back to
your personal `gh` auth. If App auth is configured but its private key fails to
load, the poller does not fall back to your personal GitHub token and retries
the App on its next start.

For GitHub Enterprise Server, set `github_api_url` to the instance's REST API
base URL, including `/api/v3`. The poller uses this URL for GitHub App token
exchange, repository lookup, PR polling, clone authentication, comments, and
commit status checks. If `github_api_url` is unset, roborev checks
`GITHUB_API_URL`, then `GH_HOST`, and finally uses public GitHub. Restart the
daemon after changing `github_api_url`.

```toml
[ci]
github_api_url = "https://github.example.com/api/v3"
```

#### Multiple Installations

If your repos span multiple GitHub organizations or user accounts, each one has
its own app installation with a separate installation ID. Use the
`[ci.github_app_installations]` table to map each owner to its installation ID:

```toml
[ci]
enabled = true
repos = ["wesm/my-project", "roborev-dev/core"]

github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"

[ci.github_app_installations]
wesm = 111111
roborev-dev = 222222
```

The poller extracts the owner from each repo (the part before `/`) and looks up
the matching installation ID. Owner matching is case-insensitive, so `wesm`
matches repos listed as `Wesm/repo` or `WESM/repo`.

You can also mix the map with the singular `github_app_installation_id` as a
fallback for owners not in the map:

```toml
[ci]
github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"
github_app_installation_id = 111111   # fallback for unlisted owners

[ci.github_app_installations]
roborev-dev = 222222                  # this org uses a different installation
```

Each installation gets its own cached access token, so there is no performance
penalty for multiple installations.

### 6. Start the daemon and verify

```bash
roborev daemon start        # background mode
roborev daemon run          # or foreground mode to watch logs
```

Look for the log line:

```
CI poller: GitHub App authentication enabled (app_id=123456)
```

PR comments will now appear as **`your-app-name[bot]`**.

Set `[ci] skip_drafts = true` to skip draft PRs. This global option defaults to
`false` and has no repository override. The poller also skips open PRs with
labels listed in `skip_labels`; label matching is case-insensitive. If both
apply, the draft reason takes precedence. A draft skip message is
`Review skipped: draft`.

When the poller publishes a skipped result, it always sets a roborev success
commit status. GitHub App authentication also creates a roborev check with a
`skipped` conclusion; personal authentication cannot, because GitHub does not
allow it to create check runs. GitHub attaches checks and statuses to the
commit, so the skip also appears on any other PR with the same head commit. An
unchanged commit and skip reason are published once while the daemon runs, then
checked again after a restart or a roborev status write to that commit; a skip
changed outside roborev stays changed until then.

Marking a draft ready, or removing the matching label, makes the same PR head
eligible on the next poll without a push, subject to the existing throttle,
quiet-hours, author, branch, and deduplication gates. When that commit is
reviewed, roborev replaces the stale `skipped` `roborev` check run with an
in-progress check and updates it to the review's final conclusion when finished.
Draft skipping does not cancel active reviews or replace completed reviews.
Explicit reruns keep their existing behavior. A PR marked ready can retain its
previous skip status until the poller next observes the change.

## Setup with Personal Auth

If you don't want to create a GitHub App, you can use your personal `gh` CLI
login instead. PR comments will appear as your GitHub account.

### 1. Add CI config

Add to `~/.roborev/config.toml` (make sure you've already run `roborev init` in
your local checkout per [Prerequisites](#prerequisites)):

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/myrepo"]
agents = ["codex"]              # which agents to use (or omit for auto-detect)
review_types = ["security"]     # "security", "design", "lookahead", "test-value", "exhaustive", or "default"
```

> `"default"` runs the standard code review (bugs, security, testing gaps,
> regressions, code quality), the same as `roborev review` without `--type`. The
> aliases `"review"` and `"general"` are also accepted. Note that the CI config
> defaults to `["security"]` if `review_types` is not set.

To use a named panel instead of the matrix, set `panel = "ci"` and define the
panel under `[review.panels.ci]`. See [Named CI Panels](#named-ci-panels).

No `github_app_*` fields needed. The daemon posts comments using whatever
account `gh auth` is logged in as.

### 2. Start the daemon

```bash
roborev daemon start        # background mode
roborev daemon run          # or foreground mode to watch logs
```

## Verifying It Works

On startup you should see:

```
CI poller started (interval: 5m0s, repos: [myorg/myrepo])
```

The poller checks for open PRs immediately, then on each interval. When a review
completes, you'll see:

```
CI poller: posted review comment on myorg/myrepo#42 (job 123, verdict=P)
```

Use `roborev daemon status` to check the daemon and queue state at any time.

!!! note "CI reasoning level"

    The CI poller defaults to `reasoning = "thorough"` for all review jobs. You can
    override this per-repo with a `[ci]` section in the repo's `.roborev.toml` (see
    [Per-Repo Overrides](#per-repo-overrides)).

## Commit Status Checks

When GitHub App authentication is configured, the CI poller posts commit status
checks on each PR's head commit. These appear as check entries on the PR and in
the commit status list on GitHub.

The status context is `roborev` and progresses through these states:

| State | When |
|-------|------|
| `pending` | A panel is queued, running, throttled, or deferred for retry |
| `success` | Review execution completed (including reviews with findings or suppressed comments), skipped, or canceled because the commit was superseded or the PR closed |
| `failure` | At least one member failed to run for a genuine reason while another member still produced usable review output |
| `error` | No reviewer produced usable output and no retry remains, no agent is available, or a panel run was canceled directly |

Skipped PRs, whether from `skip_drafts`, `skip_labels`, the
[author and branch filters](#filtering-which-prs-get-reviewed), or a change that
leaves no reviewer anything to review, get a `success` commit status that names
the skip reason, because commit statuses do not have a skipped state. With
GitHub App authentication the poller also creates a roborev check run that
completes with a `skipped` conclusion, and updates that check run if the same
commit is later reviewed.

Canceled panel runs also publish a terminal commit status when no other active
or finalized review owns that commit: superseded commits and closed PRs receive
a `success` status naming the cancellation reason, while directly canceled runs
receive an `error` status (`Review canceled`) so canceling an active review does
not satisfy a required status check. If a `roborev` check run already exists on
that commit, it is updated with a `cancelled` conclusion.

Status checks require **Commit statuses: Read and write**. Skipped checks also
require **Checks: Read and write**. The setup guide above includes both
permissions. If your app predates either permission, add them:

1. Open your GitHub App settings and go to **Permissions & events**
1. Under **Repository permissions**, set **Commit statuses** and **Checks** to
    **Read and write**
1. Save and accept the updated permissions on each installation

Without GitHub credentials, status checks are skipped. Status write failures,
including missing permissions, are logged and do not reopen finalized panels. PR
comments are still posted when a reviewer produces usable output.

### Pull requests too large to read

Each member reviews the whole pull request in one prompt. When that prompt is
too large to pass inline, the reviewer gets it as a file and must read it in
full. If the reviewer reports that it could not, roborev does not retry the same
prompt. It replaces the member with two members that each get the same prompt
with half of the changed files in the diff, and a note saying the other files
are reviewed separately. A part that is still too large splits again. Every
file's diff goes to exactly one part, so the whole change is still reviewed with
the same instructions, pull request description, and discussion, and synthesis
combines the parts into one PR comment. The PR comment lists the replaced member
as `split`.

A part with a single file cannot be split further. If its reviewer still cannot
read it, the member fails over to its backup agent, then fails as `too large`.
When every failing member failed this way, the commit status says so instead of
reporting a generic job failure. If no member produced a review, the poller does
not retry the run, because the same change would fail the same way.

Above the verdict, the PR comment names each file that was too large for a
reviewer to read. If roborev cannot determine the file names, the comment says
that part of the change was too large to read. roborev posts this comment even
when `comment_when_clean = false`.

!!! note

    Status checks are posted per commit, not per member job. The status reflects
    whether the review infrastructure completed, not whether the reviewer found code
    issues. Findings are reported in the PR comment.

## Review commits on the default branch

A finding can survive a pull request review and still land. Default-branch
reviews give each landed change its own review, so the issues that reached the
branch can be followed up, fixed, or deliberately deferred.

Set `review_default_branch = true` in the daemon's global `[ci]` section. On
each poll, the poller then:

1. Fetches each configured repo and reads its default branch from `origin/HEAD`
1. Lists the commits that landed on that branch since the previous poll,
    following first parents only
1. Reviews each commit against its first parent, with the same panel or matrix
    and the same default-branch `.roborev.toml` as pull request reviews

A merge commit is reviewed as the whole change it brought to the branch. Squash
and rebase merges are reviewed one landed commit at a time.

```toml
[ci]
enabled = true
repos = ["myorg/*"]
review_default_branch = true
```

A repo can turn these reviews off in its `.roborev.toml`:

```toml
[ci]
review_default_branch = false
```

To fix what these reviews find, pull the reviewed commits and run `/roborev-fix`
in your coding agent on the default branch. To fix and review again until the
reviews pass, run `/roborev-refine --since <commit>^`, where `<commit>` is the
oldest reviewed commit to fix. Pull request reviews still need
`/roborev-fix <job-id>`.

Expect this behavior:

- **History is not reviewed.** The first poll after you turn the option on
    records the branch head and reviews nothing. Only commits that land after
    that poll are reviewed. Turning the option off forgets this position, so
    turning it back on starts from the head again. The same happens to a repo
    that leaves the polled repos and later returns.
- **Commits that land while the daemon is stopped are reviewed.** The position
    is saved, so the first poll after a restart queues a review for every commit
    that landed in between.
- **Opted-out commits are skipped.** A commit whose own `.roborev.toml` sets
    `review_default_branch = false` is never reviewed, even when a later commit
    turns reviews back on before the next poll or other settings in that file
    are invalid. When the branch has no committed `.roborev.toml`, the poller's
    checkout of the repo decides, as it does for pull request reviews.
- **Each commit is reviewed once.** The poller records each reviewed commit in
    its local database. A restart or a repeated poll does not queue it again.
    Rerunning a default-branch review updates its commit status when the new
    result arrives. Rerunning an earlier run is refused until the latest run's
    result is published.
- **A failed review is not retried.** Pull request reviews retry after a
    reviewer outage or an exhausted quota. A default-branch review reports the
    failure once; rerun it to review the commit.
- **Invalid configuration does not block later commits.** A commit whose review
    settings fail `roborev config validate`, such as a `[ci] panel` that names
    no defined panel, gets an `error` status and is not reviewed. Later commits
    are reviewed once the configuration is fixed.
- **A commit with nothing to review is skipped.** When no voting reviewer would
    see a change, for example an empty commit or one that changes only excluded
    files, the commit gets a `success` status with the description
    `Review skipped: nothing to review` and no review is stored.
- **Quiet hours delay the reviews.** Commits that land during
    [quiet hours](#quiet-hours) are reviewed after quiet hours end.
- **`batch_timeout` applies.** As with pull requests, a reviewer that runs past
    `batch_timeout` is canceled once another reviewer has a result.
- **A rewritten branch restarts from its new head.** When the last reviewed
    commit is no longer in the branch's first-parent history, for example after
    a force push, the poller cannot tell new commits from reviewed ones. It
    reviews nothing and continues with the commits that land next. It does the
    same when its clone of the repo no longer has the last reviewed commit.
- **A new default branch starts from its head.** When the repo's default branch
    is renamed, or another branch becomes the default, the poller follows the
    new default branch and reviews the commits that land on it next.
- **Every poll fetches every repo.** With the option on, the poller runs
    `git fetch` for each configured repo on each interval, even when no pull
    request changed. It also asks the repo's remote which branch is the default,
    with `git ls-remote --symref origin HEAD`, and fetches that branch when the
    checkout's fetch settings leave it out, as in a single-branch clone. When
    the full fetch fails but the default branch can still be fetched, for
    example because the clone only fetches a deleted branch, default-branch
    reviews continue.
- **No PR comment is posted.** The review is stored like any other review. Run
    `roborev list` or `roborev show <job-id>` to read it, or use a
    [review hook](/docs/guides/hooks/) to send results elsewhere.

With GitHub credentials, the poller also posts a commit status with the context
`roborev/default-branch` on each reviewed commit. This context is separate from
the pull request's `roborev` status, which can be on the same commit after a
fast-forward merge. It is informational: as with the pull request status, its
state reports whether the review ran, and its description reports the result.

A status that GitHub does not accept is sent again on each poll, including when
credentials are missing or cannot write statuses. Once the review finished more
than 72 hours ago, the next refused send stops retries and the daemon log names
the commit. A 422 response, such as for a commit removed by a force push, stops
retries immediately. Results given up on before this change stay settled. The
review itself is still stored.

| State | Description | When |
|-------|-------------|------|
| `pending` | Review in progress | The review is queued or running |
| `success` | No issues found | The review ran and found no issues at or above `min_severity` |
| `success` | Issues found | The review ran and found issues at or above `min_severity` |
| `failure` or `error` | Varies | A reviewer failed, the review was canceled, or the repo's `.roborev.toml` is invalid |

## Keeping the Daemon Running

`roborev daemon start` runs the daemon in the background, but it won't survive a
reboot. See [Persistent Daemon](/docs/configuration/#persistent-daemon) for
launchd (macOS) and systemd (Linux) setup.

## Wildcard Repository Patterns

Instead of listing every repository individually, you can use glob patterns in
`ci.repos` to match multiple repos under an owner. The owner part (before the
`/`) must be literal.

```toml
[ci]
enabled = true
repos = [
  "myorg/*",           # All repos under myorg
  "myorg/api-*",       # Only repos starting with "api-"
  "other/specific",    # Exact repo still works
]

# Exclude repos matching these patterns
exclude_repos = ["myorg/archived-*", "myorg/internal-*"]

# Safety cap on total expanded repos (default: 100)
max_repos = 50
```

Patterns use Go's `path.Match` syntax (`*` matches any sequence of characters,
`?` matches a single character, `[...]` matches character classes). Matching is
case-insensitive.

Wildcard expansion calls the GitHub API and caches results for
`repo_refresh_interval` (default `5m`, minimum `30s`), revalidating unchanged
responses with conditional `If-None-Match` (`304 Not Modified`) requests. For an
organization, it lists every repository the token can reach. For a personal
account, it lists the public repositories plus the private ones the token can
reach: with a GitHub App, the repositories the app is installed on; with a user
token, those the user owns or collaborates on. Archived repos and repos with
pull requests explicitly disabled are excluded. Repos remain eligible when the
API omits the pull-request setting. If you enable pull requests later, the next
discovery refresh includes the repo again. Explicit (non-wildcard) repos always
take priority when `max_repos` is reached.

Failed repository lookups retry with exponential backoff starting at the lesser
of `repo_refresh_interval` and `15m` (default `5m`, then `10m`, `20m`, `40m`) up
to at least one hour (`max(repo_refresh_interval, 1h)`). Healthy lookups keep
their normal refresh cache, and the poller keeps polling known repositories
while discovery is incomplete. Config edits to `repos`, `exclude_repos`,
`max_repos`, or GitHub App installations force fresh discovery on the next poll.
Token or access fixes take effect on the first poll after the failed lookup's
retry window.

Exclusion patterns in `exclude_repos` apply to both exact entries and
wildcard-expanded entries.

## Filtering Which PRs Get Reviewed

By default the CI poller reviews every open PR. Five `[ci]` options narrow that
set by PR author and by PR head branch:

```toml
[ci]
# Review only PRs from these logins or from authors with these associations.
allowed_authors = ["trusted-contractor", "dependabot[bot]"]
allowed_author_associations = ["OWNER", "MEMBER", "COLLABORATOR"]
# Also review PRs from anyone the repo's CODEOWNERS file names.
allow_codeowners = true

# Review only these head branches, and never these.
include_branches = ["feature/*", "fix/*"]
exclude_branches = ["dependabot/*", "renovate/*"]
```

### Author filter

Use the author filter on public repos so that PRs from outside contributors are
not sent to an AI agent automatically. Their PR text and code could contain
prompt injection. To limit what an agent can read when it does review such a PR,
see [Sandboxing CI reviews](#sandboxing-ci-reviews).

- When `allowed_authors` and `allowed_author_associations` are both empty and
    `allow_codeowners` is off, every author is reviewed.
- When any of them is set, a PR is reviewed only if one of these is true:
    - The author's login is in `allowed_authors`. Login matching is
        case-insensitive.
    - The author association is in `allowed_author_associations`.
    - `allow_codeowners` is on and the author is a code owner. See
        [CODEOWNERS](#codeowners).
- The author association is the `author_association` value GitHub reports for
    the PR: `OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`,
    `FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `MANNEQUIN`, or `NONE`.
    `CONTRIBUTOR` means the author has committed to the repo before; it does not
    mean they have write access. Unknown values fail `roborev config validate`,
    and the daemon rejects them when it loads its config.
- GitHub can report an organization member whose membership is private as
    `CONTRIBUTOR` or `NONE` rather than `MEMBER`, depending on the credentials
    roborev uses. List such people in `allowed_authors`.

### CODEOWNERS

With `allow_codeowners = true`, the poller trusts every user that the
repository's `CODEOWNERS` file names as an owner, on any line.

- The poller reads `CODEOWNERS` from the PR's base branch, never from the PR
    head, so a PR cannot add its own author. It checks `.github/CODEOWNERS`,
    then `CODEOWNERS`, then `docs/CODEOWNERS`, and uses the first file it finds,
    as GitHub does.
- `@user` owners are trusted directly. `@org/team` owners are expanded to the
    team's members, including members of child teams. Email owners are ignored
    because they do not identify a GitHub login.
- A repository without a `CODEOWNERS` file has no code owners.
- The poller reads `CODEOWNERS` only for authors the other author options do not
    already admit, at most once per base branch per poll. PRs already reviewed
    at their current commit cost no reads. Non-owners, deferred retries, and
    exhausted failures at the current commit are re-checked every poll.
- Expanding a team needs permission to read organization members. Give the
    GitHub App the **Members: Read-only** organization permission. Personal `gh`
    logins need the `read:org` scope, which `gh auth login` requests by default.
- If the poller cannot read `CODEOWNERS` or a team, it logs the error and
    reports it in daemon health. It does not review the PR and does not mark it
    skipped, and it tries again on the next poll.

### Branch filters

Use the branch filters to skip automated PRs, such as dependency updates, or to
review only branches that follow a naming convention.

- When `include_branches` is empty, every branch is included. When it is set,
    only PR head branches matching one of its patterns are reviewed.
- A head branch matching `exclude_branches` is never reviewed, even when it also
    matches `include_branches`.
- Patterns use Go's `path.Match` syntax, except that `*` and `?` also match `/`,
    as in `git branch --list`. So `dependabot/*` matches
    `dependabot/npm_and_yarn/lodash-4.17.21`. Matching is case-sensitive.
    Malformed patterns fail `roborev config validate`, and the daemon rejects
    them when it loads its config.
- The PR author chooses the head branch name, including on forks. Branch filters
    are a convenience, not a trust boundary. Use the author filter for trust.

### What happens to a filtered PR

A PR that fails the author or branch filter is handled exactly like a PR with a
label in `skip_labels`: the poller logs the reason, creates no review, and marks
the head commit as skipped. See [Commit Status Checks](#commit-status-checks).
The filters are checked again on every poll, so a PR that later passes them, for
example after a config change, is reviewed at its current head. A head that
already has a review is not reviewed again.

These options are global. Like `skip_labels`, they cannot be overridden in a
repository's `.roborev.toml`.

## Named CI Panels

Named panels give the CI poller explicit reviewer roles instead of a pure agent
x review type matrix. This is the most flexible CI setup in 0.57 and later.

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/myrepo"]
panel = "ci"

[review.subagents.bug]
agent = "codex"
review_type = "default"
instructions = "Focus on correctness, regressions, and tests."

[review.subagents.security]
agent = "claude-code"
review_type = "security"
instructions = "Focus on authn/authz, injection, secrets, and unsafe file access."

[review.subagents.design]
agent = "codex"
review_type = "design"
allow_failure = true

[review.panels.ci]
members = ["bug", "security", "design"]
synthesis_agent = "codex"
```

When `panel` is set, the CI poller ignores `agents`, `review_types`, and
`[ci.reviews]` for that repo. The named panel is resolved from global config
plus the repo's `.roborev.toml` as loaded from the repo's default branch. Repo
definitions override global definitions by name.

Use `allow_failure = true` on a subagent when that reviewer is best-effort or
depends on flaky infrastructure. Its successful output is still included, but a
failure or cancellation will not block an otherwise usable CI panel comment.

Use `non_voting = true` to trial a new agent or model on real PRs without risk.
The member reviews every PR and its output is stored locally, but it never feeds
the synthesized comment, the verdict, or the commit status.

See [Subagent Review Panels](/docs/advanced/subagent-review-panels/) for the
full panel configuration reference.

## Multi-Review Types and Agents

If `panel` is not set, you can still configure multiple review types and agents
for each PR. The CI poller adapts the matrix into an implicit panel, with one
member per review type and agent pair, then posts a single synthesized comment.

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/myrepo"]

# Run both security and standard code reviews
review_types = ["security", "default"]

# Use multiple agents
agents = ["codex", "gemini"]

# This creates 4 panel members per PR (2 types x 2 agents)
```

When the matrix is 1x1 (single review type, single agent), the synthesis parent
can pass the member output through directly without an extra synthesis agent
call.

### Granular Review Matrix

For finer control, use `[ci.reviews]` to assign specific review types to
specific agents instead of the full cross-product:

```toml
[ci]
enabled = true
repos = ["myorg/backend"]

[ci.reviews]
codex = ["security"]
gemini = ["security", "default"]
```

This creates 3 panel members per PR (codex runs security, gemini runs security
and default) rather than the 4 you'd get from a 2x2 cross-product. Map keys are
sorted for deterministic job order.

When `[ci.reviews]` is set, `agents` and `review_types` are ignored. To disable
reviews for a specific repo, set an empty `[ci.reviews]` table in the repo's
`.roborev.toml`:

```toml
# .roborev.toml: disable CI reviews for this repo
[ci.reviews]
```

### Synthesis

When multiple members complete with findings, their outputs are combined by a
synthesis step into a single well-formatted PR comment. The synthesis agent:

- Deduplicates findings reported by multiple agents
- Organizes findings by severity
- Preserves file and line references
- Produces a one-line summary verdict

GitHub comments group structured findings by severity and hide findings below
the configured minimum. Full reviews retain all findings. CI `min_severity`
overrides `review_min_severity` when set. The same filtering applies when
synthesis is unavailable.

For implicit matrix CI, customize synthesis with `[ci]` settings:

```toml
[ci]
synthesis_agent = "claude-code"                  # Agent to use for synthesis
synthesis_backup_agent = "gemini"                # Backup if primary fails
synthesis_model = "claude-opus-4-8"   # Model override for synthesis
```

If the primary synthesis agent fails because of quota or availability, roborev
tries `synthesis_backup_agent` before falling back to raw formatting. Named
panels use their own `synthesis_agent`, `synthesis_model`,
`synthesis_reasoning`, `synthesis_backup_agent`, `synthesis_backup_model`, and
`synthesis_instructions` fields under `[review.panels.<name>]`. The implicit
matrix has no synthesis instructions setting; use a named panel for that.

`roborev ci review` tries the global `synthesis_backup_agent` after any
synthesis failure and posts the raw reviews only if the backup fails too. The
backup runs with its own default model, not `synthesis_model`. A `kiro` backup
is ignored because Kiro can't run in `ci review`.

## Comment display policy

The GitHub daemon poller can cap synthesized comments and stay silent when
nothing survives the display filters. The defaults are:

```toml
[ci]
comment_max_findings = 0   # Unlimited structured findings
comment_when_clean = true # Create comments even when no findings survive
comment_show_all = false # Fold eligible nits and unlikely findings
# comment_min_confidence = 0.8 # Optional; unset disables confidence filtering
```

Set `comment_max_findings` to a positive integer to show that many structured
findings after severity and confidence filtering. Comments show critical
findings first, then high, medium, and low, preserving the stored order within
each severity. An overflow line counts only findings omitted by the cap and
points to `roborev show --job <synthesis-job-id>` for the complete review.
Negative caps are invalid, including when loading, saving, or reloading global
configuration. The omission count and retrieval command remain visible when a
long finding requires comment truncation. Prose is not capped because it cannot
be ranked reliably.

Set `comment_min_confidence` to a finite number from `0` to `1` to hide
structured findings whose recorded synthesis confidence falls below that floor.
Findings at the floor and findings with no stored score remain visible. An
explicit score of zero is compared normally. Synthesis is instructed to use
`0.5` when no source scored a finding, so a floor above `0.5` can hide it. An
unset global floor disables filtering. Invalid floors are rejected when loading,
saving, or reloading configuration. If confidence removes a finding that passed
the severity filter and no findings remain, the comment says "No findings match
the comment filters." Confidence does not filter prose.

By default, structured CI comments apply the severity and confidence floors and
finding cap, then fold nits and unlikely findings into a collapsible section.
High, Critical, and security findings remain in the main list. Set
`comment_show_all = true` globally or per repository to show every structured
finding inline, ignoring the comment severity and confidence floors and finding
cap. The setting also applies to structured GitHub comments from
`roborev ci review`, including structured raw fallback comments. Text-only and
legacy comments keep their existing filters. Stored reviews retain every
finding. Comments show the review verdict and counts of inline and folded
findings.

Set `comment_when_clean = false` to avoid creating a comment when structured
synthesis has no inline findings after the display filters, even if the stored
review has findings. Folded findings alone do not create a comment.
Severity-parsed prose is also silent when no labelled findings or unlabelled
blocks survive. Verbatim prose and legacy Markdown remain publishable, even if
their text says the review is clean. Roborev does not infer cleanliness from
text or the stored verdict. With `upsert_comments = true`, silent reviews update
an existing marker comment to the no-findings line. Missing or deleted comments
are successful no-ops; cleanup never creates a replacement. Permission and
transient delivery errors keep the normal error and retry behavior.

All four settings accept per-repo `[ci]` overrides in `.roborev.toml`. An
explicit repo cap of `0` restores unlimited findings; a confidence floor of `0`
disables a global floor; an explicit `true` restores clean comments. The other
display settings apply only to synthesized GitHub daemon comments. Raw member
fallback diagnostics, daemon-free `roborev ci`, and GitLab keep their existing
behavior. Complete stored reviews, verdicts, prompts, and execution statuses are
unchanged. Unlike these display settings, `ci.min_severity` also controls the
synthesis verdict.

Silence relies on commit statuses for visible execution completion. The token
needs commit status-write permissions; personal tokens and GitHub App tokens can
both publish statuses. If status delivery fails, a silent review can have no
visible signal until the normal status retry succeeds. `roborev doctor` includes
this permission advice when silence is enabled.

## Comment Upsert

By default, each review run creates a new PR comment. When `upsert_comments` is
enabled, roborev finds and updates its existing comment instead of posting a
duplicate. This keeps PR threads clean when reviews run repeatedly on the same
PR.

```toml
[ci]
upsert_comments = true
```

roborev embeds an invisible HTML marker in its PR comments to identify them.
When upserting, it searches for the marker, patches the matching comment via the
GitHub API, and falls back to creating a new comment if the existing one can't
be updated (e.g., token mismatch between the original poster and the current
auth). The daemon remembers the comment for one run and edits it without listing
the comments. It scans after a restart or when GitHub reports the remembered
comment is missing or cannot be edited. While it remains editable, the daemon
leaves any newer marked comment from another process untouched.

Per-repo overrides in `.roborev.toml` can enable or disable upsert independently
of the global setting:

```toml
# .roborev.toml
[ci]
upsert_comments = false   # Disable upsert for this repo even if globally enabled
```

## Sandboxing CI reviews

A pull request's text and code can contain prompt injection. By default, Codex
reviewers run read-only: they cannot change files, but their commands can read
any file the daemon's account can, including login files, and a review is posted
publicly on a public repo. Set `sandbox_reviews` to run reviewers and synthesis
in the same sandbox as the [finding checker](#checking-findings-before-posting):

```toml
[ci]
sandbox_reviews = true
```

The setting is off by default and global only, so a repository cannot turn it
off. It covers pull request and default-branch reviews that the CI poller
starts. Local reviews and the daemon-free `roborev ci review` command ignore it.

Inside the sandbox, an agent:

- reads a fresh clone of the PR head and its history, the host's system files,
    and installed mise tools. It cannot read the rest of the host's files,
    including the Codex login and roborev's own data.
- writes only to a scratch directory that is deleted after the job.
- reaches only the model. Web search is off, and the login is added to model
    requests outside the sandbox.

A review that cannot be sandboxed fails; it never runs outside the sandbox.
Before you turn the setting on:

- Install the host requirements for
    [sandboxed Codex runs](/docs/agents/#sandboxed-codex-runs). Codex must be a
    native binary or the npm package installed by mise, as for the checker.
- Use Codex for every CI reviewer, for synthesis, and for their backups. A job
    on another agent does not start it: the job moves to its Codex backup, still
    in the sandbox, or fails without one.
- Set `check_log_dir` to an absolute directory that AgentsView reads if you want
    session logs and costs. Without it, each session is deleted with its job and
    roborev records tokens but no cost.
- Allow for memory. Each job can use up to 8 GiB in its own systemd scope,
    outside any limit on the daemon's service. `agent_memory_max_mb` still
    applies.

Run `roborev agent check --sandbox` as the daemon's account, with the daemon's
`PATH` and `XDG_RUNTIME_DIR`, before you turn the setting on and before each
Codex or nono update. It makes one real model call in the sandbox and fails if a
review could not run there.

The clone does not contain submodule contents or files stored in Git LFS.

## Checking findings before posting

Enable the checker to try synthesized findings in a disposable copy of the PR
head before roborev stores and posts the review:

```toml
[ci]
check = true
check_model = "gpt-6.1-sol"
check_reasoning = "high"
```

The checker is off by default. A repository can override `check` in its
`.roborev.toml` on the default branch. Only the global config selects the model
and reasoning. The checker uses the Codex command selected by `codex_cmd`. The
daemon-free `roborev ci review` command ignores these checker settings. The
checker accepts a native Linux Codex binary or the npm `@openai/codex` layout
installed by mise, with its sibling `@openai/codex-linux-x64` native package.
Other launchers and package layouts post reviews unchecked.

The host needs Linux on amd64, the pinned nono build, a systemd user manager,
Codex with a host login, Bash, and Python 3 at `/usr/bin/python3`. Go is needed
to warm Go modules. See
[sandboxed Codex runs](/docs/agents/#sandboxed-codex-runs) for the pinned nono
build and host requirements.

The checker discovers the host's globally selected, installed mise tools outside
the PR checkout and runs them ahead of mise shims on `PATH`. It can read their
installation directories and mise's default managed installs directory. This
supports Node, Bun, OpenTofu, Terraform, Python, and other installed mise tools.
It can also run `mise exec` when the mise executable links outside those
directories. It reads the repository's mise config without loading host or
parent checkout config. Provision the required versions on the host. Starting
providers or other services remains a separate requirement. The checker logs
failed mise queries and keeps its existing tools.

Before starting the sandbox, the checker prepares committed JavaScript and
Python package declarations, including nested projects such as `web/`.
JavaScript uses installed npm or Bun to install packages and installed Node and
npm to classify sources and workspace membership. It honors supported lockfiles,
includes development dependencies, and disables lifecycle scripts. Projects
without a supported npm or Bun lockfile use `package.json` through npm,
including projects with other lockfile formats. JavaScript workspace roots,
their declared members, and local dependencies are skipped, as are npm projects
with Git sources. npm must support its native `allow-file`, `allow-directory`,
and `allow-git` fetch policies; older installations skip npm preparation. Only
the selected installer's active lockfile is used, with npm shrinkwrap taking
precedence over package-lock. Preparation rejects committed directory-link
records before installation, then npm applies its native source policies during
dependency resolution and installation while preserving valid lock pins.

Python uses installed `python3` with venv and pip. Downloads use PyPI and ignore
pip configuration files. It reads static dependencies and optional dependencies
from `[project]`, plus string entries in `[dependency-groups]` in
`pyproject.toml`. It preserves version constraints and markers, downloads wheels
only, and skips requirements whose dependencies need source builds or conflict
with accepted requirements. Required dependencies come first, followed by
optional groups and dependency groups in sorted name order. Requirements files,
editable installs, direct URLs, and local packages are unsupported. References
to the project's own distribution name are excluded. These declarations do not
apply Python lockfile pins. The root `.venv/bin` leads the sandbox's `PATH`;
nested projects can use their own `.venv/bin/python`. An existing committed
`.venv` is left alone.

Installers run from private copies of dependency metadata, with private caches
and without repository package-manager settings. Downloads run on the host and
follow PR-declared remote URLs. Bun receives CI's existing Git authentication.
They can reach host-accessible network destinations; the sandbox's network rules
govern agent and PR-code execution. Prepared packages live in the disposable
checker clone. Missing tools and failed downloads are logged; tests that still
need unavailable packages keep the existing checker failure behavior.

The checker works in its own clone of the PR checkout. The clone borrows the
host clone's object store and none of its Git config, so the checker can't read
credentials stored there. It has no submodules or Git LFS files. The host warms
only the root `go.mod` in the original disposable checkout after making the
clone. The root `go.mod` must be a regular file. Any root `go.sum`, `go.work`,
or `go.work.sum` must also be a regular file; otherwise the review posts
unchecked. Warming cannot change the code being checked. Nested modules and Go
workspaces receive no separate warming; findings that need unavailable
dependencies post unchecked. Inside the sandbox, the checker can change its
scratch files and read the shared object store and warmed caches. Tests can bind
and connect to pathname Unix sockets inside the job's scratch directory,
including its temporary directory. A short alias under `/tmp` lets provider
plugins bind Unix sockets even with deeply nested checkout paths. Temporary
contents stay inside the checkout for cleanup and startup recovery. Host Unix
sockets outside scratch remain blocked. Tests can read their own scope's CPU and
memory limits, which DuckDB needs at startup. Model calls use nono's credential
route, which reads the host's current Codex login outside the sandbox. Tests
that start TCP loopback servers cannot run in this sandbox; the checker keeps
findings it cannot try.

A finding drops only when one verdict supplies evidence and a reason to drop it.
Missing or duplicate verdicts keep the finding. If every finding drops, the
stored review says "No issues found." A checker failure or timeout posts the
original review unchanged.

The stored review document records the check in its `check` member: whether the
checker completed or failed, and for every finding it received, whether the
finding was kept or dropped, with the checker's evidence and reason. Sync,
`roborev export reviews`, and the API carry this record; the posted PR comment
does not. See the [review document format](/docs/commands/#exporting-reviews).
The job log also records each verdict.

## Labeling checked findings

Reviewers rarely mark their own findings as nits or unlikely. Set
`[ci] label = true` alongside `check = true` to have a separate Codex run decide
which checked findings the PR comment folds:

```toml
[ci]
check = true
label = true
label_model = "gpt-6.1-sol"
label_reasoning = "high"
```

Labeling is off by default. A repository can override `label` in its
`.roborev.toml` on the default branch, but only global config can set the model
and reasoning. Enabling labeling alone leaves checking disabled.

After checking and before any rewrite, one additional Codex call reads the code
in a fresh clone of the committed PR head, in the same kind of sandbox as the
checker. It gives each kept finding a label and a reason:

| Label | Meaning | In the comment |
|-------|---------|----------------|
| `real` | Normal use reaches the problem, and it is worth fixing before merging | Main list |
| `nit` | True, but it can safely wait | Folded as a nit |
| `unlikely` | True, but normal use does not reach it | Folded as unlikely |
| `wrong` | The code disproves it, or the PR did not cause it | Folded as unlikely |

The label replaces the reviewers' `nit` and `unlikely` marks. High, Critical,
and security findings are labeled but never fold, and `comment_show_all = true`
still shows everything inline. Labels never remove a finding or change the
verdict.

A finding with no label or more than one keeps the reviewers' marks. If the
labeling run fails, every finding keeps them and the checked review continues to
the rewrite or the comment.

The stored `check` record holds each label and reason beside the checker's
verdicts, and the job log records them too. See the
[review document format](/docs/commands/#exporting-reviews).

Before enabling labeling, upgrade every roborev installation that reads these
reviews, such as other machines syncing through PostgreSQL, and any Go module
that decodes them with `structuredreview.Decode`. Older versions cannot read a
labeled review. An older installation syncing through PostgreSQL stops receiving
reviews and comments at the first one until you upgrade it.

## Rewriting checked findings

Set `[ci] rewrite = true` alongside `check = true` to post checked findings in
plain words. Rewrite is off by default. A repository can override it in its
`.roborev.toml` on the default branch. Enabling rewrite alone leaves checking
disabled.

After checking, two additional Codex calls use the checker model and reasoning
in a fresh clone of the committed PR head. The sandbox grants read-only access
to this clone, outside its writable directory. The first explains the problem
for the PR author. The second separates the fix sentence from the code names
listed after **Where:** on the same line. Only kept findings at the publication
severity threshold are rewritten. Both calls receive the stored finding text and
escaped PR title and body as context, without checker output. Either rewrite
failing preserves the checked text, including checker drops.

## PR Throttling

When contributors push frequently to the same PR, the poller can generate
excessive reviews. The `throttle_interval` config sets a minimum time between
reviews of the same PR:

```toml
[ci]
throttle_interval = "1h"              # default; minimum time between reviews per PR
throttle_bypass_users = ["wesm"]      # these users bypass throttling
```

When a PR is pushed within the throttle window, the poller defers the review and
posts a pending GitHub status showing the next eligible review time. Set
`throttle_interval = "0"` to disable throttling entirely.

When the ordinary throttle defers a new push, roborev cancels any in-progress
review for the older HEAD so stale results cannot post. The latest HEAD is
reviewed after the interval elapses. Authors listed in `throttle_bypass_users`
skip that delay, so their new push cancels the older run and starts its
replacement immediately.

Users listed in `throttle_bypass_users` get immediate reviews on every push
regardless of the interval. Matching is case-insensitive.

### Quiet Hours

Quiet hours apply a stronger per-PR throttle during a recurring daily window —
for example overnight, when frequent pushes from long-running agent sessions
would burn tokens on reviews that are stale by morning:

```toml
[ci.quiet_hours]
start = "23:00"            # HH:MM, 24-hour clock; both start and end are required
end = "05:00"              # start > end wraps past midnight
timezone = "US/Central"    # IANA name; empty means machine local time
throttle_interval = "1h"   # per-PR minimum between reviews in the window; default 1h
bypass_users = ["trusted-contributor"] # skips only the quiet-hours throttle
```

While the window is active, the effective throttle for every PR is the larger of
`throttle_interval` and `quiet_hours.throttle_interval`. The quiet-hours
interval applies to every author except those listed in
`quiet_hours.bypass_users`; matching is case-insensitive. The ordinary throttle
remains independent, so a quiet-hours bypass user must also appear in
`[ci].throttle_bypass_users` to bypass both intervals. A PR's first-ever review
is never blocked, and throttled pushes get the usual pending "review deferred"
status. When the window ends, the latest HEAD becomes eligible under the
ordinary throttle again, so quiet-hours-only deferrals collapse overnight pushes
into a single fresh review.

A push deferred only by quiet hours (one the base throttle would have allowed)
does not cancel an in-flight review — unlike ordinary throttling, where a new
push supersedes the stale run. Frequent overnight pushes would otherwise kill
every review before it completes; instead, the running review finishes and
posts, so a busy PR gets one snapshot review per interval. Pushes deferred by
the base throttle keep their existing supersede behavior, inside or outside the
window.

The window boundaries are start-inclusive and end-exclusive. Setting `start`
equal to `end`, or setting `quiet_hours.throttle_interval = "0"`, makes quiet
hours a no-op. Invalid values (bad clock time, unknown timezone, unparseable
interval) log a warning and disable quiet hours rather than over-throttling.

## Safe CI Retries

The CI poller tracks retry state per repo, PR number, and HEAD SHA. If any panel
member produces real review output, roborev posts the available review instead
of discarding it. If no member produces output, the poller classifies the
outcome:

| Outcome | Behavior |
|---------|----------|
| Provider outage or quota failure | Defers without a PR comment, keeps the status `pending`, and retries with exponential backoff. The first delay is 2 minutes and doubles up to a 1 hour cap. After 72 hours, retries stop with an `error` status and no PR comment. |
| Genuine member failure | Retries up to 3 consecutive genuine attempts, then sets an `error` status without a PR comment. |
| Timeout skips or empty results only | Sets an `error` status without a PR comment. |

PR comments require usable review output. Failed attempts keep their agent
errors and command output in local logs and state for diagnosis.

If GitHub refuses a review comment with HTTP 422, roborev stops retrying it,
records the run as `abandoned`, and sets the commit status to `error` with
"Review failed to post". The daemon log includes GitHub's response. A 422 saying
comments were submitted too quickly or flagged as spam keeps retrying.

If panel members produced review output but the synthesis agent hits quota or a
transient provider failure, roborev now retries the panel instead of posting the
degraded raw-member fallback. Genuine synthesis failures still fall back to the
available member output because retrying the same broken synthesis setup is
unlikely to help.

Deferred retries are rechecked before they run. By default, roborev retries only
if the PR is still open and still points at the same HEAD SHA. Closed PRs, stale
heads, and repo identity mismatches are retired without posting comments. To
keep retrying after a merge, see
[Reviews of merged PRs](#reviews-of-merged-prs). If a new push arrives while an
older panel is active, the older active panel is canceled and superseded by the
new HEAD. Retry runs preserve the PR's configured agents and review panel;
daemon cooldown state can skip an agent during execution, but it does not
rewrite the retry's configured review plan.

## Reviews of merged PRs

By default, merging a PR cancels its unfinished reviews and drops its scheduled
retries, so no comment is posted. To let them finish and comment on the merged
PR, set this in `~/.roborev/config.toml`:

```toml
[ci]
complete_merged_reviews = true   # default: false
```

With this set:

- Reviews and retries left unfinished at the merge stay on the commit they
    started with, even if a later push was merged too. While the PR is open, new
    pushes supersede older reviews as usual.
- If the PR changed target branch, newly queued reviews and retries leave out
    changes already on the new target.

Closing a PR without merging still cancels its reviews and retries. A push that
roborev had not picked up when the PR merged, or that was waiting out
`throttle_interval`, is not reviewed. A push that the poller saw while the PR
was open can still be reviewed if the PR merges before queueing finishes.

## Per-Repo Overrides

To select models for repositories centrally, add
[project overrides](/docs/configuration/#overriding-panel-models) to the
daemon's global config. Set `review_model` and `override_panel_models = true`
for each selected Git remote to replace even explicitly pinned panel member
models. The optional project `synthesis_model` controls synthesis independently.
Set project `review_reasoning` and `override_panel_reasoning = true` to also
replace pinned member reasoning. Project `synthesis_reasoning` selects synthesis
reasoning independently. These overrides apply to named panels, the implicit CI
matrix, and automatically added design reviewers. Without the override flag,
project reasoning supplies the CI default below repository `[ci].reasoning`.

Individual repos can override the global CI settings by adding a `[ci]` section
to their `.roborev.toml` file. This lets you run different panels, agents,
review types, or reasoning levels for different repos.

```toml
# .roborev.toml (in repo root)

agent = "codex"   # agent for post-commit reviews (unrelated to CI)

[ci]
panel = "ci"                         # run named [review.panels.ci] for this repo
# Or omit panel and use the compatible matrix:
# agents = ["gemini"]
# review_types = ["security", "default"]
reasoning = "standard"               # override legacy or exact reasoning level
```

Per-repo overrides take priority over the global `[ci]` config. Any field not
set in the repo's `[ci]` section falls back to the global config. If `panel` is
set, it takes priority over the matrix fields for that repo.

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `panel` | string | global `panel` | Named `[review.panels.<name>]` panel for CI reviews of this repo |
| `agents` | array | global `agents` | Agents for CI reviews of this repo |
| `review_types` | array | global `review_types` | Review types for CI reviews of this repo |
| `reviews` | table | global `reviews` | Granular agent-to-review-type map (overrides `agents` and `review_types`; empty table disables reviews) |
| `reasoning` | string | `"thorough"` | Legacy or exact reasoning level; see [Reasoning Levels](/docs/configuration/#reasoning-levels) |
| `min_severity` | string | `"low"` | Lowest severity that fails the review: `low`, `medium`, `high`, or `critical`. Lower findings remain in stored reviews but are hidden in PR comments |
| `comment_min_confidence` | float | global `comment_min_confidence` | Minimum recorded synthesis confidence in GitHub daemon comments. Finite `0`–`1`. Zero disables filtering. |
| `comment_max_findings` | int | global `comment_max_findings` | Maximum structured findings in synthesized GitHub daemon comments; `0` restores unlimited |
| `comment_show_all` | bool | global `comment_show_all` | Show all findings inline in CI comments |
| `comment_when_clean` | bool | global `comment_when_clean` | Create synthesized GitHub daemon comments when no findings survive display filters |
| `upsert_comments` | bool | global `upsert_comments` | Override global comment upsert setting for this repo |
| `include_costs` | bool | global `include_costs` | Include token cost estimates in PR comment footers for this repo |
| `check` | bool | global `check` | Try synthesized findings before posting and keep those that hold up |
| `label` | bool | global `label` | Label checked findings to decide which ones fold; requires `check` |
| `rewrite` | bool | global `rewrite` | Rewrite checked findings in plain words; requires `check` |
| `review_default_branch` | bool | `true` when on globally | Set `false` to skip default-branch reviews for this repo. It cannot turn them on when the global option is off. |

## CI Options Reference

### Core Options

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `enabled` | bool | `false` | Enable the CI poller |
| `poll_interval` | string | `"5m"` | How often to check for PRs (minimum 30s, invalid values default to 5m) |
| `repo_refresh_interval` | string | `"5m"` | How often wildcard discovery and exact-repo canonicalization re-query GitHub using conditional ETags (minimum 30s, invalid values default to 5m) |
| `repos` | array | `[]` | GitHub repos to poll in `"owner/repo"` format. Supports glob patterns (e.g. `"myorg/*"`, `"myorg/api-*"`). |
| `exclude_repos` | array | `[]` | Glob patterns to exclude from the resolved repo list |
| `skip_labels` | array | `[]` | GitHub PR labels that skip CI reviews (case-insensitive) |
| `skip_drafts` | bool | `false` | Skip draft PRs; global only. Ready PRs become eligible next poll under the normal gates. |
| `review_default_branch` | bool | `false` | Also review each commit that lands on each repo's default branch. See [Review commits on the default branch](#review-commits-on-the-default-branch). |
| `allowed_authors` | array | `[]` | GitHub logins whose PRs are reviewed (case-insensitive). See [Author filter](#author-filter). |
| `allowed_author_associations` | array | `[]` | PR author associations that are reviewed, such as `OWNER`, `MEMBER`, `COLLABORATOR`. With `allowed_authors` also empty and `allow_codeowners` off, every author is reviewed. |
| `allow_codeowners` | bool | `false` | Also review PRs from users the base branch's `CODEOWNERS` file names, directly or through a team. See [CODEOWNERS](#codeowners). |
| `include_branches` | array | `[]` (all) | Glob patterns for PR head branches to review. `*` also matches `/`. See [Branch filters](#branch-filters). |
| `exclude_branches` | array | `[]` | Glob patterns for PR head branches to skip. Wins over `include_branches`. |
| `max_repos` | int | `100` | Safety cap on total expanded repos (explicit repos have priority over wildcard-expanded ones) |
| `panel` | string | | Named `[review.panels.<name>]` panel for CI reviews. When set, overrides `agents`, `review_types`, and `reviews`. |
| `review_types` | array | `["security"]` | Review types to run for each PR: `security`, `design`, `lookahead`, `test-value`, `exhaustive`, or `default`. `"review"` and `"general"` are accepted as aliases for `"default"`. |
| `agents` | array | auto-detect | Agents to run for each PR (e.g., `["codex", "gemini"]`) |
| `reviews` | table | | Granular agent-to-review-type map. Overrides `agents` and `review_types` when set. See [Granular Review Matrix](#granular-review-matrix). |
| `model` | string | | Model override for CI reviews |
| `min_severity` | string | `"low"` | Lowest severity that fails the review: `low`, `medium`, `high`, or `critical`. Lower findings remain in stored reviews but are hidden in PR comments |
| `throttle_interval` | string | `"1h"` | Minimum time between reviews of the same PR. Set `"0"` to disable. |
| `throttle_bypass_users` | array | `[]` | GitHub usernames that bypass throttling (case-insensitive) |
| `synthesis_agent` | string | | Agent for combining implicit matrix results |
| `synthesis_backup_agent` | string | | Backup agent for implicit matrix synthesis when the primary fails |
| `synthesis_model` | string | | Model override for implicit matrix synthesis |
| `sandbox_reviews` | bool | `false` | Run Codex reviewers and synthesis in a sandbox that cannot read host files or logins. Global only. See [Sandboxing CI reviews](#sandboxing-ci-reviews). |
| `check` | bool | `false` | Try synthesized findings before posting |
| `label` | bool | `false` | Label checked findings to decide which ones fold; requires `check`. See [Labeling checked findings](#labeling-checked-findings). |
| `rewrite` | bool | `false` | Rewrite checked findings in plain words; requires `check` |
| `check_log_dir` | string | | Absolute directory for sandboxed Codex session logs. Global only |
| `check_model` | string | | Model override for the checker. Global only |
| `check_reasoning` | string | `"standard"` | Reasoning level for the checker. Global only |
| `label_model` | string | | Model override for the labeling run. Global only |
| `label_reasoning` | string | `"standard"` | Reasoning level for the labeling run. Global only |
| `comment_min_confidence` | float | unset | Minimum recorded synthesis confidence in GitHub daemon comments. Finite `0`–`1`. Unset disables filtering. |
| `comment_max_findings` | int | `0` | Maximum structured findings in synthesized GitHub daemon comments; `0` is unlimited |
| `comment_show_all` | bool | `false` | Show all findings inline in CI comments |
| `comment_when_clean` | bool | `true` | Create synthesized GitHub daemon comments when no findings survive display filters |
| `upsert_comments` | bool | `false` | Update existing PR comments instead of creating new ones |
| `include_costs` | bool | `false` | Include token cost estimates in PR comment footers |
| `discord_webhook_url` | string | | Discord webhook URL for best-effort CI job failure notifications |
| `batch_timeout` | string | `"15m"` | Maximum time to wait for panel members before posting available results. Set `"0"` to disable. |
| `complete_merged_reviews` | bool | `false` | Let queued and running reviews and scheduled retries finish and post after the PR merges. Global only. See [Reviews of merged PRs](#reviews-of-merged-prs). |

Each run keeps its Codex home under `check_log_dir/<label>/.codex-run-v1-*/`. CI
uses `job-<id>` as the default label. Session logs are in the `sessions/`
directory there, and `roborev.json` records the label as `{"label":"team/case"}`
for AgentsView to read. Label components may not begin with the reserved
`.codex-run-v1-` prefix. Roborev does not prune these files.

When `agents` is empty, the poller auto-detects the first available agent from:
codex, claude-code, gemini, copilot, opencode, cursor, kiro, kilo, droid, pi,
grok, muse, omp.

### Quiet Hours Options

Set under `[ci.quiet_hours]` (global config only). See
[Quiet Hours](#quiet-hours).

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `start` | string | | Window start as `"HH:MM"` (24-hour clock). Both `start` and `end` must be set to enable quiet hours. |
| `end` | string | | Window end as `"HH:MM"`. When `start > end` the window wraps past midnight. |
| `timezone` | string | machine local | IANA timezone name (e.g. `"US/Central"`) in which the window is evaluated |
| `throttle_interval` | string | `"1h"` | Per-PR minimum time between reviews while the window is active. |
| `bypass_users` | array | `[]` | GitHub usernames that bypass only the additional quiet-hours throttle (case-insensitive) |

### GitHub App Options

| Option | Type | Description |
|--------|------|-------------|
| `github_api_url` | string | GitHub Enterprise REST API base URL, such as `https://github.example.com/api/v3`; requires a daemon restart after changes |
| `github_app_id` | integer | App ID from the app settings page |
| `github_app_private_key` | string | Path to PEM file, `${ENV_VAR}`, or inline PEM |
| `github_app_installation_id` | integer | Installation ID (fallback for owners not in the installations map) |
| `github_app_installations` | table | Map of owner name to installation ID for multi-org setups (see [Multiple Installations](#multiple-installations)) |

App auth requires `github_app_id`, `github_app_private_key`, and at least one
installation ID (either `github_app_installation_id` or entries in
`github_app_installations`). If none are configured, the poller falls back to
default `gh` authentication. For repos whose owner has no matching installation
ID, the poller also falls back to default `gh` auth for that repo.

## Troubleshooting

The daemon logs to stdout (or to the log file if using a system service). Common
issues:

**"no local repo found matching..."** You need to run `roborev init` in a local
checkout of the repo. The poller matches GitHub `owner/repo` to local repos by
git remote URL.

**"gh pr list: ..."** The `gh` CLI is not installed, not authenticated, or
doesn't have access to the repo. Run `gh auth status` and
`gh pr list --repo owner/repo` to debug. If your org uses SSO, re-authorize your
token with `gh auth refresh`.

**"merge-base ... : ..."** The PR's base or head commit isn't available locally.
This usually means `git fetch` failed. Check that the local repo has the remote
configured correctly.

**"GitHub App token failed, falling back to default gh auth"** The GitHub App
authentication failed. Check that your PEM file path is correct, the app is
installed on the repo, and the installation ID matches. The daemon falls back to
your `gh` CLI auth. If you're also logged in via `gh auth login`, PR operations
will still work but comments will appear as your personal account. If you're not
logged in, `gh` commands will fail.

**"no installation ID for owner ..., using default gh auth"** The poller found
no installation ID for this repo's owner. If you're using
`[ci.github_app_installations]`, add an entry for the owner. If you're using the
singular `github_app_installation_id`, make sure it's set. Owner names are
matched case-insensitively, so `wesm` and `Wesm` are equivalent.

**No log output at all for CI** Check that `[ci] enabled = true` is in
`~/.roborev/config.toml`. The daemon starts or stops polling when this setting
changes, without a restart. See [Hot-Reload](/docs/configuration/#hot-reload).

**Reviews enqueue but never complete** Check `roborev daemon status` to see if
jobs are queued/running. The agent may be failing -- check the daemon logs for
error messages from the agent.

**Unexpected review burst on first start** This is normal. The poller reviews
all open PRs on first startup. After the initial run, only PRs with new commits
(different HEAD SHA) trigger new reviews. The tracking is persistent across
daemon restarts.

## Full Examples

### GitHub App -- Single Review

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/backend", "myorg/frontend"]
review_types = ["security"]
agents = ["claude-code"]
model = "claude-opus-4-8"

github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"
github_app_installation_id = 12345678
```

### GitHub App -- Named Panel

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/backend"]
panel = "ci"
include_costs = true

github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"
github_app_installation_id = 12345678

[review.subagents.bug]
agent = "codex"
review_type = "default"
instructions = "Focus on correctness, regressions, and test coverage."

[review.subagents.security]
agent = "claude-code"
review_type = "security"
instructions = "Focus on authn/authz, injection, secrets, and unsafe file access."

[review.panels.ci]
members = ["bug", "security"]
synthesis_agent = "codex"
```

### GitHub App -- Multi-Agent Matrix

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/backend"]

# 2x2 matrix = 4 members plus 1 synthesis parent per PR
review_types = ["security", "default"]
agents = ["codex", "gemini"]

# Synthesis settings
synthesis_agent = "claude-code"
synthesis_backup_agent = "gemini"
synthesis_model = "claude-opus-4-8"

github_app_id = 123456
github_app_private_key = "${ROBOREV_APP_KEY}"
github_app_installation_id = 12345678
```

### GitHub App -- Granular Review Matrix

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/backend"]
throttle_interval = "30m"
throttle_bypass_users = ["wesm"]
synthesis_agent = "claude-code"

github_app_id = 123456
github_app_private_key = "${ROBOREV_APP_KEY}"
github_app_installation_id = 12345678

# Assign specific review types per agent (3 jobs instead of 4)
[ci.reviews]
codex = ["security"]
gemini = ["security", "default"]
```

### GitHub App -- Multiple Installations

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["wesm/my-project", "roborev-dev/core", "roborev-dev/docs"]
review_types = ["security"]
agents = ["codex"]

github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"

# Each org/user has its own app installation
[ci.github_app_installations]
wesm = 111111
roborev-dev = 222222
```

### Per-Repo Overrides

Global config (`~/.roborev/config.toml`) sets defaults for all repos:

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/backend", "myorg/frontend"]
review_types = ["security"]
agents = ["codex"]

github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"
github_app_installation_id = 12345678
```

The backend repo wants deeper reviews with multiple agents. Add a
`.roborev.toml` in the backend repo root:

```toml
# myorg/backend/.roborev.toml

[ci]
review_types = ["security", "default"]
agents = ["codex", "gemini"]
reasoning = "thorough"
```

The frontend repo is lower-risk and only needs a fast security scan:

```toml
# myorg/frontend/.roborev.toml

[ci]
review_types = ["security"]
agents = ["codex"]
reasoning = "fast"
```

Result: `backend` PRs get a 2x2 implicit panel (4 members plus 1 synthesis
parent) with thorough reasoning, while `frontend` PRs get a single fast security
review. Repos without a `.roborev.toml` `[ci]` section use the global defaults.

### Wildcard Repos with Exclusions

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/*"]
exclude_repos = ["myorg/archived-*", "myorg/docs"]
max_repos = 50
review_types = ["security"]
agents = ["codex"]

github_app_id = 123456
github_app_private_key = "~/.roborev/roborev.pem"
github_app_installation_id = 12345678
```

### Personal Auth -- Single Review

```toml
[ci]
enabled = true
poll_interval = "5m"
repos = ["myorg/backend", "myorg/frontend"]
review_types = ["security"]
agents = ["claude-code"]
model = "claude-opus-4-8"
```

## Discord Failure Notifications

Set `discord_webhook_url` in the global `[ci]` config when you want an
out-of-band alert for CI poller jobs that fail before roborev can post useful PR
feedback:

```toml
[ci]
discord_webhook_url = "https://discord.com/api/webhooks/..."
```

The setting is hot-reloaded. Set it to an empty value or remove the key to
disable notifications without restarting the daemon.

Notifications are sent for terminal CI review job failures only. They are
best-effort: a slow, unavailable, or rate-limited Discord webhook does not
change job state, CI retry state, GitHub status updates, or PR comment posting.

Each message includes the repository, CI base branch, job ID, panel/member
context when available, agent, review type, ref, retry count, failure class, and
trimmed error text. Raw error text is length-bounded but not path-sanitized, so
send these notifications only to trusted private channels.

Quota/cooldown failures are deduped globally per canonical agent for the
configured `agent_quota_cooldown` window. This keeps one agent quota incident
from flooding Discord when many PRs or panel members route to the same
unavailable agent. For example, one `codex` quota failure can suppress
additional `codex` quota messages from other repos until the cooldown window
expires; the first message is the representative failure for that daemon-wide
agent cooldown.

The webhook URL is a secret-bearing credential. roborev masks it in config
output, but anyone with the raw URL can post to the Discord channel. Rotate the
webhook in Discord if the URL is accidentally shared.

## Quota Handling

When an agent hits a hard rate or quota limit, roborev puts that agent into a
timed cooldown instead of failing the review immediately.

| Setting | Default | Description |
|---------|---------|-------------|
| `agent_quota_cooldown` | `30m0s` | Maximum daemon-wide cooldown after an agent quota or session-limit error, as a Go duration such as `10m`, `30m`, or `1h` |

During cooldown:

- The agent is skipped for new jobs. CI comments show "skipped (quota)" for that
    agent instead of "failed".
- If a backup agent is configured (see
    [Backup Agents](/docs/configuration/#backup-agents)) and is not also in
    cooldown, the job is retried with the backup agent automatically.
- When all panel members hit quota limits, the commit status stays `pending`
    during retries. If the retry window expires, it becomes `error` with no PR
    comment.
- The cooldown timer resets each time the agent hits a quota error, but it is
    capped by `agent_quota_cooldown`. Provider reset hints can shorten the
    cooldown, not lengthen it beyond your configured cap.

Claude Code's "You've hit your weekly limit" error is treated as a quota
failure. roborev skips same-agent retries and sends the review to a configured
backup during the cooldown. The reset time in that message is not parsed, so the
configured maximum can expire before the provider reset.

No configuration is needed unless you want a different cap. Quota detection and
cooldown are automatic. The daemon logs cooldown start and end events so you can
monitor agent availability.

## CI Review (GitHub Actions)

The CI poller described above runs inside the roborev daemon as a background
service. For teams that prefer a stateless, daemon-free approach,
`roborev ci review` runs reviews directly inside a GitHub Actions workflow. If a
required reviewer fails, `ci review` exits with a nonzero status. It still posts
a comment if another reviewer produced a review; otherwise the failure appears
only in the CI log.

### When to Use Each Approach

| | Daemon CI Poller | `ci review` in GitHub Actions |
|---|---|---|
| **Runs on** | Your machine or server (daemon) | GitHub-hosted runners |
| **State** | SQLite database tracks reviewed SHAs | Stateless; runs on every trigger |
| **Setup** | `~/.roborev/config.toml` with `[ci]` | GitHub Actions workflow file |
| **Best for** | Continuous polling, centralized review | Per-PR checks, no infrastructure |

### Quickstart with `init gh-action`

The fastest way to set up CI reviews is with the workflow generator:

```bash
cd your-repo
roborev init gh-action --agent claude-code
```

This creates `.github/workflows/roborev.yml`. Commit and push it, then add your
agent's API key as a repository secret.

### Required Repository Secrets

Each agent needs its API key as a repository secret:

| Agent | Secret Name |
|-------|-------------|
| Claude Code | `ANTHROPIC_API_KEY` |
| Codex | `OPENAI_API_KEY` |
| Gemini | `GOOGLE_API_KEY` |
| Copilot | `COPILOT_GITHUB_TOKEN` |

Add secrets in your repository's **Settings > Secrets and variables > Actions**.

### How the Generated Workflow Works

The generated workflow listens for `opened`, `synchronize`, `reopened`, and
`ready_for_review` pull request events. It skips draft PRs by default and starts
reviewing when a PR is marked ready. Generate with
`roborev init gh-action --include-drafts` to review drafts too.

Overlapping runs for the same workflow and PR are canceled. Returning a PR to
draft alone does not trigger a run. Existing workflow files stay unchanged until
you regenerate them with `roborev init gh-action --force`; add
`--include-drafts` to keep reviewing drafts.

If you generate multiple independent workflows, give each a distinct YAML `name`
value. Generated workflows all use `name: roborev`; different output filenames
alone do not isolate their concurrency groups.

Each eligible run:

1. Checks out the PR branch with full history, without persisting Git
    credentials
1. Downloads the pinned roborev binary and verifies its SHA256 checksum
1. Runs `roborev ci review --comment` with the configured agents
1. Posts a PR comment only when an agent produced substantive review output

The review covers the commits from the point where the PR branched off its base
branch (the merge base) to the PR head. Commits that land on the base branch
later do not appear in the review. Finding the merge base needs full history, so
keep `fetch-depth: 0` on the checkout step. Without enough history, `ci review`
exits with an error.

Workflows generated by older releases pass a `--ref` that starts at the tip of
the base branch, so a PR that is behind can appear to delete newer base branch
changes. To fix this, upgrade roborev to a release newer than 0.80.0, then
regenerate them with `roborev init gh-action --force` and the flags you
originally used, except an older `--roborev-version` pin. Omit that flag to
install the latest release, or set it to one newer than 0.80.0. Keeping the old
pin installs a version that still starts at the base branch tip.

In GitHub Actions, `ci review` reads `GITHUB_REPOSITORY`, `GITHUB_REF`, and
`GITHUB_EVENT_PATH` automatically, so no flags are needed beyond `--comment`. An
all-failed or empty-output run leaves its diagnostics in the Actions log without
making a GitHub comment request. It exits nonzero for actionable failures; an
all-quota batch keeps its existing successful exit.

CI agent subprocesses, capability probes, and ACP terminals do not inherit
publishing tokens, Git author or committer variables, Git configuration
injections, SSH agent sockets, or askpass helpers. Their Git environment
disables credential helpers, hooks, default commit identity, and network
transports. Local history, status, and diff commands continue to work. The
parent roborev process retains its credentials and existing comment/upsert
behavior.

Copilot uses a separate `COPILOT_GITHUB_TOKEN` secret. Create a fine-grained
token with only the **Copilot Requests** permission, as described in
[GitHub's CLI setup documentation](https://docs.github.com/en/copilot/how-tos/set-up/install-copilot-cli).
Do not give that token repository write permissions or reuse the publishing
token. Other model-provider credentials and agent installation remain unchanged.

These controls remove inherited Git capabilities; they are not filesystem
isolation. The existing agent read-only tool permissions still apply. Regenerate
existing workflows with `roborev init gh-action --force` to disable persisted
checkout credentials and include Copilot's separate secret when selected.

### Agent configuration in the pull request

CI reviews run the agent inside a checkout of the pull request. This applies to
`roborev ci review`, GitLab pipelines, and the daemon CI poller, which reviews
each pull request head in a detached worktree. The pull request author controls
that checkout. Several agent CLIs load configuration from their working
directory that runs commands: hooks, MCP servers, and plugins. A hook is not a
tool call, so read-only tool limits do not stop it.

roborev tells each agent to skip the checkout's own configuration. User-level
configuration, credentials, and context files such as `CLAUDE.md` still load.
Local reviews of your own commits are unchanged.

| Agent | What a CI review does |
| --- | --- |
| Claude Code | Passes `--setting-sources user --strict-mcp-config`, so `.claude/settings.json` hooks and `.mcp.json` servers are skipped. |
| Codex | Always passes `--ignore-user-config`, which drops the user config's project trust list, so `.codex/config.toml` is skipped. Codex without that flag fails the review. |
| Gemini | Sets `GEMINI_CLI_TRUST_WORKSPACE=false`. With folder trust off in your Gemini user settings, Gemini skips the checkout's settings; with it on, headless Gemini exits instead of reviewing. |
| Pi | Passes `--no-approve`, and `--session-dir` set to Pi's default session directory so the checkout cannot choose where sessions are saved. Pi without `--no-approve` fails the review. |
| Cursor | Starts with an empty `CURSOR_DATA_DIR`, so saved workspace trust does not apply and Cursor refuses the untrusted checkout. |
| Grok | Sets `GROK_FOLDER_TRUST=1`, so folder trust stays on. A folder you trusted before is still trusted. |
| Copilot | Removes `COPILOT_ALLOW_ALL` and the `GITHUB_COPILOT_PROMPT_MODE_*` variables. Prompt mode then skips repository hooks and workspace MCP servers. A folder you trusted before is still trusted. |
| Kilo | Sets `KILO_DISABLE_PROJECT_CONFIG=1`, which skips project config, plugins, and MCP servers. |
| Muse | Already runs non-agentic reviews in a private home without trusted workspaces. |
| omp | Fails the review. omp has no way to skip the checkout's configuration: the checkout's `SYSTEM.md` replaces omp's system prompt, and its `.omp/config.yml` changes omp's settings. |

Some agents have no way to skip project configuration. Do not use them to review
pull requests from authors you do not trust:

- **OpenCode** gets `OPENCODE_DISABLE_PROJECT_CONFIG=1`, which skips project MCP
    servers and custom tools. OpenCode still imports plugins from
    `.opencode/plugins/` and `opencode.json`.
- **Droid** loads hooks and MCP servers from `.factory/`.
- **Kiro** loads hooks and MCP servers from `.kiro/`. `roborev ci review`
    already refuses Kiro.
- **Antigravity** loads hooks and plugins from `.agents/`.
- **ACP agents** load whatever the wrapped CLI loads. `claude-agent-acp` loads
    project settings and hooks.

These settings narrow what an agent reads from the checkout. They are not a
sandbox. An agent running with `allow_unsafe_agents` can still run shell
commands that the reviewed code asks for.

### Customizing via `.roborev.toml`

The `ci review` command reads the repo's `.roborev.toml` for CI-specific
settings:

```toml
# .roborev.toml
[ci]
review_types = ["security", "default"]
reasoning = "thorough"
min_severity = "medium"
```

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `review_types` | array | `["security"]` | Review types to run |
| `reasoning` | string | `"thorough"` | Reasoning level |
| `min_severity` | string | `"low"` | Lowest severity that fails the review; lower findings remain in stored reviews but are hidden in PR comments |

Generated workflows pass `--agent`, so only the agents they name run. Each runs
its types from `[ci.reviews]`, or every type in the table if it has none there.
See [`roborev ci review`](/docs/commands/#ci-review) for how the flags combine
with the config.

### Manual Workflow Setup

If you prefer full control over the workflow, create
`.github/workflows/roborev.yml` manually:

```yaml
name: roborev
on:
  pull_request:
    types: [opened, synchronize, reopened, ready_for_review]

concurrency:
  group: roborev-${{ github.workflow }}-${{ github.event.pull_request.number }}
  cancel-in-progress: true

permissions:
  contents: read
  pull-requests: write

jobs:
  review:
    if: ${{ !github.event.pull_request.draft }}
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
          persist-credentials: false

      - name: Install roborev
        run: |
          curl -fsSL https://roborev.io/install.sh | bash
          echo "$HOME/.roborev/bin" >> "$GITHUB_PATH"

      - name: Run review
        env:
          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
          ANTHROPIC_API_KEY: ${{ secrets.ANTHROPIC_API_KEY }}
        run: roborev ci review --comment --agent claude-code
```

Adjust the agent and secrets to match your setup. For multi-agent reviews, pass
a comma-separated list (`--agent codex,gemini`) or use `--review-types` to run
different review types.

## See Also

- [GitLab Integration](/docs/integrations/gitlab/): The equivalent GitLab CI
    pipeline setup
- [Configuration](/docs/configuration/): Global and per-repo settings
- [Event Streaming](/docs/advanced/streaming/): Stream review events for custom
    integrations
