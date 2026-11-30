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

- `roborev fix`, `roborev refine` and later reviews do not read swarm outcomes,
    and a reply never closes the Kata issue or the review.
- Teammate names are self-declared attribution, not verified identity.
- Findings and replies go to each teammate's provider, the Kata server and any
    hub it federates to.| Key | Description |
|-----|-------------|
| `enabled` | Use the API connection instead of the `kata` CLI. Default `false` |
| `endpoint` | Required when enabled: `https://host`, `http://localhost:port` (or another loopback address), or `unix:///path/to/socket`. Remote plaintext HTTP, userinfo, query strings, and fragments are rejected |
| `api_key` | Bearer credential, masked in `roborev config list` and `get`. Prefer `api_key_file` |
| `api_key_file` | File holding the credential, read by the daemon each time it connects. A leading `~/` is your home directory. Mutually exclusive with `api_key` |
| `default_project` | Project used when a repo has no binding |
| `teammate` | Teammate name included in root finding comments roborev publishes, including generic notices under the `summary` policy. Kata records the actual author separately. Default `roborev`. Letters, digits, `.`, `_`, and `-`, starting with a letter or digit, up to 64 characters |

The section is global-only. A repo's `.roborev.toml` that sets it is rejected,
because a repo must not choose where credentials are sent. A loopback HTTP
endpoint needs a key; a Unix socket does not, and roborev uses one only when the
socket and its directory are private to the daemon's user. Changes apply to the
next Kata call; the daemon needs no restart.

### What changes when it is enabled

- Review hooks, Kata task context in review prompts, and Superpowers goal
    reviews all use the connection. None of them runs the `kata` CLI.
- Roborev ignores `KATA_SERVER`, `KATA_AUTHOR`, `KATA_TEAMMATE`, and the
    `server` settings in `.kata.local.toml`. Only `[integrations.kata]` selects
    the server and the writer.
- The connection never follows redirects and uses Kata v0.19.0's five-second
    non-streaming request budget.
- If the connection is enabled but cannot be built, for example because the
    endpoint is not allowed or the key file cannot be read, every Kata call
    fails with that reason. Roborev never falls back to the `kata` CLI, which
    would send the work to a different Kata than the one you configured.

### Give roborev its own credential

Every write names `roborev` as the actor. A credential that Kata issues for a
named user or service overrides that name, and a static token uses it. Create a
credential just for roborev so its issues are not attributed to a person.

### How the project is chosen

1. The hook's `project`, when it sets one.
1. The repo's version-1 `.kata.toml` binding, resolved through its workspace
    alias.
1. `default_project`.

The legacy CLI uses `.kata.local.toml` before `.kata.toml`.

The project must exist on the server and be active. A binding file that exists
but cannot be read stops the lookup instead of falling through to
`default_project`. For an unbound repository, the default also selects the
project used by task context, commit references, and goal review snapshots;
those snapshots include the project's open issues. With no project at all, the
hook is skipped, as it is with the CLI and no binding.

### Commands and remote daemons

Only the daemon holds the Kata credential. When the connection is enabled,
`roborev review --local` and goal reviews that need Kata ask the daemon to read
it through its Kata endpoints. Because the daemon may not see the same files,
the CLI reads the repo's binding itself. It sends a workspace alias for a
committed binding. With no binding, it sends an empty selection and the daemon
supplies the configured default project. Local overrides are used by the legacy
CLI, not the API connection.

Cross-machine access requires a tunnel from a loopback address to the daemon's
local API. Point the CLI at that address; it needs neither the Kata endpoint nor
the Kata key. Signed HTTPS remote access does not support this workflow:
`roborev review --local` and `roborev doctor` require the local daemon API, and
the remote listener does not expose the `/api/kata/*` endpoints.

A command asks the daemon on first use whether the connection is on, and it
never starts the daemon. When local API config is off and no `--server` is
selected, an unavailable daemon falls back to the `kata` CLI. With an explicit
`--server`, including a loopback tunnel, a failed status probe reports an error
instead of switching to local Kata credentials. If the daemon reports that the
connection is disabled, or an older daemon returns 404 for the unsupported
status route, the command still uses the CLI when local API config is off. When
local config enables the connection, an unreachable or disabled daemon is an
error.

### Check the connection

`roborev doctor` shows the connection state, selected project, and Kata server
version under Integrations. It checks the project that `roborev review --local`
would send: the repo's binding as this machine sees it, else the daemon's
`default_project`. A binding file that cannot be read is reported separately.

| State | Meaning | What to do |
|-------|---------|------------|
| `ready` | The server is compatible and the project exists | Nothing |
| `unreachable` | The server did not answer | Check that Kata is running and the endpoint is right |
| `authentication_required` | Kata rejected the credential, or none could be read | Set `api_key_file` to a credential for roborev |
| `incompatible` | Not a Kata API, an old Kata, or an endpoint that is not allowed | Use a compatible Kata API schema as described above |
| `project_not_found` | The project does not exist or is not active | Create it, bind the repo, or set `default_project` |
| `disabled` | The connection is off | Set `enabled = true` to use it |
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
