# burrowDB Helm chart

Runs burrowDB on Kubernetes: API replicas, a cron worker, pgbouncer, and optionally an in-cluster PostgreSQL and
MinIO for tests. The full guide is [docs/guide/kubernetes.md](../../docs/guide/kubernetes.md); every value is listed
in [docs/guide/configuration.md](../../docs/guide/configuration.md) and checked by `values.schema.json`.

```bash
# kind or another test cluster: everything in-cluster
helm upgrade --install burrowdb charts/burrowdb -n burrowdb --create-namespace -f charts/burrowdb/values-local.yaml

# an existing cluster: your PostgreSQL and S3 bucket
helm upgrade --install burrowdb charts/burrowdb -n burrowdb --create-namespace -f my-values.yaml
helm test burrowdb -n burrowdb
```

Before production:

- burrowDB connects as an ordinary role (`LOGIN CREATEDB`), never a superuser. Set `postgres.admin.*` and the
  `db-bootstrap` init container creates it, or create it yourself.
- With Argo CD, Flux or `helm template`, set `secrets.mode: explicit` and give every secret through an existing
  Secret; otherwise each render generates new ones.
- The Service is `ClusterIP`. Expose it through the Ingress with TLS; a `LoadBalancer` serves plain HTTP.
- The bundled PostgreSQL and MinIO are for tests only.
