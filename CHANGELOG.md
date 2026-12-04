# Changelog

All notable changes to burrowDB are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.0] - unreleased

The first version. Not released yet.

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
