# Connecting models

topictree does not run unless three models are connected:

- **a growth model**, which files exchanges into the tree;
- **bge-m3**, which embeds text for dense search and growth candidates;
- **a judge** (Clef), which picks the topic at question time.

`topictree serve` refuses to start if any of them is missing. It exits non-zero, names each missing piece and prints the command that fixes it. Recall-only and keyword-only modes are no longer offered.

Users connect models by logging in. API keys still work but are not the main path. Every provider has a model preset, and the preset can be overridden.

## `topictree login <provider>`

| Provider (`--growth` name) | How it signs in | Growth / auxiliary preset |
|---|---|---|
| `chatgpt` | OpenAI's Sign in with ChatGPT for local apps, implemented in `internal/chatgpt`. The browser opens the authorize URL with PKCE (S256), `state` and `nonce`, a loopback callback on `127.0.0.1:<random port>/auth/callback`, scope `openid profile email offline_access resource.invoke chatgpt.tokens.use.direct` and `resource=https://api.openai.com/v1`. The first login uses `dynamic_agent_client` and keeps the `oaiapp_…` client issued in the callback, along with the `ext_agent_host_id`. The id_token is verified against the issuer's JWKS (RS256, iss, aud, exp, sub, nonce). Tokens are refreshed a minute before expiry under the credential store's lock. `logout` revokes the refresh token and keeps the registration, so the next login reuses the issued client. Inference goes to `api.openai.com/v1/responses` under the plan. | `gpt-6-luna`, effort `medium` |
| `claude-cli` (`login claude`) | The user's installed, unmodified `claude` (Claude Code) as a subprocess, signed in with Claude Code's own login. At login, topictree runs `claude --version` and one structured call. topictree never reads Claude Code's credentials. | `claude-haiku-5-5` |
| `cliproxy` | A CLIProxyAPI the user runs. topictree takes `--url` and a client `--key`, checks `/v1/models`, and picks the preset by model family. With `--management-key` and `--provider claude\|codex\|…` it first starts that provider's login through the proxy (`/v8/management/oauth/auth-url?is_webui=true`, the browser, then polling `/oauth/status`) and lists the proxy's credentials afterwards. The management key is not stored. topictree does not bundle or launch CLIProxyAPI. | `claude-*` → `claude-haiku-5-5` over `/v1/messages`; GPT → `gpt-6-luna` over `/v1/responses` |
| `anthropic` | API key from `--key` or stdin, checked with `GET /v1/models`, which spends no tokens. | `claude-haiku-5-5` |
| `openai` | API key, checked the same way. | `gpt-6-luna`, effort `medium` |
| `cloudflare` | Uses `wrangler auth token` when wrangler is installed and logged in; serve then asks wrangler again every five minutes, because wrangler refreshes its own OAuth token. Otherwise it opens the dashboard's API-token page and the user pastes a token (see below). topictree lists the token's accounts with `GET /accounts`, asks which one to use if there are several, and verifies with a one-token bge-m3 call. | Embedding `@cf/baai/bge-m3`; judge `@cf/cloudflare/clef` |

**Not built yet: `opencode`.** The plan is a relay: the topictree OpenCode plugin would answer topictree's model requests with OpenCode's `ctx.experimental.generate`, with the tool's schema in the prompt and fncall validating the answer. It is left out of the provider list until the plugin side exists. `topictree login opencode` says so. TODO.

**Cloudflare token template.** Cloudflare documents pre-filled token links (`permissionGroupKeys=…`), but not the Workers AI permission group's key. topictree therefore opens `dash.cloudflare.com/profile/api-tokens` without a template and tells the user to choose the "Workers AI" template, or a custom token with Account · Workers AI · Read and Edit.

**Choosing the growth provider.** `serve --growth <name>` (or `$TOPICTREE_GROWTH`, or `"growth"` in the config file) picks one provider. Without it, serve uses the only connected growth provider. If several are connected, serve exits with an error that lists them. `--growth codex-cli` and `--growth opencode` are rejected. When `claude-cli` grows and another provider is also connected, that provider answers recall's auxiliary question, because a `claude -p` call is too slow for the prompt's critical path.

**Overrides.** `--growth-model`, `--aux-model`, `--effort`, `--judge-confidence` on the command line, as `TOPICTREE_*` or in the config file. `login --model` stores a growth model per provider. The presets live in one table (`cmd/topictree/providers.go`, `presets`): growth model, effort, auxiliary model, and timeouts.

**Credentials.** On macOS they are stored in the login keychain (`/usr/bin/security`, generic password, service `topictree`, account `<provider>`). A credential is written as hex through `security -i`, so it never shows on a command line. A ChatGPT sign-in is too long for one item, so it is split into `<provider>#1…N` items. On Linux they go to the Secret Service through `secret-tool` when it is installed. Otherwise they go to a 0600 JSON file, `$XDG_CONFIG_HOME/topictree/credentials.json`, written atomically. Every write holds a `flock` on `$XDG_CONFIG_HOME/topictree/credentials.lock`. `--credentials keychain|secret-tool|file` forces a backend, and `$TOPICTREE_KEYCHAIN_SERVICE` changes the service name (tests use this). `topictree accounts` lists what is connected without printing secrets. `topictree logout <provider>` removes it; for `chatgpt` it also revokes the refresh token. `--cf-account`/`--cf-token` (or `CLOUDFLARE_ACCOUNT_ID`/`CLOUDFLARE_API_TOKEN`) still take precedence over a stored Cloudflare login.

**Terms of use.** Using a subscription through CLIProxyAPI, or any other proxy, is the user's decision and responsibility. The relevant terms are Anthropic's and OpenAI's, and the README links them. topictree only connects to the proxy the user points it at.

## Requests that differ by route

- **chatgpt (SIWC).** Every request streams (`stream:true`), sends `store:false`, and puts system text in `instructions`. It sends neither `max_output_tokens` nor `temperature`. The client reads the server-sent events to `response.completed`; `response.failed`, `response.incomplete` and `error` events are errors. Whether a forced `tool_choice` with a strict schema survives on this route is checked live by `topictree login chatgpt --probe`. The probe makes one forced-call request and records the answer with the credential. If the route does not honour forced calls, growth asks for the JSON object in the answer text instead (see fncall below). **Not verified:** no live probe was run while building this; its result is unknown until a user runs it.
- **claude-cli.** One `claude -p --model <m> --output-format json --json-schema <tool schema> --tools "" --max-turns 1 --no-session-persistence --strict-mcp-config --system-prompt <system>` per decision. The user message goes on stdin, and the working directory is the temp directory so no project `CLAUDE.md` is loaded. `--bare` is not used, because it requires an API key. `structured_output` becomes the call's arguments. When it is absent (the model declined), the answer is a call-less response, which fncall rejects and repairs. Each call runs in its own process group and is killed as a group when the context ends or the timeout passes. The environment carries `TOPICTREE_NESTED=1`, and `topictree hook` does nothing when that is set, so Claude Code's own topictree hooks never record a growth call as an exchange. **Latency:** each call starts a process and a session. Expect several seconds per decision, and a growth step makes two to five decisions. Timeouts are 60 s for growth and 6 s for the auxiliary model, and the auxiliary model is used only when no faster route is connected.
- **cliproxy.** The same Responses or Messages request as the API route, sent to `<url>/v1`. The proxy may relax `strict`; fncall's validation and repair rounds cover that.
- **fncall JSON-text fallback.** A model whose route cannot force a call returns `fncall.ErrNoForcedCall` (`llm.OpenAI.NoForce`). `fncall.Ask` then asks with no tool. The instructions carry the JSON schema and ask for exactly one JSON object. The text from its first `{` to its last `}` is validated, and repaired, exactly like call arguments. The switch does not use up a repair round.

## Workers AI errors

| Error | Handling |
|---|---|
| `3036` (daily free allocation used up) | `workersai.ErrDailyLimit`. The growth step's claim is released without counting an attempt, and all growth pauses until 00:00 UTC. `/v1/workspaces/{ws}/status` reports `paused:{reason:"workers_ai_daily_limit", until}`. `topictree login cloudflare` warns about it. Not built: `topictree accounts` does not show it, because accounts does not talk to a running serve. |
| `3040` (out of capacity) | `workersai.ErrCapacity`. Retried twice with jittered waits (about 0.2–0.5 s, then twice that) within the call's timeout. |
| `5035` (paid plan required) | `workersai.ErrPaidPlan`. `topictree login cloudflare` fails with this explanation. |
