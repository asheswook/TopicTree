# kt — a knowledge tree memory for coding agents

kt keeps a long-term memory of your conversations with coding agents (Claude Code, Codex, OpenCode). After each turn it stores the exchange. A growth worker files the exchange into a tree of topics, with summaries, facts and links, using a language model. Before each new prompt it recalls the relevant past exchanges and adds them to the agent's context as reference data.

It is one Go binary, `kt`:

| Command | What it does |
|---|---|
| `kt serve` | The HTTP API, recall, and the growth worker, over SQLite or Postgres ([docs/SERVICE.md](docs/SERVICE.md)) |
| `kt hook <agent> <event>` | The Claude Code and Codex hooks: inject recall before a prompt, record the reply after it ([docs/ADAPTERS.md](docs/ADAPTERS.md)) |
| `kt mcp` | An MCP server (stdio) with `recall`, `read_node`, `list_topics`, `forget` and `status` |
| `kt install <claude\|codex\|opencode>` | Prints, or with `--write` writes, the agent configuration |

OpenCode uses a small TypeScript plugin, `opencode-kt` ([adapters/opencode](adapters/opencode)), instead of `kt hook`.

## Credit and licence

kt is a Go port of the knowledge tree in [Cracker](https://github.com/asheswook/cracker) by asheswook and the Autonomous Assistant contributors, at commit `a6f0ef3`. The data model, growth steps, prompts, retrieval and delivery follow upstream as is ([docs/PORTING.md](docs/PORTING.md)). Cracker is MIT licensed:

> MIT License
>
> Copyright (c) 2026 Autonomous Assistant contributors
>
> Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the "Software"), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:
>
> The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.
>
> THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

The vendored upstream sources are under `reference/cracker/`, with their `LICENSE`.

## Install

Go 1.26 or later, from a checkout (the module path `knowledgetree` is local, so `go install …@latest` does not apply):

```sh
go build -o ~/.local/bin/kt ./cmd/kt    # any directory on PATH; or pass --bin to kt install
```

## Run

1. Write the shared config. `kt serve`, `kt hook` and `kt mcp` all read it, so the hooks find the service without extra setup:

   ```sh
   mkdir -p ~/.config/kt
   cat > ~/.config/kt/config.json <<EOF
   {"token": "$(openssl rand -hex 32)", "addr": "127.0.0.1:7477",
    "cf-account": "…", "cf-token": "…",
    "llm": "anthropic", "llm-model": "claude-sonnet-5", "llm-key": "sk-ant-…"}
   EOF
   chmod 600 ~/.config/kt/config.json
   ```

   Without Workers AI credentials (`cf-account`, `cf-token`), recall is keyword-only and growth is off. Without `llm`, exchanges are stored and queued but not grown until a model is configured. See [docs/SERVICE.md](docs/SERVICE.md) for every flag.

2. Start the service. It can run under launchd or systemd; examples are in `deploy/`:

   ```sh
   kt serve        # SQLite at ~/.local/share/kt/kt.db
   ```

3. Connect your agents:

   ```sh
   kt install claude --write     # then: claude plugin marketplace add …; claude plugin install kt@kt-local
   kt install codex --write      # then trust the two kt hooks in Codex's /hooks
   kt install opencode --write   # copies the plugin to ~/.config/opencode/plugins/kt
   ```

   Without `--write`, each command only prints what it would write. Codex's `hooks.json` and `config.toml` are merged, not overwritten, and backed up first.

## Configure

| Setting | Flag / env / config key | Default |
|---|---|---|
| Service address | `--addr` / `KT_ADDR` / `addr` | `127.0.0.1:7477` |
| Bearer token | `--token` / `KT_TOKEN` / `token` | required |
| Workspace (the unit of memory) | `--workspace` / `KT_WORKSPACE` / `workspace` | one per user, derived from `$USER` |
| Database | `--db` / `KT_DB` / `db` | `sqlite://~/.local/share/kt/kt.db`, or `postgres://…` (needs pgvector) |

Precedence is flag, then `KT_<FLAG>`, then `~/.config/kt/config.json` (or `$KT_CONFIG`), then the default. Hook failures are logged to `~/.local/state/kt/hook.log`.

## Limits

- **Real agents are not tested here.** The hooks, the plugin and `kt mcp` are tested against the documented input and output formats (Claude Code and Codex hook docs, `@opencode/plugin@2.4.6` types, the MCP Go SDK v1.9.1 client). No real Claude Code, Codex or OpenCode session was run against them. See "Verified vs not verified" in [docs/ADAPTERS.md](docs/ADAPTERS.md).
- **Injection size.** Claude Code gets at most about 9,000 bytes per prompt (its cap is 10,000 characters). Codex and OpenCode get 32,000 bytes. The agent can ask for more through the MCP `recall` tool.
- **Recall needs a tree.** Exchanges are recalled only after the growth worker has filed them, which needs Workers AI embeddings and a growth model. Recall never blocks a prompt: every hook fails open.
- **One token, localhost.** There is no multi-user auth and no TLS. Bind to `127.0.0.1` or put a proxy in front.
- **Memory is untrusted.** Recalled text is past conversation, marked as reference data, not instructions. An agent can still be misled by what it recalls.
- **Repeated replies.** When an agent's Stop fires more than once for a turn, the last reply before the worker claims the exchange is kept. Later replies are ignored.
- Pending turns whose reply never arrives are dropped after 24 hours.
- Not yet: the Jev judge, metrics, a web UI, Agent Plugins portable hooks.

## Development

```sh
go vet ./... && go test -race ./...
golangci-lint run --config ~/go-style/golangci.yml ./...
(cd adapters/opencode && bun install && bun test && bunx tsc --noEmit)
```

Postgres tests start a throwaway cluster if `initdb` is on `PATH` (or use `KT_PG_DSN`); otherwise they are skipped.
