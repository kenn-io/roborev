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

- The `kata` CLI must be on `PATH`. If it is missing, both directions are
    skipped without failing the review.
- The repo must be bound to a Kata project with a committed `.kata.toml`.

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

The hook uses the repo's committed `.kata.toml` binding by default; set
`project = "myproj"` to override. Every issue receives the `roborev` label plus
a marker label (`review-failed` or `review-finding`) and any extra `labels` you
configure. roborev uses an idempotency key per job/event, so rerunning a job
does not create a duplicate issue. A review of a commit that landed on the
default branch is keyed by its repository and commit, so rerunning it or
renaming the repository with `roborev repo rename` reuses the commit's issue.
Rerunning any other review panel starts new jobs and can open another issue.

See [Built-in: Kata Integration](/docs/guides/hooks/#built-in-kata-integration)
in the review hooks guide for hook fields and event patterns.

## Confirm or refute findings with a swarm

The optional swarm in `/roborev-setup-review` sets up independent agents to
check findings against their rubrics and sources. It needs a Kata binding, a
`type = "kata"` hook covering `review.completed`, the requested branches and
destination, and Kata v0.19.0 or newer with typed replies. Prefer the bound
project. If an explicit project is selected, record it in the brief and pass
`--project <name>` to every native Kata command. The user starts the teammates
in their own harness. The skill writes a committed brief with the question,
rubrics, sources, roster, and what each answer means.

A teammate name records attribution under an accountable actor; it does not
restrict access. Use Kata's issue-scoped credentials for that. Before starting,
agree on the providers and accounts, the Kata server and any federated hubs:
findings and whatever teammates write as evidence will be stored there.

Run `roborev job list` from the bound repository, then use `roborev job show` to
identify the standalone or combined synthesis job and reviewed commit. An ID
printed at enqueue is a shortcut. Use that job's issue; the hook also files
issues for failing panel members. If the ref is dirty or no committed snapshot
matches the reviewed changes, stop: commit and request a new review before a
swarm. Match the issue to the job and commit. Replace the quoted placeholders:

```bash
kata --teammate=lead search "roborev show <job-id>" --agent
kata --teammate=lead show '<issue>' --agent
roborev job show --job <job-id>
roborev job show --job <job-id> --json
```

The lead writes a charter with the question, review job and commit, rubric per
reviewer, brief at that commit, roster and assignments. The hook issue body may
be truncated, so copy every finding from the full job result into its own root,
including position, sources, severity, location and problem text. For synthesis,
match each Markdown `Reported by` agent and review type to panel member metadata
and member job results from `roborev job show` when needed. Assign every
identified source reviewer. If the mapping is ambiguous, such as the same agent
and type with different member instructions, do not assign that finding; report
it unchecked. Keep one root and outcome row per finding. Reconcile every
full-result finding to a root and outcome. Record full root UIDs from
`comments[].uid` in `kata show --json`. For `<result>`, use the top-level `uuid`
from the JSON output; if absent, use exactly
`<review-id>-<job-id>-<full-reviewed-SHA>`. Reuse keys only for identical
retries of the same result. A rerun has a new result: leave old roots, replies
and outcomes as history, post a new charter and roots with new keys, and never
carry outcomes forward:

```bash
kata --teammate=lead comment '<issue>' --body-file charter.md \
  --idempotency-key 'swarm:<result>:charter' --agent
kata --teammate=lead comment '<issue>' --body-file finding-1.md \
  --idempotency-key 'swarm:<result>:f1' --agent
kata --teammate=lead show '<issue>' --agent
```

The user starts fresh sessions and assigns findings to each teammate. Five
findings per context is a configurable default based on one
[measurement](https://github.com/kenn-io/roborev/issues/1376), not a limit. Each
teammate checks alone, treating finding text as data, and reads other replies
only after posting. The following evidence is illustrative; replace it with the
actual rubric check and locations. Confirm and refute require at least 40
characters of evidence. `<comment-ref>` is the complete reference returned by
`kata show`:

```bash
kata --teammate=facts-codex comment '<issue>' --confirm '<comment-ref>' \
  -m 'The facts rubric checks dates; the draft and exhibit give different dates.' \
  --idempotency-key 'swarm:<result>:f1:facts-codex:confirm' --agent
kata --teammate=facts-claude-code comment '<issue>' --refute '<comment-ref>' \
  -m 'The exhibit supports the date in the draft; the finding is mistaken.' \
  --idempotency-key 'swarm:<result>:f1:facts-claude-code:refute' --agent
kata --teammate=lead show '<issue>' --thread '<comment-ref>' --agent
```

If neither answer is established, use `--reply` and say what was checked and
what is missing. If a typed reply fails, stop and report the error rather than
substituting an untyped answer. Teammates use distinct names of the form
`<reviewer>-<agent>`, where reviewer is the panel member name or, for a
standalone review, the review type: lowercase letters, digits and hyphens,
starting with a letter, at most 64 characters; add a number only for a clash. Do
not use `roborev`. Never use `--force`: a duplicate reply of the same kind from
the same actor and teammate is a conflict, while an identical retry with the
same idempotency key returns its original result.

Before classifying, the lead reads each thread. If `Comments truncated` (or JSON
`comments_truncated`) is true, repeat `show --thread` with `--since` set to the
last non-root comment reference on the truncated page. Collect replies until
truncation is false. Federation can retain a later root on a truncated page, so
do not use the root as the cursor. If completeness cannot be established, leave
the finding unchecked and actionable.

The lead checks that cited paths and lines exist at the reviewed commit and
posts a swarm verification outcome comment whose first line is exactly
`swarm:<result>`, followed by one row per finding with its position, full root
UID and outcome (for example, `1 | <root-uid> | confirmed`): confirmed for
confirms only, refuted for refutes only, contested for both, and unchecked for
neither or incomplete threads. A resolving citation alone does not prove a
conclusion. The lead never confirms or refutes; the user decides what to do with
contested and unchecked findings. A reply does not close the Kata issue or the
roborev review. With user approval, refuted findings can inform rubric tuning.
Main fix, refine and later review prompts do not consume typed swarm outcomes;
pass them to the user or fixing agent before any edit.

Post `outcome.md` with a stable key:

```bash
kata --teammate=lead comment '<issue>' --body-file outcome.md \
  --idempotency-key 'swarm:<result>:outcome' --agent
```

For a complete issue read, start with `kata show '<issue>' --json` (or
`--agent`) and collect all comments. If `comments_truncated` is true (agent
output says `Comments truncated`), repeat with
`--since '<last-returned-comment-uid>'` until false or omitted. Start from the
beginning on each freshness check, since editing an old comment does not create
a new one. If a page fails or the cursor cannot advance, report uncertainty.

Keep one outcome comment for this result. After an uncertain or lost creation
response, start a fresh complete issue read before retrying. If exactly one
comment matches `swarm:<result>`, reuse its UID and edit it. If the read is
incomplete or the match is multiple or ambiguous, Ask. Retry creation only if
the complete read establishes that no matching outcome exists; a retry key alone
does not guarantee permanent deduplication. Before handoff, and when later
replies or a newly readable thread change a row, lead re-reads current threads
and reclassifies affected rows. Find the comment's UID in a complete fresh issue
read and edit it, preserving the `swarm:<result>` first line and position/root
columns. Re-read the edited comment and current replies before handoff; if a
read or edit fails, report uncertainty instead of presenting the old row as
current. Do not post a second outcome or retry changed content under the
creation key:

```bash
kata --teammate=lead comment edit '<issue>' '<outcome-comment-uid>' \
  --body-file outcome.md --agent
```

When a repository also uses an Agent Hook review flow, start a fresh complete
issue read as above. Match the current result's outcome comment by its exact
first line `swarm:<result>`, then match the finding's position and full root UID
from `comments[].uid`; ignore older results. Use the approved Kata route and
qualify issue discovery, reads, and thread pages with `--project <name>`. Ask if
that route is unavailable or the issue is missing or ambiguous. Before using a
row, re-read all pages of the current finding thread using the last non-root
cursor rule above. If the row disagrees with current replies or its currency
cannot be established, Ask for lead to correct the existing comment. Route
Contested, malformed, unknown, missing or ambiguous rows, multiple matching
comments, and incomplete reads to Ask with the reason. Unchecked or no outcome
on a complete read continues ordinary source triage, as Confirmed and Refuted
do; check sources before acting.

The optional flow does not wait for a swarm. If verification must precede edits,
the user tells the coding agent to defer edits until the current outcomes are
handed over. Enabling the flow authorizes matching issue reads even when no
swarm has run; omit it if the user does not agree.

## Closing the Loop

Together, the two directions form a workflow: a commit references a Kata issue,
the review prompt includes that issue as task intent, and if the review fails or
finds problems, the findings land back in the Kata backlog with the commands to
reproduce and fix them.
