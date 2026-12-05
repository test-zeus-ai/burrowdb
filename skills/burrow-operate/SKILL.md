---
name: burrow-operate
description: Run burrowDB in production - health and readiness, scaling API replicas and workers, backups and restores, upgrades and migrations, pgbouncer, logs and metrics, and diagnosing 503s, slow queries or a replica that will not get ready. Use when the user asks about operating, scaling, backing up, restoring, upgrading or debugging a burrowDB deployment.
---

# Operate burrowDB

## Rules

- `burrow backup restore` replaces the data for the whole cluster. Confirm the backup name with the
  user and take a fresh backup first.
- Never scale PostgreSQL connections blindly: replicas x pool size must stay under
  `max_connections`. pgbouncer exists to keep that true.
- Kubernetes commands always name the context: `kubectl --context CTX -n NAMESPACE ...`.

## 1. Health

```bash
burrow status            # /api/health, /readyz (ready + reason), role, version, realtime clients
burrow doctor            # what a cluster needs: S3 files, SMTP, backups, app URL
curl -s $BURROW_URL/metrics | grep burrow_
```

`/livez` = process up. `/readyz` = can serve: database reachable, no pending migration, not
draining. Load balancers and Kubernetes probes use `/readyz`.

## 2. Roles

| Role | Runs | Serves |
|---|---|---|
| `api` | REST, dashboard, realtime | everything |
| `worker` | cron jobs (each tick once per cluster, via `_burrowCronLeases`) | health and metrics only |
| `all` | both, plus migrations at start | single-node setups |
| `burrow migrate` | migrations once, under an advisory lock; settings and first superuser from env | exits |

Scale API replicas for traffic. Two workers are enough for availability; more do not run crons
faster.

## 3. Scale

```bash
docker compose -p burrowdb up -d --scale api=5            # local
helm --kube-context CTX -n burrowdb upgrade burrowdb CHART --reuse-values --set api.replicas=5
```

Helm: `api.autoscaling.enabled=true` adds an HPA. Generated secrets are kept across upgrades.

## 4. Backups

```bash
burrow backup create nightly-manual.zip
burrow backup list
burrow backup download nightly-manual.zip -O nightly.zip
burrow backup restore nightly-manual.zip --yes      # loads into a new database, then swaps for the cluster
```

Scheduled backups: `BURROW_BACKUPS_CRON` (default `0 3 * * *`), `BURROW_BACKUPS_MAX_KEEP`, stored on
S3 (`BURROW_BACKUPS_S3_BUCKET`). Also keep your provider's PostgreSQL point-in-time recovery on.

## 5. Upgrades

1. Back up.
2. Roll out the new image. In Kubernetes every pod runs `burrow migrate` as an init container; the
   advisory lock makes one of them apply new migrations and the rest find nothing to do. In compose
   the one-shot `migrate` service runs first.
3. Watch `/readyz`: replicas report not ready while a registered migration is pending.

## 6. Diagnose

| Symptom | Look at |
|---|---|
| `503` with retry hint | replica draining or database/pgbouncer restarting; brief and expected. Persistent: `burrow status`, database reachability |
| Replica never ready | `readyz` reason; pending migration (did the migrate step run?); database URL |
| Files 404 on some replicas | files not on S3: `burrow doctor` |
| Cron ran twice / not at all | it must be in a hook loaded on a `worker`; check `burrow_cron_ticks_total` on the workers |
| `too many connections` | lower pgbouncer `maxDbConnections` x replicas, or raise PostgreSQL `max_connections` |
| Slow list endpoint | `burrow logs --filter 'data.execTime > 500'`, then an index on the filtered/sorted columns |

```bash
burrow logs --filter 'data.status >= 500' --per-page 20
kubectl --context CTX -n burrowdb logs deploy/burrowdb-api -c migrate      # the migrate init container
```
