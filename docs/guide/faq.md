---
title: "FAQ: PocketBase with PostgreSQL, replicas and Kubernetes"
description: "Answers to common questions: can PocketBase use PostgreSQL, scale horizontally or run on Kubernetes, and how burrowDB differs from PocketBase, Supabase and Firebase."
---

# FAQ

## Can PocketBase use PostgreSQL?

Stock PocketBase stores everything in SQLite and does not support PostgreSQL. burrowDB is a fork of
PocketBase v0.40.5 that runs on PostgreSQL (tested on 17), with the same REST API, dashboard, SDKs and
JS hooks. Filters and API rules are translated for you; raw SQL you write yourself is PostgreSQL. See
[burrowDB and PocketBase](compatibility.md).

## Can PocketBase scale horizontally?

Not on its own: one PocketBase process owns the SQLite file and the uploaded files. burrowDB moves both
out of the process, into PostgreSQL and S3-compatible storage, so you can run as many API replicas as
you need behind a load balancer, with no sticky sessions. Realtime events reach subscribers on every
replica, and cron jobs run once per cluster. See [Architecture](architecture.md).

## Can I run PocketBase on Kubernetes?

Yes, with burrowDB. `burrow up kind` runs it on a local kind cluster, and the
[Helm chart](kubernetes.md) runs it on any cluster, with rolling restarts and several replicas.
`burrow up aws`, `gcp` and `azure` create the cluster, a managed PostgreSQL and object storage with
Terraform ([Clouds](clouds.md)).

## Do I have to change my app?

No. Point the PocketBase JavaScript or Dart SDK at the burrowDB URL. Collections, API rules, auth,
files, realtime and hooks work as they do in PocketBase. The differences, mostly about raw SQL and
hooks running on several replicas, are listed in [burrowDB and PocketBase](compatibility.md).

## How do I move an existing PocketBase app?

`burrow migrate-from-pocketbase` copies a SQLite PocketBase into PostgreSQL, checks row counts and
checksums, and compares the API of the old and new servers. You can also export back to a SQLite file
that stock PocketBase serves. See [Migrate from PocketBase](migrate-from-pocketbase.md).

## Which documentation do I read to build my app?

The [PocketBase documentation](https://pocketbase.io/docs/). burrowDB runs PocketBase v0.40.5, and
[Using the PocketBase docs](pocketbase-docs.md) lists each page and what, if anything, differs.

## How is burrowDB different from Supabase or Firebase?

burrowDB is PocketBase: one Go binary with a built-in dashboard, auth, file storage, realtime and
JavaScript hooks, and a small, simple API. Supabase is a set of services around PostgreSQL; Firebase is
a hosted service. burrowDB is for teams that want PocketBase's simplicity and need PostgreSQL, replicas
and their own infrastructure. It is open source (Apache-2.0) and you run it yourself.

## Should I use burrowDB or plain PocketBase?

If one PocketBase process on one disk serves you well, use PocketBase: it is simpler. Use burrowDB when
you need a second replica, a managed database, failover, or backups with `pg_dump`.

## Does it work with coding agents?

Yes. `burrow mcp` is an MCP server that lets Claude Code, Cursor and other agents read and change
collections and records, and the repository ships agent skills. See [Coding agents](coding-agents.md).

## Is burrowDB production ready?

It is 0.x. The local Docker and Kubernetes setups are tested end to end, including killing replicas
and restarting PostgreSQL under load. The cloud modules pass `terraform validate` but have not been
applied to a real account yet. See the [roadmap](https://github.com/test-zeus-ai/burrowdb/blob/main/ROADMAP.md).

## Who makes it, and what does it cost?

burrowDB is made by [TestZeus](https://testzeus.com) and is free and open source under Apache-2.0. It
builds on PocketBase by Gani Georgiev and the PostgreSQL port by fondoger, both MIT.
