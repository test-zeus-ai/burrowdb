# Contributing to burrowDB

Thank you for helping. burrowDB is PocketBase on PostgreSQL with many replicas, licensed under
Apache-2.0. Contributions of every size are welcome: bug reports, docs fixes, tests, features.

## Before you start

- **Questions and ideas**: open a GitHub Discussion (or an issue while Discussions are off).
- **Bugs**: open an issue with what you ran, what you expected, what happened, the error message, and
  your versions (`burrow --version`, PostgreSQL, pgbouncer, Kubernetes if any). Remove passwords,
  tokens, connection strings and internal host names from anything you paste.
- **Features**: open an issue first for anything bigger than a small fix, so we can agree on the
  approach before you write it. [ROADMAP.md](ROADMAP.md) and [docs/DESIGN.md](docs/DESIGN.md) say where
  the project is going.
- **Bugs that are PocketBase's**: if the same thing happens on stock PocketBase with SQLite, report it
  to [PocketBase](https://github.com/pocketbase/pocketbase) instead, and link it here if burrowDB needs
  the fix sooner.
- **Security issues**: do not open a public issue. See [SECURITY.md](SECURITY.md).

By taking part you agree to follow our [Code of Conduct](CODE_OF_CONDUCT.md). How decisions are made
is in [GOVERNANCE.md](GOVERNANCE.md).

## Set up

You need Go 1.27 or later and Docker. For the Kubernetes and cloud parts: kind, Helm, kubectl and
Terraform.

```bash
git clone https://github.com/test-zeus-ai/burrowdb && cd burrowdb
go build -o bin/burrow ./cmd/burrow
go test -race ./internal/...
```

Coding agents working on this repository: read [AGENTS.md](AGENTS.md). It has the layout and every
build and test command.

## Run everything

| What | Command |
| --- | --- |
| Vet and unit tests | `go vet ./... && go test -race ./internal/...` |
| PostgreSQL 17 + pgbouncer for the PostgreSQL tests | `scripts/pg-test/up.sh && source scripts/pg-test/env.sh` |
| The PocketBase suite on PostgreSQL | `(cd engine && go test ./...)` |
| A local cluster from your checkout | `bin/burrow up local --source . --replicas 3` |
| Cluster end-to-end tests | `E2E_STACK_DIR=~/.burrow/stacks/local go test -tags e2e -v -timeout 30m ./test/e2e` |
| PocketBase migration round trip | `test/e2e/migrate-from-pocketbase.sh /path/to/pocketbase` |
| The chart | `helm lint charts/burrowdb` |
| Terraform | `terraform init -backend=false && terraform validate` in each `deploy/terraform/*` |

## Make a change

1. Fork the repository and create a branch from `dev`, the default branch. Pull requests target `dev`;
   releases are cut from it.
2. Keep the change focused: one fix or feature per pull request.
3. Add or update tests. Unit tests sit next to the code. Behaviour that needs several replicas belongs
   in `test/e2e`.
4. **Engine changes** (`engine/`, `dbx/`): keep the patch small, do not reformat upstream code, and
   add or update the entry in [engine/PATCHES.md](engine/PATCHES.md). Run the engine suite on
   PostgreSQL.
5. Update the docs in `docs/guide/` when you change what users see: commands, flags, environment
   variables, Helm values, error messages.
6. Add a line under `[Unreleased]` in [CHANGELOG.md](CHANGELOG.md).

## Commits and pull requests

- Commit messages follow [Conventional Commits](https://www.conventionalcommits.org): `feat:`, `fix:`,
  `docs:`, `test:`, `refactor:`, `chore:`, `perf:`, `ci:`. Use the scope `engine` for engine patches,
  for example `fix(engine): ...`.
- A pull request says what changed, why, and how you tested it. Link the issue it closes.
- A maintainer reviews it. Changes to the engine patch series, the cluster model (roles, leases,
  realtime bridge, migrations) or the release process get a second review once the project has more
  than one listed maintainer (see [GOVERNANCE.md](GOVERNANCE.md)).

## Licensing of contributions

burrowDB is licensed under Apache-2.0. By sending a contribution you agree that it is licensed under
the same terms (section 5 of the license). Changes to `engine/` and `dbx/` are contributed under their
MIT licenses, so they can go upstream.

We encourage signing off commits with the [Developer Certificate of Origin](https://developercertificate.org)
(`git commit -s` adds `Signed-off-by: Your Name <you@example.com>`). It is not checked or required
today; if that changes, it will be enforced by a CI check and announced here first.
