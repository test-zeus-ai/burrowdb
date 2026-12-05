---
name: burrow-hooks-at-scale
description: Write or review PocketBase JS hooks (pb_hooks/*.pb.js) so they behave correctly on burrowDB with many API replicas and a cron worker - which process runs what, idempotency, cron jobs, in-memory state, outbound calls, PostgreSQL in $app.db(). Use when the user adds or debugs hooks, routes, cron jobs or event handlers on burrowDB, or moves hooks from a single PocketBase.
---

# JS hooks at scale

Hooks are the same PocketBase JSVM API. What changes is that several processes load them.

The JSVM API itself is documented by PocketBase:
[Extend with JavaScript](https://pocketbase.io/docs/js-overview/),
[Event hooks](https://pocketbase.io/docs/js-event-hooks/), [Routing](https://pocketbase.io/docs/js-routing/),
[Database](https://pocketbase.io/docs/js-database/), [Jobs scheduling](https://pocketbase.io/docs/js-jobs-scheduling/),
[Sending emails](https://pocketbase.io/docs/js-sending-emails/). This skill covers only what changes with many
processes. JS console commands (`$app.rootCmd.addCommand`) cannot be run on burrowDB.

## What runs where

| Hook | Runs on |
|---|---|
| `onRecord*Request`, `onRecordCreate/Update/Delete*`, model events | the replica that handled the write: once per write |
| `routerAdd` | API replicas (workers answer 404 for API routes) |
| `cronAdd` | workers (and role `all`); each tick runs once across the cluster |
| `onBootstrap`, `onServe` | every process at start: keep idempotent |
| `onTerminate` | every process on shutdown |

## Rules

- No in-memory state that must be shared: a JS variable or `$app.store()` lives in one replica.
  Keep shared state in a collection.
- Make side effects idempotent. A request can be retried by the client or the load balancer after
  a replica dies; send webhooks and emails with an idempotency key, or record "sent" in a collection
  inside the same transaction.
- Cron handlers must finish within their interval and tolerate a missed tick (a worker that dies
  mid-run loses its lease; the next tick runs elsewhere).
- `$app.db()` raw SQL is PostgreSQL: `now()`, `||`, `ILIKE`, `jsonb` (`meta->>'key'`). Bind values
  with dbx `{:param}` placeholders as before; never build SQL from user input.
- Do not start goroutine-like background loops in `onServe`; use `cronAdd`.
- Hooks are loaded at start. Ship them with the image, the compose `pb_hooks/` folder, or the Helm
  `hooks:` values (a ConfigMap), then roll the pods.

## Patterns

```js
// once per minute for the whole cluster
cronAdd("expire-sessions", "* * * * *", () => {
  $app.db().newQuery("DELETE FROM sessions WHERE expires < now()").execute();
});

// idempotent outbound webhook
onRecordAfterCreateSuccess((e) => {
  const key = `post-created-${e.record.id}`;
  $http.send({ url: process.env.WEBHOOK_URL, method: "POST", headers: { "Idempotency-Key": key },
               body: JSON.stringify({ id: e.record.id }), timeout: 10 });
  e.next();
}, "posts");
```

## Check

```bash
burrow logs --filter 'level >= 4' --per-page 20      # hook errors
curl -s $BURROW_URL/metrics | grep burrow_cron_ticks_total   # on a worker: ran / skipped / error
```

Test with at least two API replicas and one worker (`burrow up local --replicas 2`) before
shipping a hook that sends anything outside.
