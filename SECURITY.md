# Security policy

## Reporting a vulnerability

Please report security issues privately, through GitHub's security advisories:

1. Go to the repository's **Security** tab.
2. Choose **Report a vulnerability**.
3. Describe the issue, the affected version or commit, and how to reproduce it.

Direct link: <https://github.com/test-zeus-ai/burrowdb/security/advisories/new> . It needs GitHub's private
vulnerability reporting, which maintainers turn on when the repository becomes public. If the link does
not work, open a minimal public issue that asks a maintainer for a private channel, with no details.

Do not open a public issue, pull request or discussion for a vulnerability. Do not include real
passwords, tokens, connection strings or customer data in the report.

If the issue is in PocketBase itself and also affects stock PocketBase, follow
[PocketBase's security policy](https://github.com/pocketbase/pocketbase/security) as well. We will
help coordinate.

## What to expect

- We acknowledge a report within 3 working days.
- We confirm or rule out the issue, and tell you our plan, within 10 working days.
- We fix confirmed issues privately, publish an advisory with the release that fixes them, and credit
  you unless you ask us not to.

## Supported versions

burrowDB is before 1.0. Security fixes go into the latest release only.

## Scope

In scope: the `burrow` binary (server, CLI, MCP server), the engine patches in `engine/` and `dbx/`,
the Helm chart, the Docker Compose stack and the Terraform modules in this repository. Examples of what
we want to hear about:

- A request on one replica getting past an API rule that the same request on stock PocketBase would
  not pass.
- Realtime events reaching a subscriber whose API rules should hide them, including through the
  cross-replica bridge.
- The MCP server running a write tool without `confirm=true`, or a write tool present with
  `--read-only`.
- A secret (database password, encryption key, S3 key, superuser password) written to logs, CLI output,
  backups in clear text, or a world-readable file.
- The chart or Terraform modules exposing PostgreSQL, pgbouncer or MinIO outside the cluster or network
  by default.

Out of scope: vulnerabilities in PostgreSQL, pgbouncer, MinIO, Kubernetes or cloud services themselves
(report those upstream), and setups that remove the protections the stack ships with.

Known and documented, not vulnerabilities: `/metrics`, `/livez` and `/readyz` answer without
authentication (restrict them at your ingress if that matters to you), and `burrow up local` writes its
generated secrets to `~/.burrow/stacks/local/.env` with mode 0600.

Files that hold secrets on the operator's machine: the local stack's `.env`, and for the clouds the
stack directory `~/.burrow/stacks/<target>` (mode 0700) with `terraform.tfstate`, `burrow.tfplan` and
`*.tfvars` (mode 0600). The Terraform state holds the database passwords, the S3 key and the cluster's
credentials: keep it private, or move it to an encrypted remote backend (see
[Clouds](docs/guide/clouds.md#terraform-state)). The Helm release also stores the values it was
given, including any secrets passed as values; prefer existing Secrets (`*.existingSecret`).

Database privileges: burrowDB should connect as an ordinary role with `LOGIN CREATEDB` that owns its
databases, never as a superuser. A superuser can use the dashboard's SQL console, which is open to
burrowDB superusers by design, to read server files or run programs on the database host. The Compose
stack, the bundled chart PostgreSQL and the Terraform modules all set this up.
