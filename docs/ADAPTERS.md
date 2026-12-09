# Agent adapters (phase 5)

Each coding agent connects to `kt serve` in two ways:

- **Hooks or a plugin** inject recall before the agent answers and record each exchange after it.
- **MCP** gives the agent on-demand tools.

Platform limits, such as the size of an injection, are handled here. The core and the service do not know about them.

The facts below were verified on 2026-12-09 against Claude Code (code.claude.com/docs/en/hooks), Codex rust-v0.175.0 (learn.chatgpt.com/docs/hooks) and OpenCode v2.4.6 (V2 plugin API, the published `@opencode/plugin@2.4.6` types). The implementation was rechecked against the same sources on 2026-12-09; corrections to the original spec are listed at the end.

## Shared pieces

- `kt hook <agent> <event>` reads the event JSON from stdin and calls the service over HTTP. It prints only the JSON the agent expects. Neither the hook nor the service writes anything else to stdout.
- **Fail open.** If the service is down, slow or erroring, or the hook is misconfigured (no token, bad workspace, bad stdin), the hook prints nothing and exits 0, so the user's turn is never blocked. Errors are written to the hook log at `$XDG_STATE_HOME/kt/hook.log` (default `~/.local/state/kt/hook.log`; moved to `hook.log.1` past 1 MiB). Only usage errors (an unknown agent or event) exit non-zero, because they mean the install is wrong.
- **Client configuration** (`kt hook`, `kt mcp`, same precedence as `kt serve`): flag, then `KT_<FLAG>`, then the config file (`--config`, `$KT_CONFIG`, `$XDG_CONFIG_HOME/kt/config.json`, the file `kt serve` reads), then the default.

  | Flag | Default | Meaning |
  |---|---|---|
  | `-addr` | `127.0.0.1:7477` | `kt serve`'s listen address (an unspecified host means this machine) or a base URL |
  | `-token` | (required) | the bearer token |
  | `-workspace` | per user | workspace UUID; default `tree.NameUUID("workspace\0" + $USER)` |
  | `-timeout` | 8 s (hooks), 60 s (mcp) | bound on each call to the service |

- **Timeouts.** The installed hooks have `timeout` 10 s (prompt) and 30 s (stop); the client gives up after 8 s, so the agent never kills a hook mid-call.
- **Pairing a prompt with its reply.**
  - At prompt time, inject (`POST /v1/workspaces/{ws}/turns` `{agent, session_id, turn_key, prompt, max_bytes}`) records the prompt as a pending turn keyed by `(agent, session_id, turn_key)` and returns the recall text in the same response. The turn gets its user and assistant message ids at that moment; the packet's `message_id` is the user message id.
  - At stop time, record (`PUT /v1/workspaces/{ws}/turns/{agent}/{session}/{turn_key}/reply` `{text}`) sends the final reply. The first reply stores the exchange through the same path as `POST /exchanges` (retention allowed) and queues it.
  - The turn key is the Claude `prompt_id`, the Codex `turn_id`, or the OpenCode user `messageID`.
  - The conversation id is derived, not stored per session: `tree.ConversationID(agent, session_id)`, a version 5 UUID. Every turn of one session lands in one conversation.
  - **Repeated replies** (Stop fires again after a stop-hook continuation): *last before claim wins, else ignored.* A later reply replaces the assistant text while the exchange's queue item is still `pending` and no growth op refers to it (`outcome: "updated"`). Once the worker has claimed it, or it has been grown, the reply is ignored (`outcome: "ignored"`), so nothing already grown changes.
  - Pending turns older than 24 h (`tree.TurnTTL`) are dropped; a reply after that gets 404, which the hook treats as nothing to do. So does a reply whose prompt was never recorded (the service was down at prompt time).
- **Workspace.** `KT_WORKSPACE` (a UUID) if set, otherwise the per-user default above. The OpenCode plugin derives the same id.
- **Injection budget.**
  - The service renders the packet under the byte budget the adapter passes, which is `max_bytes` on inject. The packet is upstream's `renderTreePacket` JSON, marked as reference data, not instructions; items are dropped whole from the end, never cut mid-JSON.
  - Claude Code: 10,000 characters per string. Anything over that is spilled to a file with only a 2,000-character preview. The adapter requests `max_bytes` = 9,000 UTF-8 bytes (never more than 9,000 characters), and then checks the rendered text against 10,000 UTF-16 code units; if it is over, trailing items are dropped and the packet re-rendered.
  - Codex: about 2,500 tokens by default, then spilled. The hook config sets `additionalContextLimit` to 16,000 and the adapter requests the same 32,000 bytes as upstream.
  - OpenCode: no documented cap. It uses the upstream budget (32,000 bytes).
- **Turns the agent did not start from user input** cannot be told apart in Claude Code's UserPromptSubmit input (scheduled tasks, `/loop`, background subagents reporting back all fire it with a plain `prompt`), so they are injected and recorded like any turn. Empty prompts are skipped. A prompt without a turn key (Claude sends no `prompt_id` before the first user input) is recalled for but not recorded.

## Claude Code

| Event | Input used | Output |
|---|---|---|
| `UserPromptSubmit` (command hook, exec form, `timeout` 10) | `session_id`, `prompt_id`, `prompt` | `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"…"}}`, or nothing |
| `Stop` (command hook, exec form, `async: true`, `timeout` 30) | `session_id`, `prompt_id`, `last_assistant_message` | nothing. It never blocks |
| `StopFailure` | — | Not installed. Its `last_assistant_message` is the API error string; `kt hook claude stop` also ignores input whose `hook_event_name` is `StopFailure` |

- `kt install claude [--write] [--bin kt]` writes a **local plugin marketplace** under `$XDG_DATA_HOME/kt/claude-marketplace/`:
  - `.claude-plugin/marketplace.json` (marketplace `kt-local`)
  - `plugins/kt/.claude-plugin/plugin.json`
  - `plugins/kt/hooks/hooks.json`: the two hooks in exec form (`"command": "kt", "args": ["hook","claude",…]`), so no shell quoting is involved
  - `plugins/kt/.mcp.json`: `{"mcpServers":{"kt":{"command":"kt","args":["mcp"]}}}`

  and prints how to add it:

  ```sh
  claude plugin marketplace add ~/.local/share/kt/claude-marketplace
  claude plugin install kt@kt-local
  ```

- The binary is found on `PATH`; `--bin /abs/path/kt` writes an absolute path instead. The alternative to the plugin is the same `hooks` object in `~/.claude/settings.json` plus `claude mcp add kt -- kt mcp`.
- Workspace trust: hooks do not run until the folder is trusted. This is documented for users.

## Codex

| Event | Input used | Output |
|---|---|---|
| `UserPromptSubmit` (command, `timeout` 10, `additionalContextLimit` 16000) | `session_id`, `turn_id`, `prompt` | same `hookSpecificOutput` JSON, or nothing |
| `Stop` (command, `async: true`, `timeout` 30) | `session_id`, `turn_id`, `last_assistant_message` (can be null; skipped if so) | nothing (exit 0 with no output is success; plain text is invalid here) |

- `kt install codex [--write] [--bin kt]` merges into `$CODEX_HOME` (default `~/.codex`):
  - `hooks.json`: kt's two handlers are added as their own matcher groups; earlier kt groups (recognised by `hook codex` in the command) are replaced, every other key, event and handler is kept.
  - `config.toml`: the `[mcp_servers.kt]` table (and any `[mcp_servers.kt.*]` sub-tables) is replaced with `command = "kt"`, `args = ["mcp"]`; every other line, comments included, is kept.
  - Each file that changes is first copied to `<file>.kt-backup-<UTC time>`. A file that would not change is not written. A `hooks.json` that is not JSON is left alone and the install fails.
- Every user hook must be trusted once in `/hooks`. Trust is tied to the hook's hash, so a changed hook needs it again. `kt install codex` prints this instruction.

## OpenCode (V2 plugin, npm `opencode-kt`, `adapters/opencode/`)

- `Plugin.define({ id: "kt", setup(ctx) { … } })` with three hooks:
  - `ctx.session.hook("prompt", e => …)` takes `e.prompt.text`, `e.sessionID` and `e.messageID`, calls inject, and caches the packet per `messageID` (the last 64). It does **not** edit the prompt. A repeated `prompt` for the same message does not call the service again.
  - `ctx.session.hook("context", e => e.system.push({type:"text", text: cached}))` re-sends the same cached text on every step, which keeps the prompt cache stable.
  - `ctx.session.hook("experimental.idle", ({sessionID}) => …)` reads `ctx.session.context({sessionID})`, takes the last assistant message, joins its `text` parts and calls record with the user message before it as the turn key. It is deduplicated by assistant message id.
- MCP is added as `kt` (`type: "local"`, `command: [bin, "mcp"]`) via `ctx.mcp.transform`.
- The plugin calls the service over `fetch` with an 8 s timeout and swallows every error. It reads plugin options, then `KT_ADDR`/`KT_TOKEN`/`KT_WORKSPACE`/`KT_BIN`, then the kt config file; without a token it registers nothing.
- `kt install opencode [--write]` copies the plugin into `$XDG_CONFIG_HOME/opencode/plugins/kt/`, which OpenCode discovers without a config change. Published use: `"plugins": ["opencode-kt"]` in `opencode.json`.

## MCP (`kt mcp`, stdio, a proxy to the service)

These are on-demand tools. They do not replace injection. Server: the official Go SDK, `github.com/modelcontextprotocol/go-sdk` v1.9.1 (latest stable on 2026-12-09). Every description of a tool or resource that returns memory says it is untrusted reference data.

| Tool | Purpose | Service call |
|---|---|---|
| `recall` | Search memory for a question, with an optional `max_bytes` (at most 32,000) | `POST /recall` (conversation `tree.ConversationID("mcp", workspace)`) |
| `read_node` | A node's summary, children, links and its 20 most recent source exchanges | `GET /nodes/{id}?sources=true` |
| `list_topics` | Top-level nodes | `GET /nodes`, roots only |
| `forget` | Remove exchanges; refuses unless `confirmed: true` (set after the user confirmed) | `POST /forget` |
| `status` | Queue status and tree size | `GET /status` |

Resources: `kt://nodes` (every live node) and the template `kt://nodes/{id}` (as `read_node`). Service errors become tool errors (`isError`), not protocol errors, so the session survives the service being down.

## Not in this phase

- The Agent Plugins 1.1 portable hooks are a working draft, and their `Stop` event carries no reply text, so they cannot record exchanges. Revisit when they do.
- The Jev judge.

## Verified vs not verified

- Verified here: every stdin→stdout mapping against sample payloads with the documented fields (golden tests), fail-open, turn pairing in both stores, Claude's character budget, an end-to-end run through `run()`, the MCP server through the SDK's in-memory client, install merges in a temporary HOME, and the OpenCode plugin's type-check against `@opencode/plugin@2.4.6` plus a bun test with a fake context.
- Not verified: real agent processes. No Claude Code, Codex or OpenCode was run against these hooks, the plugin or `kt mcp`; behaviour such as trust prompts, async hook scheduling, spilling, and whether OpenCode's `experimental.idle` fires as documented is taken from the documentation only.

## Corrections to the original spec (found while implementing)

- Claude's `UserPromptSubmit` input has no field that marks scheduled, `/loop` or background-subagent turns, so "recorded but not injected" for them cannot be implemented; they are treated as user turns.
- Codex `Stop` with exit 0 and no output is success ("Exit 0 with no output is treated as success"); `{}` is not needed. Plain text is what is invalid.
- `additionalContextLimit` is in approximate tokens, not bytes, so it is set to 16,000 tokens (enough for a 32,000-byte packet) rather than "the budget".
- The `cwd` field of Claude's prompt input is not used: the workspace is per user, not per directory.
- Claude hooks are written in exec form (`command` + `args`), which the hooks reference recommends whenever paths may contain spaces.
