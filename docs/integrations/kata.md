---
title: Kata
description: Pull Kata task context into review prompts and file review findings back as Kata issues
---

[Kata](https://katatracker.com/) is a local-first issue tracker for humans and
coding agents. Issue state lives in a local daemon and SQLite database rather
than in the repository; a repo commits only a small `.kata.toml` binding to its
Kata project. The roborev integration is bidirectional: reviews can pull task
context from your Kata project into the review prompt, and review hooks can file
failed reviews and review findings back into Kata as issues.

## Prerequisites

- The `kata` CLI must be on `PATH`, unless you
    [connect roborev to Kata's API](#explicit-api-connection). If the CLI is
    missing, both directions are skipped without failing the review.
- The repo must be bound to a Kata project with a committed `.kata.toml`. With
    the API connection, hooks can also file issues from an unbound repo into its
    `default_project`.

## Explicit API connection

By default roborev runs the `kata` CLI, so it uses the Kata server and identity
of whoever started the daemon. The global `[integrations.kata]` settings give
roborev its own endpoint and credential instead. See
[Explicit Kata Connection](/docs/configuration/#explicit-kata-connection) for
the keys.

With the connection enabled:

- Review hooks, task context in review prompts, and goal reviews use Kata's API.
    The `kata` CLI is not needed for them.
- [Rubric archiving](#archiving-custom-rubrics) still runs the `kata` CLI,
    because Kata's API has no route for it. Point the daemon's `kata` CLI at the
    same Kata server, or archives go to the server the CLI selects.
- `roborev doctor` reports the connection's state, the project a hook files into
    for the current repo, and the server version.
- A connection that cannot be built, such as one with an unreadable
    `api_key_file`, fails hooks and bound repos with the reason. It never falls
    back to the CLI. Repos with no binding are not affected.

Unix socket endpoints are supported on non-Windows platforms. Both the socket
and its parent directory must be owned by the same user running roborev, neither
may be a symlink, and the parent directory must be private (no group or other
permissions, such as `0700`). Windows refuses Unix sockets because it cannot
verify those checks. The API client does not start a local Kata daemon, so a
Unix socket endpoint requires a running daemon rather than an implicitly started
one that exits after an idle timeout.

The API client checks the current server and active project before each
operation. It requires Kata API schema 0.21.0 or newer, and uses cursor
pagination starting at 0.27.0. Invalid credential headers are authentication
errors; invalid retry-key headers are request errors. For API connections,
workspace discovery stops at the nearest `.git` file or directory and reads the
nearest `.kata.toml`. It follows the physical Git boundary when a symlink
crosses into another repository. The binding must use version 1 and contain a
valid project name or legacy `project.identity`. An invalid binding stops
lookup. Local `.kata.local.toml` files do not select the API project. Existing
CLI-based workflows retain their previous binding rules.

A hook's `project` selects a project by name. Otherwise, implicit API selection
sends the workspace's Git or local alias without a project name and returns its
current canonical project name, so a renamed project still resolves. When Kata
has no record of the alias, as in a fork, roborev uses the project name in
`.kata.toml`, as the `kata` CLI does. The lookup never registers an alias or
rewrites binding files; run `kata init` to register the workspace. An
issue-scoped credential that forbids alias-only lookup returns
`project_not_found`; set an explicit hook `project` for it. Other resolver
refusals remain errors.

A repo with no binding files hook issues into `default_project`, when set. It
gets no task context and no goal-review issues: those come only from the repo's
own binding.

## Superpowers specs, plans and the open graph

[Superpowers Intent Reviews](/docs/integrations/goal-review/) review design
intent before implementation, using the spec, its linked plan and the complete
open Kata graph. They include issues filed by roborev, preserve graph relations
and fail when a bound ledger is unavailable. A synchronous API can also evaluate
a proposed issue or edit before a caller writes it to Kata.

The optional code-review context below has separate settings and limits.

## Task Context in Review Prompts

When enabled, roborev includes Kata issue content in local review prompts so the
reviewer understands the task intent behind a change:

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
comments. Fix and task jobs do not receive task context either.

If the prompt exceeds `max_prompt_size`, roborev trims other optional context
first and drops Kata context last.

See [Kata Integration](/docs/configuration/#kata-integration) in the
configuration reference for full details.

## Filing Findings as Kata Issues

A `type = "kata"` review hook files review failures and findings as Kata issues:

```toml
[[hooks]]
event = "review.*"
type = "kata"
branches = ["main"]
labels = ["from-review"]
priority = 2
```

| Event | Verdict | Action |
|-------|---------|--------|
| `review.failed` | n/a | Legacy hook creates a priority-1 Kata issue for the failed review job |
| `review.completed` | `F` (fail) | Legacy hook creates a priority-2 Kata issue for the review findings, including compatible `roborev show` and `roborev fix` commands |
| `review.completed` | `P` (pass) | No action |

A review panel files one issue, from its synthesis review. A legacy hook issue
names the reviewed commit and, for GitHub repos, links to the commit and its
pull request.

To file issues only for the daemon's reviews of commits that landed on the
default branch, add `sources = ["ci_branch"]` and use
`event = "review.completed"`; see
[Review commits on the default branch](/docs/integrations/github/#review-commits-on-the-default-branch).

The hook uses the repo's committed `.kata.toml` binding by default; set
`project = "myproj"` to override. Legacy hook issues receive the `roborev`
label, a marker label (`review-failed` or `review-finding`), and any configured
extra `labels`. Structured publications receive `roborev` and the configured
labels, and send a priority when configured. Legacy hooks use an idempotency key
per job/event, so rerunning a job does not create a duplicate issue. A review of
a commit that landed on the default branch is keyed by its repository and
commit, so rerunning it or renaming the repository with `roborev repo rename`
reuses the commit's issue. Rerunning any other review panel starts new jobs and
can open another issue.

### Publish individual findings

Enable the daemon API connection below and configure a `review.completed` hook
with `findings = "comments"` to publish one root comment per finding. Use
`findings = "summary"` for generic notices without finding text, paths, fixes,
review summaries, or diagnostic text. For a `review.failed` event, `summary`
still creates the failed-review issue but omits the error diagnostic. Replies
are supplied explicitly by their sender and are not covered by this export
setting. Omit `findings` to retain the legacy issue-body hook.

```toml
[[hooks]]
type = "kata"
event = "review.completed"
findings = "comments" # or "summary"
```

This requires Kata API schema 0.28.0 and a matching enabled daemon connection.
It applies to failing local review and synthesis results, excluding CI, panel
members, and rebuttals. Equivalent hooks coalesce; conflicting hooks publish
nothing. A rerun produces a new review UUID and issue; previous comments remain.

```bash
roborev kata show 42
roborev kata create 42
roborev kata create 42 --findings summary
```

`show` reads issue, comment handles and actual authors. The markers correlate
comments with findings but do not prove authorship. `create` resumes an existing
local authorization; an unmarked eligible review requires an explicit policy
matching its configured hook. Synced reviews do not publish automatically.
Retries use the original review's seven-day window and stop when a full Kata
request cannot fit inside it. Expired reviews remain readable. Ambiguous,
modified, unavailable or truncated comments stop replay. If an unrecognized
top-level comment could be a finding whose marker was removed, missing finding
positions are ambiguous and replay stops. Every encoded request is preflighted
against Kata's 1 MiB body limit before any write; oversized findings are never
clipped. An outage may require a daemon restart or an explicit retry.

An explicit issue read can report unobserved finding positions as ranges. A root
with `end_position` covers the inclusive zero-based range from `position` to
`end_position`; roots with observed comments remain individual entries. These
remote markers and counts are untrusted correlation data.

See [Built-in: Kata Integration](/docs/guides/hooks/#built-in-kata-integration)
in the review hooks guide for hook fields and event patterns.

### Reply to a finding

Use `roborev kata show JOB` to see the issue UID, canonical project, destination
ID, finding roots, and stored replies. Edited replies are marked; their
displayed body is the current text. Backlinks returned with a comment, including
a finding root, are listed with the comment they belong to, their kind, author,
teammate, and source issue or UID. `Backlinks truncated` means Kata may have
more links for that comment. Reply to a root or a reply in that finding's
thread, using the displayed issue UID, project, destination ID, and target UID:

```bash
roborev kata comment ISSUE_UID --project PROJECT --destination-id DESTINATION_ID --refute TARGET_UID -m 'Evidence explaining the finding and the observed behavior.'
```

Choose one of `--reply`, `--confirm`, `--refute`, or `--supersede`. Confirm and
refute need at least 40 Unicode characters after whitespace is normalized;
supersede is an explanatory assertion. The original message is sent unchanged.
Without `--project`, an unqualified issue reference uses the daemon's
`default_project`, which may differ from the project a hook selected. The
destination ID checks that the reply still goes to the destination shown.
Roborev prints the destination, full target UID, teammate, key, and a retry
command before sending. Keep that command if the outcome is uncertain. It
retries the same body, destination, target, kind, teammate, and key; a changed
teammate stops the retry. Automatic daemon selection is repeated on retry; an
explicit `--server` stays pinned. On Unix, retry commands containing control
characters use portable shell quoting. Kata checks the authenticated actor as
part of the keyed request, so a changed actor can cause an idempotency mismatch.
Inspect the thread before using a new key after Kata's seven-day deduplication
window.

Kata returns the actual author and the configured teammate. Use native Kata to
write under your own identity. Duplicate, idempotency mismatch, closed issue,
missing or ambiguous target, unsupported server, and connection failures are
errors. An exact replay can return `Changed: false`. If the reply was edited
after it was created, the replay reports its current edited body.

### Read replies back

`roborev kata show` reads the current discussion by job, review UUID, or issue:

```bash
roborev kata show 42
roborev kata show 0193f0c2-5b1e-7c4a-9d2e-3f4a5b6c7d8e
roborev kata show 12 --issue --project reviews
```

A numeric selector is a job unless `--issue` is given; `--project` applies only
to an issue. It prints the publication status, the issue, each published
finding's comment, and the issue's current comments, replies and backlinks with
their authors, teammate labels and edit markers. An issue read whose comments
may be incomplete reports `unavailable`. The `roborev_get_kata_context` MCP tool
returns the same view.

When the daemon's Kata connection is enabled, `roborev fix`, `roborev refine`,
background fix jobs, and later daemon reviews add each included source review's
current discussion after its findings, marked as untrusted evidence. The agent
keeps the original findings and judges the replies itself. A discussion that
cannot be read, or that belongs to a replaced review, adds only
`Kata discussion unavailable`. Replies never change a verdict or close a review,
and CI reviews are left out. Only the source reviews a command already selected
are read; roborev does not search past issues.

Bodies, authors, teammate labels and edits are untrusted claims, and missing,
ambiguous, edited, unavailable, truncated or incomplete content or unknown edit
history does not prove that a claim is true or that no other evidence exists.

## Confirm or refute findings with a swarm

`/roborev-kata-swarm` (`$roborev-kata-swarm` in Codex) sets up an optional
swarm: teammates the user starts in separate sessions confirm or refute each
finding in a review's Kata issue with a typed reply, so the issue shows who
answered and why. A lead records one outcome per finding: `confirmed`,
`refuted`, `contested` or `unchecked`. It needs a Kata binding, a `kata` whose
help lists the brief's options, and a hook that
[files the review's issue](#filing-findings-as-kata-issues). The skill proposes
a committed brief, such as `review-rubrics/swarm.md`, that holds every command.

Limits:

- `roborev fix`, `roborev refine` and later reviews show replies to the agent as
    [untrusted evidence](#read-replies-back), not verdicts, and a reply never
    closes the Kata issue or the review.
- Teammate names are self-declared attribution, not verified identity.
- Findings and replies go to each teammate's provider, the Kata server and any
    hub it federates to.

## Closing the Loop

Together, the two directions form a workflow: a commit references a Kata issue,
the review prompt includes that issue as task intent, and if the review fails or
finds problems, the findings land back in the Kata backlog with the commands to
reproduce and fix them.

## Archiving custom rubrics

Roborev can attach the exact rendered custom rubric to issues referenced by a
local commit, range, or panel member review. This requires Kata 0.21.0 or later,
with `kata` on the roborev daemon's `PATH`, including when the
[API connection](#explicit-api-connection) is enabled. First configure the Kata
vault with `kata docbank setup`. Then opt in globally in
`~/.roborev/config.toml`:

```toml
[kata_rubrics]
mode = "current" # off (default) or current
```

The vault is readable by everyone who can read issues or write metadata on that
Kata daemon. Enable this only if that audience may read your rubrics. A
repository can opt out with `[kata_rubrics] mode = "off"` in `.roborev.toml`; it
cannot enable the feature.

Roborev archives after the review completes, subject to these rules:

- It attaches `roborev-rubric.<type>.<digest>.md` to every referenced issue in
    the bound project. The name uses the first 16 SHA-256 characters; the review
    records the full digest. A moved issue is skipped if it now belongs to
    another project. A move between the last check and the attachment write can
    still change the destination.
- Repeated reviews reuse an existing reference with the same name. Editing a
    rubric adds a new reference and retains the old ones. Concurrent archiving
    from separate machines can create duplicates.
- A repository-defined type is eligible only when its template and all includes
    resolve inside the repository, including through symlinks. Untracked and
    ignored files are eligible. Global types can use external absolute or `~`
    paths, while any repository-relative paths they use must also resolve inside
    the repository.
- The full rendered rubric is preserved. Built-in types, supplied prompts or
    settings, dirty reviews, CI reviews and synthesis are excluded.
- Archiving is best effort. Failures are logged without a durable retry; the
    next review referencing the issue tries again.
- Before Kata's federated evidence support ships, a relayed project uploads to
    the serving daemon's vault, which other hubs may not be able to read.

Run `roborev doctor` in the repository to check the mode, project binding, and
Kata CLI. Repositories without a `.kata.toml` binding report `info` and do not
archive rubrics. When Kata exposes its Docbank credential state, doctor reports
whether its key resolves. This does not verify connectivity. If Kata omits that
state or its health cannot be read—including for an unconfigured Docbank, a
local Docbank, a stopped Kata daemon, older daemons, or restricted
diagnostics—doctor reports it as unknown. Run `kata doctor` in the repository on
the daemon host to check Docbank configuration without starting the daemon.
