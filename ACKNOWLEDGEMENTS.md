# Acknowledgements

burrowDB stands on other people's work. Most of what makes it useful was built by them.

## PocketBase

[PocketBase](https://pocketbase.io) ([github.com/pocketbase/pocketbase](https://github.com/pocketbase/pocketbase))
is an open-source backend in one file: a database, auth, realtime subscriptions, file storage, an admin
dashboard, and Go and JavaScript hooks. It was created by **Gani Georgiev** and is maintained by him and
its contributors under the MIT License.

burrowDB is a fork of PocketBase. The REST API, the realtime protocol, the dashboard, the collection
model, the auth flows, the hook system, the migrations and the JS and Dart SDKs you use with burrowDB are
PocketBase's. burrowDB changes where the data lives (PostgreSQL) and how many processes can serve it.
Everything else is Gani's design, and the reason burrowDB exists is that PocketBase is so good to build on.

PocketBase is deliberately a single-node SQLite application, and that is the right choice for most apps.
burrowDB is not a criticism of that choice. If one PocketBase process serves your app well, keep using it.

The engine in `engine/` is PocketBase v0.40.5 with the patches listed in
[engine/PATCHES.md](engine/PATCHES.md). Its license is in [engine/LICENSE.md](engine/LICENSE.md).

If burrowDB is useful to you, please consider supporting PocketBase; see <https://pocketbase.io>.

## fondoger/pocketbase

[fondoger/pocketbase](https://github.com/fondoger/pocketbase) is the PostgreSQL port of PocketBase by
**fondoger** and its contributors, under the MIT License. It did the hard part first: the PostgreSQL
driver and connection setup, the dialect and DDL changes, the SQLite function shims (`hex`,
`randomblob`, `json_valid`, the `nocase` collation and others), the PostgreSQL view-schema inference,
the PostgreSQL adaptation of PocketBase's test suite, and the first realtime bridge over
`LISTEN`/`NOTIFY`.

burrowDB's engine applies that port to PocketBase v0.40.5 and builds the clustering work on top of it.
Without it, burrowDB would have taken much longer to exist.

## dbx

[pocketbase/dbx](https://github.com/pocketbase/dbx), a fork of ozzo-dbx by **Qiang Xue**, is the query
builder PocketBase uses. burrowDB carries a small fork of v1.12.0 in `dbx/` (MIT, license in
[dbx/LICENSE](dbx/LICENSE)); the changes are listed in [engine/PATCHES.md](engine/PATCHES.md).

## Other open-source software

burrowDB runs on, or ships configuration for:

- [PostgreSQL](https://www.postgresql.org) and its client tools (`pg_dump`, `pg_restore`).
- [pgx](https://github.com/jackc/pgx), the PostgreSQL driver for Go.
- [PgBouncer](https://www.pgbouncer.org), the connection pooler.
- [MinIO](https://min.io), for S3-compatible storage in local and in-cluster setups.
- [nginx](https://nginx.org), the edge in the local Docker Compose stack.
- [Helm](https://helm.sh), [kind](https://kind.sigs.k8s.io) and [Terraform](https://www.terraform.io).
- [Cobra](https://github.com/spf13/cobra) for the CLI, and the
  [Model Context Protocol Go SDK](https://github.com/modelcontextprotocol/go-sdk) for `burrow mcp`.
- [modernc.org/sqlite](https://gitlab.com/cznic/sqlite), which reads and writes SQLite files during
  migration and export.

Their licenses are in their own repositories and in the Go module cache when you build burrowDB.

The license notices burrowDB must carry are in [NOTICE](NOTICE).
