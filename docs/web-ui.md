---
title: Browser UI
description: Browse reviews and analyze project review health in the native Roborev web application
---

Browse reviews, follow the live queue, and compare review performance in your
browser. Roborev release packages include the web UI, served by the same daemon
that runs your reviews.

<figure class="hero-shot" data-lightbox>
  <img src="/docs/assets/generated/web-ui.png" alt="Roborev browser application showing the review queue and an open review" loading="eager">
</figure>

## Open the Application

For normal local use, install a Roborev release and run:

```bash
roborev ui
```

The command starts the daemon when needed and opens its browser application. No
web configuration is required: the browser listener is enabled on loopback and
uses an available port by default.

Open a particular review with its local job ID:

```bash
roborev ui 42
```

This opens `/reviews/42`, or the same route below `web.base_path` when a path
prefix is configured. Job IDs belong to one daemon's SQLite database, so a
numeric review URL is not portable between machines.

The application has three workspaces:

- **Reviews** provides the live queue, filters, logs, prompts, rendered review
    output, comments, and review actions.
- **Analytics** summarizes cost, latency, failures, outcomes, and agent attempts
    from the daemon's SQLite history.
- **Settings** chooses agents and review instructions for every repository, and
    adds, pauses, or removes the repositories roborev reviews.

Browser tabs name the current workspace. An open review shows its commit subject
and job ID, or `Review (#ID) · Roborev` when the subject is unavailable.

The theme button in the application header switches between light, dark, and the
operating system's setting. The browser remembers the choice. Dark mode uses
shared colors, and an embedding host can supply its own theme.

Use the book icon in the application header to read recent Roborev release
notes. Select a version from the list to view its rendered Markdown without
leaving the application. The daemon shares the same SQLite-backed release-note
cache with the terminal UI and refreshes it from GitHub after one hour. If
GitHub is temporarily unavailable, the viewer labels and displays the saved
copy.

The Go module source archive does not contain the generated application assets.
An installation made with `go install` still provides the CLI and terminal UI,
but the native browser application requires a release package or a source build
made with `make build`.

## Reviews Workspace

When no manual review agent can run, the status reads **No review agent**. Until
the first review exists, the Reviews page shows **Set up automatic reviews**
while either step is missing: an automatic review agent, or an unpaused
repository with an active post-commit hook. Local users can add a repository by
its full path or install a missing post-commit hook there; anyone can copy
`roborev init` or a setup prompt for their coding agent. When an agent is ready
but every repository is paused, the page shows **Reviews paused** so local users
can resume one directly. Once both steps are done, local users can select
**Review latest commit** beside each watched repository when a manual review
agent is available.

When adding a repository, installing a hook, resuming a repository, or starting
a review fails, the error stays beside it. Errors that can clear on their own,
such as a daemon error, an expired session, a timeout, or a dropped connection,
offer **Retry**, as does a hook that needs repair once you fix it. Other errors
stay until you change what they name. If the connection drops before the daemon
answers **Review latest commit**, the page says it could not confirm the review
started, and **Retry** does not queue the same review twice. A review error
stays above the queue after the first review fills it, with **Retry** where it
can help and **Dismiss** to clear it.

The Reviews workspace follows the daemon's queue in real time. Use the
repository and branch picker, **Filter** menu (status), search box, and
closed-review toggle to narrow the list. When your filters or search leave the
list empty, select **Clear filters** to reset them; **Hide closed** stays as you
set it. A bar along the bottom shows the daemon connection and job counts.
Inside a host app's tab, the roborev logo is left out and the repository picker
takes its place. Hiding closed reviews also hides failed and canceled jobs,
because they have no review to resolve; select **Failed** or **Canceled** in the
**Filter** menu to list them anyway. The Closed column shows `yes` for a closed
review, `no` for an open review, and `--` when no closed state is available.
Panel member rows show `--` because the synthesis row owns the panel's closed
state.

Open **All Repos** and start typing to filter repositories by name or path.

If loading branches or a review fails, use **Retry** in the affected view. If
the page cannot reach the daemon at all, or the list of reviews fails to load,
it shows the error code with **Try again** and **Copy details**. Rows already on
screen stay.

Search matches jobs whose ref, or the end of a range ref, starts with the text
you type, and jobs whose branch contains it. A number such as `123`, `#123`, or
`PR 123` also matches CI reviews of that pull request. Search previews results
as you type. Press Enter to submit the current text immediately, without waiting
for the preview delay.

The **Reviews** page opens in **Table**. Choose **Grid** to group loaded jobs by
repository. Repositories appear in the order you first encounter them in the
table. Each row keeps the table’s sort order and filters. The badge beside a job
ID shows its execution status. Hover over an ID or focus it to preview the
commit subject, ref, date or age and review verdict. A completed job can have a
**Fail** verdict.

Press `j` or `k` to move through the grid. Click, tap or press **Enter** on a
job to open its detail drawer. **Escape** closes the drawer and returns focus to
that job if it is still in the grid. As pages load or new jobs arrive, the grid
keeps the visible focused job, or the first visible job when scrolled, in place
when the scroll range allows. If a refresh fails, **Last known status** marks
the previous results until the next successful refresh. Choose **Try again** to
refresh them. If older jobs fill rows above you and leave the end in view,
choose **Load more jobs** to continue.

Both layouts load the most recent jobs first. Scroll to the end of the list to
load the next page. Loading continues until the list fills its scroll area or no
more jobs remain. Paging stops at 10,000 jobs. The grid can keep up to three
additional jobs that still match the filters after a refresh. These are the
focused job, the job that opened the drawer and the first visible job. A note at
the end marks the paging limit. Use filters to reach the rest. If a page fails
to load, the list shows an error with a **Retry** button. After that, or after a
failed list load, scrolling loads nothing more until a retry succeeds.

Select a column header to sort by that column; select it again to reverse the
order. Numeric and time columns sort largest or newest first. The daemon sorts
every job that matches the filters. Changing the sort scrolls to the top and
reloads the table; the rows dim until the new order arrives. Each page you
scroll to continues in the same order. If the reload fails, the table keeps the
previous rows and shows an error under the headers with a **Retry** button.

Each row fits on one line: the commit column shows the repository, branch, short
ref, and commit subject, and the Agent column shows the model beside the agent.
The Findings column counts a completed review's findings like the TUI does:
critical and high, then medium, then low, as in `2/1/0`. It shows `--` when the
review has no counts, such as a job that has not finished. Sorting by findings
ranks critical and high findings first, then medium, then low, and puts jobs
without counts last. Panel reviews appear as a synthesis row that can be
expanded to show its individual reviewers.

The detail drawer shows the job's recorded reasoning level beside the agent and
model. In an owner-local browser session, the Prompt tab shows the recorded
agent command above the prompt; click it to copy. Remote token and proxy
sessions omit command lines because agent arguments can contain credentials.

With **Follow** enabled in the **Log** tab, the view stays at the bottom as new
lines arrive. Scroll up to read earlier output without losing your place. Scroll
back to the bottom or select **Follow** to catch up.

The Type column identifies standard reviews as `default` and shows the
configured name for specialized or custom reviews. The detail drawer repeats
that value in its header. Panel synthesis rows show `panel`, while expanded
panel members show their configured review types. Jobs other than single-commit
reviews and panel syntheses name their job type first, such as
`range · security` or `compact · default`.

Select a row to open its detail drawer without leaving the queue. The drawer
provides:

- rendered review output and existing comments;
- the persisted agent log and the exact stored prompt;
- close or reopen, rerun, and eligible cancellation actions; and
- review-output copying and a comment form.

Mermaid diagrams in review output support pan and zoom. Resizing the review pane
preserves the current view of the diagram.

Hover over the review output to reveal the copy icon in its top-right corner. It
copies the original Markdown, including headings, lists, links, and code blocks.
The icon floats over the content without reserving space. It also appears on
keyboard focus and stays visible on touch devices. Release notes provide the
same action labeled "Copy release notes as Markdown".

When a review agent fails before producing output, the **Review** tab shows the
recorded failure reason so the problem can be diagnosed without leaving the
browser application.

Available actions depend on both the job and the browser session. For example, a
running review can be canceled but has no completed output to close, while
remote sessions have the narrower mutation policy described under
[Browser Sessions](#browser-sessions).

The most common keyboard controls are:

| Key | Action |
|-----|--------|
| `j` / `k` | Move down or up through the queue |
| `Enter` | Open the selected review |
| `Left` / `Right` | Collapse or expand a review panel |
| `/` | Focus search |
| `a` | Close or reopen the open review |
| `c` | Focus its comment field |
| `l` / `p` | Show its log or prompt |
| `y` | Copy its review output |
| `Esc` | Close the detail drawer |
| `?` | Show all keyboard shortcuts, with a search box |

Review deep links and Analytics filters are stored in the URL. They can be
bookmarked on one daemon, but numeric job IDs and local data are not portable to
a different daemon.

## Analytics

Open **Analytics** in the application shell, or navigate directly to
`/analytics` (below `web.base_path` when configured). Filters are encoded in the
URL, so a time range and project, source, agent, model, bucket, or breakdown
selection can be bookmarked and shared with another user of the same daemon.

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/web-analytics.png" alt="Roborev Analytics workspace showing review volume, failure rate, latency, and estimated cost" loading="lazy">
</figure>

Use **Break down by** to compare review volume, cost, failure rate, and latency
by agent, model, project, or source. Volume and cost become stacked bars, and
failure rate and latency show one line per value. The first eight values have
their own colors; past eight, the smaller values are combined as **Other**. The
latency chart omits **Other** because percentiles cannot be combined. Select a
legend entry to hide or show that value, or hover over it to highlight its
series.

The table below the charts lists every value with its reviews, failure rate,
median latency, agent runs, estimated cost, and pricing coverage. Select a
column header to sort it. Without a breakdown, the table lists projects.

Each logical review and agent attempt counts under its own agent, model,
project, or source. Charts leave a gap for a period with no rated or finished
reviews instead of plotting zero. The final period is drawn faded or dashed
while it is still in progress. Use the percentile control on the latency chart
to switch between p50, p90, and p99. The p50 value is the median review time;
p90 and p99 show the time within which 90% and 99% of reviews finish, helping
you see how long slower reviews take.

Project analytics use the display names shown elsewhere in Roborev. Repositories
with the same display name are intentionally grouped together.

The page separates two populations:

- A **logical review** is a standalone review, range review, dirty review,
    compact review, or panel synthesis parent. Panel member jobs are not counted
    as additional logical reviews.
- An **agent attempt** is a terminal job that actually invoked an agent. Cost
    and attempt latency use this population.

The headline values have these meanings:

- **Failure rate** is failing review verdicts divided by all rated reviews:
    `F / (P + F)`. Both open and addressed failures remain failures. Reviews
    without a parsed verdict do not enter the denominator.
- **Run errors** are logical reviews whose daemon jobs failed to complete. They
    are operational errors, not failing review verdicts, and are reported
    separately with canceled and skipped reviews.
- **Review latency** runs from enqueue to finish. A panel synthesis parent's
    latency therefore includes the complete panel run. Percentiles use linear
    interpolation.
- **Estimated cost** includes eligible attempts that have a readable cost in
    their token-usage data. It counts attempts by `finished_at` within the
    selected half-open time range and is not an external billing total.
- **Agent runs with known cost** is priced eligible attempts divided by all
    eligible attempts. When coverage is incomplete, estimated cost is a lower
    bound. Retries clear the prior job's token-usage data, so historical retried
    work can also be undercounted.
- **Outcomes** partition verdicts into pass, fail-open, and fail-addressed. The
    failure-rate card shows them as a bar. Addressed means the review's mutable
    `closed` state is true. Historical outcome mixes can therefore change when a
    user closes or reopens a review.

Agent and model filters apply to attempt metrics. Logical-review metrics retain
their review-based population rather than silently changing meaning.

Analytics refresh when the page opens, when its filters change, when the browser
regains focus, or when **Refresh** is selected. The browser retries brief
connection failures when loading jobs, reviews, branches, or analytics. If a
refresh for the current filters fails, the page labels the existing snapshot as
stale and offers a retry. It never displays results from old filters under a new
filter selection.

## Settings

Select the gear in the application header, or navigate directly to `/settings`
(below `web.base_path` when configured). The page edits the global configuration
file (`~/.roborev/config.toml`, or the file passed to
`roborev daemon run --config`):

- **Agents** picks the agent, model, and reasoning level for reviews, fixes, and
    analysis, and one backup agent used when the main agent fails or runs out of
    quota. The **Default model** menu uses Codex's catalog when the installed
    Codex client provides it. Other suggestions come from global workflow
    settings and completed jobs for the selected agent. You can also type a
    model ID. Suggestions are available when the default model applies to one
    agent across the workflow's settings. Choose **Configured default** or clear
    the field to inherit the default. The backup agent has its own model menu.
    Choose **Agent default** to use that agent's default model. Review and fix
    agents or models set for one reasoning level, and review and fix backup
    agents or models, are listed under **Overrides**, where **Clear** removes
    one.
- **Reviews** sets the review instructions, the files to skip, the lowest
    severity that fails a review, and whether passing reviews close by
    themselves.
- **Limits** sets concurrent reviews, job timeout, daily spend routing, and how
    long prompts and job logs are kept. Retention runs hourly.

A **Discard** and **Save** bar appears once something changes. **Save** writes
the file and the daemon applies it before answering, so the next review uses the
new values. A repository's `.roborev.toml` still wins for the single-value
settings it sets; its skip patterns are added to the global ones. Its review
instructions are also added unless it sets `review_guidelines_supersede_global`.
A value the daemon rejects, such as an unknown reasoning level, leaves the file
unchanged and shows the daemon's message.

Only a session on the daemon's own computer can save. Token and proxy sessions
from another machine see the page read-only, because agent settings can grant
tools to the agents that run reviews.

### Repositories

**Settings > Repositories** shows one row per repository. Filter by name,
origin, or checkout path at the top of the list. Linked worktrees share their
main checkout's row. Checkouts that no longer exist stay out of the list.

**Pause reviews** and **Remove** apply to all checkouts that share the
[registered repository identity](/docs/guides/repository-management/), including
clones discovered later. A fork with its own origin has separate controls.

Paste a checkout path and press **Add repository** to install Git hooks in that
checkout and enable automatic reviews for the repository. Adding a checkout
again reinstalls missing hooks. If setup fails, fix the reported problem and
press **Add repository** again.

- **Pause reviews** skips automatic reviews of new commits. If
    `post_commit_batch_size` or `post_commit_quiet_period` is set, commits
    waiting in a batch when you resume are reviewed with that batch.
    `roborev review` still works. The switch shows the saved choice; it doesn't
    check that the hooks are installed.
- **Remove** hides the repository and stops future automatic reviews of new
    commits, scheduled analysis, and goal reviews. Queued work may still finish.
    Manual reviews and CI polling remain available. Past reviews stay in
    **Reviews**, and your files and commits don't change. Adding the repository
    again brings it back.

If an unpaused checkout has no working post-commit hook, run `roborev init` in
that checkout. The warning lists the affected paths when several checkouts share
an origin.

Pause and Remove are available only in Settings.

The window can't add a checkout whose Git hooks folder is outside its `.git`
folder, such as one set by a hook manager or shared by several checkouts, or one
with a `post-commit`, `post-rewrite`, or `pre-push` hook that isn't a shell
script. Run `roborev init` in those checkouts instead. As with the other
settings, only a session on the daemon's own computer can make these changes.

## Private Network Access

Keep the CLI listener on loopback. Expose only the browser listener through your
reverse proxy. If the proxy runs on the same host, keep the browser listener on
loopback too and use HTTPS. For a separate container, see
[Proxy in Another Container](#proxy-in-another-container).

Choose whether Roborev authenticates each browser with a token or delegates
admission to an external proxy and private-network boundary.

### Token Authentication

Choose a fixed loopback port. Generate a 32-byte base64url token:

```bash
openssl rand -base64 32 | tr '+/' '-_' | tr -d '='
```

Store the generated value in a host-local file owned by the user running the
Roborev daemon, with an optional single trailing newline. On macOS and Linux,
run `chmod 600` on the file; see [Secret Files](configuration.md#secret-files)
for all the rules. Then configure the file in `~/.roborev/config.toml`:

```toml
[web]
enabled = true
listen = "127.0.0.1:7374"
public_origin = "https://reviews.example.com"
base_path = "/reviews"
auth_token_file = "/etc/roborev/web-auth-token"
```

`public_origin` must be the exact origin users open, without a path or trailing
slash, and that origin must serve only Roborev-controlled content. Serve sibling
applications from separate origins. `base_path` is an optional canonical path
prefix: it starts with `/`, has no trailing slash, and must be preserved by the
reverse proxy. It cannot contain a percent escape, backslash, control character,
or surrounding whitespace. The browser session cookie is scoped to that prefix
to reduce incidental transmission, but same-origin scripts can still make
requests below it. The prefix provides routing, not isolation. `auth_token_file`
and `auth_token` are mutually exclusive; the token file must contain exactly one
token. Protect the token file and restart the daemon after changing any `[web]`
setting:

```bash
roborev daemon restart
```

The restart output prints the canonical `Web UI` URL. You can retrieve it again
at any time with `roborev daemon status`; if browser serving is disabled, both
commands report `Web UI: unavailable` explicitly.

### Proxy in Another Container

In Docker Compose, put the proxy and Roborev on a private network. Point the
proxy at `http://roborev:7374` if the service is named `roborev`. Publish only
the proxy port. Mount the [browser token file](#token-authentication) in the
Roborev container and list the exact origins users open in their browsers. When
`public_origin` is unset, list the origin opened by `roborev ui` first. Use one
origin per hostname and a fixed backend port.

```toml
[web]
listen = "0.0.0.0:7374"
allowed_origins = ["http://server.local:7374", "http://192.0.2.10:7374"]
auth_token_file = "/etc/roborev/web-auth-token"
```

Restart the daemon. It advertises the first listed origin unless you also set
`public_origin`, which takes precedence. The proxy must preserve the browser's
`Host`, including any non-default port, and pass through `Origin` when present.
Both must match the same configured origin. Forwarding headers cannot add a
host, and binding an address does not add it to the list.

Use a browser token or a
[daemon auth key](configuration.md#daemon-authentication). Every session on this
listener has [remote permissions](#browser-sessions), even when the connection
comes from loopback. Leave `auth_mode` unset.

**Use trusted networks only.** Plain HTTP exposes the login credential, session
cookie and review data to anyone who can read the traffic. Prefer HTTPS at the
proxy and a dedicated browser token. The proxy-to-daemon hop still uses HTTP.
HTTPS logins receive a `Secure` cookie even if another listed host uses HTTP.
Serve only trusted content at every listed origin.

### Proxy Authentication

When the reverse proxy and private network already restrict access to intended
users, enable proxy mode and omit both token settings:

```toml
[web]
enabled = true
listen = "127.0.0.1:7374"
public_origin = "https://reviews.example.com"
base_path = "/reviews"
auth_mode = "proxy"
```

Proxy mode requires an exact HTTPS `public_origin`. It automatically creates a
remote browser session after validating the public Host, exact Origin,
same-origin browser fetch metadata, and conventional forwarding headers. It does
not grant owner-local capabilities: proxy users retain the existing remote
mutation restrictions and every mutation still requires a tab-scoped CSRF
credential.

Roborev does not verify proxy identity, tailnet identity, or a proxy user
header. The external origin and network path are the admission boundary.
Forwarding headers confirm the expected request shape but are not
authentication. Keep the listener loopback-bound and ensure the public origin is
not reachable outside the intended network.

Proxy mode trusts every application on the configured origin. Scripts at a
sibling path can make same-origin requests below Roborev's `base_path`, so a
base path is not isolation. Use a dedicated origin unless every sibling
application is equally trusted.

### Tailscale Serve

[Tailscale Serve](https://tailscale.com/docs/reference/tailscale-cli/serve) can
provide the private HTTPS reverse proxy. Configure the fixed listener above,
then run:

```bash
tailscale serve --bg http://127.0.0.1:7374
```

For tokenless tailnet access, set `auth_mode = "proxy"`, use the HTTPS origin
printed by `tailscale serve` as `web.public_origin`, and restart Roborev. Open
that origin on another device in the tailnet; no Roborev token prompt appears.
To retain Roborev token authentication, omit `auth_mode` and configure one token
source instead. A path-mounted deployment needs a reverse proxy that preserves
the configured `base_path`.

Do not combine tokenless proxy mode with Tailscale Funnel. Serve keeps access
inside the tailnet; Funnel makes the service public and therefore removes the
network admission boundary.

### Other Reverse Proxies

For the loopback deployments above, an alternative proxy must:

- terminate HTTPS and preserve the public `Host`;
- set conventional forwarding headers;
- pass streaming responses without buffering, especially `/api/stream/events`
    and `/api/job/output?stream=1`; and
- route only the browser listener, never the CLI listener.

Forwarding headers do not authenticate a request. In proxy mode, network and
proxy policy admit the user; Roborev then validates the exact Host, Origin, and
same-origin fetch metadata before creating a browser session.

## Browser Sessions

For loopback-only use without `web.auth_token`, Roborev creates a local browser
session automatically. Owner-local browser bootstrap also supports clients that
omit the `Origin` header, but only for a direct loopback connection with an
exact loopback Host, no forwarding headers, no remote authentication, and no
cross-site fetch metadata. In token mode, every browser, including one on the
daemon host, must enter the token. In proxy mode, browsers admitted through the
configured public origin bootstrap automatically.

In token mode, login exchanges the token for an HTTP-only cookie and credentials
stored in the current tab's `sessionStorage`. The application does not retain
the daemon token. Proxy mode creates the same credentials automatically after
admission checks pass. Opening a deep link in a new tab uses the cookie to
bootstrap fresh tab-scoped credentials.

Browser sessions are held in memory. Restarting or upgrading the daemon signs
out every browser tab. Token users must enter the token again; proxy users
receive a replacement session automatically on their next valid bootstrap.
Sessions are never written to disk. Logging out or reaching the session expiry
also closes any active event or job-output streams.

Remote browser sessions can cancel only standalone, non-agentic, non-CI code
reviews and cannot rerun jobs. Panel and CI cancellations, reruns, and
stored-prompt workflows remain available through the loopback CLI API or an
automatically bootstrapped local browser session. The application hides cancel
and rerun controls when the current browser session or selected job does not
permit them.

Invalid token exchanges trigger a process-wide exponential cooldown of up to one
minute. The daemon checks a valid token before applying that cooldown, so a
valid login remains available and resets the failure count immediately.

Disable the browser listener with:

```bash
roborev config set web.enabled false --global
roborev daemon restart
```

With the listener disabled, `roborev ui` reports that browser access is
unavailable instead of opening a dead URL.
