# Roadmap

Where burrowDB is and where it is going. The design record is [docs/DESIGN.md](docs/DESIGN.md); what
ships is in the [changelog](CHANGELOG.md). Dates are not promised. To propose or pick up an item, open
or comment on an issue first.

## Done (in the code today)

| Area | What |
| --- | --- |
| Engine | PocketBase v0.40.6 on PostgreSQL 15+ (from fondoger/pocketbase), with the upstream test suite running on PostgreSQL; filter and sort parity with SQLite; pgbouncer-safe statement mode; 503 with read retry while the database is unavailable; C-collation databases created on first start ([engine/PATCHES.md](engine/PATCHES.md)) |
| Cluster | Roles `all`, `api`, `worker`; cron jobs once per cluster through `_burrowCronLeases`; realtime across replicas over `LISTEN`/`NOTIFY`; collection and settings changes reloaded on every replica; `/livez`, `/readyz`, `/metrics`; graceful shutdown timeout |
| Migrate step | `burrow migrate` under an advisory lock on the direct connection, pgbouncer `RECONNECT` after a schema change, settings and first superuser from `BURROW_*` variables |
| Backups | The Backups API and dashboard page on PostgreSQL: `pg_dump` of both databases in the usual zip, one backup at a time across the cluster, restore by database swap |
| Deploy | `burrow up local` (Docker Compose with nginx, pgbouncer, MinIO), `burrow up kind`, `burrow up k8s` (Helm chart), `burrow up aws/gcp/azure` (Terraform, plan by default) |
| Client | JSON-first CLI for records, collections, files, realtime, SQL, settings, logs, backups and raw API calls; `status` and `doctor` |
| Agents | `burrow mcp` (stdio or streamable HTTP, `confirm=true` gate, `--read-only`), six agent skills, the Claude Code plugin |
| Migration | `burrow migrate-from-pocketbase` (preflight, schema, copy, indexes, verify, apidiff, files) and `burrow export-to-sqlite` with `verify-sqlite` |

## Done in 0.1.0

- The image at `ghcr.io/test-zeus-ai/burrowdb` and signed binaries for Linux, macOS and Windows.
- CI: unit tests on PostgreSQL 17 with pgbouncer, `helm lint`, kubeconform, `terraform validate`, the
  image build.
- A public repository with a documentation site.

## Before 0.2.0

- Run the engine suite on PostgreSQL 15, 16 and 17 and the cluster end-to-end suite in CI. Today they run
  locally (see AGENTS.md).

- Apply the AWS, GCP and Azure modules against real accounts and fix what that finds. Today they only
  pass `terraform validate`.

## Next

**Cluster behaviour**

- A cluster-wide rate limiter. Today PocketBase's limiter counts per replica.
- Server-side optimistic concurrency on record updates. Today `burrow records update --if-updated` is a
  client-side check.
- Helpers for hooks on many replicas: a cross-replica lock, a shared key/value store, and "after commit"
  side effects ([Hooks at scale](docs/guide/hooks-at-scale.md)).
- Refuse local file storage when more than one replica is running (today the server logs a warning
  and `burrow doctor` flags it).

**Deploy and operations**

- Workload identity for files on the clouds (IRSA on AWS, Workload Identity on GCP) instead of static
  keys, and a native Azure Blob driver instead of in-cluster MinIO.
- A ServiceMonitor, alert rules and a Grafana dashboard in the chart; more metrics (realtime bridge,
  read retries, 503s).
- A migrate Job as a Helm hook as an alternative to the migrate init container.
- Managed poolers (RDS Proxy, Cloud SQL and Azure built-in pooling) as first-class options.
- TLS out of the box in the cloud modules (an Ingress controller and cert-manager), so a public endpoint
  never needs the plain-HTTP load balancer.
- Remote Terraform state created by `burrow up` (an encrypted bucket with locking) instead of local state.
- A published Helm chart repository (OCI on GHCR), signed like the image.

**Later**

- Read replicas for lag-tolerant reads.
- Realtime from logical replication (sees writes made outside the API; allows replay).
- PostgreSQL features as field types: full-text search, pgvector.
