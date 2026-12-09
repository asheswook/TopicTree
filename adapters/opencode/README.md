# opencode-kt

The OpenCode V2 plugin for kt, the knowledge tree memory. It is the OpenCode counterpart of `kt hook`:

- **prompt**: records the user's prompt as a pending turn in `kt serve` and caches the recall text for that message. The prompt itself is not edited.
- **context**: adds the cached text as a system part on every step of the turn. The text is the same each time, so the prompt cache stays stable.
- **experimental.idle**: records the last assistant message's text as the reply, once per assistant message.
- **mcp.transform**: adds the `kt` MCP server (`kt mcp`).

Every failure is swallowed. kt being down never blocks a turn.

## Install

```sh
kt install opencode --write   # copies package.json and src/index.ts to ~/.config/opencode/plugins/kt
```

Or, once published, add it to `opencode.json`:

```jsonc
{ "plugins": ["opencode-kt"] }
```

Configuration is resolved in this order: plugin `options` (`addr`, `token`, `workspace`, `bin`), then `KT_ADDR`, `KT_TOKEN`, `KT_WORKSPACE` and `KT_BIN`, then the kt config file (`$KT_CONFIG` or `~/.config/kt/config.json`). Without a token the plugin does nothing.

## Status

- **Type-checked** with `tsc --noEmit` against the published `@opencode/plugin@2.4.6` types (`Plugin.define`, `Plugin.Context["session"].hook` for `prompt`, `context` and `experimental.idle`, `session.context`, `mcp.transform`).
- **Tested** with `bun test`, using a fake context and a fake `fetch`.
- **Not run inside a real OpenCode.** Hook timing, especially when `experimental.idle` fires, which is marked experimental, comes from the type documentation only.

## Develop

```sh
bun install
bun test
bunx tsc --noEmit
```
