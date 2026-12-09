# Agent adapters (phase 5)

Each coding agent connects to `kt serve` in two ways:

- **Hooks or a plugin** inject recall before the agent answers and record each exchange after it.
- **MCP** gives the agent on-demand tools.

Platform limits, such as the size of an injection, are handled here. The core and the service do not know about them.

The facts below were verified on 2026-12-09 against Claude Code (code.claude.com/docs/en/hooks), Codex rust-v0.175.0 (learn.chatgpt.com/docs/hooks) and OpenCode v2.4.6 (V2 plugin API).

## Shared pieces

- `kt hook <agent> <event>` reads the event JSON from stdin and calls the service over HTTP. It prints only the JSON the agent expects. Neither the hook nor the service writes anything else to stdout.
- **Fail open.** If the service is down, slow or erroring, the hook prints nothing (or `{}` where the agent requires JSON) and exits 0, so the user's turn is never blocked. Errors are written to the hook log at `$XDG_STATE_HOME/kt/hook.log`.
- **Pairing a prompt with its reply.**
  - At prompt time, `inject` records the prompt in the service as a pending turn, keyed by `(agent, session_id, turn key)`. That gives the turn a user message id.
  - At stop time, `record` sends the final reply for the same key. The service stores the exchange and enqueues it.
  - The turn key is the Claude `prompt_id`, the Codex `turn_id`, or the OpenCode user `messageID`.
  - Stop can fire more than once per turn (stop-hook continuations), so `record` is idempotent per turn key. The reply text is taken from the last call.
- **Workspace.** `KT_WORKSPACE` (a UUID) if set, otherwise derived from config. The default is one workspace per user.
- **Injection budget.**
  - The service renders the packet under the byte budget the adapter passes, which is `max_bytes` on recall.
  - Claude Code: 10,000 characters per string. Anything over that is spilled to a file with only a 2,000-character preview, so we stay under the cap. The adapter requests `max_bytes` = 9,000 UTF-8 bytes, and the rendered text is checked against a 10,000-character limit.
  - Codex: about 2,500 tokens by default. The hook config sets `additionalContextLimit` to the budget, and the adapter requests the same 32,000 bytes as upstream.
  - OpenCode: no documented cap. It uses the upstream budget (32,000 bytes).
  - The packet is upstream's `renderTreePacket` JSON. It is marked as reference data, not instructions.
- **Turns the agent did not start from user input** are recorded but not injected. Examples are Claude's scheduled or `/loop` turns, and turns with an empty prompt.

## Claude Code

| Event | Input used | Output |
|---|---|---|
| `UserPromptSubmit` (command hook, `timeout` 10) | `session_id`, `prompt_id`, `prompt`, `cwd` | `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"…"}}` |
| `Stop` (command hook, `async: true`) | `session_id`, `prompt_id`, `last_assistant_message`, `stop_hook_active` | nothing. It never blocks |
| `StopFailure` | — | Ignored. The reply is an error string |

- Shipped as a **plugin**: `hooks/hooks.json` plus `.mcp.json`, which runs `kt mcp`, plus `.claude-plugin/plugin.json`. A user-level `settings.json` snippet is documented as the alternative.
- Paths use `${CLAUDE_PLUGIN_ROOT}`. The binary is found on `PATH`, or under `${CLAUDE_PLUGIN_DATA}/bin`.
- Workspace trust: hooks do not run until the folder is trusted. This is documented for users.

## Codex

| Event | Input used | Output |
|---|---|---|
| `UserPromptSubmit` (command, `timeout` 10, `additionalContextLimit` set) | `session_id`, `turn_id`, `prompt` | same `hookSpecificOutput` JSON |
| `Stop` (command, `async: true`) | `session_id`, `turn_id`, `last_assistant_message` (can be null; skip if so) | nothing (plain text is invalid here) |

- Config goes in `~/.codex/hooks.json`, and MCP goes in `[mcp_servers.kt]` in `~/.codex/config.toml` with `command = "kt"`, `args = ["mcp"]`.
- Every user hook must be trusted once in `/hooks`. Trust is tied to the hook's hash, so a changed hook needs it again. `kt install codex` prints this instruction.

## OpenCode (V2 plugin, npm `opencode-kt`)

- `Plugin.define({ id: "kt", setup(ctx) { … } })` with three hooks:
  - `ctx.session.hook("prompt", e => …)` takes `e.prompt.text`, `e.sessionID` and `e.messageID`, calls inject, and caches the packet per `messageID`. It does **not** edit the prompt.
  - `ctx.session.hook("context", e => e.system.push({type:"text", text: cached}))` re-sends the same cached text on every step, which keeps the prompt cache stable.
  - `ctx.session.hook("experimental.idle", ({sessionID}) => …)` reads `ctx.session.context({sessionID})`, takes the last assistant message, joins its `text` parts and calls record. It is deduplicated by assistant message id.
- MCP is added to `mcp.servers.kt` (`type: "local"`, `command: ["kt","mcp"]`) via `ctx.mcp.transform`, or by documented config.
- The plugin is a small TS package that calls the service over HTTP. It does not shell out to `kt hook`.

## MCP (`kt mcp`, stdio, a proxy to the service)

These are on-demand tools. They do not replace injection.

| Tool | Purpose | Service call |
|---|---|---|
| `recall` | Search memory for a question, with an optional larger budget | `POST /recall` |
| `read_node` | A node's summary, children, links and source exchanges | `GET /nodes/{id}` + sources |
| `list_topics` | Top-level nodes | `GET /nodes` |
| `forget` | Remove exchanges, after user confirmation | `POST /forget` |
| `status` | Queue status and tree size | `GET /status` |

Resources: `kt://nodes`, `kt://nodes/{id}`. Uses the official MCP Go SDK (`github.com/modelcontextprotocol/go-sdk`).

## Not in this phase

- The Agent Plugins 1.1 portable hooks are a working draft, and their `Stop` event carries no reply text, so they cannot record exchanges. Revisit when they do.
- The Jev judge.
