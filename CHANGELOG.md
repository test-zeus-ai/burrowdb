# Changelog

All notable changes to burrowDB are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.3] - 2026-12-22

Fewer database round trips, with the same API behaviour.

**Before you upgrade:** a pgbouncer that you run yourself must be 1.22 or later. The compose stack and the Helm chart
ship 1.26.2.

### Security

- pgbouncer 1.26.2 (from 1.24.1) in the compose stack and the Helm chart. It fixes several CVEs, among them
  CVE-2026-145683, which let a client run SQL as another user in transaction pooling, the mode burrowDB uses.
- vite 8.2.6 for the dashboard sources. The flaw (GHSA-p4f5-76q4-ffq7) is in the development server only; the
  dashboard in the binary is not affected.

### Changed

- Realtime: one write no longer runs an access query per subscriber. Subscribers whose API rule or filter
  check has the same inputs share one query for that write.
- The same request now sends PostgreSQL the same statement text (create rules, multi-match filters, and
  joins that apply another collection's list rule), so its cached description is reused.
- A replica that starts or reconnects loads the auth records of remote realtime clients in batches instead
  of one query per client.
- Dependencies: Alpine 3.25, newer `golang.org/x` modules, MCP Go SDK 1.9.1, mimetype 1.4.17.

### Fixed

- A connection that was in use while a collection changed no longer runs its cached statements with the old column
  types ("operator does not exist: text = numeric"), in a transaction too. It forgets them before its next use, and
  outside a transaction such a statement is tried once more.
- The realtime bridge heartbeat no longer spins on a CPU core while the database is closed.
- A refresh of the remote realtime clients that is cut short by a connection error no longer drops the clients
  it had not read yet.

## [0.1.2] - 2026-12-05

Cron jobs get stronger guarantees against running twice.

### Added

- `BURROW_CRON_EXCLUSIVE`: cron jobs listed here (or `*` for all) also hold a PostgreSQL advisory lock
  while they run, so a run never starts while the previous one is still going, even if that run lost
  its lease because its worker was slow, frozen or short of database connections.
- `BURROW_CRON_LEASE_TTL`: the cron lease TTL, `2m` by default, at least `30s`.
- A worker that loses a cron lease while the job is still running logs `cron lease lost` and counts it in
  the new `burrow_cron_lease_lost_total` metric.

### Docs

- [What the lease does not promise](https://test-zeus-ai.github.io/burrowdb/guide/architecture/#what-the-lease-does-not-promise):
  missed ticks, lost leases, exclusive jobs, and why a database failover needs a synchronous standby.

## [0.1.1] - 2026-12-05

The engine moves to PocketBase v0.40.6 and burrowDB moves to the MIT License.

### Changed

- The engine is now PocketBase v0.40.6 (from v0.40.5): extra bucket path escape checks in the local
  filesystem, a cap on thumbnail source size (`PB_THUMBS_MAX_SOURCE_PIXELS`, default 262,144,000 pixels)
  to reduce the risk of running out of memory, newer goja and `golang.org/x` modules, and small dashboard
  fixes. PocketBase's new `update` command is included in the engine but `burrow` does not expose it.
- burrowDB is now licensed under the MIT License, the same as PocketBase. Version 0.1.0 was released
  under Apache-2.0.
- Dependencies: pgx 5.13, pgbouncer 1.24.1, Alpine 3.24, newer `golang.org/x` modules, goja and regexp2.
  PostgreSQL major versions are no longer proposed by Dependabot (a major needs `pg_upgrade` and a
  matching `pg_dump`), and the dashboard's packages follow PocketBase releases.

### Docs

- [Using the PocketBase docs](https://test-zeus-ai.github.io/burrowdb/guide/pocketbase-docs/): every
  PocketBase docs page and whether it applies to burrowDB as written.
- An [FAQ](https://test-zeus-ai.github.io/burrowdb/guide/faq/), a title and description on every docs
  page, and a social card for link previews.

## [0.1.0] - 2026-12-05

First public release: PocketBase v0.40.5 on PostgreSQL 15 to 17, with API replicas behind a load balancer,
realtime across replicas, cron once per cluster, S3 files and backups, and `burrow up` for a laptop,
Kubernetes, AWS, Google Cloud and Azure.

### Docs

- A documentation site (GitHub Pages) with a PocketBase compatibility page, a tutorial with screenshots
  and a subtitled walkthrough video.

### Fixed (CLI)

- `burrow backups create` prints the backup's name.
- `burrow records list --fields` picks the table columns; tables align and drop columns no row has.
- `burrow up local --replicas N` keeps PostgreSQL and the running replicas instead of recreating every
  container.

### Security (deploy kit, from the v0.1 review)

- burrowDB connects as an ordinary role (`LOGIN CREATEDB`, owner of its databases), never a superuser,
  in the Compose stack, the bundled chart PostgreSQL and the Terraform modules. The chart's
  `db-bootstrap` init container creates the role and databases with `postgres.admin.*`. A Compose or
  kind volume created by an earlier build still has `burrow` as its superuser: recreate it
  (`burrow down local`, then remove the `burrowdb_pgdata` volume).
- The chart: `secrets.mode: explicit` for Argo CD, Flux and `helm template` (generates nothing),
  `encryptionKeyExistingSecret`, `postgres.admin.existingSecret`, a checksum that no longer changes on
  every render, `service.annotations`/`loadBalancerSourceRanges`/`externalTrafficPolicy`, pod security
  contexts for every pod (Pod Security `restricted`), a read-only root filesystem for burrow
  containers, topology spread, a pgbouncer PodDisruptionBudget, `BURROW_ALLOW_CREATE_DATABASE=false`
  and `BURROW_SHUTDOWN_TIMEOUT` on API and worker pods, scheduled backups only with S3,
  `values.schema.json`, a `helm test`, digest-pinned images, names kept within Kubernetes limits.
- The Terraform modules: an internal load balancer by default (`public_lb`, `lb_source_ranges`), a
  Kubernetes API allow-list (`api_allowed_cidrs`), `deletion_protection` and `force_destroy_bucket`
  variables, a unique final snapshot id, S3 versioning and an HTTPS-only bucket policy, GCS
  versioning, `jit=off` and `idle_in_transaction_session_timeout` on every cloud, optional Azure
  zone-redundant HA, `pgcrypto` allow-listed on Azure, and image references with registry ports and
  digests.
- CI: actions pinned by commit SHA, kubeconform, `terraform fmt`, shellcheck; Dependabot; a tag-only
  release workflow that publishes a signed multi-arch image and binaries with SBOMs.

### Added

- **Engine**: PocketBase v0.40.5 on PostgreSQL, built on the PostgreSQL port in fondoger/pocketbase,
  with PocketBase's test suite adapted to PostgreSQL. The changes against upstream are listed in
  [engine/PATCHES.md](engine/PATCHES.md).
- **Roles**: `BURROW_ROLE=all|api|worker`. `api` serves HTTP and realtime and never runs crons;
  `worker` runs crons and answers only health and metrics.
- **Cron leases**: every cron job (built-in, Go and `cronAdd`) fires once per tick across the cluster,
  claimed in `_burrowCronLeases`.
- **Realtime across replicas** over PostgreSQL `LISTEN`/`NOTIFY`, with collection and settings changes
  reloaded on every replica.
- **Health**: `/livez`, `/readyz` (database reachable, migrations applied, not draining) and
  `/metrics` (Prometheus text).
- **Migrate step**: `burrow migrate` applies migrations once under a PostgreSQL advisory lock, asks each
  pgbouncer to `RECONNECT` after a schema change, and writes settings and the first superuser from
  `BURROW_*` variables.
- **Backups** on PostgreSQL through the usual Backups API: `pg_dump` archives, one backup at a time
  across the cluster, restore by database swap.
- **Database outages** answer 503; reads retry for up to `BURROW_READ_RETRY_BUDGET` (3 s).
- **Deploy kit**: `burrow up local | kind | k8s | aws | gcp | azure` and `burrow down`; Docker Compose
  stack, Helm chart, Terraform modules for AWS, GCP and Azure.
- **CLI**: `login`, `status`, `doctor`, `collections`, `records`, `files`, `realtime watch`, `sql`,
  `api`, `settings`, `logs`, `backup`.
- **MCP server**: `burrow mcp` over stdio or streamable HTTP; write tools need `confirm=true`;
  `--read-only`.
- **Agent skills** and a Claude Code plugin: `burrow-setup`, `burrow-connect-app`,
  `burrow-schema-and-data`, `burrow-migrate-from-pocketbase`, `burrow-operate`,
  `burrow-hooks-at-scale`.
- **Migration from PocketBase**: `burrow migrate-from-pocketbase` (preflight, schema, copy, indexes,
  verify, apidiff, files) and the way back, `burrow export-to-sqlite` with `verify-sqlite`.

### Known limits

- The AWS, GCP and Azure Terraform modules pass `terraform validate` but have not been applied against
  real accounts.
- Rate limits count per replica.
- The image is not published yet; use `burrow up ... --source .`.
