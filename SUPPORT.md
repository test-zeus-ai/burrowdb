# Getting help

- **Docs first.** The [guides](docs/guide/index.md) have one page per task. Most PocketBase questions
  (collections, rules, auth, SDKs, hooks) are answered by the [PocketBase docs](https://pocketbase.io/docs/),
  which apply to burrowDB unchanged except where
  [What is different from PocketBase](README.md#what-is-different-from-pocketbase) says otherwise.
- **Check your deployment**: `burrow status` and `burrow doctor` say whether the server is ready and
  what a cluster still needs (S3 files, SMTP, backups, app URL).
- **Questions and ideas**: GitHub Discussions on this repository (or an issue while Discussions are
  off).
- **Bugs**: open an issue with what you ran, what you expected, the error message, and your versions.
  Remove passwords, tokens, connection strings and internal host names from anything you paste.
- **Security issues**: never in public. Follow [SECURITY.md](SECURITY.md).

Your coding agent can help too: `burrow skills install` gives it the burrowDB skills, and `burrow mcp`
lets it read collections, records, logs and settings. See
[Coding agents](docs/guide/coding-agents.md).

burrowDB is maintained by a small team. There is no paid support and no response-time promise for
issues and discussions; security reports follow the timeline in SECURITY.md.
