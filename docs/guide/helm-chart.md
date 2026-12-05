---
title: "Helm chart reference"
description: "Values reference for the burrowDB Helm chart: API and worker replicas, pgbouncer, PostgreSQL, storage, ingress and secrets."
---

# Helm chart

The chart lives in [`charts/burrowdb`](https://github.com/test-zeus-ai/burrowdb/tree/main/charts/burrowdb).
It runs API replicas, a cron worker and pgbouncer, plus an in-cluster PostgreSQL and MinIO for tests.
`burrow up kind` and `burrow up k8s` install it for you; you can also install it with Helm directly.

```bash
# kind or another test cluster: everything in-cluster
helm upgrade --install burrowdb charts/burrowdb -n burrowdb --create-namespace -f charts/burrowdb/values-local.yaml

# an existing cluster: your PostgreSQL and S3 bucket
helm upgrade --install burrowdb charts/burrowdb -n burrowdb --create-namespace -f my-values.yaml
helm test burrowdb -n burrowdb
```

| Reference | Where |
| --- | --- |
| Every value, with its default | [`values.yaml`](https://github.com/test-zeus-ai/burrowdb/blob/main/charts/burrowdb/values.yaml) |
| Value types and allowed values | [`values.schema.json`](https://github.com/test-zeus-ai/burrowdb/blob/main/charts/burrowdb/values.schema.json) (Helm checks it on every install) |
| The values that matter most | [Configuration: Helm values](configuration.md#helm-values) |
| What the chart runs, production values, secrets with GitOps, exposing it | [Kubernetes](kubernetes.md) |

## Before production

- burrowDB connects as an ordinary PostgreSQL role (`LOGIN CREATEDB`), never a superuser. Set
  `postgres.admin.*` and the `db-bootstrap` init container creates it, or create it yourself
  ([PostgreSQL for the chart](kubernetes.md#postgresql-for-the-chart)).
- With Argo CD, Flux or `helm template`, set `secrets.mode: explicit` and give every secret through an
  existing Secret; otherwise each render generates new ones
  ([Secrets, helm upgrade and GitOps](kubernetes.md#secrets-helm-upgrade-and-gitops)).
- The Service is `ClusterIP`. Expose it through the Ingress with TLS; a `LoadBalancer` serves plain HTTP
  ([Exposing it](kubernetes.md#exposing-it)).
- The bundled PostgreSQL and MinIO are for tests only. Use managed PostgreSQL and S3, GCS or another
  S3-compatible store in production.
