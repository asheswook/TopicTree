# Service (phase 4)

This phase builds the resident process that runs a knowledge tree for coding agents. Upstream ran the same logic inside a control service and a daemon. Here one binary does both jobs.

## Process model

- One binary, `cmd/topictree`, with subcommands:
  - `topictree serve`: the HTTP API plus the growth loop. It runs as a system service (launchd or systemd; examples in `deploy/`) or on a homelab host.
  - `topictree version`.
  - Phase 5 adds the agent adapters: `topictree hook`, `topictree mcp` and `topictree install` (docs/ADAPTERS.md).
- `main` only installs the signal context and calls `run(ctx, args, stdin, stdout, stderr) error`, which the tests call in-process.
- Storage is chosen by flag or env:
  - `--db sqlite:///path/topictree.db` (default `sqlite://$XDG_DATA_HOME/topictree/topictree.db`, i.e. `~/.local/share/topictree/topictree.db`; the directory is created)
  - `--db postgres://...` (needs pgvector)
- Configuration. Flags are parsed first (so `-h` and flag errors never depend on a config file). Every flag that was not given is then looked up as `TOPICTREE_<FLAG>` in the environment (`-llm-model` → `TOPICTREE_LLM_MODEL`), then in the config file, then left at its default. The config file is a JSON object keyed by flag name (`deploy/config.example.json`). It is read from `--config`, `$TOPICTREE_CONFIG` or `$XDG_CONFIG_HOME/topictree/config.json`. A missing default file is fine; a named one that is missing is an error.

  | Flag | Default | Meaning |
  |---|---|---|
  | `-addr` | `127.0.0.1:7477` | listen address |
  | `-db` | see above | store |
  | `-token` | (required) | bearer token for `/v1` |
  | `-shutdown-timeout` | `10s` | bound on shutdown after SIGINT/SIGTERM |
  | `-max-body` | `1048576` | request body limit (bytes) |
  | `-log-level` | `info` | slog level (logs go to stderr) |
  | `-cf-account`, `-cf-token` | `$CLOUDFLARE_ACCOUNT_ID`, `$CLOUDFLARE_API_TOKEN`, else `topictree login cloudflare` | Workers AI (Clef, bge-m3) |
  | `-judge` | `clef` | the recall judge; `clef` is the only one (docs/JUDGES.md) |
  | `-judge-confidence` | the judge's (clef 0.35) | confidence at or above which the judge decides alone |
  | `-growth` | the only connected provider | growth provider: `chatgpt`, `claude-cli`, `cliproxy`, `anthropic` or `openai` (docs/LOGIN.md); an error if several are connected and none is chosen |
  | `-growth-model`, `-aux-model`, `-effort` | the provider's preset | override the growth model, the recall auxiliary model and the growth reasoning effort |
  | `-credentials` | the OS keychain if there is one | credential store: `keychain`, `secret-tool` or `file` (`$XDG_CONFIG_HOME/topictree/credentials.json`) |

- Required models. `serve` exits non-zero before opening the store unless a growth model, the bge-m3 embedder and the Clef judge are all connected. The message lists each missing one with the `topictree login …` command that connects it (docs/LOGIN.md).
- `serve` follows guide concurrency shape 2. Inside `run`:
  - `http.Server.Serve` and the growth loop (`server.Server.Run`) run under an errgroup. `Run` starts one drain goroutine per workspace with open queue items (found at start, then every 30 s poll, and at once when an exchange or a requeue wakes it). A drain grows that workspace's queue step by step and ends when a claim finds nothing runnable. Every drain is awaited by `Run`. When a growth step fails with Workers AI error 3036 (the daily free allocation is used up), its claim is released without counting an attempt and every workspace's growth pauses until 00:00 UTC; `/status` reports the pause.
  - On SIGINT or SIGTERM: the listener closes, growth is cancelled (a growth step cut short releases its claim, so the item is retried in 60 s instead of after the 10 min lease), `Shutdown` lets requests in flight run until the timeout, and then the store is closed. The whole sequence shares one deadline (`-shutdown-timeout`). Past it, requests are cancelled and their connections closed, and `run` returns without waiting further (invariant 6). Nothing committed is lost; an interrupted growth step is retried from the queue.
- Growth yields to question time (upstream `busy()`). The server counts recalls in flight, and no growth step claims while any recall runs. A claim already in progress finishes.
- The growth memo is persisted per workspace in the store (`knowledge_tree_memo`, `ReadMemo`/`SaveMemo`).

## Identity

- A **workspace** is the unit of memory. Clients pass one (a UUID) in every request. Typical choices are one per user, or one per user and project. It is created on first use.
- A **conversation** is an agent session, for example a Claude Code `session_id` mapped to a UUID. Message ids are UUIDs that the client generates or the server assigns. Ids are stored lowercase. Sequence numbers are assigned by the server per workspace, starting at 1: the user message gets max+1 and its assistant messages the following numbers. They are monotonic and given out atomically when the exchange is stored. SQLite gets this from its single writer; Postgres from a per-workspace advisory lock.

## HTTP API (JSON, under `/v1`)

Authentication is a bearer token from config. A single token is enough for now. The server binds to `127.0.0.1` by default. Request bodies must be one JSON object with no unknown fields.

| Method and path | Body / result | Upstream equivalent |
|---|---|---|
| `POST /v1/workspaces/{ws}/recall` | `{query, conversation_id, message_id?, max_bytes?}` returns `{text, timing}` or `{text:null}`. `message_id` (the turn being answered) is echoed in the packet; one is generated if absent | `KnowledgeTree.reference` → `retrieveTree` |
| `POST /v1/workspaces/{ws}/exchanges` | `{conversation_id, user:{id?, text}, assistant:[{id?, text}], retention_allowed?}` (retention defaults to true) stores the messages and enqueues the user message in one transaction. Returns `201 {user_message_id, assistant_message_ids, sequence, queued, created:true}`. Repeating a stored exchange (same user id and conversation) returns `200` with `created:false` and writes nothing. | the daemon outbox `delivered` plus `enqueue` |
| `POST /v1/workspaces/{ws}/forget` | `{user_message_ids:[...]}` returns `{touched, removed}` | `forget` |
| `GET /v1/workspaces/{ws}/status` | `{queue:{pending,claimed,done,parked}, nodes, links, growth, paused?:{reason, until}}`; `paused` is set while growth waits for the Workers AI daily allocation (error 3036) to reset at 00:00 UTC | `queueStatus` |
| `POST /v1/workspaces/{ws}/requeue` | requeue parked items; returns `{requeued}` | `requeueParked` |
| `GET /v1/workspaces/{ws}/nodes` | `{nodes:[{id,parent_id,kind,title,aliases,status,depth,revision,facts,owners}]}` for live nodes | snapshot |
| `GET /v1/workspaces/{ws}/nodes/{id}` | `{node, children, links}` (404 if unknown); with `?sources=true` also `sources`, the node's 20 most recent owned exchanges as `ReadSources` returns them | snapshot |
| `POST /v1/workspaces/{ws}/turns` | `{agent, session_id, turn_key, prompt, max_bytes?}` records a pending agent turn and recalls for its prompt: `{conversation_id, user_message_id, completed, text, timing?}` (phase 5, docs/ADAPTERS.md) | |
| `PUT /v1/workspaces/{ws}/turns/{agent}/{session}/{turn_key}/reply` | `{text}` completes the turn: `201` with `outcome:"created"` and the exchange fields of `POST /exchanges` the first time; then `200` with `outcome` `updated` (still pending, not grown: the reply text is replaced) or `ignored`. `404` for an unknown or expired turn | |
| `GET /healthz` | `{ok:true}`; no token needed | |

Error mapping is one switch at the HTTP edge (`server.fail`). Errors carry a body of `{error}`:

| Error | Status |
|---|---|
| missing or wrong token | 401 |
| `ErrSchema`, malformed JSON, unknown fields, validation | 400 |
| body over `-max-body` | 413 |
| unknown node, unknown or expired turn (`ErrUnknownTurn`) | 404 |
| `ErrInvalidSource` (for example a message id reused by another message), `ErrInvalidEvidence`, `ErrInvalidOperation`, `ErrStaleRevision`, `ErrStaleClaim` | 409 |
| ctx cancelled (client gone) | nothing written |
| anything else | 500, logged |

Judge and embedding failures never reach a status: retrieval failures that are not cancellation give `{text:null}`, as below.

## Running it

```sh
go build -o topictree ./cmd/topictree
export TOPICTREE_TOKEN=$(openssl rand -hex 32)
./topictree serve --db sqlite:///tmp/topictree.db   # nothing connected yet
# topictree: serve needs three models and is missing:
#   - a growth model: topictree login chatgpt (or: claude, cliproxy, anthropic, openai)
#   - the bge-m3 embedder (Workers AI): topictree login cloudflare
#   - the Clef judge (Workers AI): topictree login cloudflare
# Connect them, then run topictree serve again (docs/LOGIN.md).
```

With models connected (docs/LOGIN.md):

```sh
./topictree login cloudflare
./topictree login chatgpt          # or: claude, cliproxy, anthropic, openai
./topictree serve --db sqlite:///tmp/topictree.db
# topictree: growth: chatgpt gpt-6-luna; recall auxiliary: chatgpt gpt-6-luna
# topictree: serving on http://127.0.0.1:7477 (db sqlite:///tmp/topictree.db)
```

Requests:

```sh
WS=00000000-0000-4000-8000-000000000009
CONV=00000000-0000-4000-8000-000000000001
H="Authorization: Bearer $TOPICTREE_TOKEN"
URL=http://127.0.0.1:7477/v1/workspaces/$WS

curl -sH "$H" $URL/exchanges -d '{"conversation_id":"'$CONV'",
  "user":{"text":"Kafka brokers need three replicas for durability"},
  "assistant":[{"text":"Use min.insync.replicas=2 with three brokers."}]}'
# {"user_message_id":"…","assistant_message_ids":["…"],"sequence":1,"queued":true,"created":true}

curl -sH "$H" $URL/status
# {"queue":{"pending":0,"claimed":0,"done":1,"parked":0},"nodes":1,"links":0,"growth":true}

curl -sH "$H" $URL/recall -d '{"query":"how many kafka replicas?","conversation_id":"'$CONV'"}'
# {"text":"…knowledge_tree_reference…","timing":{"decided_by":"clef",…}}

curl -sH "$H" $URL/nodes
curl -sH "$H" $URL/forget -d '{"user_message_ids":["<user_message_id>"]}'
curl -sH "$H" -X POST $URL/requeue
```

Service examples (not installed): `deploy/dev.topictree.serve.plist` (launchd) and `deploy/topictree.service` (systemd). Each keeps its stop timeout above `-shutdown-timeout`.

## Code

- `cmd/topictree`: `run`, flag and config parsing (`config.go`), model and store wiring plus the shutdown sequence (`serve.go`: `openServer` opens SQLite or Postgres and passes its `Workspace` and `QueuedWorkspaces` method values to `server.New`, `newModels` in `providers.go` the model clients from the stored credentials and the preset table, failing when a required one is missing), the login commands (`login.go`, `login_providers.go`, `accounts.go`), and the typed HTTP client the hook and the MCP server use (`client.go`).
- `internal/server`: `server.New(open, queued, token)`, routes (`http.ServeMux` method patterns), bearer auth, `MaxBytesReader`, the error switch, the recall-in-flight counter, and the growth loop `Run` (per-workspace drains, wakes, the snapshot cache, memo through the store). Handlers call the workspace handle, the `growth.Grower` and the `retrieval.Retriever` directly; there is no service layer.
- Stores (`(*sqlite.Store).Workspace` and `(*postgres.Store).Workspace` return handles implementing `store.Workspace`; same contract in `internal/store/storetest`): `PutExchange` (workspace creation, sequence assignment, messages and enqueue in one transaction, idempotent retry), `QueuedWorkspaces`, `ReadMemo`/`SaveMemo`, `RecordTurn`/`CompleteTurn` (table `agent_turns`; phase 5). Node listing reads `ReadSnapshot`.

## Behaviour carried over from upstream

- Recall returns no text when the tree is empty, or when retrieval fails for a non-cancellation reason. Upstream fell back to the old path; this product returns nothing and logs once.
- The auxiliary model for recall is the growth provider's preset (docs/LOGIN.md), the same family as the growth model.
- Growth claims per workspace, works through items one at a time in sequence order, and persists its memo through the store.

## Differences from upstream added in this phase

- A growth step cut short by shutdown releases its claim (`Release`: retried after 60 s, attempt not counted). Upstream's daemon kept the lease until it expired.
- Growth drains are started per workspace on demand instead of one daemon tick loop. Each workspace still claims strictly in sequence order.

## Out of scope for phase 4

The following come later: agent hooks and plugins, MCP (both phase 5), the Jev judge (now an extension point, docs/JUDGES.md), multi-user auth, a web UI, TLS (bind to localhost or put a proxy in front), and metrics.
