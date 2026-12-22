# burrowDB design

Status: v0.1.0 design, with the deviations listed under "As built". Last updated 2026-12-05.

## As built (0.1.0)

This document is the design as proposed. The code differs in the places below; where they disagree,
the code and [the user guide](guide/index.md) are right. Everything not listed here was built as
described, or is a detail the guide covers.

**Engine**

- The engine is PocketBase **v0.40.6** (built on v0.40.5, upgraded to v0.40.6 after 0.1.0), with dbx v1.12.0. The patch list is
  [engine/PATCHES.md](../engine/PATCHES.md); there is no `make engine-upgrade`, the upgrade path is
  `scripts/upgrade-engine.sh`.
- **Not built:** P12 shared rate limiter (limits are per replica), P14 cloud storage drivers (GCS and
  Azure Blob drivers, IRSA or Workload Identity; files use the S3 API with static keys), P15 server-side
  optimistic concurrency (`burrow records update --if-updated` is a client-side check that exits 5),
  P16 JSON NUL scrub in the engine (the migration tool has `-json-nul replace|fail` instead).
- P8: outages answer 503, but without a `Retry-After` header.
- P10: databases are created with C collation, but a database with another collation is not refused.
- Tested on PostgreSQL 17 only. Other versions and the managed services listed in section 1 are untested.

**Running many replicas**

- The cron lease table is `_burrowCronLeases`, with a 2-minute TTL (`BURROW_CRON_LEASE_TTL`) and a
  heartbeat every third of it (not half the period). Jobs in `BURROW_CRON_EXCLUSIVE` also hold a
  transaction-scoped advisory lock. Metrics: `burrow_cron_ticks_total{outcome="ran|skipped|error"}` and
  `burrow_cron_lease_lost_total`, not `burrow_cron_runs_total` and `burrow_cron_duplicate_total`.
- There is a single database user (`burrow`), not separate `burrow_admin` and `burrow_app` roles.
- Lifecycle on Kubernetes: the chart's `preStop` is `sleep 10` (`api.preStopSleepSeconds`), not a drain
  file plus 15 s; grace period 45 s; `BURROW_SHUTDOWN_TIMEOUT` keeps PocketBase's 1 s default unless set.
  No topology spread constraints. The drain file exists (`BURROW_DRAIN_FILE`) but the chart does not use it.
- No Redis (section 8), no `$burrow.lock`, `$burrow.kv` or `$burrow.afterCommit` hook helpers.

**Migration**

- The command is `burrow migrate-from-pocketbase` (not `migrate-from-sqlite`), with steps `preflight`,
  `schema`, `copy`, `indexes`, `verify`, `all`, `files`, `apidiff`, `export`, `verify-sqlite`. There is
  no snapshot step (the operator copies `data.db` with PocketBase stopped). Files move with
  `migrate-from-pocketbase files -from X -to Y`, not `burrow migrate files`.
- No `lint-sql` or `lint-migrations`.

**Deploy kit**

- Default image `ghcr.io/test-zeus-ai/burrowdb:<CLI version>` (`latest` for dev builds); `--source .` builds it from a checkout.
  `go install ...@latest` does not work (replace directives).
- `burrow up` has no `--workers`, `--size` or `--domain` flags. No `burrow scale` or `burrow token`.
- `burrow up k8s` never uses the current context: `--kube-context` and a `--values` file are required.
  `burrow up kind` uses the chart's bundled PostgreSQL and MinIO.
- The migrate step runs as an init container in every API and worker pod, not a Helm hook Job.
- No CloudNativePG option, no PrometheusRule template, no cloud alarms, no `docs/runbooks`. A ServiceMonitor
  is rendered when `metrics.serviceMonitor.enabled=true`.
- Terraform: no OpenTofu testing, no remote state backends (state stays in the stack directory). AWS
  files use an IAM user with a static access key, not IRSA. Azure runs in-cluster MinIO on premium
  disks because Blob Storage has no S3 API. The modules pass `terraform validate` but have **not been
  applied** against real cloud accounts.

**Observability and agents**

- Metrics are served at `/metrics` on the main HTTP port (not a separate `:9090`) and have no
  authentication. No OpenTelemetry.
- The CLI stores tokens in `~/.burrow/credentials.json` (mode 0600), not the OS keychain.
- MCP tool names: `status`, `list_collections`, `get_collection`, `list_records`, `get_record`,
  `file_url`, `list_logs`, `list_backups`, `get_settings`; writes `create_record`, `update_record`,
  `delete_record`, `save_collection`, `import_collections`, `sql`, `create_backup`, each gated by
  `confirm=true`. See [the coding agents guide](guide/coding-agents.md).

burrowDB runs [PocketBase](https://pocketbase.io) on vanilla PostgreSQL, scales it out to many
replicas behind a load balancer, and brings the whole stack up with one command on a laptop, on any
Kubernetes cluster, and on AWS, GCP and Azure. Coding agents can drive it through a CLI, an MCP
server and agent skills.

It is built on PocketBase (Gani Georgiev and contributors, MIT) and on the PostgreSQL port in
[fondoger/pocketbase](https://github.com/fondoger/pocketbase) (MIT). Everything here was first proven
in production-like conditions on a real deployment: a 435,324-row database migrated from
SQLite with zero mismatches, 2 API replicas + 2 workers + 2 poolers on managed Postgres, realtime
across pods, pod kills, rolling restarts and a database reboot. Section 15 lists what that taught us.

---

## 1. Goals and non-goals

**Goals**

1. **Drop-in PocketBase.** Same REST API, same realtime protocol, same admin dashboard, same JS and
   Dart SDKs, same Go and JS hooks. An app written for PocketBase runs unchanged.
2. **Vanilla PostgreSQL.** Any PostgreSQL 15, 16 or 17: self-hosted, CloudNativePG, RDS/Aurora,
   Cloud SQL, AlloyDB, Azure Database for PostgreSQL, Neon, Supabase. Only `pgcrypto` is required,
   which every managed service ships.
3. **Horizontal scale with every feature working.** N stateless API replicas. Realtime, crons,
   settings and schema changes, rate limits, backups and files behave as one PocketBase, not N.
4. **One command, everywhere.** `burrow up local | kind | k8s | aws | gcp | azure`.
5. **Agent-ready.** A JSON-first CLI, an MCP server and agent skills, packaged as a Claude Code
   plugin marketplace.
6. **Track upstream.** Each PocketBase release lands in burrowDB within days, through a documented
   patch series.
7. **Migrate in and out.** Move an existing SQLite PocketBase in with verification, and export back to
   SQLite if needed.

**Non-goals (v1)**

- A multi-tenant hosting control plane (many projects per install). Possible later (section 17).
- Databases other than PostgreSQL. burrowDB is Postgres-only; use upstream PocketBase for SQLite.
- Multi-region active-active writes. One primary Postgres; read replicas come later.
- Replaying realtime events a client missed while disconnected (section 6.3 says what clients do).

---

## 2. Architecture

```text
                 clients (JS/Dart SDK, browsers, agents)
                                 │  HTTPS, SSE
                        ┌────────▼────────┐
                        │  load balancer  │  no stickiness needed, SSE-friendly timeouts
                        └──┬──────┬──────┬┘
             ┌─────────────▼┐ ┌───▼──────┐ ┌▼─────────────┐
             │ burrow  api  │ │ api      │ │ api  (HPA)   │   role=api: HTTP, realtime SSE
             └──┬────────┬──┘ └─┬──────┬─┘ └─┬─────────┬──┘
                │ pooled │      │      │     │         │ direct (LISTEN/NOTIFY)
             ┌──▼────────▼──────▼──┐   │     │         │
             │ pgbouncer (txn) x2  │   │     │         │
             └──────────┬──────────┘   │     │         │
             ┌──────────▼──────────────▼─────▼─────────▼──┐
             │ PostgreSQL 15+  ── data DB  ── aux DB (logs) │
             └──────────▲──────────────────────────────────┘
             ┌──────────┴───┐   ┌─────────────────────────┐   ┌──────────────────────┐
             │ burrow worker│   │ migrate Job (one-shot)  │   │ object storage       │
             │ crons, leases│   │ direct DSN, adv. lock   │   │ S3 / GCS / Azure Blob│
             └──────────────┘   └─────────────────────────┘   └──────────────────────┘
```

- **One binary, `burrow`.** `burrow serve` runs the server (the PocketBase engine with burrowDB's
  patches). Every other subcommand is the CLI: `up`, `status`, `migrate`, `backup`, the data client,
  `mcp`, `skills`.
- **Roles** (`BURROW_ROLE`): `all` (default, one process does everything, for local and small
  installs), `api` (HTTP and realtime only, never runs crons), `worker` (runs crons and background
  jobs, serves only `/livez` and `/readyz`). Kubernetes installs run `api` with a HorizontalPodAutoscaler and 1–2 `worker`.
- **All shared state lives in PostgreSQL.** Realtime fan-out, cache invalidation, cron leases, rate
  limits and backup locks all go through Postgres. Redis is optional (section 8).
- **Files live in object storage** whenever there is more than one replica (section 7).

---

## 3. Repository layout

```text
burrowdb/
├── engine/                  PocketBase fork (git subtree of pocketbase/pocketbase), MIT
│   ├── PATCHES.md           the patch series, one entry per burrowDB change, with upstream status
│   └── LICENSE.md           PocketBase's MIT licence, unchanged
├── dbx/                     patched pocketbase/dbx (RETURNING, quoting), MIT
├── cmd/burrow/              the single binary: serve + CLI + MCP
├── internal/
│   ├── cluster/             roles, cron leases, readiness gates, drain, shutdown
│   ├── cli/                 up/down/status/doctor, data client, output formatting
│   ├── mcp/                 MCP server (stdio and streamable HTTP)
│   ├── provision/           local (compose), kind, k8s, aws, gcp, azure drivers
│   └── migrate/             SQLite → burrowDB copy/verify/export (from pgmigrate)
├── charts/burrowdb/         self-contained Helm chart
├── deploy/
│   ├── compose/             docker-compose for `burrow up local`
│   └── terraform/           modules: aws, gcp, azure (+ examples/)
├── skills/                  agent skills (SKILL.md each)
├── .claude-plugin/          plugin.json + marketplace.json
├── docs/                    DESIGN.md, guide/ (mkdocs), runbooks/
├── test/
│   ├── e2e/                 scale-out suite (compose, kind)
│   └── conformance/         PocketBase API golden tests on PostgreSQL 15/16/17
├── AGENTS.md  NOTICE  ACKNOWLEDGEMENTS.md  LICENSE (MIT)
└── CONTRIBUTING.md  SECURITY.md  CODE_OF_CONDUCT.md  GOVERNANCE.md  ROADMAP.md  CHANGELOG.md
```

Licensing: burrowDB's own code is MIT. `engine/` and `dbx/` stay MIT with their original
copyright notices; `NOTICE` and `ACKNOWLEDGEMENTS.md` credit PocketBase, dbx and fondoger.

---

## 4. The engine: a PocketBase fork that tracks upstream

### 4.1 Strategy

- `engine/` is a **git subtree** of `pocketbase/pocketbase` at a release tag (start: v0.40.6).
- burrowDB's changes are commits on top, each listed in `engine/PATCHES.md` with: purpose, files,
  tests that cover it, and whether it could go upstream.
- **Upgrade procedure** (`make engine-upgrade TAG=v0.40.7`): `git subtree pull --squash` the tag,
  resolve conflicts patch by patch, run the full suite (section 13) on PostgreSQL 15/16/17, release.
  Target: within 7 days of an upstream release.
- Starting point: the engine proven in production (PocketBase v0.40.5 + the fondoger port + ~20
  fixes), rebased onto v0.40.6, with fondoger's Postgres-adapted upstream test suite restored
  (the production copy dropped it).

### 4.2 Patch series

| # | Patch | What | Origin |
|---|---|---|---|
| P1 | Postgres driver & config | pgx stdlib; `--postgresUrl`, `--postgresDirectUrl`, `--postgresDataDB`, `--postgresAuxDB`; separate data and aux (logs) databases | fondoger + direct DSN ours |
| P2 | Dialect & DDL | TIMESTAMP, jsonb, BOOLEAN, quoting, view-schema inference, unique-violation parsing | fondoger |
| P3 | SQLite function shims | `nocase`, `hex`, `randomblob` (fix: VOLATILE), `json_valid`, `json_query_or_null`, `uuid_generate_v7`, `strftime` | fondoger + ours |
| P4 | Filter/sort parity | literal alignment by SQLite affinity, NULLS FIRST dates, stable `id` tie-break, DISTINCT/COUNT fixes | ours |
| P5 | pgbouncer safety | default `default_query_exec_mode=cache_describe`; `describe_exec` only on the direct DSN | ours |
| P6 | Realtime bridge | LISTEN/NOTIFY fan-out, heartbeats, overflow table, batching, bounded queues, re-announce | fondoger + ours |
| P7 | Cluster cache invalidation | collection and settings changes reload on every replica | fondoger + ours |
| P8 | Outage handling | DB-unavailable → 503 with Retry-After; read retry with budget; final status in request log | ours |
| P9 | Graceful lifecycle | `PB_SHUTDOWN_TIMEOUT`, drain file, readiness gate on pending migrations | ours |
| P10 | DB bootstrap | `CREATE DATABASE … LC_COLLATE 'C' TEMPLATE template0`; refuse non-C collation; `PB_ALLOW_CREATE_DATABASE` | ours |
| P11 | **Cluster-singleton crons** (new) | `app.Cron()` (system jobs, Go `Cron().Add`, JS `cronAdd`) runs each job once per cluster via Postgres leases; `role=api` never runs crons | new, from our lease package |
| P12 | **Shared rate limiter** (new) | the built-in rate limiter counts across replicas (UNLOGGED table, sliding window); Redis optional | new |
| P13 | **Postgres backups** (new) | the Backups API and dashboard page work again: `pg_dump` of data + aux to the configured storage, cluster-wide lock, restore via the same API | new |
| P14 | **Cloud object storage** (new) | storage drivers with ambient credentials: S3 (IRSA / instance role / static keys), GCS (Workload Identity), Azure Blob (Workload Identity) | new |
| P15 | **Optimistic concurrency** (new) | `If-Match`/`X-Expect-Updated` on record updates → 412/409 on lost update, on any collection | new, from our CAS header |
| P16 | JSON NUL scrub | `\u0000` in JSON fields replaced (jsonb rejects it), counted in a metric | ours |
| P17 | Removed SQLite-only jobs | WAL checkpoint / optimize crons removed; `/api/sql`-style SQLite paths disabled | ours |

Every patch ships with tests. Before the first public release, P1–P10 and P16–P17 are cleaned of any
private-deployment wording ("SPIKE" markers, product names, private module paths).

### 4.3 Feature parity matrix

| PocketBase feature | Single PocketBase | burrowDB with N replicas | How |
|---|---|---|---|
| REST CRUD, filters, sort, expand, batch API | ✓ | ✓ | P2–P4; same SQL semantics as SQLite |
| Auth: password, OAuth2, OTP, MFA, impersonation | ✓ | ✓ | state is in DB tables (`_otps`, `_mfas`, `_externalAuths`); JWTs are stateless |
| Realtime subscriptions | ✓ | ✓ | P6; event reaches subscribers on every replica |
| Collections & settings changes at runtime | ✓ | ✓ | P7 |
| Files & thumbs | ✓ (local disk) | ✓ (object storage required) | P14; local disk only for `replicas=1` |
| Go and JS hooks | ✓ | ✓, per replica | a hook runs on the replica that handles the event; section 6.5 |
| Cron jobs (system, Go, `cronAdd`) | ✓ | ✓, once per cluster | P11 |
| Rate limits | ✓ | ✓, cluster-wide | P12 |
| Backups (API + dashboard) | ✓ (SQLite file) | ✓ (`pg_dump`) | P13, plus cloud snapshots/PITR |
| Logs | ✓ | ✓ | aux database; cleanup cron is a singleton (P11) |
| Mail (SMTP) | ✓ | ✓ | unchanged |
| Admin dashboard | ✓ | ✓ | unchanged UI |
| Migrations (Go/JS) | ✓ | ✓ | run once by the migrate step (section 6.4) |
| View collections | ✓ | ✓ | P2 view-schema inference; SQLite-only SQL in a view must be ported |
| Raw `$app.db()` SQL in hooks | ✓ SQLite SQL | ✓ PostgreSQL SQL | documented difference; `burrow lint-sql` helps port |

Documented differences live in `docs/guide/compatibility.md`.

---

## 5. PostgreSQL

### 5.1 Requirements and settings

- PostgreSQL 15, 16 or 17 (CI runs all three). Extension: `pgcrypto`.
- Databases `burrow_data` and `burrow_aux`, created with `LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE
  template0`. C collation keeps SQLite's byte ordering for sorts and unique indexes. burrowDB refuses
  to start on another collation unless `BURROW_ALLOW_NON_C_COLLATION=true`.
- Server parameters set by every module: `jit=off` (JIT made graph-like queries 7–18x slower),
  `idle_in_transaction_session_timeout=60s`, `deadlock_timeout=1s`, `log_min_duration_statement=1s`,
  `log_lock_waits=on`, `pg_stat_statements` loaded.
- Role settings (not server parameters: some managed services reject them there):
  `ALTER ROLE burrow_app SET lock_timeout='15s'; ALTER ROLE burrow_app SET statement_timeout='30s'`.
  The migrate step uses its own role or session without the statement timeout.
- Roles: `burrow_admin` (owner, used only by the migrate step and backups), `burrow_app` (runtime).

### 5.2 Connections: pooled and direct

- **Pooled DSN** (`BURROW_POSTGRES_URL`) goes through pgbouncer in transaction mode for all queries.
- **Direct DSN** (`BURROW_POSTGRES_DIRECT_URL`) bypasses the pooler for LISTEN (one connection per
  replica), the migrate step, `CREATE DATABASE` and backups. Without it the realtime bridge breaks
  behind a transaction pooler, so burrowDB refuses `replicas > 1` with a pooler and no direct DSN.
- Per-replica pool defaults behind a pooler: data 20 open / 5 idle, aux 5 / 2.
- **Connection budget** (checked by `burrow doctor` and the Helm chart's NOTES):
  `poolers × min(max_db_connections, default_pool_size + reserve_pool_size) + replicas (LISTEN) +
  1 (migrate) + admin headroom (20) ≤ max_connections`. Example: 2 poolers × 25 + 8 replicas + 1 +
  20 = 79 against `max_connections=200`.

### 5.3 pgbouncer

- pgbouncer ≥ 1.22 (`DEALLOCATE ALL`) in transaction mode, `max_prepared_statements=200`, `default_pool_size=20`,
  `reserve_pool_size=5`, `max_db_connections=60`, `query_wait_timeout=15s` (larger than the 3 s read
  retry), `server_tls_sslmode=require` on managed databases. Two replicas with a PodDisruptionBudget.
- pgx uses `cache_describe` (P5). Measured cost: about −19% throughput against named statements, which
  fail with `08P01 prepared statement name is already in use` after an aborted transaction and with
  thousands of `0A000 cached plan must not change result type` errors during a migration. Correctness
  wins.
- Managed poolers (RDS Proxy, Cloud SQL Managed Connection Pooling, Azure built-in PgBouncer) can
  replace the in-cluster pgbouncer if they meet the same settings; v1 ships the in-cluster one
  everywhere because it is the configuration we have proven.

### 5.4 Read replicas

Out of scope for v1. The design keeps reads and writes on one pooled DSN; a later
`BURROW_POSTGRES_READ_URL` can route list/view reads that tolerate lag.

---

## 6. Running many replicas

### 6.1 What must be true for a replica to be stateless

| Concern | Single PocketBase | burrowDB |
|---|---|---|
| Data | `pb_data/data.db` | PostgreSQL |
| Logs | `pb_data/auxiliary.db` | aux database |
| Files | `pb_data/storage` | object storage (P14) or an RWX volume |
| Encryption of settings | `PB_ENCRYPTION_KEY` env | same; **must be identical on every replica** (doctor checks) |
| Realtime clients | in memory | per replica + bridge (P6) |
| Collection/settings cache | in memory | reloaded on change (P7) |
| Crons | in process | leases (P11) |
| Rate limiter | in memory | shared (P12) |
| Backups | file copy | `pg_dump` with a cluster lock (P13) |

### 6.2 Realtime across replicas

- Each replica keeps its own SSE clients. A record change is published with `NOTIFY` on a shared
  channel; every replica evaluates subscriptions and API rules for its own clients.
- Tables: `_realtimeChannels` (one row per replica, heartbeat every 5 s, valid 20 s),
  `_realtimeClients` (subscriptions), `_realtimeOverflow` (UNLOGGED, payloads over 7,000 bytes, kept
  2 minutes). Auth records are never put in a NOTIFY payload.
- Delivery: batched (5 ms window, up to 256 KB / 500 events), bounded per-client queue (256 events,
  10 s send timeout), LISTEN liveness probe every 30 s plus TCP keepalive, re-announce after a lapse.
- Measured: a client on a killed replica reconnects in about 5 s and can miss events sent during that
  gap; clients on surviving replicas miss nothing; a rolling restart with preStop drains cleanly.
- A committing transaction that notifies is serialised cluster-wide by PostgreSQL. Fine for
  thousands of writes per second; documented as the scaling limit of the bridge.

### 6.3 What clients must do

Refetch the data a page shows when the SDK fires `PB_CONNECT` after a reconnect. burrowDB ships
`@burrowdb/realtime-helpers` (a 30-line wrapper for the JS SDK) and documents the pattern. A replay
log is a non-goal for v1; logical-replication-based realtime (which also sees writes made outside the
API) is a v2 option.

### 6.4 Migrations and startup

- `burrow migrate` runs system and app migrations once, on the direct DSN, under
  `pg_advisory_lock`, with `lock_timeout=60s`, then tells the poolers to `RECONNECT` (drops stale
  plans).
- In Kubernetes it is a Helm pre-install/pre-upgrade Job with inline env (never a ConfigMap the
  same release is still updating). API and worker pods run with `BURROW_RUN_MIGRATIONS=false` and stay
  not-ready while a registered migration is unapplied.
- Migrations must be additive in one release (expand, then contract in a later release), because old
  and new replicas overlap during a rolling update. `burrow lint-migrations` flags drops and renames.

### 6.5 Hooks on many replicas

A hook runs in the replica that handles the request or event, exactly once per event. What changes is
anything a hook keeps in process memory (`$app.store()`, Go globals): it is per replica. burrowDB adds:

- `$burrow.lock(name, fn)` / `cluster.Lock(ctx, name, fn)`: a cross-replica mutex on Postgres
  (lease rows, no advisory locks, so it is pooler-safe).
- `$burrow.kv`: a small shared key/value table for state hooks used to keep in memory.
- `$burrow.afterCommit(fn)`: run side effects only after the transaction commits (never start a
  goroutine on a transaction's `e.App`).

### 6.6 Cron leases (P11)

One row per job in `_cronLeases`. A replica claims the due minute slot with compare-and-set, holds
the lease with a heartbeat every TTL/3 (TTL = half the period, 20 s to 2 min), releases it on
shutdown. A job fires once per slot even with clock skew up to the TTL. Known limit carried over:
losing the lease mid-run does not cancel the job; jobs should be idempotent. Metrics:
`burrow_cron_runs_total{job,result}`, `burrow_cron_duplicate_total`.

### 6.7 Outage behaviour

- Database or pooler unreachable → **503** with `Retry-After`, never a misleading 400/403/404.
  Reads retry for up to `BURROW_READ_RETRY_BUDGET` (3 s). Writes are not retried by the server.
- Measured on a managed database reboot: no replica restarts, clients see only 503s during the
  outage, full recovery without intervention.

### 6.8 Lifecycle

- `/livez` (process up), `/readyz` (DB reachable, migrations applied, not draining).
- preStop: create the drain file, sleep 15 s (load balancer deregistration), then graceful shutdown
  with `BURROW_SHUTDOWN_TIMEOUT=25s`; `terminationGracePeriodSeconds=60`. Rolling update with
  `maxSurge=1, maxUnavailable=0`, topology spread across zones.

---

## 7. Files and object storage

- `replicas = 1`: local disk is allowed (as in PocketBase).
- `replicas > 1`: object storage is required; `burrow serve` refuses local storage when it detects
  peers in `_realtimeChannels`.
- P14 adds storage drivers that use the platform's ambient identity, because static keys are often
  forbidden by policy (we hit this on AWS):

| Cloud | Driver | Identity |
|---|---|---|
| AWS | S3 | IRSA / EKS Pod Identity / instance role; static keys optional |
| GCP | GCS (native API) | Workload Identity |
| Azure | Blob Storage (native API) | Workload Identity |
| Local / any | S3-compatible (MinIO, R2, Ceph) | static keys |

- An RWX volume (EFS, Filestore, Azure Files) remains a supported fallback (`storage.mode=volume`):
  it is what moved 580 GB of existing files without changing the app.
- `burrow migrate files` copies `pb_data/storage` into object storage (parallel, resumable).

---

## 8. Optional Redis

Not required. If `BURROW_REDIS_URL` is set, the rate limiter (P12) and `$burrow.kv` use Redis instead
of Postgres, with a circuit breaker (3 failures → 5 s fallback to Postgres). Recommended only above
roughly 5,000 rate-limited requests per second.

---

## 9. Backups and restore

- P13 reimplements PocketBase's Backups API on PostgreSQL: `pg_dump --format=custom` of the data and
  aux databases plus a manifest, written to the configured storage under `backups/`. Scheduled
  backups use the existing settings and run once per cluster (P11). Restore (`burrow restore` or the
  dashboard) runs `pg_restore` into fresh databases, then switches the app with a rolling restart.
- Cloud installs also turn on the provider's snapshots and point-in-time recovery: RDS automated
  backups (7 days), Cloud SQL PITR, Azure Flexible Server backups. The runbook `restore-drill.md`
  (measured on AWS: about 13 min RTO, about 4.5 min RPO) is part of the docs.

---

## 10. Migrating from SQLite PocketBase

`burrow migrate-from-sqlite` (from the production migrator):

1. `preflight`: NUL bytes and invalid UTF-8 in text, Go `time.String()` values in date columns,
   empty autodates, SQLite-only view SQL, Litestream tables.
2. `snapshot`: online, read-only `VACUUM INTO` copy of the live database.
3. `schema` → `copy` (batched, parallel key ranges, resumable) → `indexes` (deferred, then ANALYZE)
   → `verify` (row counts and canonical checksums per table).
4. `apidiff`: run the old and new servers side by side and compare N API responses.
5. `files`: copy storage into object storage.
6. Cutover runbook: freeze writes, final snapshot, copy, verify, switch. Measured: 2.7 GB / 435k rows
   in about 3.5 minutes; total downtime about 19 minutes. Planning numbers are in the runbook.
7. `export`: burrowDB → SQLite, for rollback. Refuses to drop data it cannot place.

Flags carried over: `-empty-autodate=fail|updated|epoch`, `-json-nul=replace|fail`,
`-allow-conversion table.column`, `-parallel`, `-resume`, `-strict`.

---

## 11. Deploy kit

### 11.1 `burrow up` targets

| Command | What it creates | Postgres | Pooler | Files | LB |
|---|---|---|---|---|---|
| `burrow up local` | Docker Compose project | postgres:17 container | pgbouncer | MinIO | nginx (no stickiness) |
| `burrow up kind` | kind cluster + Helm | CloudNativePG cluster | pgbouncer | MinIO | ingress-nginx |
| `burrow up k8s` | Helm into the current context | CloudNativePG, or `--postgres-url` | pgbouncer | MinIO, or `--s3-*` | Service / Ingress / Gateway API |
| `burrow up aws` | VPC, EKS, RDS, S3, IRSA, Helm | RDS PostgreSQL 17 | pgbouncer | S3 | NLB |
| `burrow up gcp` | VPC, GKE Autopilot, Cloud SQL, GCS, WI, Helm | Cloud SQL PG 17 (private IP) | pgbouncer | GCS | GCLB / NEG |
| `burrow up azure` | VNet, AKS, Flexible Server, Blob, WI, Helm | Azure DB for PostgreSQL 17 | pgbouncer | Blob | Azure LB |

Common flags: `--replicas`, `--workers`, `--size small|medium|large`, `--domain`, `--allow-cidr`,
`--existing-cluster`, `--existing-postgres-url`, `--dry-run`, `--yes`. `burrow down <target>` removes
what `up` created (keeps databases and buckets unless `--delete-data`). `burrow up` prints the URL, the
dashboard link, and how to get the superuser login without echoing a secret.

- Cloud targets run **OpenTofu or Terraform** (whichever is installed) on the modules in
  `deploy/terraform/`, always showing the plan and asking before applying (`--yes` for CI).
- Every cloud target supports `--existing-cluster` (skip the cluster, create database and storage) and
  `--existing-postgres-url` (skip the database).
- State: local by default (`~/.burrow/<name>/`), with `--state-backend s3|gcs|azurerm` for teams.

### 11.2 Helm chart `charts/burrowdb`

Self-contained (no private dependencies):

- `api` Deployment + HPA (CPU 70%, 2–10), PDB (`minAvailable: 1`), topology spread, probes, preStop.
- `worker` Deployment (1–2) + PDB.
- `pgbouncer` Deployment ×2 + Service + PDB + ConfigMap + userlist Secret; optional exporter sidecar.
- `migrate` Job (pre-install/pre-upgrade hook, inline env, `backoffLimit: 0`, `activeDeadlineSeconds:
  1800`). On first install the Secret it needs is created by a lower hook weight.
- Optional subcharts/CRs: CloudNativePG `Cluster` (`postgres.mode=cnpg`), MinIO (`storage.mode=minio`).
- Secrets: plain Secret, existing Secret, or ExternalSecret (`secrets.mode=plain|existing|external`).
- ServiceMonitor, PrometheusRule (alerts in 12.2), Grafana dashboard ConfigMap, NetworkPolicy.
- Cloud identity annotations: IRSA role ARN, GCP service account, Azure client ID.
- `values-{local,aws,gcp,azure}.yaml` profiles; `--set size=` presets.
- `helm test` runs the smoke suite from section 13.2 against the release.

### 11.3 Terraform modules

| Module | Creates | Notes from production |
|---|---|---|
| `aws` | VPC (or existing), EKS + managed node groups + cluster autoscaler, RDS PG 17 (gp3, encrypted, PI, deletion protection, parameter group from 5.1), S3 bucket + IRSA role, Secrets Manager entries, CloudWatch alarms (10), SNS | `aws login` creds are not read by the provider: CLI exports them; the plan aborts if it would replace a tainted database |
| `gcp` | VPC, GKE Autopilot, Cloud SQL PG 17 (private IP, PITR, flags from 5.1), GCS bucket + Workload Identity binding, Secret Manager | |
| `azure` | VNet, AKS (workload identity on), Azure DB for PostgreSQL Flexible Server (private access, server params), Storage account + container + federated identity, Key Vault | |

Each module outputs the values the Helm release needs; the CLI wires them. Multi-AZ/HA database is a
flag (`ha=true`), off by default for cost.

---

## 12. Observability

### 12.1 Metrics and logs

Prometheus on `:9090/metrics` (separate port): HTTP by route and status, DB pool waits, read retries,
503s by cause, realtime clients/bridge lag/overflow/dropped, cron runs and duplicates, rate-limit
hits, JSON NUL scrubs, backup age. Structured JSON logs; request logs also in the aux DB as in
PocketBase. Optional OpenTelemetry traces (`BURROW_OTEL_ENDPOINT`).

### 12.2 Alerts (PrometheusRule and cloud alarms)

Replicas below minimum; 5xx/503 ratio; DB pool waiting; pgbouncer `cl_waiting` and saturation;
realtime bridge heartbeat lapse; cron duplicate fire; cron job missing; backup older than 26 h;
database storage, CPU, memory, connection count near the ceiling.

### 12.3 Runbooks

`docs/runbooks/`: cutover-from-sqlite, rollback-to-sqlite, pooler-saturation, database-failover,
replica-rollout, restore-drill, duplicate-cron, realtime-bridge-lapse, connection-budget.

---

## 13. Testing

### 13.1 Engine

- **The upstream PocketBase test suite on PostgreSQL** (fondoger's adapted tests, restored), sharded
  in CI, on PostgreSQL 15, 16 and 17, through pgbouncer and direct. Test DBs are cloned from
  templates per test, as in the production harness.
- Patch-specific tests: bridge, read retry, 503 mapping, exec mode, leases, rate limiter, backups,
  storage drivers (MinIO, fake GCS, Azurite), optimistic concurrency.
- Pooler conformance: additive migration under load through pgbouncer, aborted-transaction recovery,
  prepared-statement churn.

### 13.2 Scale-out end-to-end (`test/e2e`, runs against `local` and `kind`)

1. CRUD, filters, expand, batch, auth (password, OTP, OAuth2 against a mock), files and thumbs.
2. Realtime: subscriber on replica A, writes on replica B and vice versa, all events in order.
3. Collection and settings change on A, visible on B within 1 s.
4. Cron fires once per slot across 3 replicas over 5 minutes; JS `cronAdd` too.
5. Rate limit holds cluster-wide.
6. Kill a replica under load: no 5xx except the killed replica's in-flight requests; SSE reconnects.
7. Rolling update under load: zero HTTP errors.
8. Restart Postgres / pgbouncer: only 503s during the outage, recovery without restarts.
9. Backup → restore round trip.
10. Migrate a sample SQLite PocketBase in, `apidiff` zero diffs, export back out.

### 13.3 Cloud modules

`tofu validate`, `tflint`, `checkov` and `tofu plan` against mocked providers in CI. Live runs on a
real account are manual (`make e2e-aws` etc.) until accounts are provided; AWS settings come from the
proven production configuration.

### 13.4 CLI, MCP and skills

Golden tests for CLI JSON output; MCP protocol tests (initialize, tools/list, every tool against a
local stack); a skill lint (frontmatter, links, commands exist).

---

## 14. Agents: CLI, MCP and skills

### 14.1 CLI as a data client

Every command supports `--output json` (default when stdout is not a TTY) and stable exit codes.

```text
burrow login [--url URL]                 superuser or user auth; token kept in the OS keychain
burrow status | doctor | logs [--follow] cluster health, prerequisites, server/request logs
burrow collections list|get|apply|diff   schema as code (JSON/YAML), dry-run diffs
burrow records list|get|create|update|delete <collection> [--filter --sort --expand --page]
burrow files upload|download|url
burrow realtime watch <collection>[/id]  stream events as NDJSON
burrow backup create|list|download|restore
burrow migrate | lint-migrations | migrate-from-sqlite | migrate files
burrow scale api=N worker=M              (k8s targets)
```

Secrets: `BURROW_URL`, `BURROW_TOKEN`, or the keychain entry from `burrow login`. The CLI never prints
a token; `burrow token` writes one only to a pipe or file.

### 14.2 MCP server

`burrow mcp` speaks MCP over stdio (and `--http :8765` for streamable HTTP). It uses the same
settings and permissions as the CLI; a non-superuser token sees only what the collection API rules
allow.

| Area | Tools |
|---|---|
| Cluster | `status`, `doctor`, `logs_search`, `request_logs`, `metrics_snapshot` |
| Schema | `collections_list`, `collection_get`, `collection_create`, `collection_update`, `collection_diff`, `collection_delete`* |
| Records | `records_list` (filter/sort/expand/page), `record_get`, `record_create`, `record_update`, `record_delete`*, `records_count` |
| Auth | `users_list`, `user_create`, `auth_methods`, `impersonate_token`* |
| Files | `file_upload`, `file_url` |
| Realtime | `realtime_sample` (collect events for N seconds) |
| Ops | `backup_create`, `backups_list`, `backup_restore`*, `migrate_status`, `scale`* |
| Help | `filter_syntax`, `rules_explain` (explain an API rule against a record) |

Tools marked * change or destroy data and require `confirm: true`; `--read-only` disables every
writing tool. Results are size-capped with pagination hints.

### 14.3 Skills and plugin

`skills/` (installed with `burrow skills install`, or by adding the repo as a Claude Code plugin
marketplace; also readable by Codex, Cursor, Copilot and Gemini CLI via `AGENTS.md`):

| Skill | Purpose |
|---|---|
| `burrow-setup` | install the CLI, choose a target, `burrow up`, verify, get credentials safely |
| `burrow-connect-app` | point a JS/Dart/Go app at burrowDB; realtime refetch-on-reconnect; env-only secrets |
| `burrow-schema-and-data` | model collections and rules as code, query and change data via CLI/MCP |
| `burrow-migrate-from-pocketbase` | the SQLite cutover with preflight, verify, apidiff and rollback |
| `burrow-operate` | status, logs, scaling, backups/restore, upgrades, incident runbooks |
| `burrow-hooks-at-scale` | writing hooks that are correct on many replicas (locks, kv, afterCommit, idempotent crons) |

Rules shared by all skills: never ask for or print a secret; show infrastructure commands before
running them; ask before anything that costs money or deletes data.

`.claude-plugin/plugin.json` registers the MCP server (`burrow mcp`, env `BURROW_URL`,
`BURROW_TOKEN`) and the skills; `.claude-plugin/marketplace.json` lists the plugin.
`docs/guide/coding-agents.md` has the paste-in setup prompt.

---

## 15. Lessons carried over from production

| Lesson | Where it lives |
|---|---|
| LISTEN needs a direct connection behind a transaction pooler | 5.2, CLI refuses the misconfiguration |
| pgx named statements break pgbouncer after an aborted tx; use `cache_describe` | P5 |
| `describe_exec` cannot go through the pooler; only the migrate step uses it, on the direct DSN | 6.4 |
| `jit=off` | 5.1, every module |
| `lock_timeout` belongs on the role, not the parameter group | 5.1 |
| Collation C or sorts/uniques differ from SQLite | P10 |
| Comparing `''` with timestamp/bool/json columns aborts the tx (25P02); a swallowed error became a 400 | P4 + P8 tests |
| jsonb rejects `\u0000`; text columns too | P16, migrator preflight |
| Go `time.String()` dates in real data | migrator preflight |
| Litestream tables in SQLite files | migrator skips them |
| Migrate Job must not read a ConfigMap the same release is updating | 11.2 inline env |
| First install: the Secret must exist before the pre-install Job | 11.2 hook weights |
| No preStop → connection resets on rolling restart | 6.8 |
| PDB held a node replacement; helper pods evicted by Karpenter drift | chart sets PDBs carefully; jobs annotated `do-not-disrupt` |
| Static S3 keys blocked by policy | P14 ambient identity |
| `aws login` creds not read by Terraform; a cut-short apply tainted the DB | CLI exports creds, refuses DB replacement |
| Name collisions with other releases' Services (`pgbouncer`) | chart prefixes every name with the release |
| 503, not 400/403, during DB outages; final status in the request log | P8 |
| Clients must refetch on reconnect | 6.3 |

---

## 16. Security

- TLS to the database by default (`sslmode=require`, `verify-full` where the CA is known).
- Least-privilege roles: runtime role cannot create databases or roles.
- Secrets only in Secret Manager/Key Vault/Secrets Manager or Kubernetes Secrets; never in values
  files committed to git; CLI and MCP never print secrets.
- NetworkPolicy: only API/worker reach pgbouncer; only pgbouncer, API (LISTEN) and migrate reach
  PostgreSQL egress.
- Supply chain: signed images (cosign), SBOM, SLSA provenance via GoReleaser; Dependabot.
- Telemetry: none by default (opt-in only).

---

## 17. Roadmap after v1

1. Read replicas for lag-tolerant reads.
2. Realtime from logical replication (sees writes made outside the API; enables replay).
3. Multi-project control plane (many burrowDB apps per cluster, per-project DB, quotas).
4. Postgres-native features exposed as field types: full-text search, pgvector.
5. Managed pooler support (RDS Proxy, Cloud SQL pooling) as first-class options.

---

## 18. Build order (one PR, one release)

| Step | Deliverable | Proof |
|---|---|---|
| 1 | Repo scaffolding, licences, governance docs, CI skeleton | CI green |
| 2 | `engine/` subtree at v0.40.6 + patches P1–P10, P16, P17 ported from production, upstream tests restored | upstream suite green on PG 17 |
| 3 | `cmd/burrow serve` with roles, leases (P11), readiness, drain | unit + PG tests |
| 4 | P12 rate limiter, P13 backups, P14 storage drivers, P15 optimistic concurrency | tests per patch |
| 5 | Compose stack + `burrow up local` | e2e 13.2 on local |
| 6 | Helm chart + `burrow up kind` / `k8s` | e2e 13.2 on kind, `helm test` |
| 7 | Terraform aws/gcp/azure + `burrow up <cloud>` | validate/lint/plan in CI |
| 8 | Migrator (`migrate-from-sqlite`, `export`, `apidiff`) | round trip in e2e |
| 9 | CLI data client + MCP server | golden + protocol tests |
| 10 | Skills, plugin manifests, docs guide | skill lint, docs build |
| 11 | PG 15/16 matrix, release pipeline (GoReleaser, images, install.sh) | release dry run |

## 19. Open questions

1. A hosted documentation site (for example GitHub Pages) next to the guides in `docs/guide`.
2. Whether to offer P4/P6/P11/P13 upstream to PocketBase or fondoger (likely declined upstream:
   the maintainer has said PocketBase will stay SQLite-only).
3. Who owns the GCP and Azure live tests once accounts exist.
