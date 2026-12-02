---
title: PostgreSQL Sync
description: Sync reviews across multiple machines using PostgreSQL
last_edited: 2026-12-02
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
current batch, pushes up to 500 items and pulls, then background sync pushes the
rest.

`sync status` and `roborev status` show the worker's last finished ping,
refreshed in the background when read and at most every 10 seconds. The first
read after a quiet period shows the previous ping. The command lists jobs,
comments, experiment definitions, and reviews that could not sync. It shows why
RoboRev held each item and when it first did so. After three refusals, sync
stops retrying a job or comment until `roborev sync now` or a sync target
change. Rerunning a job also releases its hold.

When a review uses a field this RoboRev version does not understand, pulls keep
moving and `sync status` lists the review as needing a newer RoboRev. The daemon
retries that review after you upgrade, without replaying unrelated review
history.

Experiment definitions are immutable by ID. When a definition differs from
PostgreSQL, RoboRev holds that experiment and its assignments, then continues
syncing unrelated work. `roborev sync status` names the experiment, lists local
pending job IDs or panel UUIDs that remain on this machine, and tells you to use
a new ID for future reviews. Changing the sync target clears the old hold, but
the next sync can hold the same experiment again if the new database already has
a different definition under that ID. Existing assignments stay on their source
machines. This release advances the local database version. RoboRev v0.72.0 and
later releases without support for the new schema refuse to open it and ask you
to upgrade RoboRev, instead of silently ignoring experiment holds.

`Pending push` counts every unsynced job, review, and comment, including held
items. The held-item list shows which ones have stopped retrying.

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
into the URL. Ensure the account running the daemon can read the file, and
restrict the file's permissions to that account. If the file is missing or
unreadable, configuration validation warns about it and the reference expands to
an empty value, causing the PostgreSQL connection to fail.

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
- This triggers a complete bidirectional sync: all local data is pushed, and all
    remote data is pulled

This means you can safely:

- Switch between PostgreSQL servers (e.g., dev to prod)
- Reset/recreate your PostgreSQL database
- Sync the same local database to multiple PostgreSQL instances over time

The sync will never be left in an inconsistent state where it thinks data was
synced but the target database doesn't have it.

## See Also

- [Configuration](/docs/configuration/) - Global configuration options
- [Repository Management](/docs/guides/repository-management/) - Managing repos
