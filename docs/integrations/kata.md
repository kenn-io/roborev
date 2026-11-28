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

`/roborev-setup-review` can set up an optional swarm: teammates the user starts
in separate sessions check each finding in a review's Kata issue and confirm or
refute it with a typed reply, so the issue shows who answered and why. A lead
records one outcome per finding: `confirmed`, `refuted`, `contested` or
`unchecked`.

It needs a Kata binding, a `kata` whose help lists the brief's options (typed
replies, lexical search continuation and thread pages), and a `type = "kata"`
hook that files the review's issue, as described in
[Filing Findings as Kata Issues](#filing-findings-as-kata-issues). The skill
proposes a committed brief, such as `review-rubrics/swarm.md`, that holds the
roles, rules and every command; the brief is the reference for a run.

Limits:

- `roborev fix`, `roborev refine` and later reviews do not read swarm outcomes,
    and a reply never closes the Kata issue or the review.
- Teammate names are self-declared attribution, not verified identity.
- Findings and replies go to each teammate's provider, the Kata server and any
    hub it federates to.

## Closing the Loop

Together, the two directions form a workflow: a commit references a Kata issue,
the review prompt includes that issue as task intent, and if the review fails or
finds problems, the findings land back in the Kata backlog with the commands to
reproduce and fix them.
