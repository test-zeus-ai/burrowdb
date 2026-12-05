---
name: burrow-schema-and-data
description: Design and change burrowDB (PocketBase-on-PostgreSQL) collections, fields, API rules and indexes as code, and read or write records, files and SQL with the burrow CLI or MCP tools. Use when the user wants a collection, field, rule, index, relation or view changed, wants to seed or query data, or needs PostgreSQL-flavoured SQL for a view or raw query.
---

# Schema and data

## Reference

Collections, fields, rules and filters are PocketBase's:
[Collections](https://pocketbase.io/docs/collections/),
[API rules and filters](https://pocketbase.io/docs/api-rules-and-filters/),
[Working with relations](https://pocketbase.io/docs/working-with-relations/),
[Collections API](https://pocketbase.io/docs/api-collections/),
[JS migrations](https://pocketbase.io/docs/js-migrations/). Raw SQL (views, `$app.db()`, `burrow sql`) is
PostgreSQL. What differs, page by page:
[Using the PocketBase docs](https://test-zeus-ai.github.io/burrowdb/guide/pocketbase-docs/).

## Rules

- Schema is code: export it, change the JSON, import it, commit it. Prefer
  `burrow collections import` (or JS migrations in `pb_migrations/`) over clicking in the dashboard
  for anything that must reach another environment.
- Destructive changes need the user's yes first: deleting a collection or field, or
  `collections import --delete-missing`, drops data.
- Raw SQL is PostgreSQL. View queries, `burrow sql`, and `$app.db()` in hooks use PostgreSQL syntax
  (`||` for concat, `now()`, `jsonb` operators), not SQLite's.
- API rules decide who can read and write. An empty rule (`""`) means everyone; `null` means
  superusers only. Say which you are setting.

## 1. Look

```bash
burrow collections list -o table
burrow collections get posts            # fields, rules, indexes as JSON
```

## 2. Change the schema

```bash
burrow collections get posts > posts.json      # edit
burrow collections update posts posts.json
burrow collections create '{"name":"tags","type":"base","listRule":"","viewRule":"","fields":[{"name":"label","type":"text","required":true}]}'
# whole schema in one go (as the dashboard exports it):
burrow collections import schema.json
```

Field types: text, editor, number, bool, email, url, date, autodate, select, json, file, relation,
password, geoPoint. Add `created`/`updated` autodate fields to base collections you will update
with optimistic concurrency.

Indexes are `CREATE [UNIQUE] INDEX idx_name ON table (col)` strings in `indexes`. On large tables
prefer adding them in a quiet period; they are built by the migrate step under a lock.

With several replicas a schema change reaches every replica by itself (idle connections are reset
and pgbouncer is told to reconnect). No restart is needed.

## 3. Migrations as files

Put JS migrations in the stack's `pb_migrations/` (Helm: `migrations:` values). The migrate step
applies them once for the cluster before replicas serve. `burrow migrate create NAME` writes a
template.

## 4. Data

```bash
burrow records list posts --filter 'published = true && views > 100' --sort -created --per-page 50
burrow records list posts --all > posts.json          # one JSON object: {"items": [...], "totalItems": N}
burrow records create posts '{"title":"Hello"}' --file cover=./cover.png
burrow records update posts ID '{"title":"New"}' --if-updated '2026-01-02 10:00:00.000Z'   # 409 if changed meanwhile
burrow records delete posts ID
burrow files download posts ID cover_abc.png -O cover.png
burrow sql "SELECT count(*) FROM posts WHERE meta->>'lang' = 'en'"
```

Filters use PocketBase syntax (`=`, `!=`, `~`, `?=`, `&&`, `||`, `@now`, `meta.nested.key`).

Exit codes: 0 ok, 2 usage, 3 auth, 4 not found, 5 conflict, 6 bad input, 7 unavailable or rate-limited (retry).

## 5. With MCP

Same operations as tools: `list_collections`, `get_collection`, `list_records`, `get_record`,
`file_url`, and (with `confirm: true`) `save_collection`, `import_collections`, `create_record`,
`update_record`, `delete_record`, and `sql` when the server was started with `--allow-sql`. Read first,
show the user the change, then write. `confirm` is a promise you make, not a lock: never set it before the
user said yes. Writes to system collections (`_superusers` and other `_` names) are refused unless the
server runs with `--allow-system-collections`.
