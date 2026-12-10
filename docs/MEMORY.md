# How topictree remembers

topictree gives a coding agent a long-term memory that is organised by topic, not by session. Every finished turn (your prompt and the agent's reply) is stored as an **exchange**. In the background, a growth loop files each exchange into a **knowledge tree**: topics, sub-topics, rules and events, each with a short summary whose facts cite your conversations word for word. Before the agent answers your next prompt, **layered retrieval** picks the topics that matter and hands the agent the original exchanges, not summaries, inside a fixed byte budget.

This document describes that system as it runs in topictree: the data model, how the tree grows, how recall chooses what to show, how it connects to agents, and where each part lives in the code.

```
  agent turn ──► exchange stored ──► queue ──► growth (background) ──► knowledge tree
                                                                         │
  next prompt ──► recall: BM25 ‖ dense ‖ neighbours → RRF → judge ──────┘
                        └─► original exchanges, within the agent's budget ──► agent context
```

## 1. Data model

| Element | What it is |
|---|---|
| **Exchange** | One user message and the assistant's reply. The unit of memory, identified by the user message id. |
| **Node** | `kind` is `topic`, `rule` or `event`. It has a `title`, `aliases` and `entities` in the words actually used in the conversation, a `summary` of facts, a parent (or none, for a top-level node), a `status` (`active`, `archived` or `merged`), a depth and a revision. |
| **Fact** | One line of a node's summary. Every fact cites 1–4 pieces of evidence: a message id and a quote that must occur verbatim in that message. A node holds at most 24 facts. |
| **Membership** | Each exchange has exactly one **owner** node and any number of **mention** nodes. |
| **Link** | A typed edge between two live nodes, with evidence and a confidence. Growth creates `reference` (two nodes in different branches about the same thing) and `governs` (a rule node over a topic it applies to); the schema also accepts `branch` and `part_of`. Sub-topics are expressed by the parent pointer, not by links. |
| **Operation** | Every change to the tree is one of 13 operations (`create_node`, `attach`, `patch_summary`, `set_summary`, `merge`, `split`, `create_parent`, `add_link`, `set_status`, `set_kind`, `set_parent`, `set_title`, `drop_node`). Each applied operation is written to an append-only log (`knowledge_ops`) with the node state before and after; the database rejects updates and deletes on that table. |

Rules ("always run the linter before committing", "use the staging cluster for tests") are nodes of their own, so recall can deliver them in a separate slot whatever the ranking.

## 2. Growth

Growth runs off the answer path. When an exchange is stored it is queued, and a per-workspace drain grows the queue one exchange at a time, in sequence order. It does not claim new work while any recall is in flight, so recall never waits behind tree writes. A claim holds a 10-minute lease; a failed step is retried with exponential backoff (10 s after the first failure, doubling, capped at 5 min) and parked after 8 attempts (`POST /requeue` brings parked items back). A step interrupted by shutdown releases its claim and is retried after 60 s.

Growth needs two models: bge-m3 embeddings (1024 dimensions, on Workers AI) and a decision model (OpenAI or Anthropic) that answers through a single forced tool call, with validation and repair rounds.

For one exchange:

```
  exchange
    │
    ├─ noise? ──────────────────────────────► attach to previous exchange's node (no model call)
    │
    ▼
  candidates: hierarchical descent ∪ BM25 top 3 ∪ previous exchange's node
    ▼
  attach to a candidate, or create a node            (model)
    ▼
  patch owner summary; rewrite up to 3 ancestors     (model)
    ▼
  merge candidates by code → "same topic?" yes/no    (model)
    ▼
  owner has ≥ 12 exchanges? cluster → confirm split  (model)
    ▼
  reference / governs link candidates → confirm      (model)
    ▼
  every 25th exchange: sweep merges + parent overviews (model)
```

1. **Noise.** An exchange whose user text is empty, at most 8 characters, or a greeting or acknowledgement ("hi", "thanks", "ok", and their Korean equivalents) attaches to the previous exchange's node without a model call.

2. **Candidates by hierarchical descent.** The exchange is embedded and compared with node embeddings (title, aliases and facts), starting at the top level. The descent keeps the best two top-level nodes, then follows the best child at each level while the cosine stays at or above a depth-dependent threshold:

   ```
   θ(d) = θ₀ · e^(r·d / D),   θ₀ = 0.45, r = 0.5, D = 15
   θ(0) = 0.450   θ(1) ≈ 0.465   θ(2) ≈ 0.481   θ(3) ≈ 0.497
   ```

   Deeper, more specific nodes must match more closely. Up to three descent hits are joined with the top three BM25 hits over node text (title, aliases, facts) and with the previous exchange's node.

3. **Attach or create.** The model either attaches the exchange to one candidate (preferring the most specific one that fits) or creates a node with a title, kind, aliases, up to 8 entities and an optional parent among the candidates and their ancestors. It may also list other candidates the exchange merely mentions.

4. **Summaries.** The owner's summary is patched: the model removes superseded or corrected facts and adds at most 3 new ones, keeping the summary at 20 facts or fewer. Up to 3 ancestors have their overviews rewritten (up to 8 facts) from the new exchange and their children's summaries.

5. **Merge.** Code proposes pairs: the owner and another live node of the same rule-ness that is not its ancestor or descendant, with node embedding cosine ≥ 0.80, or ≥ 0.70 when they share an entity. The model is asked at most 3 pairs and answers only *same topic: yes or no*. A rejected pair is not asked again until the two nodes have gained 3 more revisions. A confirmed pair is merged into one node with a consolidated summary.

6. **Split.** When the owner has 12 or more exchanges, its exchanges are clustered by embedding (average linkage, 2 or 3 clusters of at least 3 exchanges each, silhouette ≥ 0.12, cluster gap ≥ 0.08). If a split is proposed, the model confirms it and names each part, and the parts become children of the node. A node is not reconsidered until it has gained 6 more exchanges.

7. **Links.** Nodes in other top-level branches that share an uncommon entity with the exchange become `reference` candidates (up to 3). Rules get `governs` candidates where the two node embeddings have cosine ≥ 0.4 (up to 5 for a rule node, up to 2 rules for a newly created topic). The model confirms or rejects each.

8. **Sweep.** On every 25th exchange, all comparable node pairs with cosine ≥ 0.75 are swept for merges (up to 10 asked), and top-level topics that cluster together (mean cosine ≥ 0.70, 2–5 nodes, up to 5 clusters per sweep) are offered a shared **parent overview** node, which the model accepts only if they share one broader theme.

### Validation

Every step produces operations, and every batch is applied **atomically or not at all**:

- Growth applies the batch to its in-memory copy first, with the same pure function the store uses. If that fails, the step is skipped; an optional step is never half-applied and never ends the job.
- The store then applies it in one transaction. The batch must leave the tree's invariants intact; every new piece of evidence must cite an exchange already processed and not newer than the current one, and its quote must occur verbatim in a retained message of that exchange. Nodes the step read must still have the revisions it read (optimistic concurrency).

Model answers are checked before they become operations: quotes must be exact substrings of the supplied text, ids must be candidates, and counts must be within limits. An answer that fails is sent back for repair.

### Forgetting

`forget` removes exchanges everywhere: as owners and mentions, and as evidence on facts and links. Facts and links left without evidence are dropped, then every node left with no owners, mentions, facts or live children is removed, repeatedly, so empty branches disappear too. The result is validated like any other change.

## 3. Layered retrieval

Recall runs before every prompt, so it must be fast. It is layered: broad, cheap signals first, a fast judge next, and a slower model only when the judge is unsure.

```
  question
    │
    ├─ BM25 over node text (top 48)  ‖  bge-m3 dense search (top 48)  ‖  structural neighbours
    ▼
  reciprocal rank fusion → top 24 candidates
    ▼
  Clef judge (top 12 cards)   ‖   light LLM (top 12 views, started at the same time)
    │
    ├─ Clef picked a node with confidence ≥ 0.35 → use it, cancel the light LLM
    ├─ otherwise → light LLM's pick (up to 3 nodes, or none)
    └─ both failed → RRF top 3
    ▼
  delivery: order exchanges, rules slot, fit the byte budget
```

1. **Recall.** Three lists, built in parallel:
   - BM25 over each node's title, aliases and facts.
   - bge-m3 dense search over node embeddings (Postgres with pgvector, or exact cosine in SQLite).
   - **Structural neighbours:** the previous exchange's node, its parent, its children and its linked nodes. A short follow-up ("and the second one?") stays on topic even with no shared words.

2. **Fusion.** Reciprocal rank fusion: each node scores `Σ 1 / (61 + i)` over the lists, where `i` is its zero-based position in each. The top 24 go on. RRF needs no weights to tune.

3. **Judge.** Clef, a fast decision model on Workers AI that returns a probability, sees the question (up to 4,000 characters), up to 4 turns of the last two exchanges (600 characters each) and compact cards for the top 12 candidates (title, first four aliases, parent title, first three facts; up to 320 characters). It picks one option or *uncertain*, with a confidence.

4. **Escalation.** The light LLM starts at the same time as Clef. If Clef picked a node with confidence ≥ 0.35 (the gate; `--judge-confidence` overrides it), its pick is used and the light model is cancelled. Otherwise the light model, which sees slightly richer views (four children titles and four facts per node) and is told to tell a return to an older subject from a short follow-up and to prefer the most specific node, returns up to three node ids or none. It may only return ids it was given. It has 5 s for a Claude-family model and 8 s otherwise. If both fail, the top three fused candidates are used.

5. **Delivery.** For each selected node, its exchanges (descendants included) are ordered: the best 3 by in-node BM25 against the question, then the 2 most recent, then the remaining BM25 hits (up to 12 in all), the remaining recent ones (up to 4 in all), and the exchanges its facts cite. The previous exchange is inserted 4th, the last two exchanges are appended, and then up to 3 cited exchanges from each linked node. At most 24 exchanges are ranked. **Rules** go in a separate lane, delivered first, up to 8. Each exchange is cut to 2,400 characters: the user turn (up to a third of that) and the head of the reply. The packet carries the selected nodes' titles and first 12 facts, and keeps items whole, dropping from the end until it fits the budget. It is marked as untrusted reference data, not instructions.

Recall works with less. Without Workers AI credentials there is no dense search and no Clef, so BM25 and structural neighbours are fused and the light LLM (or RRF alone) decides. `--judge none` turns the judge off.

### Budgets per agent

The packet never exceeds 32,000 bytes. Adapters ask for less where the agent's limits require it (details in [ADAPTERS.md](ADAPTERS.md)):

| Client | Budget requested |
|---|---|
| Claude Code hook | 9,000 bytes, then checked against Claude's 10,000-character cap |
| Codex hook | 32,000 bytes |
| OpenCode plugin | 32,000 bytes |
| MCP `recall` tool | caller's `max_bytes`, at most 32,000 |

## 4. How it connects to coding agents

`topictree serve` holds the tree and runs growth. Agents reach it three ways:

- **Turns API.** At prompt time, `POST /v1/workspaces/{ws}/turns` records the prompt as a pending turn and returns the recall packet in the same response. At stop time, `PUT …/turns/{agent}/{session}/{turn_key}/reply` completes the turn: the exchange is stored and queued for growth. Pending turns whose reply never arrives are dropped after 24 hours. Plain `POST /exchanges` and `POST /recall` are there for other clients ([SERVICE.md](SERVICE.md)).
- **Hooks and plugin.** `topictree hook claude|codex …` implements UserPromptSubmit (inject recall) and Stop (record the reply) for Claude Code and Codex; OpenCode uses the `opencode-topictree` plugin. Every hook fails open: if the service is down or slow, the turn goes ahead without memory.
- **MCP.** `topictree mcp` gives the agent on-demand tools: `recall`, `read_node`, `list_topics`, `forget` (only after the user confirms) and `status`.

The workspace is the unit of memory, one per user by default, so what you discussed in Claude Code can come back in Codex.

## 5. Evaluation

The design and its evaluation come from Cracker's design note, [Memory as a Tree of Thought](https://github.com/asheswook/cracker/blob/main/docs/MEMORY.md), which reports the replay, metrics and ablations behind these choices (including the 0.35 Clef gate). topictree reproduces the algorithms, constants and prompts, and every pure function is parity-tested against the upstream TypeScript ([PORTING.md](PORTING.md)). topictree itself has not been independently evaluated yet, so those numbers are not claims about it.

## 6. Code map

| Concern | Package |
|---|---|
| Tree types, constants, invariants, descent, merge/split/link candidates, RRF, judge selection, apply, forget | `internal/tree` (`schema.go`, `rules.go`, `candidates.go`, `apply.go`, `validate.go`, `forget.go`), BM25 in `internal/tree/bm25` |
| Background growth (the eight steps, prompts, answer checks) | `internal/growth` |
| Question-time retrieval (recall lists, fusion, judge ‖ light LLM) | `internal/retrieval` |
| Delivery order and byte budget | `internal/deliver` |
| Clef judge; bge-m3 embeddings | `internal/clef`, `internal/embed` (over `internal/workersai`) |
| Growth and light models; forced tool calls with repair rounds | `internal/llm`, `internal/fncall` |
| Storage, validated atomic apply, operation log, queue | `internal/store` (interface), `internal/sqlite`, `internal/postgres` |
| HTTP API, growth loop, yielding to recall | `internal/server` |
| Hooks, MCP server, install, wiring | `cmd/topictree`; OpenCode plugin in `adapters/opencode` |

Judges and how to add one: [JUDGES.md](JUDGES.md).
