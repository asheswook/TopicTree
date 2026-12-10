# topictree — a topic-tree memory for coding agents

topictree gives Claude Code, Codex and OpenCode a long-term memory that follows your topics instead of your sessions. Every turn you finish is stored, and in the background a language model files it into a tree of topics, sub-topics and standing rules, with short summaries whose facts quote your conversations word for word. Before the agent answers your next prompt, topictree picks the relevant topics and adds the original past exchanges to its context, marked as reference data and kept within the agent's limits. Something you worked out in one session, or in a different agent, comes back when it matters, and you can forget any exchange at any time. The memory design comes from [Cracker](https://github.com/asheswook/cracker) (see [Acknowledgements](#acknowledgements)).

How the tree grows and how recall decides what to show: [docs/MEMORY.md](docs/MEMORY.md).

It is one Go binary, `topictree`:

| Command | What it does |
|---|---|
| `topictree login <provider>` | Connects a model: `chatgpt`, `claude`, `cliproxy`, `anthropic`, `openai` (growth) and `cloudflare` (embeddings and the judge) ([docs/LOGIN.md](docs/LOGIN.md)) |
| `topictree accounts`, `topictree logout <provider>` | Lists what is connected (never secrets); disconnects one |
| `topictree serve` | The HTTP API, recall, and the growth loop, over SQLite or Postgres ([docs/SERVICE.md](docs/SERVICE.md)) |
| `topictree hook <agent> <event>` | The Claude Code and Codex hooks: inject recall before a prompt, record the reply after it ([docs/ADAPTERS.md](docs/ADAPTERS.md)) |
| `topictree mcp` | An MCP server (stdio) with `recall`, `read_node`, `list_topics`, `forget` and `status` |
| `topictree install <claude\|codex\|opencode>` | Prints, or with `--write` writes, the agent configuration |

OpenCode uses a small TypeScript plugin, `opencode-topictree` ([adapters/opencode](adapters/opencode)), instead of `topictree hook`.

## Install

Go 1.26 or later:

```sh
go install github.com/asheswook/topictree/cmd/topictree@latest
```

This puts `topictree` in `$(go env GOBIN)` (default `~/go/bin`); keep that directory on `PATH`, or pass `--bin` to `topictree install`. From a checkout, `go build -o ~/.local/bin/topictree ./cmd/topictree` does the same.

The module path is `github.com/asheswook/topictree`, all lower case, as Go module paths should be. The repository is `github.com/asheswook/TopicTree`; GitHub resolves the path case-insensitively, so the lower-case path fetches the same repository (`go list -m` reports `github.com/asheswook/topictree`; `go install …@latest` works once the repository has a commit on `main`). If the repository moves, the module path changes in one place, the `module` line of `go.mod`, and the imports follow with:

```sh
go mod edit -module github.com/NEW/topictree
grep -rl --include='*.go' 'github.com/asheswook/topictree' . | xargs perl -pi -e 's#github.com/asheswook/topictree#github.com/NEW/topictree#g'
```

The command is deliberately not called `tt`, which Homebrew already uses for Tarantool's CLI. A shell alias is fine if you want one: `alias tt=topictree`.

## Run

1. Connect the models. topictree needs three, and `topictree serve` will not start without them: bge-m3 embeddings and the Clef judge, both on Cloudflare Workers AI, plus one growth model.

   ```sh
   topictree login cloudflare   # uses wrangler's login if you have one, else a pasted API token
   topictree login chatgpt      # Sign in with ChatGPT in the browser; then once: topictree login chatgpt --probe
   ```

   Other growth models work as well; one is enough:

   ```sh
   topictree login claude                                   # your installed Claude Code (claude -p), its own login
   topictree login cliproxy --url http://127.0.0.1:8317 --key <client-key>
   topictree login anthropic                                # or openai: an API key, read from stdin
   ```

   Credentials go to the macOS keychain, the Linux Secret Service, or a 0600 file under `~/.config/topictree/`. `topictree accounts` shows what is connected. [docs/LOGIN.md](docs/LOGIN.md) covers each route, its presets and how much it has been verified.

   Using a ChatGPT or Claude subscription through a proxy such as CLIProxyAPI is your own decision under the vendors' terms: see Anthropic's [legal and compliance](https://code.claude.com/docs/en/legal-and-compliance) page and OpenAI's [terms of use](https://openai.com/policies/terms-of-use/). topictree does not bundle or start any proxy.

2. Write the shared config. `topictree serve`, `topictree hook` and `topictree mcp` all read it, so the hooks find the service without extra setup:

   ```sh
   mkdir -p ~/.config/topictree
   echo '{"token": "'$(openssl rand -hex 32)'", "addr": "127.0.0.1:7477"}' > ~/.config/topictree/config.json
   chmod 600 ~/.config/topictree/config.json
   ```

3. Start the service. It can run under launchd or systemd; examples are in `deploy/`:

   ```sh
   topictree serve        # SQLite at ~/.local/share/topictree/topictree.db
   ```

   If a model is missing, serve exits and prints the `topictree login …` command that connects it. With several growth providers connected, pick one with `--growth` (or `"growth"` in the config).

4. Connect your agents:

   ```sh
   topictree install claude --write     # then: claude plugin marketplace add …; claude plugin install topictree@topictree-local
   topictree install codex --write      # then trust the two topictree hooks in Codex's /hooks
   topictree install opencode --write   # copies the plugin to ~/.config/opencode/plugins/topictree
   ```

   Without `--write`, each command only prints what it would write. Codex's `hooks.json` and `config.toml` are merged, not overwritten, and backed up first.

## Configure

| Setting | Flag / env / config key | Default |
|---|---|---|
| Service address | `--addr` / `TOPICTREE_ADDR` / `addr` | `127.0.0.1:7477` |
| Bearer token | `--token` / `TOPICTREE_TOKEN` / `token` | required |
| Workspace (the unit of memory) | `--workspace` / `TOPICTREE_WORKSPACE` / `workspace` | one per user, derived from `$USER` |
| Database | `--db` / `TOPICTREE_DB` / `db` | `sqlite://~/.local/share/topictree/topictree.db`, or `postgres://…` (needs pgvector) |
| Growth provider | `--growth` / `TOPICTREE_GROWTH` / `growth` | the only connected one |
| Models | `--growth-model`, `--aux-model`, `--effort` | the provider's preset ([docs/LOGIN.md](docs/LOGIN.md)) |
| Credential store | `--credentials` / `TOPICTREE_CREDENTIALS` / `credentials` | the OS keychain if there is one, else `file` |

Precedence is flag, then `TOPICTREE_<FLAG>`, then `~/.config/topictree/config.json` (or `$TOPICTREE_CONFIG`), then the default. Every serve flag is listed in [docs/SERVICE.md](docs/SERVICE.md). Hook failures are logged to `~/.local/state/topictree/hook.log`.

Earlier development builds were called `kt`. They used `KT_*` variables and `kt` directories; to keep their data, move `~/.config/kt/config.json` to `~/.config/topictree/config.json` and `~/.local/share/kt/kt.db` to `~/.local/share/topictree/topictree.db`, then rerun `topictree install` for each agent and remove the old `kt` entries: the Claude plugin `kt@kt-local`, Codex's `[mcp_servers.kt]` table and `~/.config/opencode/plugins/kt`. (`topictree install codex` already replaces the old `kt hook codex` handlers, because it recognises its handlers by `hook codex` in the command.) The old `llm`, `llm-model` and `llm-key` settings are gone: run `topictree login anthropic` or `topictree login openai` instead.

## Limits

- **Real agents are not tested here.** The hooks, the plugin and `topictree mcp` are tested against the documented input and output formats (Claude Code and Codex hook docs, `@opencode/plugin@2.4.6` types, the MCP Go SDK v1.9.1 client). No real Claude Code, Codex or OpenCode session was run against them. See "Verified vs not verified" in [docs/ADAPTERS.md](docs/ADAPTERS.md).
- **Injection size.** Claude Code gets at most about 9,000 bytes per prompt (its cap is 10,000 characters). Codex and OpenCode get 32,000 bytes. The agent can ask for more through the MCP `recall` tool.
- **Recall needs a tree.** Exchanges are recalled only after growth has filed them. Recall never blocks a prompt: every hook fails open.
- **Workers AI free allocation.** When the daily free allocation runs out (error 3036), growth pauses until 00:00 UTC and `/status` reports it. Recall keeps working from the existing tree.
- **Subscription routes are less tested than API keys.** Sign in with ChatGPT and `claude -p` are tested against fakes only. Whether ChatGPT honours forced tool calls is unknown until you run `topictree login chatgpt --probe`; if it does not, growth uses schema-checked JSON text. `claude -p` takes several seconds per decision.
- **One token, localhost.** There is no multi-user auth and no TLS. Bind to `127.0.0.1` or put a proxy in front.
- **Memory is untrusted.** Recalled text is past conversation, marked as reference data, not instructions. An agent can still be misled by what it recalls.
- **Repeated replies.** When an agent's Stop fires more than once for a turn, the last reply before growth claims the exchange is kept. Later replies are ignored.
- Pending turns whose reply never arrives are dropped after 24 hours.
- **Judge.** Recall's judge is Clef. Jev is a documented extension point, not implemented ([docs/JUDGES.md](docs/JUDGES.md)).
- Not yet: metrics, a web UI, Agent Plugins portable hooks.

## Development

```sh
go vet ./... && go test -race ./... && go fix -diff ./...
golangci-lint run ./...   # .golangci.yml: the go-style guide's config (v3.2)
(cd adapters/opencode && bun install && bun test && bunx tsc --noEmit)
```

Postgres tests start a throwaway cluster if `initdb` is on `PATH` (or use `TOPICTREE_PG_DSN`); otherwise they are skipped, so check that `internal/postgres` really ran. Parity goldens: `cd parity && bun gen.ts`, then `git diff --exit-code internal/` (see [parity/README.md](parity/README.md)).

Code layout and the parity rules are in [docs/PORTING.md](docs/PORTING.md). In short: `internal/tree` is the pure tree, `internal/growth` and `internal/retrieval` the two algorithms, `internal/store` the one interface (`store.Workspace`) that `internal/sqlite` and `internal/postgres` implement, and `internal/server` the HTTP API plus the growth loop.

## Acknowledgements

topictree's knowledge tree (the data model, growth steps, prompts, retrieval and delivery) follows the design in [Cracker](https://github.com/asheswook/cracker) by asheswook and the Autonomous Assistant contributors, at commit `a6f0ef3`. [docs/PORTING.md](docs/PORTING.md) records how topictree keeps parity with it. Cracker is MIT licensed:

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
