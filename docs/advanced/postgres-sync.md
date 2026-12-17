---
title: PostgreSQL Sync
description: Sync reviews across multiple machines using PostgreSQL
last_edited: 2026-12-16
---

Sync reviews across multiple machines using PostgreSQL as a central store while
keeping SQLite as the local primary database. To publish different repositories
to separate databases, use [named targets](#named-targets).

Native [request signing](request-signing.md) protects restricted HTTP history
reads. It does not transport this PostgreSQL protocol or replicate another
machine's local history over HTTP.

Before upgrading from a version older than 0.72.0, follow the
[upgrade steps](/docs/installation/#upgrading-to-0720) for all machines sharing
the mirror. See
[stored prompts and retention](/docs/configuration/#stored-prompts-and-retention)
for how the schema change preserves prompts and associates each review with the
attempt that produced it.

## Purpose

The primary purpose is to consolidate reviews from multiple machines into a
single database without duplicates. Each review job, review, and response has a
UUID that uniquely identifies it across all machines, so PostgreSQL ends up with
exactly one copy of each item regardless of which machines have synced.

## Configuration

```toml
# ~/.roborev/config.toml
[sync]
enabled = true
postgres_url = "postgres://roborev:${ROBOREV_PG_PASS}@nas.tailnet:5432/roborev"
interval = "1h"           # Sync interval (default: 1h)
machine_name = "laptop"   # Friendly name for this machine
```

!!! note

    Sync configuration is not hot-reloaded. After changing `[sync]` settings in
    `config.toml`, restart the daemon with `roborev daemon restart` for changes to
    take effect.

## Pull selection

With a single database, set `pull_repos` under `[sync]` to download only the
repositories you work on. The daemon still publishes every eligible repository.

```toml
[sync]
enabled = true
postgres_url = "${POSTGRES_URL}"
pull_repos = ["git@example.org:team/service.git"]
```

- Omit `pull_repos` to pull all repositories.
- Set `pull_repos = []` to publish only.
- List repository identities to pull their jobs, prompts, reviews, comments and
    shared search vectors. Equivalent HTTPS and SSH remotes match only for jobs
    recorded with a remote-derived identity. Explicit `.roborev-id` and
    unknown-source identities require an exact match. Leading and trailing
    whitespace in selection entries is trimmed, so identities that depend on
    that whitespace cannot be selected exactly.

When you set `pull_repos`, the daemon skips experiment downloads. You also stop
receiving comments and edits, including closed state, on your own reviews in
repositories outside the list. The daemon rejects blank entries and the use of
`pull_repos` with named targets.

Restart the daemon with `roborev daemon restart` after editing the list.
Changing which repositories you pull starts the next pull from the beginning,
including when you remove the list to pull everything again. Publish-only sync
preserves your last pull position. Narrowing the list leaves existing local
history in place.

Selected pulls use separate cursors, so older versions resume from the last
unrestricted position. Older versions ignore `pull_repos` and pull all
repositories.

Changing an identity to an equivalent SSH or HTTPS spelling restarts the pull.
Each selected page resolves repository identities again so newly appearing
repositories can be found during catch-up. Sparse selections can also rescan
unselected history on each poll, especially when no selected rows match.

This client-side filter leaves PostgreSQL permissions unchanged. See
[database credentials](https://github.com/kenn-io/roborev/issues/1995).

## Named targets

Use a separate list of repository identities for each destination. Remove
`postgres_url` from `[sync]` when configuring named targets.

```toml
[sync]
enabled = true
interval = "1h"

[sync.targets.personal]
postgres_url = "${PERSONAL_POSTGRES_URL}"
repos = ["https://example.org/me/notes.git"]

[sync.targets.company]
postgres_url = "${COMPANY_POSTGRES_URL}"
repos = ["git@example.org:team/service.git", "https://example.org/team/tools"]
```

Use lowercase letters, digits, underscores and hyphens for target names. Each
target needs a URL and at least one identity. Equivalent HTTPS and SSH remotes
match the same repository. Use the exact identity for a `.roborev-id` or
`local://` repository. The daemon rejects duplicate or overlapping entries.

When you queue a job, the daemon binds it to the matching target. Its reviews
and comments follow it. Unmatched jobs and earlier history stay local, even if
you add a matching target later. Removing a target or reassigning a repository
leaves pending work dormant until you restore the original mapping. Pending jobs
keep their prompts through outages and pauses; dormant jobs cannot be rebound.
Jobs queued while sync is disabled are unbound and remain local after
re-enabling. A repository first reviewed without a remote retains its `local://`
identity; run `roborev repo move . .` from its main checkout after adding a
remote to record the new identity for future jobs.

Named targets only push. They leave search vectors and experiments local. Each
worker retries independently. Run `roborev sync status` to see pending counts,
connection failures and pauses for each target, plus the dormant count.
`roborev sync now` tries targets sequentially in name order and reports which
succeeded or failed; an offline target can delay later targets.

### Confirm a replacement database

The daemon records the database ID on first connection and tracks acknowledged
revisions by target, database, record type and UUID. If the ID changes, that
target pauses before machine registration or uploading records and metadata.
Connecting runs roborev’s normal schema upgrade on the new database before that
pause. Verify the new database, copy the full ID from `roborev sync status` into
the affected target section and restart the daemon with
`roborev daemon restart`. For example, inside `[sync.targets.company]` add the
following line using the ID shown for your database.

```toml
confirm_database_id = "11111111-2222-4333-8444-555555555555"
```

The replacement receives only pending work and the parent jobs needed for edited
reviews or new comments. When returning to a previous database, pending records
and edits to records it already acknowledged are sent. Records written only to
the replacement database and already published there stay there.

### Return to a single database

Switching back to one `[sync].postgres_url` pauses sync until you set
`confirm_database_id` under `[sync]` to the full ID shown in
`roborev sync status` and restart the daemon. **Confirmation uploads all
eligible local history, including work kept local by named targets**, even if
you used this database before. Single-database sync preserves the separate
acknowledgments for named targets. If you return to named targets, jobs queued
in single-database mode stay unbound.

## Key Features

- **UUID-based deduplication**: Each job, review, and response has a globally
    unique UUID. Local review numeric IDs may differ between machines, but UUIDs
    ensure PostgreSQL stores only one copy of each item.
- **Local-first**: SQLite remains the source of truth. CLI commands use the
    generated daemon API; the daemon owns SQLite access.
- **Text compatibility**: Invalid UTF-8 and NUL bytes in review text, including
    strings nested in structured review JSON, and in commit authors and subjects
    are replaced in the PostgreSQL copy. Pushing reviews and commits leaves the
    source SQLite data unchanged.
- **Graceful degradation**: If PostgreSQL is unreachable, everything continues
    to work. Sync resumes when connectivity returns.
- **Schema isolation**: Tables are created in a dedicated `roborev` schema,
    avoiding conflicts with other applications.
- **Remote indicator**: Jobs pulled from other machines show `[remote]` in the
    TUI and status output.

## Commands

```bash
roborev sync status    # Show daemon sync health and pending items
roborev sync now       # Trigger immediate sync
```

With a single database, if the daemon is pushing a backlog, `roborev sync now`
takes over after the current batch, pushes up to 500 items of each kind, and
pulls. If more work waits, it prints "Sync incomplete" above the totals and
exits successfully. Run `roborev sync now` again or wait for background sync.

If PostgreSQL refuses a job or comment for a reason other than its own data,
`sync now` still pulls teammates' work, then fails with the reason. When a
comment batch rolls back because PostgreSQL rejects one response, roborev
retries responses individually so valid comments still sync. Items refused for
their own data remain in the pending-push counts in `sync status` and retry on
the next sync. Duplicate automatic design reviews created on different machines
are stored alongside the local copy instead of stalling pulls.

If the daemon's stream ends before it reports completion, `sync now` returns an
error. Retry `roborev sync now`, or run `roborev sync status` to check the
connection and pending pushes.

`sync status` and `roborev status` show the worker's last finished ping,
refreshed in the background when read and at most every 10 seconds. The first
read after a quiet period shows the previous ping. When sync cannot connect,
`sync status` prints the reason (such as a newer mirror schema, TLS mismatch,
authentication or permission error, or an unreachable or timed-out server)
without exposing the host, user, password, or database.

## What Gets Synced

- Completed jobs (done, failed, canceled)
- Reviews with closed/open state
- Responses/notes
- Review-search vectors, when `[search.embeddings]` is configured. See
    [shared vectors](/docs/search/#shared-vectors-across-synced-machines).

Jobs in `queued` or `running` states remain local-only until they complete.

## Credential Expansion

Sensitive values can reference environment variables:

```toml
postgres_url = "postgres://roborev:${ROBOREV_PG_PASS}@host:5432/db"
```

Set the password in your shell:

```bash
export ROBOREV_PG_PASS="secret"
```

Alternatively, keep the password in a file and reference its absolute path:

```toml
postgres_url = "postgres://roborev:${file:/run/secrets/roborev-postgres-password}@host:5432/db"
```

Store the raw password in the file; roborev trims leading and trailing
whitespace and percent-encodes URL-reserved characters before substituting it
into the URL. The file must be a
[private secret file](../configuration.md#secret-files): for example `chmod 600`
in a folder that group and others cannot write. If the file is missing, empty,
or refused, configuration validation warns about it and roborev does not
connect.

File references and environment variables can be used together in the same URL.
Restart the daemon after editing `postgres_url`. Updating only the contents of a
referenced password file does not require a restart; roborev reads it again on
the next connection attempt.

## Changing Sync Servers

In single-database mode, when you change `[sync].postgres_url` or reset the
database, roborev automatically detects this and performs a full resync:

- Each PostgreSQL database has a unique identifier stored in a `sync_metadata`
    table
- On connection, roborev compares this ID with the last synced database
- If different, all local `synced_at` timestamps and pull cursors are cleared
- The daemon pushes all eligible local data and pulls remote data according to
    your [pull selection](#pull-selection)

For separate repository lists and independent delivery, configure
[named targets](#named-targets) instead of alternating URLs.

## See Also

- [Configuration](/docs/configuration/) - Global configuration options
- [Repository Management](/docs/guides/repository-management/) - Managing repos
