---
name: roborev-respond
description: Use only when the user explicitly invokes $roborev-respond
---

# roborev-respond

Record a comment on a roborev code review and close it.

## Usage

```
$roborev-respond <job_id> [message]
```

## Explicit invocation only

Invocation must be explicit: literal personal `$roborev-respond`, plugin
`$roborev:roborev-respond`, or structured Codex skill selection.
Requests such as “respond to this review” without one of these explicit mechanisms must use
native behavior and must not run roborev.

## Sandbox access

roborev uses a local daemon. If a command fails with `permission denied`, the sandbox may be
blocking access to its loopback port or Unix socket. Retry the same command with
`sandbox_permissions: "require_escalated"`. Do not start or restart the daemon because a
sandboxed status probe cannot reach it.

## IMPORTANT

This skill requires you to **execute bash commands** to record the comment and close the review. The task is not complete until you run both commands and see confirmation output.

These instructions are guidelines, not a rigid script. Use the conversation
context. Skip steps that are already satisfied. Defer to project-level
AGENTS.md instructions when they conflict with these steps.

## Instructions

When the user invokes `$roborev-respond <job_id> [message]`:

### 1. Validate input

If no job_id is provided, inform the user that a job ID is required. Suggest `roborev daemon status` or `roborev job list --open` to find job IDs. Discovery surfaces synthesis parents (and non-panel reviews), never individual panel members, so the job ID you comment on and close is the parent.

If a job_id is provided, inspect it before closing:

```bash
roborev job show --from-skill --job <job_id> --json
```

If `job.panel_role` is `"member"`, do **not** comment on or close that job.
Use its synthesis parent from `panel.synthesis_job_id` in the same output; if
that field is missing, ask the user for the synthesis parent ID. Only continue
once the resolved job ID is a synthesis parent or a non-panel review.

### 2. Record the comment and close the review

**If a message is provided**, immediately execute:
```bash
IFS= read -r -d '' comment <<'ROBOREV_COMMENT' || true
<message>
ROBOREV_COMMENT
roborev job comment --from-skill --job <resolved_job_id> -m "$comment" && roborev job close --from-skill <resolved_job_id>
```

Always pass the message via the heredoc as shown above, without escaping it. Never interpolate it into a quoted shell string, where backticks and `$` still run as code. Do not put the heredoc inside `$(...)`: the bash 3.2 that macOS ships misparses quotes, backticks, and parentheses there.

**If no message is provided**, ask the user what they'd like to say, then execute the commands with their comment.

### 3. Verify success

Both commands will output confirmation. If either fails, report the error to the user. Common causes:
- The daemon is not running
- The job ID does not exist
- The repo is not initialized (suggest `roborev init`)
- The review is already closed (not an error, but worth noting to the user)

The comment is recorded in roborev's database and the review is closed. View results with `roborev job show`.

## Examples

**With message provided:**

User: `$roborev-respond 1019 Fixed all issues`

Agent action:
```bash
IFS= read -r -d '' comment <<'ROBOREV_COMMENT' || true
Fixed all issues
ROBOREV_COMMENT
roborev job comment --from-skill --job 1019 -m "$comment" && roborev job close --from-skill 1019
```
Then confirm: "Comment recorded and review #1019 closed."

---

**Without message:**

User: `$roborev-respond 1019`

Agent: "What would you like to say about review #1019?"

User: "The null check was a false positive"

Agent action:
```bash
IFS= read -r -d '' comment <<'ROBOREV_COMMENT' || true
The null check was a false positive
ROBOREV_COMMENT
roborev job comment --from-skill --job 1019 -m "$comment" && roborev job close --from-skill 1019
```
Then confirm: "Comment recorded and review #1019 closed."

## See also

- `$roborev-fix` — fix a review's findings in code, then comment and close it
