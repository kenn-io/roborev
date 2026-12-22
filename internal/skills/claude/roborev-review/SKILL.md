---
name: roborev-review
description: Use only when the user explicitly invokes /roborev-review
disable-model-invocation: true
---

# roborev-review

Request a code review for a commit and present the results.

## Usage

```
/roborev-review [commit] [--type security|design] [--panel <name>|none]
```

## Explicit invocation only

Invocation must be explicit: literal personal `/roborev-review`, or structured
Claude Code skill selection.
Requests such as “review this commit” without one of these explicit mechanisms must use native
behavior and must not run roborev.

## Sandbox access

roborev uses a local daemon. If a command fails with `permission denied`, the sandbox may be
blocking access to its loopback port or Unix socket. Retry the same Bash command with
`dangerouslyDisableSandbox: true`. Do not start or restart the daemon because a sandboxed
status probe cannot reach it.

## When NOT to invoke this skill

Do NOT invoke this skill when the user is presenting or pasting existing review
results. Messages that contain review findings, verdicts, or summaries are
outputs — not requests to start a new review.

## IMPORTANT

This skill requires you to **execute bash commands** to validate the commit and launch the review. The task is not complete until the background review finishes and you present the results to the user.

These instructions are guidelines, not a rigid script. Use the conversation
context. Skip steps that are already satisfied. Defer to project-level
CLAUDE.md instructions when they conflict with these steps.

## Instructions

When the user invokes `/roborev-review [commit] [--type security|design] [--panel <name>|none]`:

### 1. Validate inputs

If a commit ref is provided, use the commit-provided command snippet below; it stores and validates the ref before invoking `roborev review`.

If validation fails, inform the user the ref is invalid. Do not proceed.

### 2. Build the command

Construct the review command:

If no commit is specified:

```
roborev review --from-skill --wait [--type <type>] [--panel <name>|none]
```

If a commit is specified:

```
read -r commit <<'ROBOREV_REF'
<commit>
ROBOREV_REF
git rev-parse --verify --end-of-options "$commit^{commit}" || exit 1
roborev review --from-skill "$commit" --wait [--type <type>] [--panel <name>|none]
```

- If `--type` is specified, include it
- If `--panel <name>` is specified, include it (fans out to the named config panel); `--panel none` forces a single-agent review

### 3. Run the review in the background

Launch a background task that runs the command. This lets the user continue working while the review runs.

Use the `Task` tool with `run_in_background: true` and `subagent_type: "Bash"`:

If no commit is specified:

```
roborev review --from-skill --wait [--type <type>] [--panel <name>|none]
```

If a commit is specified:

```
read -r commit <<'ROBOREV_REF'
<commit>
ROBOREV_REF
git rev-parse --verify --end-of-options "$commit^{commit}" || exit 1
roborev review --from-skill "$commit" --wait [--type <type>] [--panel <name>|none]
```

Tell the user that the review has been submitted and they can continue working. You will present the results when the review completes.

### 4. Present the results

When the background task completes, read the output.

#### Follow a job to its result

Keep the `Enqueued job <id>` ID, even if the wait is interrupted (see Panels
for panel reviews). `roborev job wait --from-skill --job <id>` waits for that
existing job and displays its result; `roborev job show --from-skill --job <id>`
shows all findings once it finishes. Use the explicit `--job` to avoid treating
a numeric ID as a Git ref. A skipped job reports its reason, not a review.

If it is queued or running, check `roborev daemon status` and `roborev job list --from-skill`
for queue and worker state. A wait error does not necessarily mean the job
stopped: reconnect and wait on the same ID. If the job failed, inspect the
reason with `roborev job show --from-skill --job <id>` and report it. For a missing provider,
check installation and availability with `roborev agent check --agent <name>`
and correct the provider setup before retrying. Report a canceled job as
canceled, not as a passing review. To cancel a queued or running job, use
`roborev job cancel --from-skill <id>`; terminal jobs cannot be canceled.

To retry the original review after resolving a failure, select the job in
`roborev tui` and press `r`. Select the synthesis row for a panel; its rerun
creates a new panel run. The TUI does not report its new parent ID. Do not
guess from the job list or launch a duplicate if you cannot establish the exact
successor; ask the user to confirm it from the rerun response (its `job_id`)
or stop. A rerun retries the original job and may resolve settings from current
configuration. To review changed code, request a new review with the appropriate
commit or branch
selection and follow its new job ID.

If submission failed before an ID was issued, report the error; check
`roborev daemon status` or initialize the repository with `roborev init` as
appropriate before submitting again.

When a review is available, present it to the user:
- Show the verdict prominently (Pass or Fail)
- If there are findings, list them grouped by severity with file paths and line numbers so the user can navigate directly
- If the review passed, a brief confirmation is sufficient

#### Panels (multi-reviewer reviews)

If you pass `--panel <name>`, or a `default_panel` is configured for explicit
reviews, the review fans out to a panel of reviewers. In that case the
`Enqueued job <id>` is the **synthesis (parent)** job that aggregates them, and
its verdict and findings are the synthesized result across the whole panel.
Present that synthesized verdict/findings, and offer fix on that parent id —
never an individual reviewer. `roborev job show` prints a one-line reviewers summary
(e.g. `3 reviewers: bug P, security F`) for a synthesis job. `--panel none`
forces a single-agent review, and automatic post-commit hook reviews stay
single-agent regardless of `default_panel`.

### 5. Offer next steps

If the review has findings (verdict is Fail), offer to address them:

- "Would you like me to fix these findings? You can run `/roborev-fix <job_id>`"

Extract the job ID from the review output to include in the suggestion. Look for it in the `Enqueued job <id> for ...` line or in the review header. For a panel review this id is the synthesis parent.

If the review passed, confirm the result and do not offer `/roborev-fix`.

## Examples

**Default review of HEAD:**

User: `/roborev-review`

Agent:
1. Launches background task: `roborev review --from-skill --wait`
2. Tells user: "Review submitted for HEAD. I'll present the results when it completes."
3. When complete, presents the verdict and findings grouped by severity
4. If findings exist: "Would you like me to fix these findings? Run `/roborev-fix 1042`"
5. If passed: "Review passed with no findings."

**Security review of a specific commit:**

User: `/roborev-review abc123 --type security`

Agent:
1. Validates `abc123` resolves to a valid commit
2. Launches background task: `roborev review --from-skill abc123 --wait --type security`
3. Tells user: "Security review submitted for abc123. I'll present the results when it completes."
4. When complete, presents the verdict and findings
5. If findings exist: "Would you like me to fix these findings? Run `/roborev-fix 1043`"

## See also

- `/roborev-design-review` — shorthand for `/roborev-review --type design`
- `/roborev-fix` — fix a review's findings in code
- `/roborev-review-branch` — review all commits on the current branch
