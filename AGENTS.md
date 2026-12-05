# AGENTS.md

Guidance for coding agents (and people) working **on** this repository. To *use* burrowDB from an
agent, see [`skills/`](skills/) and [docs/guide/coding-agents.md](docs/guide/coding-agents.md).

burrowDB is PocketBase on vanilla PostgreSQL with many API replicas: a fork of PocketBase v0.40.6 that
carries the PostgreSQL port from fondoger/pocketbase, plus a `burrow` binary that adds process roles,
cluster-wide cron leases, health endpoints, a migrate step, a CLI, an MCP server and a deploy kit. Read
[docs/guide/architecture.md](docs/guide/architecture.md) before changing how processes talk to each
other or to PostgreSQL.

## Layout

| Path | What |
| --- | --- |
| `cmd/burrow` | `main`: hands the command line to `internal/cli` |
| `internal/cli` | Cobra commands: `up`/`down` (deploy kit), data client (`records`, `collections`, `files`, `realtime`, `sql`, `api`, `settings`, `logs`), ops (`status`, `doctor`, `backup`), `migrate-from-pocketbase`, `export-to-sqlite`, `mcp`, `skills`. `serve`, `migrate` and `superuser` pass through to the engine |
| `internal/server` | Turns the engine into a cluster member: `BURROW_*` env handling (`env.go`, `settings_env.go`), roles (`role.go`), cron leases (`lease.go`), `/livez` `/readyz` `/metrics` (`health.go`, `server.go`), the migrate step and pgbouncer `RECONNECT` (`migrate.go`), engine start-up (`run.go`) |
| `internal/mcp` | The MCP server (`burrow mcp`): read tools, and write tools gated by `confirm=true` |
| `internal/migrate` | PocketBase SQLite to PostgreSQL: preflight, schema, copy, indexes, verify, apidiff, export back to SQLite |
| `internal/client` | REST client and stored credentials (`~/.burrow/credentials.json`, or `BURROW_HOME`) |
| `engine/` | The PocketBase fork (Go module `github.com/pocketbase/pocketbase`, MIT). Upstream tag in `engine/UPSTREAM_VERSION`; every change listed in [engine/PATCHES.md](engine/PATCHES.md) |
| `dbx/` | The pocketbase/dbx fork (module `github.com/pocketbase/dbx`, MIT). Upstream tag in `dbx/UPSTREAM_VERSION` |
| `assets.go` | `go:embed` of `skills/`, `deploy/compose`, `charts/burrowdb` and `deploy/terraform` into the binary (used by `burrow up` and `burrow skills install`) |
| `charts/burrowdb` | Helm chart; `values-local.yaml` for kind |
| `deploy/compose` | Docker Compose stack for `burrow up local` |
| `deploy/terraform/{aws,gcp,azure}` | Terraform for `burrow up <cloud>` |
| `skills/`, `.claude-plugin/` | Agent skills and the Claude Code plugin marketplace |
| `test/e2e` | End-to-end tests against a running stack (build tag `e2e`) and `migrate-from-pocketbase.sh` |
| `scripts/pg-test` | PostgreSQL 17 + pgbouncer in Docker for the PostgreSQL-backed tests |
| `scripts/upgrade-engine.sh` | Rebases `engine/` (and optionally `dbx/`) onto a new upstream tag |
| `docs/guide` | User docs. `docs/DESIGN.md` is the design record |

The root module replaces `github.com/pocketbase/pocketbase` and `github.com/pocketbase/dbx` with
`./engine` and `./dbx` (see `go.mod`), so `go install ...@latest` does not work. Build from a checkout.

## Build

```bash
go build -o bin/burrow ./cmd/burrow
docker build -t burrowdb:local .          # the server image (adds pg_dump/pg_restore)
```

## Test

Unit tests (no database needed; PostgreSQL-backed tests skip themselves):

```bash
go vet ./...
go test -race ./internal/...
```

PostgreSQL-backed tests (cron leases, the stale-description retry, the export round trip) and the
engine's own suite need PostgreSQL 17 and pgbouncer. `scripts/pg-test` runs both in Docker:

```bash
scripts/pg-test/up.sh                 # postgres on 127.0.0.1:55433, pgbouncer on :56433
source scripts/pg-test/env.sh         # PB_TEST_POSTGRES_URL, PB_TEST_POSTGRES_DIRECT_URL, ...
go test -race ./internal/...
(cd engine && go test ./...)          # the upstream PocketBase suite, adapted to PostgreSQL
(cd dbx && go test ./...)
scripts/pg-test/down.sh
```

Engine tests that cannot pass on PostgreSQL are skipped with `tests.PGSkip(t, reason)`, which reports
`PG-SKIP: reason`; `grep -rn 'PGSkip(' engine` lists them.

End to end, against a local stack. These tests kill and restart containers: never point them at a stack
you care about.

```bash
burrow up local --source . --replicas 3
E2E_STACK_DIR=~/.burrow/stacks/local go test -tags e2e -v -timeout 30m ./test/e2e
test/e2e/migrate-from-pocketbase.sh /path/to/stock/pocketbase   # PocketBase -> burrowDB -> PocketBase
```

Chart and modules:

```bash
helm lint charts/burrowdb
helm template t charts/burrowdb -f charts/burrowdb/values-local.yaml >/dev/null
(cd deploy/terraform/aws && terraform init -backend=false && terraform validate)   # also gcp, azure
```

## Rules

- **Engine changes are patches.** `engine/` and `dbx/` track upstream. Keep each change small and
  local, mark it with a `burrowDB:` or `PostgreSQL:` comment where it is not obvious, and add or update
  its entry in [engine/PATCHES.md](engine/PATCHES.md) in the same change. Prefer putting new behaviour
  in `internal/` behind an engine hook (as the cron `Guard` does) over growing the fork.
- **Do not reformat or reorganise upstream files.** A whitespace or rename diff in `engine/` makes the
  next upgrade harder for no gain.
- **Upgrading upstream** goes through `scripts/upgrade-engine.sh`, then the full PostgreSQL suite.
  Update `engine/UPSTREAM_VERSION` and `engine/PATCHES.md`.
- **Everything shared lives in PostgreSQL.** A replica may die at any time. Never keep cluster state
  in process memory, on the replica's disk, or in a session lock taken through pgbouncer (transaction
  pooling drops session state). Session-level work (`LISTEN`, advisory locks, DDL) uses the direct
  connection.
- **Migrations are additive within a release.** Old and new replicas run side by side during a rolling
  update.
- **Configuration**: a new `BURROW_*` variable goes into `internal/server/env.go` or
  `settings_env.go` and into [docs/guide/configuration.md](docs/guide/configuration.md). A new Helm
  value goes into `charts/burrowdb/values.yaml` and the same guide.
- **CLI output** is JSON when stdout is not a terminal. Keep field names and exit codes stable
  (`internal/cli/root.go`); agents depend on them.
- **MCP**: a tool that changes data must take `confirm` and refuse without it, and must not be
  registered with `--read-only`.
- **Secrets**: never log, print or commit them. Use placeholders in docs and tests.
- **Docs**: short sentences, concrete commands, and what the user should see. Say plainly what is not
  built or not tested yet.
- **Go**: `gofmt`, `go vet` clean, errors wrapped with context, no `panic` outside start-up.
