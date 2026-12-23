---
title: Event Streaming & Daemon API
description: Stream review events and integrate with the daemon REST API
---

## Daemon API

When a daemon auth key source is configured, all API and streaming requests
require `Authorization: Bearer <key>`. CLI and TUI clients add it automatically.
See [Daemon authentication](../configuration.md#daemon-authentication) for setup
and key rotation.

The daemon exposes a REST API on the configured `server_addr`. With the default
value of `127.0.0.1:7373`, the API is reachable at `http://127.0.0.1:7373`. An
OpenAPI 3.1.0 spec is available at `/openapi.json` for client generation and
integration tooling. roborev also ships a generated public Go client for
integrations that want a stable typed wrapper.

```bash
# Fetch the OpenAPI spec (TCP, default address)
curl http://127.0.0.1:7373/openapi.json

# With Unix domain socket (path depends on your configuration; see Configuration > Unix Domain Socket)
curl --unix-socket "$XDG_RUNTIME_DIR/roborev/daemon.sock" http://localhost/openapi.json
```

### Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/jobs` | GET | List review jobs, newest first by default. `sort` and `direction` choose the order; pass a page's `next_cursor` as `cursor` to get the next page |
| `/api/review` | GET | Get review by job ID or SHA |
| `/api/comments` | GET | List comments for a job or commit |
| `/api/repos` | GET | List repos with job counts (pass `review_counts=true` for completed review counts) |
| `/api/branches` | GET | List branches with job counts |
| `/api/status` | GET | Get daemon status |
| `/api/health` | GET | Get daemon health checks |
| `/api/activity` | GET | List recent daemon activity |
| `/api/summary` | GET | Get review summary statistics |
| `/api/cost` | GET | Get approximate aggregate review cost |
| `/api/queue/pause` | POST | Pause queue processing |
| `/api/queue/unpause` | POST | Resume queue processing |
| `/api/job/cancel` | POST | Cancel a queued or running job |
| `/api/job/rerun` | POST | Re-enqueue a completed or failed job |
| `/api/review/close` | POST | Close or reopen a review |
| `/api/comment` | POST | Add a comment to a job or commit |

These endpoints have typed request/response schemas in the OpenAPI spec. The
daemon also exposes endpoints used by the CLI, TUI, and subsystems for
enqueueing jobs, streaming job output, reading logs and patches, sync
operations, and token backfill. Most JSON endpoints are represented in the
generated client; endpoints that stream or return raw bytes are exposed through
raw helper methods.

`POST /api/enqueue` accepts an agent, provider, model, and reasoning level.
Codex provider IDs select trusted daemon profiles. A non-OpenAI Codex provider
requires an explicit model. `POST /api/job/rerun` accepts optional `agent`,
`provider`, `model`, and `reasoning` overrides for a single job. When changing
providers, include a model for the selected provider. Panel reruns reject these
execution overrides. A `request_id` identifies one rerun request: repeating it
for the same job returns the first result without applying later overrides.

### Agent health

`/api/health` reports the `agents` component as unhealthy when the daemon cannot
run the agents that the global config selects for post-commit and manual
reviews. Enqueue would reject those reviews. While this component is unhealthy,
the daemon reports both `healthy` and `ready` as false. The message names the
missing agents and includes the daemon's `PATH`. A repo config can select other
agents; `roborev doctor` checks those for the current repo.

The check covers each way a review can run:

- Post-commit and manual reviews are checked separately, each with its panel or
    its single agent, at the default review reasoning level.
- When a review experiment is enabled, its experimental arm is checked too,
    unless its ratio is 0 and no review can be assigned to it. The base config
    is always checked, because reviews with no branch and prompt-based tasks are
    not enrolled in the experiment.
- A panel needs its synthesis agent only when it has more than one voting
    member. A single voting member's result is passed through.

Checking can run an agent executable to identify it, which can be slow, so a
health request never runs the check itself. The daemon starts the first check
when it starts, and until that check finishes the component reports that the
check is still running. After that, each request returns the last result and
starts one background refresh. After you install or remove an agent, the next
request after the refresh shows the new state.

`/api/status` returns live queue counts. When both manual and automatic reviews
can run, status polls reuse that result for two minutes. The next poll starts a
background check. A global config reload or a change in an agent’s sign-in state
makes the next poll check again. Registering a repository or changing its review
state in the web UI triggers a check directly. If an agent is missing, each poll
can start a new check so the daemon can detect a new installation. The browser
defers automatic status polls while the tab is hidden.

### Worker health

`/api/health` reports stalled jobs through the `workers` component. A running
job with no active worker becomes unhealthy after 30 minutes, though the
recovery sweep usually fails it first. A job a live worker still holds becomes
unhealthy after 30 minutes if its assigned execution deadline has passed. Longer
reviews remain healthy while their worker still has time remaining. The deadline
includes repository, global, and panel-member timeout settings resolved when the
attempt starts; configuration reloads do not change it during that attempt.

The daemon sweeps every 60 seconds. It fails a locally claimed running job if no
worker holds it and no update requeue is pending, with the error "daemon did not
save the job's outcome". The failure event, hooks, and CI notifications match
any other failed job. Local reviews stay failed until manually rerun. A CI panel
that failed this way is handled like any other failed panel.

### CI health

When CI polling is enabled, `/api/health` includes a `ci` component. The
component and overall `healthy` field become false when polling stops,
repository discovery fails, or a repository cannot list its pull requests or
queue a review, including a deferred retry. Failures to list, check, claim, or
remove retries, cancel superseded reviews, clean up closed pull requests, or
re-arm stuck attempts also make CI unhealthy. Failed cleanup remains eligible
for another poll, including when only part of a panel was canceled. An HTTP 200
response alone does not indicate healthy polling.

The `ready` field reports whether the daemon can process work. It requires
healthy database and workers, configured sync health, and a completed initial CI
poll without discovery or repository polling errors. Outstanding review failures
keep `healthy` false while their retries run, but do not prevent `ready` from
becoming true. Deployment checks may use `ready`; availability monitoring must
use `healthy`.

A missing cost usage source makes `healthy` false, but does not block `ready` or
suppress CI recovery information. Reviews can run without cost accounting.

Polling continues for other pull requests and repositories after a failure. Each
repository stays unhealthy until its next successful poll or until a successful
discovery removes it from the configured set. Discovery failures remain
unhealthy even when polling can use cached or partial repository lists.
Successful discovery clears the discovery failure.

A failed review stays unhealthy during backoff and while its retry is queued or
running. Health reads current durable failures, including after a restart and
between polls. Recovery requires a posted review with usable output; exhausting
retries or abandoning delivery does not restore health. Ordinary queued reviews
with no previous failure are healthy. An enqueue error alone can clear once
polling confirms an active panel. A first attempt that finishes without usable
output also makes CI unhealthy, including when every reviewer times out.

While every retained CI failure is a transient review failure with a scheduled
retry, active dispatch, live panel, or output awaiting automatic publication,
the `ci` component can include `recovery: {observed_at, deadline}`. Both
timestamps use RFC 3339. The deadline is the earliest affected review's existing
72-hour retry deadline; retries and health requests do not extend it. A due
retry remains scheduled while it waits for the next poll. Missing, exhausted, or
terminal work, genuine failures, operational polling errors, and unhealthy
daemon components receive no recovery evidence. The daemon reads retry and panel
state in one snapshot on each health request, so delivery restores health
immediately and evidence expires even if no further retry completes. Monitoring
may use current recovery evidence to defer a new incident. It must retain the
failed health result and require actual recovery before resolving an existing
incident.

Each error belongs to that commit. A successful review of another commit does
not clear an older retry's error until the obsolete attempt is removed.
Closed-PR cleanup and removal of obsolete retries clear their errors only after
they succeed. An intentionally empty review matrix removes a claimed retry
instead of re-arming disabled work. Adding a configured skip label removes a
deferred retry and its health error on the next poll, without waiting for
backoff to expire.

Terminal failures do not expire. After an agent or provider repair, restarting
the daemon gives exhausted agent failures a fresh retry budget. Normal polls do
not reset that budget. Polling checks that the PR remains open, eligible, and at
the same commit before retrying. Empty reviews, timeouts, and permanent delivery
failures remain terminal. An explicit rerun of a CI panel retains its GitHub
delivery target, including after the PR closes and reopens, and checks the PR
commit before posting. A historical CI run whose delivery target is missing
cannot be rerun. Recovery leaves previous runs available for inspection, and
health stays unhealthy until a usable review is posted.

The latest requested run determines review status and health. When a commit has
a delivered review, reruns and their automatic retries leave its GitHub status
in place instead of setting pending. A completed rerun replaces that status;
exhausted retries set error. Canceling a rerun or its automatic retry preserves
the delivered review and does not cause the normal poll to review that commit
again.

If GitHub rejects a final status after accepting the review comment, polling
retries the status without posting the comment again, including after a daemon
restart. Retry follows normal repository discovery and configuration; removing a
repository from polling stops its status retries. A newer run or a successful
skip supersedes an undelivered final status from the previous run.

An unresolved PR also clears from health when it closes, advances to a new
commit, or gets a skip label. To acknowledge a failure after retries stop, add a
configured skip label. This waives review while the label remains. Skipping
publishes the skipped check and sets the commit status to success with a "Review
skipped" description before clearing the failure; a publishing error leaves the
failure for the next poll. Later polls leave an identical skip status unchanged.

Cleanup also retires the failed panel, allowing a fresh review if the PR reopens
or the skip label is removed at the same commit. Active and successfully posted
reviews are left unchanged.

Cleanup also removes stored review state for numbers GitHub confirms are
ordinary issues. This verification requires access to GitHub's issue endpoint. A
pull-request lookup returning 404 is insufficient: failed verification retains
the records and keeps CI unhealthy.

CI failures also appear in `recent_errors` with a repository or discovery
summary. Detailed errors remain in the daemon log. Recovery preserves the error
history; use the component and overall `healthy` fields for current health.
These checks report observed failures and stopped polling, without imposing a
poll-duration limit.

CI fetches prune obsolete remote-tracking refs before updating them. This lets
polling recover when a remote branch changes between names such as `feature` and
`feature/update` without a conflicting stale ref blocking new reviews. Each CI
`git fetch` times out after 5 minutes so one stalled repository cannot halt
polling of other repositories; `roborev doctor` reports
`polling failed for <repo>` until a later pass succeeds.

## Public Go Client

External Go integrations can import the public daemon client:

```go
import roborevclient "go.kenn.io/roborev/pkg/client"

func main() {
    c, err := roborevclient.New("http://127.0.0.1:7373")
    if err != nil {
        panic(err)
    }
    _ = c
}
```

The client embeds typed methods generated from `pkg/client/openapi.yaml`. For
streaming or raw-byte endpoints, use the hand-written helpers:

| Helper | Endpoint |
|--------|----------|
| `GetJobLogRaw` | `/api/job/log` |
| `GetJobOutputRaw` | `/api/job/output` |
| `GetJobPatchRaw` | `/api/job/patch` |
| `StreamEventsRaw` | `/api/stream/events` |
| `SyncNowRaw` | `/api/sync/now` |

The generated package is intended for integrations that run against the same
installed roborev version as the daemon. The CLI and TUI still evolve in
lockstep with the daemon, so pin roborev versions when building long-lived
external tools.

## Event Stream

Stream review events in real-time for integrations, notifications, or custom
tooling:

```bash
roborev job stream              # Stream all events
roborev job stream --repo .     # Stream events for current repo only
```

## Event Format

Events are emitted as newline-delimited JSON (JSONL):

```json
{"type":"review.started","ts":"2025-01-11T10:00:00Z","job_id":42,"repo":"/path/to/repo","repo_name":"myrepo","sha":"abc123","agent":"codex"}
{"type":"review.completed","ts":"2025-01-11T10:01:30Z","job_id":42,"repo":"/path/to/repo","repo_name":"myrepo","sha":"abc123","branch":"main","agent":"codex","verdict":"P"}
```

## Event Types

| Type | Description |
|------|-------------|
| `review.started` | Review job started processing |
| `review.completed` | Review finished successfully |
| `review.updated` | A finished review's token usage or cost was recorded. Stream only; hooks don't run. |
| `review.failed` | Review failed (includes `error` field) |
| `review.canceled` | Review was canceled |
| `review.closed` | Review was marked closed |
| `review.reopened` | Review was reopened |
| `review.commented` | A comment was added to a job or commit |

Pending `review.updated` events may merge and arrive out of order with lifecycle
events; a remote update may have `job_id: 0` and empty repository fields.

## Event Fields

Common fields:

- `type`: Event type
- `ts`: ISO 8601 timestamp
- `job_id`: Unique job identifier
- `job_uuid`: Stable job UUID when available
- `repo`: Repository path
- `repo_name`: Repository display name
- `sha`: Commit SHA (or `dirty` for uncommitted changes)
- `branch`: Branch used for event and hook matching, when known. For CI
    pull-request reviews this is the PR base branch
- `source`: Why roborev started the review, such as `ci` or `ci_branch`. Omitted
    for reviews you start yourself. See
    [Source Filtering](/docs/guides/hooks/#source-filtering)
- `panel_role`: `member` or `synthesis` for a review panel job
- `agent`: Agent that processed the review, when available
- `review_type`: Review type name (e.g., `security` or a custom review type),
    when set
- `rubric_sha256`: Full SHA-256 digest of the rendered rubric for custom review
    types; omitted for built-in types, supplied prompts, and synthesis
- `worktree_path`: Worktree path used by the job, when different from the main
    repo path

Additional fields:

- `verdict`: Pass/Fail verdict (on `review.completed`)
- `error`: Error message (on `review.failed`)

## Filtering with jq

Use `jq` to filter events:

```bash
# Only completed reviews
roborev job stream | jq -c 'select(.type == "review.completed")'

# Only failures
roborev job stream | jq -c 'select(.type == "review.failed")'

# Specific repo
roborev job stream | jq -c 'select(.repo_name == "myproject")'

# Failed verdicts
roborev job stream | jq -c 'select(.verdict == "F")'
```

## Integration Examples

### Desktop Notifications (macOS)

```bash
roborev job stream | while read -r event; do
  type=$(echo "$event" | jq -r '.type')
  repo=$(echo "$event" | jq -r '.repo_name')
  if [ "$type" = "review.completed" ]; then
    verdict=$(echo "$event" | jq -r '.verdict')
    if [ "$verdict" = "F" ]; then
      osascript -e "display notification \"Review failed\" with title \"$repo\""
    fi
  fi
done
```

### Webhook

```bash
roborev job stream | while read -r event; do
  curl -X POST -H "Content-Type: application/json" \
    -d "$event" https://your-webhook.example.com/reviews
done
```

## See Also

- [TUI](/docs/integrations/tui/) - Interactive terminal interface
- [Commands Reference](/docs/commands/) - Full command list
