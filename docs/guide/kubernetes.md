# Kubernetes

burrowDB ships a self-contained Helm chart in `charts/burrowdb`. `burrow up kind` and `burrow up k8s`
install it for you; you can also use Helm directly.

## What the chart runs

| Object | What |
| --- | --- |
| `<release>-api` Deployment | API replicas (`BURROW_ROLE=api`), rolling update with `maxUnavailable: 0, maxSurge: 1`, a PodDisruptionBudget, optional HorizontalPodAutoscaler |
| `<release>-worker` Deployment | Cron workers (`BURROW_ROLE=worker`) |
| `migrate` init container | In every API and worker pod: `burrow migrate`. The advisory lock makes concurrent runs safe; a run with nothing to apply only checks |
| `<release>-pgbouncer` StatefulSet | pgbouncer in transaction mode, plus a headless Service so the migrate step can send `RECONNECT` to each one by name |
| `<release>` Service | The API (ClusterIP on port 80 by default; LoadBalancer in the cloud modules) |
| `<release>-metrics` Service | Headless; every burrow pod's `/metrics` on port 8090 |
| `<release>` ServiceMonitor | With `metrics.serviceMonitor.enabled=true` (needs the Prometheus Operator CRDs) |
| Ingress | Optional (`ingress.enabled`) |
| Secret | Database password, encryption key, superuser password, S3 keys; generated when not given, kept across upgrades |
| ConfigMaps | `hooks` and `migrations` from values, mounted at `/pb_hooks` and `/pb_migrations` |
| Bundled PostgreSQL and MinIO | Optional, for tests and kind (`postgres.bundled.enabled`, `s3.bundled.enabled`) |

API pods are ready only when `/readyz` passes: database reachable and every registered migration
applied. On stop, an API pod keeps serving for `api.preStopSleepSeconds` (10 s) so the Service drops it
first, then shuts down within `api.terminationGracePeriodSeconds` (45 s).

`<release>` is the release name, or `<release>-burrowdb` when the release name does not contain
`burrowdb`.

## On kind

```bash
burrow up kind --source .        # builds burrowdb:local and loads it into kind
burrow up kind                   # or pulls ghcr.io/test-zeus-ai/burrowdb:latest (not published yet)
```

Needs Docker, kind, Helm and kubectl. It:

1. creates a kind cluster named `burrowdb` (if there is none) and uses the context `kind-burrowdb`;
2. writes the chart to `~/.burrow/stacks/kind/chart`;
3. installs it as release `burrowdb` in namespace `burrowdb` with `values-local.yaml`: in-cluster
   PostgreSQL and MinIO, one pgbouncer, superuser `admin@burrow.local`, and `api.replicas` from
   `--replicas` (default 2);
4. waits for the release (`helm --wait`, up to 10 minutes) and prints how to reach it:

```bash
kubectl --context kind-burrowdb -n burrowdb port-forward svc/burrowdb 8090:80 &
kubectl --context kind-burrowdb -n burrowdb get secret burrowdb -o jsonpath='{.data.superuser-password}' \
  | base64 -d | burrow login --url http://127.0.0.1:8090 --email admin@burrow.local --password-stdin
```

Run `burrow up kind` again to upgrade in place; the generated secrets are kept. Add `--values extra.yaml`
for your own values. `burrow down kind` uninstalls the release; `burrow down kind --delete-cluster`
deletes the kind cluster.

Tested on kind: install, superuser login, CRUD, file upload to the in-cluster MinIO, an upgrade to 3
API replicas and 2 pgbouncers that kept the generated secrets, and a rolling restart of the API and
pgbouncer under load with 27,221 of 27,221 requests answered 200.

## On an existing cluster

You need a PostgreSQL server the cluster can reach (burrowDB is tested on PostgreSQL 17), and an S3-compatible bucket. Write a values
file:

```yaml
# my-values.yaml
postgres:
  host: mydb.example.internal
  user: burrow
  existingSecret: burrowdb-postgres     # key postgres-password; must be URL-safe
  sslmode: require
s3:
  endpoint: ""                          # empty for AWS S3; https://storage.googleapis.com for GCS
  bucket: my-burrowdb-files
  region: eu-west-1
  existingSecret: burrowdb-s3           # keys s3-access-key, s3-secret
superuser:
  email: admin@example.com              # password generated into the release Secret
appURL: https://api.example.com
api:
  replicas: 3
ingress:
  enabled: true
  className: nginx
  host: api.example.com
extraEnv:
  - {name: BURROW_SHUTDOWN_TIMEOUT, value: "25s"}
```

Install it:

```bash
burrow up k8s --kube-context my-cluster --values my-values.yaml
```

`--kube-context` is required: `burrow` never installs into the current context by default. `--values`
is required too. `--namespace` (default `burrowdb`), `--release` (default `burrowdb`), `--replicas`
(default 2, sets `api.replicas`) and `--image` work as for kind. `burrow up k8s` runs
`helm upgrade --install --wait --timeout 10m`, so running it again upgrades.

Or with Helm directly, from a checkout:

```bash
helm --kube-context my-cluster upgrade --install burrowdb charts/burrowdb \
  -n burrowdb --create-namespace -f my-values.yaml
```

Remove it with `burrow down k8s --kube-context my-cluster` (or `helm uninstall`). The release Secret
has `helm.sh/resource-policy: keep` and stays; delete it yourself if you mean to.

### PostgreSQL for the chart

- The `pgcrypto` extension must be available; the first migration runs `CREATE EXTENSION IF NOT EXISTS pgcrypto`.
- The user needs `CREATEDB` for the migrate step to create `burrow_data` and `burrow_aux`. Otherwise
  create them yourself with `LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0` and set
  `postgres.createDatabases: false`.
- Recommended server settings: `jit=off` and `idle_in_transaction_session_timeout=60s`.
- Connection budget: `pgbouncer.replicas x pgbouncer.maxDbConnections` plus one `LISTEN` connection per
  replica plus the migrate step plus headroom must stay under `max_connections`. With the defaults
  (2 x 80) that means `max_connections` of 200 or more.

### Files

With more than one API replica, set `s3.*`. The chart warns in its notes when `api.replicas` is above 1
and no S3 storage is configured. Backups go to `backups.bucket`, or to `s3.bucket` when that is empty.

### Hooks and migrations

Put small JS files straight in the values:

```yaml
hooks:
  audit.pb.js: |
    onRecordAfterCreateSuccess((e) => {
      e.app.logger().info("created", "collection", e.record.collection().name, "id", e.record.id)
      e.next()
    })
migrations:
  1733400000_add_index.js: |
    migrate((app) => { /* up */ }, (app) => { /* down */ })
```

A change to them changes the pods' checksum annotation, so a `helm upgrade` rolls the pods and the new
migrate step applies new migrations. For larger sets, build your own image `FROM` burrowDB with the files
in `/pb_hooks` and `/pb_migrations`.
