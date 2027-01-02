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
roborev sync status                # Show daemon sync health and pending items
roborev sync now                   # Trigger immediate sync
roborev sync recover               # Pull all history from PostgreSQL after restoring a backup
roborev sync recover --clear-hold  # Release a recovery hold without running recovery
```

## Recovering from a SQLite Backup

If you restore an older copy of `~/.roborev/reviews.db`, follow these steps so
stale backup rows do not overwrite newer records in PostgreSQL:

1. Stop or update every `roborev` process on this machine (`roborev daemon stop`
    and any other running `roborev` daemon or worker). Older `roborev` versions
    ignore the recovery hold, and `roborev sync recover` refuses to run if it
    detects an older or extra running daemon on this machine.
1. Restore `~/.roborev/reviews.db`.
1. Start the daemon with the recovery hold already on:
    `roborev daemon start --sync-recovery-hold` (or
    `roborev daemon run --sync-recovery-hold` under a service manager).
1. Run `roborev sync recover` (pass `--yes` in non-interactive scripts).

While the hold is active (persisted in SQLite across restarts), automatic and
shutdown uploads, background job claiming, CI polling, scheduled sweeps, and
mutating API/UI/MCP requests are paused or rejected with HTTP 409. Read-only
inspection and shutdown still work.

When you run `roborev sync recover`, the daemon takes the hold if it is not
already on, waits for any in-flight uploads, job claims, CI polls, and mutating
requests to finish, connects to PostgreSQL, and checks one consistent server
snapshot for local unsynced closes, reopens, and reruns (including older
unpublished attempts superseded by another machine) that recovery would
overwrite. Comments and local-only rows survive recovery and are not listed. If
conflicts exist, the CLI lists them and asks for confirmation bound to that
exact database ID and conflict list. If you decline, a hold that was already on
stays on; a hold taken by `sync recover` itself is released.

Confirmed recovery verifies the preview and pulls all history from PostgreSQL
(including reviews authored by this machine) from one consistent server snapshot
so server records overwrite stale backup rows without pulling unpreviewed
changes. If conflicts changed on the server since the preview, recovery shows
the updated preview and stops without proceeding (leaving the hold active).
After the pull, recovery pushes every remaining local-only batch and clears the
hold only after both pull and all push batches finish. If recovery is
interrupted or fails, the hold stays on so stale rows still cannot upload; rerun
`roborev sync recover` to finish, or run `roborev sync recover --clear-hold` to
release the hold immediately (even when PostgreSQL is unreachable or sync is
disabled).

Known limits: only changed conflicts lead to a new preview, and a comment that
PostgreSQL refuses can stay waiting, as with ordinary sync.

Warning: recovery pulls every repository present in PostgreSQL, which restores
repositories that were deliberately deleted locally.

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
