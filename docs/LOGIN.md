# Connecting models (design)

topictree does not run unless three models are connected:

- **a growth model**, which files exchanges into the tree;
- **bge-m3**, which embeds text for dense search and growth candidates;
- **a judge** (Clef by default), which picks the topic at question time.

`topictree serve` refuses to start if any of them is missing. It names each missing piece and prints the command that fixes it. Recall-only and keyword-only modes are no longer offered.

Users connect models by logging in. Pasting API keys is still possible but is not the main path. Every provider has a model preset, and the preset can be overridden.

## `topictree login <provider>`

| Provider | How it signs in | Growth / auxiliary preset |
|---|---|---|
| `chatgpt` | OpenAI's official Sign in with ChatGPT for open-source local apps. topictree implements it directly: browser, PKCE, loopback callback, refresh before expiry. Inference goes to `api.openai.com/v1/responses` under the subscription. | `gpt-6-luna`, effort `medium` |
| `cliproxy` | A CLIProxyAPI the user runs. topictree is given its base URL and client key, then lists the proxy's models. If the user supplies the management key, topictree can start a Claude, Codex or other login through the proxy's management API and wait for it. topictree does not embed or bundle CLIProxyAPI. | By upstream family: `claude-*` → `claude-haiku-5-5`; GPT → `gpt-6-luna` |
| `anthropic` | API key, verified with one call. | `claude-haiku-5-5` |
| `openai` | API key, verified with one call. | `gpt-6-luna`, effort `medium` |
| `opencode` | Through the topictree OpenCode plugin, which answers topictree's model requests with OpenCode's own `ctx.experimental.generate`. No separate login is needed. | Follows the user's connected OpenCode provider: `opencode-go` → `gpt-6-luna`; Anthropic → `claude-haiku-5-5`; OpenAI → `gpt-6-luna` |
| `cloudflare` | Takes a token from `wrangler auth token` when wrangler is logged in. Otherwise it opens a token-creation link with the Workers AI permission pre-filled and the user pastes the token. topictree then discovers the account, lets the user pick one if there are several, and runs a one-token bge-m3 call to verify. | Embedding `@cf/baai/bge-m3`; judge `@cf/cloudflare/clef` |

**Overrides.** Set `--growth-model`, `--aux-model`, `--effort`, `--judge` and `--judge-confidence` on the command line or in the config file.

**Credentials.** Stored in the OS keychain where available, otherwise in a 0600 file under `$XDG_CONFIG_HOME/topictree/`. `topictree accounts` lists what is connected. `topictree logout <provider>` removes it.

**Terms of use.** Using a subscription through CLIProxyAPI, or any other proxy, is the user's decision and responsibility. The relevant terms are Anthropic's and OpenAI's, and the README links them. topictree only connects to the proxy the user points it at.

## Requests that differ by route

- **chatgpt (SIWC).** The request must stream with `store:false` and put system text in `instructions`. Whether a forced function call and a strict schema survive on this route is checked with a live call before release. If they don't, growth falls back to schema-validated JSON output with the existing repair rounds.
- **cliproxy.** Uses the same Responses or Messages request as the API route, sent to the proxy's base URL. The proxy may relax `strict`; fncall's validation and repair rounds already cover that.
- **opencode relay.** `generate.text` takes no schema or tools. The request carries the tool's JSON schema in the prompt, and the answer is validated and repaired by fncall exactly as on the other routes.

## Workers AI errors

| Error | Handling |
|---|---|
| `3036` (daily free allocation used up) | Growth pauses until the reset. Status and `topictree accounts` report it. |
| `3040` (out of capacity) | Retry with jitter. |
| `5035` (paid plan required) | Shown at login. |
