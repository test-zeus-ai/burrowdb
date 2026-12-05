---
name: burrow-setup
description: Install the burrow CLI and bring up a burrowDB stack (PocketBase on PostgreSQL, many replicas) locally with Docker, on a kind cluster, on an existing Kubernetes cluster, or on AWS, GCP or Azure with Terraform; then sign in and wire the MCP server. Use when the user wants burrowDB running, asks for "PocketBase that scales" or "PocketBase on Postgres", or has no BURROW_URL yet.
---

# Set up burrowDB

Goal: a running burrowDB the user can reach, a stored login, and (if they use an agent) the MCP server
connected. burrowDB is PocketBase on PostgreSQL: same REST API, dashboard (`/_/`), realtime and JS
hooks, with API replicas, a cron worker, pgbouncer and S3-compatible file storage.

## Rules

- Never install into a Kubernetes context the user did not name. `burrow up k8s` requires
  `--kube-context`; do not "fix" that by using the current context.
- `burrow up aws|gcp|azure` only plans: it prints the account and region the credentials point at and
  saves `burrow.tfplan`. Applying creates billable resources: show the identity, region and plan summary,
  get the user's explicit yes, then run `--apply --yes`, which applies exactly that saved plan. Use
  `--stack NAME` for a second environment so it gets its own state.
- Never print or commit secrets. Generated passwords live in `~/.burrow/stacks/<target>/.env`
  (mode 0600) or in the Helm release's Secret.
- `burrow down local --volumes` and `burrow down <cloud> --yes` delete data. Ask first.

## 1. Look first

```bash
burrow --version 2>/dev/null || echo "no burrow CLI"
docker info --format '{{.ServerVersion}}' 2>/dev/null
kubectl config get-contexts 2>/dev/null
echo "BURROW_URL=${BURROW_URL:-unset}"
```

If `BURROW_URL` points at a running server, skip to step 4.

## 2. Install the CLI

```bash
git clone https://github.com/test-zeus-ai/burrowdb && cd burrowdb
go build -o ~/bin/burrow ./cmd/burrow      # Go 1.27+; `go install ...@latest` does not work (the module uses replace directives)
```

The container image carries the same binary: `docker run --rm ghcr.io/test-zeus-ai/burrowdb --help`.

## 3. Bring up a stack (pick one)

| Target | Command | Needs |
|---|---|---|
| This machine | `burrow up local --replicas 3` | Docker with compose |
| Local Kubernetes | `burrow up kind --replicas 2` | Docker, kind, helm, kubectl |
| Existing cluster | `burrow up k8s --kube-context CTX --values my-values.yaml` | helm; a PostgreSQL 15+ and S3 bucket |
| AWS | `burrow up aws` then `burrow up aws --apply --yes` | terraform, AWS credentials |
| GCP | `TF_VAR_project=P burrow up gcp` then `--apply --yes` | terraform, gcloud credentials |
| Azure | `ARM_SUBSCRIPTION_ID=S burrow up azure` then `--apply --yes` | terraform, az login |

Add `--source .` inside a burrowDB checkout to build the image instead of pulling it.

`local` prints the URL (`http://127.0.0.1:8090`) and the superuser email; the password is in
`~/.burrow/stacks/local/.env` as `BURROW_SUPERUSER_PASSWORD`. `kind` prints the
`kubectl port-forward` command and how to read the superuser password from the Secret.

For `k8s`, the values file needs at least:

```yaml
postgres: {host: mydb.example.com, password: "<url-safe password>", sslmode: require}
s3: {bucket: my-bucket, region: eu-west-1, accessKey: "...", secret: "..."}   # endpoint: for non-AWS stores
superuser: {email: admin@example.com}
appURL: https://api.example.com
ingress: {enabled: true, className: nginx, host: api.example.com}
```

Use `postgres.existingSecret` / `s3.existingSecret` instead of inline secrets in real deployments.

## 4. Sign in and check

```bash
export BURROW_URL=http://127.0.0.1:8090
burrow login --email admin@burrow.local      # prompts; or BURROW_PASSWORD=... / --password-stdin
burrow status                                 # health, readiness, role, version
burrow doctor                                 # S3 files, SMTP, backups, app URL: what a cluster needs
```

Ask the user to type the password themselves when you can (`! burrow login --email ...`).

## 5. Agents: MCP and skills

```bash
claude mcp add burrowdb -- burrow mcp             # stdio, uses the stored login
claude mcp add burrowdb-ro -- burrow mcp --read-only
burrow skills install                              # copies these skills to ~/.claude/skills
```

Write tools (create/update/delete records, save collections, SQL, backups) need `confirm: true`
and are not registered with `--read-only`.

## Next

- Connect an app: `burrow-connect-app`. Schema and data: `burrow-schema-and-data`.
- Coming from PocketBase: `burrow-migrate-from-pocketbase`. Day 2: `burrow-operate`.
