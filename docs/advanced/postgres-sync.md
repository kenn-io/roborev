---
title: PostgreSQL Sync
description: Sync reviews across multiple machines using PostgreSQL
last_edited: 2027-01-01
---

Sync reviews across multiple machines using PostgreSQL as a central store while
keeping SQLite as the local primary database.

Native [request signing](request-signing.md) protects restricted HTTP history
reads. It does not transport this PostgreSQL protocol or replicate another
machine's local history over HTTP.

Before upgrading from a version older than 0.72.0, follow the
[upgrade steps](/docs/installation/#upgrading-to-0720) for all machines sharing
the mirror. When upgrading all machines to PostgreSQL schema v30 (timestamped
review close state), restart the daemon on every machine sharing the mirror so
an already-connected older daemon cannot overwrite close state before
reconnecting.

The one-time v30/v32 upgrade backfills close timestamps from each review's
existing `updated_at` (using the archived pre-conversion record for resolved
legacy conversions). Because PostgreSQL recorded upload time in `updated_at`
before v30, delayed pre-upgrade uploads or reviews whose close state already
diverged across machines before upgrading cannot be distinguished from edit
times and are not retroactively repaired. Timestamp-based close resolution
applies cleanly to close and reopen changes made after upgrading. See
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
- Reviews with closed/open state, resolved by the newest change timestamp so a
    late offline close does not undo a newer reopen from another machine
- Responses/notes
- Experiment definitions and assignments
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
roborev automatically detects this and performs a full resync:

- Each PostgreSQL database has a unique identifier stored in a `sync_metadata`
    table
- On connection, roborev compares this ID with the last synced database
- If different, all local `synced_at` timestamps and pull cursors are cleared
- This triggers a complete bidirectional sync: all local data (including
    reviews, comments, and experiment records previously synced from other or
    retired machines) is pushed without overwriting newer data from the original
    owning machine, and all remote data is pulled

This means you can safely:

- Switch between PostgreSQL servers (e.g., dev to prod)
- Reset/recreate your PostgreSQL database
- Sync the same local database to multiple PostgreSQL instances over time

The sync will never be left in an inconsistent state where it thinks data was
synced but the target database doesn't have it.

## See Also

- [Configuration](/docs/configuration/) - Global configuration options
- [Repository Management](/docs/guides/repository-management/) - Managing repos
