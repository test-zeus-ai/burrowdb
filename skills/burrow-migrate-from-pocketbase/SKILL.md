---
name: burrow-migrate-from-pocketbase
description: Move an existing PocketBase app (SQLite pb_data) to burrowDB on PostgreSQL with a short maintenance window - preflight, schema, copy, indexes, verify, file copy, API comparison, cut-over - and the way back to SQLite. Use when the user runs PocketBase today and wants burrowDB, asks how to migrate data.db to Postgres, or needs to roll a migration back.
---

# Migrate from PocketBase

The SQLite file is only ever read. The way back (`export-to-sqlite`) stays available after the move.

Docs: docs/guide/migrate-from-pocketbase.md in the burrowDB repository.

## Rules

- Migrate from a snapshot taken while PocketBase is stopped (or in a maintenance window with writes
  stopped). Copying a live data.db gives you a database that does not match what users saw.
- Do not delete the old pb_data until the user has run on burrowDB for a while and agreed.
- Same PocketBase major schema: burrowDB is based on PocketBase v0.40. Upgrade the PocketBase app to
  v0.40 first if it is older, then migrate.
- Hooks and raw SQL: JS hooks run unchanged, but any raw SQL in hooks or view collections must be
  PostgreSQL. Search for it before the window: `grep -rn "db()\|newQuery\|viewQuery" pb_hooks pb_migrations`.

## 1. The day before: preflight

```bash
cp pb_data/data.db /tmp/snap.db    # any recent copy is fine for preflight
burrow migrate-from-pocketbase preflight -sqlite /tmp/snap.db
```

It reports values PostgreSQL refuses (NUL bytes, invalid UTF-8). Fix them in PocketBase first.

Have a burrowDB stack ready (`burrow-setup`) and its direct PostgreSQL URL
(`BURROW_POSTGRES_DIRECT_URL`, not the pgbouncer one).

## 2. The window

```bash
# stop PocketBase (or stop writes), then snapshot
cp pb_data/data.db* /backup/snap/

export PG="$BURROW_POSTGRES_DIRECT_URL"
burrow migrate-from-pocketbase all -sqlite /backup/snap/data.db -pg-url "$PG" -data-db burrow_data -report report.json
```

`all` = schema, copy, indexes, verify (`-verify-tier full` checks every row). `copy` continues from its
saved state when re-run after an interruption. Run the steps one by one for large databases
(`-parallel N`, `-batch N`). The steps refuse a source whose `data.db-wal` is not empty: stop PocketBase
first so the snapshot is consistent. Keep the Postgres password in `PGPASSWORD` rather than in `-pg-url`.

Files:

- PocketBase already used S3: point burrowDB at the same bucket (`BURROW_S3_*`). Nothing to copy.
- Local `pb_data/storage`: upload it into the burrowDB bucket with the same keys, e.g.
  `aws s3 sync pb_data/storage s3://BUCKET/` (or `mc mirror`), or for a single node
  `burrow migrate-from-pocketbase files -from pb_data/storage -to /data/storage`.

## 3. Prove it before cut-over

```bash
# old PocketBase back up read-only on the snapshot, burrowDB on the migrated data
burrow migrate-from-pocketbase apidiff -sqlite /backup/snap/data.db \
  -a http://old-pocketbase:8090 -b https://new-burrowdb -user ADMIN_EMAIL -sample 100 -pages 5   # password from BURROW_PASSWORD
```

Then by hand: a superuser and a regular user can log in (password hashes are copied), a view
returns the same rows, a file downloads.

## 4. Cut over

Point DNS or the app's base URL at burrowDB. The SDKs need no code change.

## 5. The way back

```bash
burrow export-to-sqlite -pg-url "$PG" -data-db burrow_data -template /backup/snap/data.db -out rollback.db
burrow migrate-from-pocketbase verify-sqlite -sqlite /backup/snap/data.db -other rollback.db -pg-url "$PG" -data-db burrow_data
```

`verify-sqlite` only matches the snapshot right after the migration; later it reports the writes
made since. Start stock PocketBase with `rollback.db` as `pb_data/data.db` plus the files.
