---
title: PostgreSQL Sync
description: Sync reviews across multiple machines using PostgreSQL
last_edited: 2026-10-16
---

Sync reviews across multiple machines using PostgreSQL as a central store while
keeping SQLite as the local primary database.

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

If the daemon is pushing a backlog, `roborev sync now` takes over after the
current batch, pushes up to 500 items of each kind, and pulls. If more work
waits, it prints "Sync incomplete" above the totals and exits successfully. Run
`roborev sync now` again or wait for background sync.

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

- Completed jobs (done, failed, canceled), preserving locally rebased commit
    mappings across same-attempt pulls and syncing backfilled branch names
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

When you change the `postgres_url` to a different server or reset the database,
roborev automatically detects this and resyncs this machine's own history:

- Each PostgreSQL database has a unique identifier stored in a `sync_metadata`
    table
- On connection, roborev compares this ID with the last synced database
- If different, all local `synced_at` timestamps and pull cursors are cleared
- Automatic sync uploads only history authored on this machine, and pulls all
    remote data from the new server

Cached history pulled earlier from other machines stays local and is not
uploaded automatically. If you want to seed the new server with cached history
from retired or offline machines, run:

```bash
roborev sync push-all
```

The command connects to the configured PostgreSQL server, reports how many
cached rows from how many other machines would be uploaded to that server, and
asks for confirmation on a terminal (pass `--yes` for non-interactive scripts or
agents). If the server changes before confirmation, `push-all` aborts and asks
you to re-run the preview. Once confirmed, `push-all` runs an ordinary sync
first so this machine's own new edits (including reruns, and closes or reopens
on this machine's or already-synced reviews) reach PostgreSQL, stopping if that
sync fails. It then inserts only rows that PostgreSQL does not already have
without modifying any existing server row, and only marks rows it actually
inserted as synced locally. Because existing server rows are never overwritten
during that backfill, a close or reopen on another machine's review made while
connected to another server (or right after switching back before that job is
synced) is not carried back by `push-all`; repeat the close or reopen after
syncing.

This means you can safely:

- Switch between PostgreSQL servers (e.g., dev to prod) without uploading other
    machines' history by surprise
- Reset/recreate your PostgreSQL database and explicitly seed cached peer
    history when needed
- Sync the same local database to multiple PostgreSQL instances over time

The sync will never be left in an inconsistent state where it thinks data was
synced but the target database doesn't have it.

## Duplicate Machine ID Detection

Each local SQLite database has a `machine_id` that identifies which computer
authored synced jobs and reviews. If you copy `~/.roborev/reviews.db` to another
machine and run both daemons against the same PostgreSQL server, they share a
`machine_id` and can miss each other's updates.

When PostgreSQL observes two active daemons syncing with the same `machine_id`
within 24 hours, both daemons surface a warning in `roborev sync status`. Normal
restarts of a single daemon do not trigger the warning, and the warning clears
automatically once only one daemon has synced for 24 hours.

## See Also

- [Configuration](/docs/configuration/) - Global configuration options
- [Repository Management](/docs/guides/repository-management/) - Managing repos
