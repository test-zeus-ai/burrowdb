---
title: "Guides"
description: "burrowDB guides: run PocketBase on PostgreSQL locally, on Kubernetes or in the cloud, and operate it in production."
---

# Guides

Short guides, one task each. Start with the [Quick start](quickstart.md).

burrowDB is [PocketBase](https://pocketbase.io) on PostgreSQL with many replicas. Everything about
collections, API rules, auth, the SDKs and hooks is in the [PocketBase docs](https://pocketbase.io/docs/)
and applies unchanged, except where these guides say otherwise. [Using the PocketBase docs](pocketbase-docs.md)
maps each PocketBase page to what differs.

## Start here

| Guide | What it covers |
| --- | --- |
| [Quick start](quickstart.md) | A three-replica cluster on your laptop with `burrow up local`, sign in, first collection |
| [Tutorial](tutorial.md) | Step by step with screenshots: the dashboard, a collection with rules, the SDK, realtime, a hook, a backup |
| [Videos](videos.md) | Short walkthroughs with a voice-over and subtitles |
| [burrowDB and PocketBase](compatibility.md) | What works unchanged, what works with a caveat, what is not supported |
| [Using the PocketBase docs](pocketbase-docs.md) | Every PocketBase docs page, and whether it applies to burrowDB as written |
| [Architecture](architecture.md) | Roles, the two connections, cron leases, the realtime bridge, the migrate step, files, what is different from PocketBase |
| [Configuration](configuration.md) | Every `BURROW_*` variable, the server flags, and a summary of the Helm values |

## Deploy

| Guide | What it covers |
| --- | --- |
| [Kubernetes](kubernetes.md) | `burrow up kind`, `burrow up k8s`, the Helm chart, a values file for production |
| [Clouds](clouds.md) | `burrow up aws`, `gcp` and `azure`: what each creates, how to apply, how to tear down |
| [Operations](operations.md) | Scaling, health endpoints, backups and restore, upgrades, pgbouncer and schema changes, drain |
| [Helm chart](helm-chart.md) | Installing the chart directly, the values reference, what to set before production |

## Use

| Guide | What it covers |
| --- | --- |
| [The burrow command](cli.md) | Every command: deploy, sign in, data, files, realtime, SQL, settings, logs, backups, MCP, skills |
| [Coding agents](coding-agents.md) | `burrow mcp` for Claude Code, Codex and Cursor; the tool list; the confirm gate; skills and the plugin |
| [Hooks at scale](hooks-at-scale.md) | Writing JS hooks and crons that are correct when many replicas run them |
| [Migrate from PocketBase](migrate-from-pocketbase.md) | Move a SQLite PocketBase in during a maintenance window, verify it, and the way back |

The design record, with the reasons behind these choices, is [docs/DESIGN.md](https://github.com/test-zeus-ai/burrowdb/blob/main/docs/DESIGN.md).
