# Engine patches

`engine/` is [PocketBase](https://github.com/pocketbase/pocketbase) at the tag in `UPSTREAM_VERSION`
(v0.40.6), and `../dbx/` is [pocketbase/dbx](https://github.com/pocketbase/dbx) at the tag in
`../dbx/UPSTREAM_VERSION` (v1.12.0). Both are MIT-licensed; their license files stay in place.

The PostgreSQL port is based on [fondoger/pocketbase](https://github.com/fondoger/pocketbase), applied to
v0.40.6. The clustering patches (realtime bridge, cron guard, outage handling, PostgreSQL backups,
statement safety under pgbouncer) are burrowDB's.

This file lists every file that differs from upstream, grouped by purpose. The repository history keeps
the pristine upstream import as its own commit, so you can see the full series with:

```bash
git log --oneline -- engine/UPSTREAM_VERSION       # find the import commit
git diff IMPORT_COMMIT -- engine dbx
```

Where a change is not obvious, the code carries a `burrowDB:` or `PostgreSQL:` comment. When you change
the engine, update this file in the same change. To move to a new upstream tag, use
[`scripts/upgrade-engine.sh`](../scripts/upgrade-engine.sh).

## 1. Driver and configuration

Connect to PostgreSQL through pgx instead of opening SQLite files.

| File | Change |
| --- | --- |
| `core/base.go` | Config gains the PostgreSQL URLs (pooled and direct) and the data and logs database names; pool sizes; `PB_RUN_SYSTEM_MIGRATIONS` gate; test app constructor for PostgreSQL |
| `core/db_connect.go` | `PostgresDBConnectFunc`; exec mode `cache_describe` by default (safe with pgbouncer transaction pooling); `CREATE DATABASE` with C collation from `template0` when allowed (`PB_ALLOW_CREATE_DATABASE`, off for `false`, `0`, `no`, `off`); connection errors redacted; opens the pool with `openPostgres` (`core/db_reset_postgres.go`) |
| `core/db_url_redact.go` (new) | `RedactDBURL`, `RedactDBError`: hide the password of a connection string in anything printed |
| `core/db.go`, `core/app.go` | UUIDv7 ids; app interface additions for the above |
| `pocketbase.go` | Flags and environment defaults for the PostgreSQL settings, `PB_DATA_DIR`, `PB_REALTIME_BRIDGE`; the URL flags default to empty so `--help` never prints a password, and the fallback URL carries no credentials |
| `go.mod`, `go.sum` | pgx |

## 2. Dialect and DDL

Generate PostgreSQL DDL and SQL where PocketBase writes SQLite.

| File | Change |
| --- | --- |
| `core/db_table.go`, `core/collection_record_table_sync.go`, `core/collection_model.go`, `core/collection_import.go`, `core/collection_query.go`, `core/collection_validate.go` | Table, column and index DDL for PostgreSQL; catalog queries; collection and index names limited to 63 bytes (`PostgresMaxIdentifierLength`) |
| `core/view.go`, `tools/sort/topological_sort.go` (new) | View column inference on PostgreSQL; recreate dependent views in order |
| `core/field.go` (field names limited to 63 bytes), `core/field_autodate.go`, `core/field_date.go`, `core/field_file.go`, `core/field_geo_point.go`, `core/field_json.go`, `core/field_relation.go`, `core/field_select.go`, `core/field_text.go` | Column types: `TIMESTAMP`, `JSONB`, `BOOLEAN`, nullable autodate; reserved words |
| `core/migrations_runner.go` | `BIGINT` timestamps in the migrations table |
| `core/log_query.go`, `core/record_model.go`, `core/record_query_expand.go` | Queries that used SQLite-only syntax |
| `core/validators/db.go` | Unique-violation detection from PostgreSQL error `23505` |
| `tools/dbutils/index.go`, `tools/dbutils/json.go` | Index parsing and JSON helpers for PostgreSQL |
| `tools/types/datetime.go` | A zero datetime is stored as `NULL` |
| `tools/security/random_by_regex.go` | The `<uuidv7>` id pattern |
| `migrations/1640988000_init.go`, `migrations/1640988000_aux_init.go`, `migrations/1717233556_v0.23_migrate.go`, `..._migrate2.go`, `..._migrate3.go`, `..._migrate4.go` | System migrations rewritten for PostgreSQL |
| `migrations/1778828400_normalize_indexes.go` | Skipped on PostgreSQL |

## 3. SQLite function shims

| File | Change |
| --- | --- |
| `migrations/postgres_functions.go` (new) | `pgcrypto`, a `nocase` collation, and SQL functions PocketBase relies on: `hex`, `randomblob`, `json_valid`, `json_query_or_null` and others |
| `migrations/1778900000_pg_strftime.go` (new) | `strftime` for filters and views |

## 4. Filter and sort parity

Make PocketBase filter, sort and expand expressions return the same results as on SQLite.

| File | Change |
| --- | --- |
| `tools/search/filter.go`, `tools/search/literal_align.go` (new) | Type alignment of literals against columns (PostgreSQL does not coerce like SQLite) |
| `tools/search/provider.go` | `id` tie-break for stable pagination; `COUNT(DISTINCT ...)` |
| `tools/search/sort.go`, `tools/search/simple_field_resolver.go`, `tools/search/token_functions.go`, `tools/search/multi_match_subquery.go` | JSON paths, functions and multi-match subqueries in PostgreSQL syntax |
| `core/record_field_resolver.go`, `core/record_field_resolver_runner.go` | Field resolution for JSON, relation and select fields |
| `apis/record_crud.go` | Request handling that depended on SQLite behaviour |

## 5. Database outages

Answer 503 instead of 500 when PostgreSQL or pgbouncer is unreachable.

| File | Change |
| --- | --- |
| `tools/router/db_unavailable.go` (new), `tools/router/error.go` | Classify connection errors and answer 503; the message says reads can be retried and a write should be checked first |
| `apis/read_retry.go` (new) | Retry record list and view reads within `PB_READ_RETRY_BUDGET` (default 3 s) |
| `apis/middlewares.go` | Log the status actually sent |
| `../dbx/conn_lost.go` (new) | `ConnectionLostError` (SQLSTATE `08006`) for a connection lost mid-query |

## 6. Statement safety under pgbouncer

| File | Change |
| --- | --- |
| `../dbx/query.go` | Rewrite backtick-quoted identifiers to double quotes on pgx; retry once, outside transactions, when a cached statement description is stale after a schema change (result columns or parameter types) |
| `../dbx/model_query.go` | String primary keys read back through `RETURNING` |
| `tools/search/filter.go`, `core/record_field_resolver.go`, `apis/record_crud.go` | The same request sends the same statement text: fixed multi-match aliases, list rule join aliases derived from the table alias, a fixed name and column order for the create rule's dummy CTE. Upstream uses random names, which defeat pgx's description cache (one more round trip per query, and useful entries evicted) |
| `core/db_reset_postgres.go` (new) | Reset idle pooled connections after a collection change, restoring the configured idle limit; connections in use forget their statements before their next use (`openPostgres`); `IsPostgresApp` and `ResetIdleDBConnections` work through any `App` wrapper |

## 7. Realtime bridge

Deliver realtime events to subscribers on every replica, not only the one that handled the write.

| File | Change |
| --- | --- |
| `apis/realtime_bridge.go`, `apis/realtime_bridge_delivery.go`, `apis/realtime_bridgedclient.go` (new) | `LISTEN`/`NOTIFY` bridge with the `_realtimeChannels`, `_realtimeClients` and `_realtimeOverflow` tables; heartbeat 5 s, channel valid 20 s; payloads over 7,000 bytes go through the overflow table; 5 ms batching; cluster reloads on collection and settings changes; channel ids at most 48 bytes (long hostnames hashed); a subscription JSON may contain `|`; after a LISTEN reconnect the replica closes its local SSE connections so clients refetch; a full refresh reads the auth records of remote clients in batches of 500 clients, and one that is cut short does not remove the clients it did not get to; the heartbeat waits a second when the database is closed instead of spinning |
| `apis/realtime.go` | Hook the bridge into subscribe and broadcast; access checks go through `realtimeAccessChecks` |
| `apis/realtime_access.go` (new) | Equal access checks of one broadcast share one query. The key holds everything a check can read: the rule and the auth state, query and header values it names, or the filter (with the whole request when it can go through a relation, whose list rule may read any of it). Requests that an enrich hook gave a body are checked on their own. Answers are never kept for the next write, and errors are not shared |
| `tools/subscriptions/client.go` | Stable client ids and raw subscription access for the bridge |

## 8. Cron guard

| File | Change |
| --- | --- |
| `tools/cron/cron.go` | `Guard` and `SetGuard`: every due job passes through a guard that may skip it. burrowDB's guard (`internal/server/lease.go`) claims the tick in PostgreSQL so each job fires once per cluster |

## 9. Lifecycle

| File | Change |
| --- | --- |
| `apis/serve.go` | `PB_SHUTDOWN_TIMEOUT` (graceful shutdown wait); honour `PB_RUN_SYSTEM_MIGRATIONS` |

## 10. Backups

| File | Change |
| --- | --- |
| `core/backup_postgres.go` (new) | Backup zip with `pg_dump` archives of both databases plus local files; restore into new databases and swap names (a failed swap puts the original name back); cluster-wide advisory lock; password in `PGPASSWORD`, never on the command line; `BURROW_PG_DUMP`, `BURROW_PG_RESTORE`, `BURROW_RESTORE_DROP_PREVIOUS` |
| `core/backup_create.go`, `core/backup_restore.go` | Use the PostgreSQL path; backup zips (0600) and temporary directories (0700) are owner-only |
| `apis/base.go` | The backups API and the superuser SQL console run on PostgreSQL |
| `apis/sql.go`, `apis/sql_guard.go` (new) | SQL console guards on PostgreSQL: `BURROW_SQL_CONSOLE=off\|readonly\|readwrite`, every statement in a transaction (reads `READ ONLY`), `SET LOCAL statement_timeout` (`BURROW_SQL_CONSOLE_TIMEOUT`), a deny-list for server file, process and role access, no session-level `SET` |

## 11. Tests

The upstream test suite runs against PostgreSQL. Tests that cannot pass there are skipped with
`tests.PGSkip(t, reason)` and print `PG-SKIP: reason`.

| File | Change |
| --- | --- |
| `tests/app.go`, `tests/pgskip.go` (new), `tests/dynamic_stubs.go` (new) | Test app on PostgreSQL, skips, stubs |
| `tests/data/*.pg-dump.sql` (new) | The upstream test data as PostgreSQL dumps |
| `core/testdata/golden_*`, `core/filter_differential_test.go`, `core/golden_behaviour_test.go` (new) | Results checked against stock SQLite PocketBase |
| `tests/issues/*` (new) | Regression tests for issues found during the port |
| `tools/filesystem/thumb_palette_test.go` (new) | The TIFF decoder rejects the file behind GHSA-q7pp-wcgr-pffx, which `imaging` has no fix for |
| `ui/package.json`, `ui/package-lock.json` | vite 8.2.6 (GHSA-p4f5-76q4-ffq7); `ui/dist` is still the upstream build |
| Many `*_test.go` | Expectations adjusted for PostgreSQL SQL text, ordering and types |
| `Makefile` | A `build-frontend` target for the dashboard |

Run them with PostgreSQL from `scripts/pg-test` (see [AGENTS.md](../AGENTS.md)).
