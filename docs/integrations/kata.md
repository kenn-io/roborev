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
- The repo must be bound to a Kata project. The binding need not be committed.
    On the CLI path, in each directory from the working directory upward,
    roborev's check reads `.kata.local.toml` and then `.kata.toml`, so a nearer
    `.kata.toml` wins over a parent's `.kata.local.toml`, and a
    `.kata.local.toml` alone is enough. The hook runs `kata create` without a
    project, so issues land in the project the `kata` CLI resolves for the repo,
    from its own `.kata.toml` lookup (which stops at the Git root) or the Git
    remote alias. The API connection reads only `.kata.toml`, up to the Git root
    (see [Explicit API connection](#explicit-api-connection)), so a repo bound
    only by `.kata.local.toml` counts as unbound there; hooks can then file its
    issues into the connection's `default_project`.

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
comments. Fix and task jobs do not receive Kata context either.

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
| `review.failed` | n/a | Creates a priority-1 Kata issue for the failed review job |
| `review.completed` | `F` (fail) | Creates a priority-2 Kata issue for the review findings, including compatible `roborev show` and `roborev fix` commands |
| `review.completed` | `P` (pass) | No action |

A review panel files one issue, from its synthesis review. The issue names the
reviewed commit and, for GitHub repos, links to the commit and its pull request.

To file issues only for the daemon's reviews of commits that landed on the
default branch, add `sources = ["ci_branch"]` and use
`event = "review.completed"`; see
[Review commits on the default branch](/docs/integrations/github/#review-commits-on-the-default-branch).

By default the hook files into the repo's bound project: on the CLI path, the
project the `kata` CLI resolves; with the API connection, the project resolved
from `.kata.toml` or `default_project` (see [Prerequisites](#prerequisites) and
[Explicit API connection](#explicit-api-connection)). Set `project = "myproj"`
to override. Every issue receives the `roborev` label plus a marker label
(`review-failed` or `review-finding`) and any extra `labels` you configure.
roborev uses an idempotency key per job/event, so rerunning a job does not
create a duplicate issue. A review of a commit that landed on the default branch
is keyed by its repository and commit, so rerunning it or renaming the
repository with `roborev repo rename` reuses the commit's issue. Rerunning any
other review panel starts new jobs and can open another issue.

See [Built-in: Kata Integration](/docs/guides/hooks/#built-in-kata-integration)
in the review hooks guide for hook fields and event patterns.

### Individual finding comments and typed replies

With `[integrations.kata] enabled = true` and a Kata server reporting API schema
`0.28.0` or newer, set `findings` on a `type = "kata"` hook to publish one
top-level comment per structured finding instead of putting all findings in the
issue body:

```toml
[[hooks]]
event = "review.completed"
type = "kata"
findings = "comments" # or "summary"
```

- `findings = "comments"` files one Kata issue per failing local review (and
    panel synthesis review) and posts one root comment per structured finding.
- `findings = "summary"` files a generic notice and placeholder finding comments
    without disclosing finding text, file paths, or fixes. On a matching
    `review.failed` event, `summary` also uses a generic title and body,
    withholding repository, commit, pull request, and error diagnostic details.
- CI reviews, legacy unstructured reviews, panel member jobs, and rebuttals are
    excluded and are not filed by a `findings` hook (add a separate hook without
    `findings` if you want legacy issue-body filing for them).
- Omit `findings` to keep the legacy single-issue-body hook.

Each published issue records `roborev.review_uuid`, `roborev.policy`, and
`roborev.finding_count` in its Kata metadata, and each root comment carries a
correlation marker (`<!-- roborev:v1 review=<uuid> n=<pos> -->`). Every request
is checked against Kata's 1 MiB body limit before any write so oversized
findings are never silently clipped.

Use the `roborev kata` commands to inspect, resume, and reply to findings:

```bash
roborev kata show 42
roborev kata create 42
roborev kata comment 42 --refute 1 --reason false-positive \
  -m 'Session middleware checks nil in middleware.go:24 before auth.go:42 runs.'
```

- `roborev kata show <job|issue>` is strictly read-only and never creates issues
    or posts comments. It works on any machine with the daemon's Kata API
    connection enabled and a synced review UUID, without local publication
    state. Pass `--issue` to force issue-ref interpretation (such as
    `project#short` or a UID), or `--json` for machine-readable output.
- `roborev kata create <job>` publishes or resumes an interrupted publication
    when a matching `findings` hook is configured and the review is still within
    seven days of creation. It checks the seven-day deadline before every write,
    refuses to recreate a soft-deleted pinned issue, and stops without reposting
    when comments are truncated, the issue is closed, markers conflict, or the
    issue author left an unmarked top-level comment.
- `roborev kata comment <job|issue>` sends a typed reply (`--reply`,
    `--confirm`, `--refute`, or `--supersede`) targeting a 1-based finding
    number, exact comment UID, or exact `c:<handle>`. For `--refute`, pass
    `--reason false-positive`, `--reason spurious`, or `--reason risk-accepted`
    to classify the refutation beside its evidence; omitted reasons and older
    replies remain unspecified. The reason marker is stored in the reply body
    and does not count toward Kata's 40-character normalized Unicode evidence
    minimum. Rerunning the exact same command within Kata's seven-day
    deduplication window replays safely without creating a duplicate. Pass
    `--force` to send a second reply of the same kind under the same actor and
    teammate, or `--teammate <name>` to override `[integrations.kata].teammate`
    for this reply (for example, in a multi-teammate swarm).

When `[integrations.kata]` is enabled, subsequent `roborev fix` (single, batch,
and `--plan`), background daemon fixes, `roborev refine`, and later local
reviews read current Kata replies for failing structured reviews they already
include. Replies appear in their own untrusted-evidence section with quoted
bodies and Kata's attribution (`author`/`teammate`, kind, handle, and edited
state). Conflicting replies remain visible. Fixing, passing, re-reviewing, or
closing a roborev review never auto-confirms a finding or closes its Kata
discussion. CI reviews never read Kata finding discussions. Because replies are
embedded into stored review and fix prompts, any remote reader permitted to
inspect stored job prompts can see replies included in those prompts.

## Check pinned evidence

`/roborev-kata-evidence` (`$roborev-kata-evidence` in Codex) traces a finding to
its root comment and checks which claim each reply addresses. It uses the Kata
CLI to check the full Docbank attachment ID, version, size and stored SHA-256 on
the planning issue. A pin identifies a version. Docbank retention determines
whether the original is still available. If the checksum or original is missing,
the skill reports what it cannot verify and skips dependent steps.

The skill compares the verified bytes with the stored
[goal review](goal-review.md) snapshot. A fresh goal review captures checkout
files and every open issue in the bound project. It does not fetch attachments
or replies. Request a review only if you can share the full graph with the
provider and allow prompt storage and hooks.

If you ask to record a result, the skill sends one typed reply per claim on the
issue containing the target and checks the recorded reply. It leaves both the
issue and review open.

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

- Teammate names are self-declared attribution, not verified identity.
- A reply never closes the Kata issue or the roborev review.
- Findings and replies go to each teammate's provider, the Kata server, and any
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
- Repeated reviews can reuse an existing reference with the same name. Editing a
    rubric adds a new reference and retains the old ones. When the Kata CLI
    supports `docbank attachments add --reuse-existing` (Kata v0.24.0 or later),
    roborev uses atomic reuse without listing attachments. This requires daemon
    API 0.47.0 or later; an older daemon rejects the upload until upgraded.
    Older CLIs use list then add, so concurrent archives can create duplicates.
    Atomic reuse applies to the same resolved Docbank version; changed Docbank
    state can resolve a different version.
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
