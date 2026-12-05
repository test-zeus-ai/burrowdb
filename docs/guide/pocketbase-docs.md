---
title: "Using the PocketBase docs with burrowDB"
description: "Which PocketBase documentation pages apply to burrowDB as written, which need a note, and what differs on PostgreSQL."
---

# Using the PocketBase docs

burrowDB runs PocketBase v0.40.6, so the [PocketBase documentation](https://pocketbase.io/docs/) is the reference
for building your app: collections, rules, auth, files, the SDKs, the REST API and JS hooks. This page lists each
PocketBase docs page and says whether it applies to burrowDB as written. Where it says **as written**, follow the
PocketBase page. Where there is a note, the page applies and the note says what is different. The full list of
differences, with the reasons, is in [burrowDB and PocketBase](compatibility.md).

Two things hold everywhere:

- **Use the burrowDB URL.** Where PocketBase says `http://127.0.0.1:8090`, use your cluster's URL (on
  `burrow up local` it is the same address).
- **Anything you write in SQL is PostgreSQL.** Filters and rules are translated for you; raw SQL in hooks, view
  queries and the SQL console is not. See [Raw SQL is PostgreSQL](compatibility.md#raw-sql-is-postgresql).

## Build your app

| PocketBase page | Applies | burrowDB note |
| --- | --- | --- |
| [Introduction](https://pocketbase.io/docs/) | Partly | Ignore the download-and-run steps: start burrowDB with `burrow up` ([Quick start](quickstart.md)). |
| [How to use PocketBase](https://pocketbase.io/docs/how-to-use/) | As written | |
| [Collections](https://pocketbase.io/docs/collections/) | Note | View collection queries are PostgreSQL. Names are limited to 63 bytes. |
| [API rules and filters](https://pocketbase.io/docs/api-rules-and-filters/) | Note | Same results. PostgreSQL refuses comparisons between unrelated types that SQLite coerced. |
| [Authentication](https://pocketbase.io/docs/authentication/) | As written | OTP and verification mail need SMTP, as in PocketBase. |
| [Files upload and handling](https://pocketbase.io/docs/files-handling/) | Note | With more than one replica, use S3-compatible storage so every replica sees the files (`burrow up` sets it up). |
| [Working with relations](https://pocketbase.io/docs/working-with-relations/) | As written | |
| [Client-side SDKs](https://pocketbase.io/docs/client-side-sdks/) | As written | The JavaScript and Dart SDKs work unchanged. |
| [Going to production](https://pocketbase.io/docs/going-to-production/) | No | burrowDB deploys differently: see [Kubernetes](kubernetes.md), [Clouds](clouds.md) and [Operations](operations.md). |

## Web API reference

| PocketBase page | Applies | burrowDB note |
| --- | --- | --- |
| [Records](https://pocketbase.io/docs/api-records/) | As written | Including batch requests. |
| [Realtime](https://pocketbase.io/docs/api-realtime/) | Note | Works across replicas, at most once: refetch what the page shows when the SDK reconnects (`PB_CONNECT`). |
| [Files](https://pocketbase.io/docs/api-files/) | As written | |
| [Collections](https://pocketbase.io/docs/api-collections/) | As written | |
| [Settings](https://pocketbase.io/docs/api-settings/) | Note | Settings also set through `BURROW_*` variables are written again on every deploy. |
| [Logs](https://pocketbase.io/docs/api-logs/) | As written | Stored in a second PostgreSQL database shared by every replica. |
| [Crons](https://pocketbase.io/docs/api-crons/) | Note | Jobs run on worker processes only, once per tick for the whole cluster. |
| [Backups](https://pocketbase.io/docs/api-backups/) | Note | The zip holds `pg_dump` archives; a restore swaps databases for the whole cluster. PocketBase and burrowDB backups do not restore into each other. |
| [Health](https://pocketbase.io/docs/api-health/) | As written | burrowDB adds `/livez` and `/readyz` for load balancers. |

## Extend with JavaScript

Every API replica loads the same hooks. Read [Hooks at scale](hooks-at-scale.md) first.

| PocketBase page | Applies | burrowDB note |
| --- | --- | --- |
| [Overview](https://pocketbase.io/docs/js-overview/) | Note | Hooks load when a process starts; burrowDB does not watch the folder. Put them in the stack's `pb_hooks` folder and restart the replicas. |
| [Event hooks](https://pocketbase.io/docs/js-event-hooks/) | Note | Run on the replica that handled the request. Side effects (mail, webhooks) must be safe to repeat. |
| [Routing](https://pocketbase.io/docs/js-routing/) | As written | Custom routes exist on every replica. |
| [Database](https://pocketbase.io/docs/js-database/) | Note | `$app.db()` runs PostgreSQL SQL. |
| [Record operations](https://pocketbase.io/docs/js-records/) | As written | |
| [Collection operations](https://pocketbase.io/docs/js-collections/) | As written | |
| [Migrations](https://pocketbase.io/docs/js-migrations/) | Note | Applied once per deploy by the migrate step. Automatic migration files are off unless `BURROW_AUTOMIGRATE=true`. |
| [Jobs scheduling](https://pocketbase.io/docs/js-jobs-scheduling/) | Note | `cronAdd` jobs run on worker processes, once per tick for the cluster. |
| [Sending emails](https://pocketbase.io/docs/js-sending-emails/) | Note | Send from a hook that runs once per event, not from code that every replica runs. |
| [Rendering templates](https://pocketbase.io/docs/js-rendering-templates/) | As written | |
| [Console commands](https://pocketbase.io/docs/js-console-commands/) | No | `burrow` hands only `serve`, `migrate` and `superuser` to the engine, so commands added from JS cannot be run. Use a custom route or a cron job. |
| [Sending HTTP requests](https://pocketbase.io/docs/js-sending-http-requests/) | As written | |
| [Realtime messaging](https://pocketbase.io/docs/js-realtime/) | Note | Clients connected to other replicas are listed in `$app.subscriptionsBroker()` too, so messages sent from a hook reach them. |
| [Filesystem](https://pocketbase.io/docs/js-filesystem/) | As written | |
| [Logging](https://pocketbase.io/docs/js-logging/) | As written | |

## Extend with Go

[Extend with Go](https://pocketbase.io/docs/use-as-framework/) does not apply: burrowDB ships as the `burrow`
binary. Use JS hooks, or fork the repository and add Go code to `internal/server`.
