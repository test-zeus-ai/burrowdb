# Coding agents

burrowDB gives coding agents two things:

- **`burrow mcp`**, an MCP server with tools to read and change a running burrowDB.
- **Skills**: short instructions that teach an agent how to set up, use, migrate to and operate
  burrowDB. They live in [`skills/`](../../skills/) and are also built into the binary.

Both work with any agent that speaks MCP or reads `SKILL.md` files: Claude Code, Codex, Cursor and others.

## The MCP server

`burrow mcp` uses the same server URL and token as the rest of the CLI: `--url` and `--token`,
`BURROW_URL` and `BURROW_TOKEN`, or the stored `burrow login`. Log in once, then register it.

```bash
burrow login --url http://127.0.0.1:8090 --email admin@example.com --password-stdin < password.txt
```

### Claude Code

```bash
claude mcp add burrowdb -- burrow mcp
claude mcp add burrowdb --env BURROW_URL=https://api.example.com --env BURROW_TOKEN=YOUR_TOKEN -- burrow mcp
```

### Codex

```bash
codex mcp add burrowdb -- burrow mcp
```

Or in `~/.codex/config.toml`:

```toml
[mcp_servers.burrowdb]
command = "burrow"
args = ["mcp"]
env = { BURROW_URL = "http://127.0.0.1:8090" }
```

### Cursor

`.cursor/mcp.json` in the project (or `~/.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "burrowdb": {
      "command": "burrow",
      "args": ["mcp"],
      "env": { "BURROW_URL": "http://127.0.0.1:8090" }
    }
  }
}
```

### Tools

Read tools:

| Tool | What |
| --- | --- |
| `status` | Health, readiness, version, and whether the token is a superuser |
| `list_collections`, `get_collection` | Schema, API rules and indexes |
| `list_records`, `get_record` | Records, with PocketBase filter, sort, expand and fields |
| `file_url` | URL of a stored file, with a short-lived token for protected files |
| `list_logs` | Recent request and app logs (superuser) |
| `list_backups` | Backups (superuser) |
| `get_settings` | App settings, secrets masked (superuser) |

Write tools. Each refuses to run unless the call has `confirm=true`. The server's instructions tell the
agent to say what it will change and get your go-ahead first.

| Tool | What |
| --- | --- |
| `create_record`, `update_record`, `delete_record` | Change records |
| `save_collection` | Create a collection, or update one |
| `import_collections` | Create or update many collections; `delete_missing` drops collections not listed, with their data |
| `sql` | One SQL statement on the data database, through the superuser SQL console |
| `create_backup` | Create a backup now |

The token decides what the tools can do. A superuser token can do everything above; a user token gets
what the collection API rules allow.

To give an agent read access only:

```bash
burrow mcp --read-only          # write tools are not registered at all
```

### Over HTTP

```bash
burrow mcp --listen 127.0.0.1:8765
```

serves the same tools as streamable HTTP. The MCP endpoint has no authentication of its own: anyone who
can reach the address acts with the token `burrow mcp` was started with. Bind it to `127.0.0.1` unless
you put your own authentication in front.

## Skills

| Skill | Covers |
| --- | --- |
| `burrow-setup` | Install the CLI and bring up a stack locally, on kind, on Kubernetes or in a cloud |
| `burrow-connect-app` | Connect an app with the PocketBase SDKs or REST: base URL, auth, realtime, files |
| `burrow-schema-and-data` | Collections, fields, API rules and indexes as code; records, files and SQL |
| `burrow-migrate-from-pocketbase` | Move a PocketBase app to burrowDB with a short maintenance window |
| `burrow-operate` | Health, scaling, backups, upgrades, pgbouncer, logs |
| `burrow-hooks-at-scale` | JS hooks that behave with many API replicas and a cron worker |

Install them from the binary:

```bash
burrow skills list
burrow skills install                          # all of them, into ~/.claude/skills
burrow skills install burrow-setup burrow-operate
burrow skills install --dir ~/.codex/skills    # any other skills directory
burrow skills install --force                  # replace copies already there
```

### Claude Code plugin

The repository is also a Claude Code plugin marketplace. The plugin bundles the skills and registers
`burrow mcp`:

```text
/plugin marketplace add test-zeus-ai/burrowdb
/plugin install burrowdb@burrowdb
```

The plugin's skills are namespaced, for example `burrowdb:burrow-setup`. Its MCP server reads
`BURROW_URL` (default `http://127.0.0.1:8090`) and `BURROW_TOKEN` from your environment. Without
`BURROW_TOKEN` it uses the token `burrow login` stored for that URL. You still need the `burrow` binary on your `PATH`.

## Working on burrowDB itself

Agents changing this repository should read [AGENTS.md](../../AGENTS.md).
