# Porting Cracker's knowledge tree to Go (as-is)

> This is the engineering record of parity with upstream. For how the memory works, read [MEMORY.md](MEMORY.md).

Upstream: https://github.com/asheswook/cracker @ `a6f0ef3` (MIT). Reference sources are vendored read-only under
`reference/cracker/` (keep `reference/cracker/LICENSE`).

## Rules

1. **As-is.** Same data model, same 8 growth steps, same constants, same prompts, same tool schemas, same
   validation/repair rounds, same retrieval layers (BM25 ‖ dense → RRF → Clef ‖ light LLM → fallback), same delivery
   order/budget, same forget cascade, same queue semantics. No "simplifications" justified by observed data sizes.
2. **Correctness = parity with upstream**, not quality claims. Upstream's published numbers (nDCG etc.) are not
   evidence for this port. Every pure function is checked against the original TypeScript via golden tests (`parity/`).
3. **Platform constraints live at the edges.** Hook/MCP/agent adapters (Claude Code, Codex, OpenCode) and their limits
   (e.g. 10k-char injection) are handled in adapter packages later, never inside core packages.
4. Storage: Postgres (pgvector HNSW, as upstream) and SQLite (same contract; dense search = exact cosine top-N in
   memory). Two concrete stores whose per-workspace handles implement one shared interface, `store.Workspace`,
   declared once in package `store`; one contract suite (`internal/store/storetest`). See *Storage*.

## Package layout and dependency direction

Code follows the general Go style guide (go-style v3.2; start with its README; invariants are mandatory); its lint configuration is `.golangci.yml` at the repository root. This file adds only port-specific rules, which win over the general guide where they conflict (see *Parity beats idiom*). Packages are nouns, not layers; an interface is declared once, by the package that owns the concept (`store.Workspace`, `retrieval.Judge`, `fncall.Model`).

```
internal/jsstr        JS-parity string/number/JSON helpers (no deps)
internal/tree/bm25    structure-bm25.ts                                                       → jsstr
internal/tree         pure: types (schema.ts), Snapshot methods (Node, Live, Children, Members, …), rules,
                      candidates, clustering, RRF, selection, ApplyOps/Validate (core.ts),
                      Forget (forget.ts), the wire schema, ids (NewUUID, CheckIDs, NameUUID)  → jsstr, tree/bm25
internal/deliver      deliver.ts                                                              → tree, bm25, jsstr
internal/workersai    workersai.Client: Run(ctx, model, body, timeout) on …/ai/run/{model} (no deps)
internal/clef         Clef: request body (clefBody), request/answer validation (ai.ts rawClef), the judge
                      client (`Client.Judge`, 8 s timeout, measures ms)                       → workersai, tree, jsstr
internal/embed        bge-m3 (encodeContext validation: count, 1024 finite)                   → workersai, tree
internal/llm          thin OpenAI Responses / Anthropic Messages clients (forced single tool call,
                      net/http) + auxiliary-model choice (auxiliary-model.ts)                → fncall
internal/golden       test-only: loads parity goldens, compares JSON token-by-token          → jsstr
internal/scripted     test-only: the scenario fakes (fakeEmbed, scripted model, id counter)  → fncall, tree
internal/fncall       askTree: one function call + validation-repair rounds; zod-subset schemas (JSON schema
                      + parse with zod's issue text); declares `Model`                        → jsstr
internal/sqlite       store on SQLite (exact cosine top-N in memory for dense search)        → store, tree
internal/postgres     store on Postgres + pgvector HNSW (upstream SQL)                       → store, tree
internal/store        store.Workspace (the one shared interface), storage types, sentinels, shared codec,
                      pure parts of store.ts                                                  → tree, jsstr
internal/store/storetest  contract suite run against both stores                             → store, tree
internal/growth       knowledge-tree-growth.ts: growth.New(embed, model).Grow(ctx, ws, …)       → store, tree, fncall
internal/retrieval    knowledge-tree-retrieval.ts: Retriever{Embed, Judge, Gate, Aux, AuxTimeout};
                      declares Judge (+ JudgeFunc)                                            → store, tree, deliver, fncall
internal/server       HTTP API + knowledge-tree.ts (Run: claim → grow → finish/fail per workspace,
                      snapshot cache); server.New(open, queued, token)                         → growth, retrieval, store
cmd/topictree         wiring (concrete stores and clients, the open/queued funcs), hook, mcp, install
```

Pure packages never import I/O packages. Every consumer of a store takes a `store.Workspace` handle. Both stores'
`Workspace(id)` methods return that interface (driver style, like `driver.Conn.Begin` returning `driver.Tx`), so
`main` passes `server.New` the method values `st.Workspace` and `st.QueuedWorkspaces`. Optional dependencies are
nil when off: no embedder (`retrieval.EmbedFunc`), no judge, no auxiliary model, no growth model. Upstream's HTTP hop
(daemon → control routes) disappears: each `TreeClient` method maps to a store or model call.

Judge: `retrieval` consumes `Judge(ctx, tree.ClefRequest) (tree.ClefRaw, error)` (raw answer: `Choice`,
`Confidence`, `Probabilities`, `MS`; no confidence gate). `clef.Client` is one implementation, Jev another later. The
gate is the judge's and is `retrieval.Retriever.Gate` (0: `tree.ClefConfidence`); docs/JUDGES.md. A nil `Judge`
is judge "none": `clef_error` is `"judge: none"`.

Upstream TreeClient → Go: `sources` → `ReadSources`; `vectors` → `ReadVectors(nil)`; `embedTexts` →
`growth.EmbedFunc` (texts cut to 8000 units by the caller, as the client did); `embed` → `SetEmbeddings` with the
vectors growth already computed (upstream's route embedded the same text again); `apply` → `ApplyOps`; `search`
→ `Embed(query[:12000])` + `DenseSearch(…, 48)`; `clef` → `Judge`; `snapshot`/`snapshotSince` → `ReadSnapshot`
/ `TreeVersion` + `ReadSnapshot`; queue routes → `ClaimNext`/`Finish`/`Fail` (the latter two take the claimed
`store.QueueItem`). Growth's model is any
`fncall.Model`; node ids are `tree.NewUUID` (tests set a counter). Tree core keeps
`ClefCandidates`, `ClefCandidateText`, `ClefChoiceIDs`, `SelectNodes` (they are about tree options, not Clef wire).

Goldens live in `<package>/testdata/*.json`, produced by `bun parity/gen.ts` (see `parity/README.md`). Never edit
them by hand; change the fixture in `parity/*.ts` and regenerate.

## Known upstream quirks

Behaviour kept on purpose even if it looks wrong. Each entry: location, behaviour, why kept (always: parity).

- `core.ts applyOps`: re-parses every op with `Op.parse`, so an op that is out of schema (stale, hand-built) fails
  with a ZodError, never a TreeError. Go: `ApplyOps` re-encodes and re-decodes each op; failures wrap
  `tree.ErrSchema`. Callers that map `*tree.Error` to 409 must let `ErrSchema` through, as upstream does.
- `core.ts applyOps`: `quote_not_in_source` is checked against `ctx.texts` for **all** evidence the batch carried,
  including evidence a later op in the same batch removed again; an empty (non-nil) `texts` map rejects every quote.
- `core.ts applyOps`: quotes are matched with `String#includes` on UTF-16 code units, so a quote that is half of a
  surrogate pair matches (`jsstr.Includes`).
- `core.ts validateState`: the second `owner_not_exactly_one` clause (an owner that is not processed) is unreachable,
  because `future_member` fires first; kept anyway.
- `core.ts validateState`/`recomputeDepth`: `new Map(nodes)` keeps the **last** node of a duplicated id, so
  `missing_parent`/`parent_cycle` can be reported for a state that would also fail `duplicate_node`.
- `core.ts createParent`: a member listed twice is re-parented and its revision bumped twice; members must be live,
  but a merged member yields `invalid_parent_members` before `parent_members_differ`.
- `core.ts splitNode`/`mergeNodes`/`unionOrdered`: new owner lists are rebuilt from `processed` order, silently
  dropping ids that are not processed.
- `core.ts mergeNodes`: the default summary dedupes facts by `JSON.stringify` (first position, last value) and keeps
  the last 24; link dedupe uses `linkKey`, so two reference links in opposite directions collapse into one.
- `core.ts attach`: entity and mention limits apply after `unique`; node entities keep the **last** 40 while
  `createNode` keeps the **first** 40.
- `core.ts rrf`/`descend`: ties break with `localeCompare`, i.e. ICU collation (`a` < `A` < `b`), not byte order.
- `core.ts isNoise`: anything of at most 8 code points is noise (`"12345678"`, `"가나다라마바사아"`); the GREETING
  regex has the `i` flag, so `ſ` (U+017F) and `K` (U+212A) case-fold to `s`/`k` and match.
- `core.ts clefCandidateText`: an empty title or fact is dropped by `.filter(Boolean)`; the result is cut at UTF-16
  units, so it can end in a lone high surrogate, which `JSON.stringify` writes as `\udXXX`.
- `core.ts clefChoiceIds`: `context_001` maps to index 1 and `context_999…` to a missing index (empty result).
- `core.ts crossLinkCandidates`: the "common entity" key strips only whitespace, while `sharedEntities` also strips
  punctuation, so frequency is counted on a different normalisation than the shared list.
- `core.ts proposeSplit`: `k` in the result is the number of big clusters, which can differ from the requested `k`.
- `core.ts selectNodes`: an empty (non-null) aux answer wins over the RRF fallback.
- `forget.ts`: the removal loop iterates a snapshot of live nodes per pass while child checks see removals from the
  same pass; `removed` lists merged tombstones before the node they were merged into.
- `deliver.ts orderV3`: a negative `cap` is a slice end (`-1` drops the last id).
- `deliver.ts treeDeliveryPacket`: `withheld`/`deduplicated` count every call of `usable`, so an id that appears in
  both the rule list and the ranked list is counted twice; `pending` wins over `present`.
- `ai.ts rawClef`: probabilities under the key `__proto__` are silently dropped by zod, then not checked.

- `knowledge-tree-growth.ts`: the noise batch's `commit` result is ignored (a locally rejected noise attach still
  returns `noise: true`); the GrowthLog's `node` is then `''`.
- `knowledge-tree-growth.ts insert`: `title_must_follow_conversation_wording_korean` uses `/[가-힣]/` (syllables
  only) against `\p{L}` letters per code point, so jamo (ㄱ) count as letters but not as Hangul; the substring
  fallback compares `toLowerCase()` of the whole user text.
- `knowledge-tree-growth.ts summaries`: inherited quotes are registered into `texts` after the decisions are
  started but before any answer is checked, so a fact quoting an inherited pair of a *different* node passes the
  `checker` (the text map is shared); `commit` then checks quotes against those registered texts, i.e. against the
  quote itself.
- `knowledge-tree-growth.ts optional`: only `TreeValidationExhausted` and errors whose message starts with
  `unknown_message` or contains `quote_not` are skipped; `lift` runs after the decision, so an unknown message id
  in an accepted answer throws `unknown_message:` and the step is **not** skipped when it happens outside
  `optional` (patch/ancestor/merge/split/parent lifts) — Go returns that error too.
- `knowledge-tree-growth.ts confirmMerges`: `merge_asked` counts every pair, including ones whose question failed;
  a failed question is not remembered.
- `knowledge-tree-growth.ts maybeSplit`: the `split:` memo is written before the proposal, so a failed or declined
  split waits 6 more owners.
- `knowledge-tree-llm.ts askTree`: a rejection's text is the error message cut to 500 UTF-16 units: zod's
  `JSON.stringify(issues, null, 2)` for schema errors (Go reproduces the issue list exactly), JavaScriptCore's
  `JSON Parse error: …` for syntax errors, the check's own message otherwise. The rejection replaces, not
  accumulates; the system text ends with a space when there is none.
- `knowledge-tree-retrieval.ts`: `memberIdsOf` calls `orderV3` twice with empty docs; `recent` for the auxiliary
  model is all recent turns (up to 2 exchanges, 600 units each) while Clef gets the last 4.
- `store.ts forget`: `removed` in the result and in the logged `after` image is deduplicated
  (`[...new Set(result.removed)]`), while `forgetExchanges` itself may list an id twice. Only user messages the tree
  refers to are forgotten; their queue rows are marked done even when nothing in the tree changes.
- `store.ts loadExchanges`: the first 16 answers are taken **before** retention filtering, so a denied answer still
  uses one of the 16 slots. Assistant messages are matched by `response_to`, `applied_user_ids`, or (neither set)
  same task (`IS NOT DISTINCT FROM`) before the next non-synthetic user message of that task.
- `store.ts persist`: membership rows are deleted and re-inserted for every touched node, so `created_at` of a
  membership is the time of the last touch. Links rewritten by `PutLinks` get a new `created_at` and therefore move
  to the end of `readSnapshot`'s link order (`ORDER BY created_at,…`); unchanged links keep their position.
- `store.ts setEmbeddings`: the vector is validated only for items whose hash matches; a malformed vector of a stale
  item is reported as stale, not as an error. An invalid vector of a fresh item fails the whole call.
- `store.ts claimNext(null)`: not ported. Upstream tries at most 32 workspaces by their lowest open sequence. Here
  every claim is made on a workspace handle (`Workspace.ClaimNext`); `server.Server.Run` lists queued workspaces
  (`QueuedWorkspaces`) and drains each one. No caller needed the all-workspaces claim, so its branch and contract
  test were removed with the move to handles (docs/REFACTOR.md, decision 1).

## Parity gaps

Behaviour the Go port does **not** reproduce exactly. Each entry says what differs and why it is accepted.

- **Map key order.** *Resolved for everything that reaches a model or a byte budget (phase 3):* every JS object
  growth, retrieval and fncall build by insertion order is a struct in literal order or a `jsstr.Object` (ordered
  members, `Set` keeps the first position, index keys first — `JSON.stringify` order); this covers the render cards
  (`...(detail ? {...} : {})`, `found_by`, `summary` overrides), tool JSON schemas and zod issue objects. Still Go
  maps, and only there: `Snapshot.Sequence`, `Snapshot.Entities`, `ApplyRequest.Expected`, `ClefRaw.Probabilities`
  and the growth memo. None of these is sent to a model or measured; `expected` is sent to the store, whose result
  does not depend on key order. The goldens normalise them to sorted order.
- **`toLowerCase` on post-Unicode-15 code points.** Go 1.26's tables are Unicode 15.0; Bun 1.3.5 uses ICU 74 /
  Unicode 15.1+ data. `jsstr.Lower` copies the 55 simple mappings that differ (checked over every code point) and
  special-cases İ and Σ, but the Final_Sigma context uses Go's Unicode 15 categories, so Σ next to a character
  assigned or recategorised later (e.g. U+1E030–U+1E06D, U+10780–U+107BA) may lower differently.
- **`localeCompare` outside printable ASCII.** `jsstr.CompareIDs` reproduces ICU root order only for printable
  ASCII (fuzzed against Bun with 3,000 random pairs); other strings fall back to code-unit order. Ids are UUIDs.
- **Float last-ulp.** `Math.log`/`Math.exp` may differ from Go's `math` by one ulp. Exactly one golden number
  differs (a BM25 score, `1.192657660690784` vs `1.1926576606907837`); goldens compare numbers at relative 1e-12.
  Orderings are exact in every fixture, but an exact score tie in JS could in principle be broken differently.
- **`orderV3.ms`** is wall-clock time and is not compared.
- **Schema error text.** Go reports which field failed, not zod's issue list; only accept/reject is compared.
- **`ParseAnswer`** returns `MS = 0`; `clef.Client.Judge` measures the call (wall time of the HTTP request, which
  upstream measured inside the control service).
- **Growth concurrency.** Upstream's `Promise.all` decisions (summary patch ‖ ancestor rewrites, merge questions,
  parent themes) run as goroutines; the model sees them in a different order. The scenario test compares each
  exchange's requests as a multiset; contents are byte-identical. Commits stay sequential in upstream order.
- **Cancellation.** Upstream rethrows the rejection when the signal aborted mid-round; Go returns an error that
  satisfies `errors.Is(err, ctx.Err())` (guide invariant 9). Retrieval waits for a cancelled auxiliary call to
  return before `Retrieve` returns (upstream stops awaiting it); the call is cancelled, so this is bounded.
- **`JSON.parse` messages.** `fncall.ParseJSON` reproduces JavaScriptCore's syntax-error text for the corpus in
  `parity/fncall.ts` (unexpected EOF/token/identifier, missing `}`/`]`/`:`, bad escape, trailing data); other
  malformed inputs may word the rejection differently. Accept/reject is always the same.
- **Zod subset.** `fncall.Schema` implements only what tree decisions use: strict objects, string min/max, number
  min/max/int (safe-integer), boolean, string enum, array min/max, nullable. Issue order, `continue: false` of
  `.int()` (skips the enclosing array's length checks) and messages follow zod 4.4.3.
- **Growth loop scope.** No daemon outbox, runs table or mode gate: this product enqueues through the store. The
  memo is kept per workspace by the server and saved through `SaveMemo` (upstream: daemon SQLite). A claim error
  waits one tick (upstream: next daemon tick, error logged). Failure reasons: `validation:<name>`, otherwise the error text (no HTTP codes).
- **Retrieval timing.** `snapshot_ms`/`search_ms`/… are wall time and not compared; `decided_by`, `clef_confidence`,
  `clef_error`, `candidates`, `delivered`, `bytes` are. `clef_error` is the Go error text, not the route's
  message.
- **LLM adapters** send a forced call (`tool_choice` function/tool, parallel calls off) and no streaming; upstream's
  providers stream with `tool_choice: auto` and rely on the prompt ("Call X exactly once"). The request sequence
  fncall builds is identical; what the provider returns may differ.
- **`QueueBackoffMS` with negative attempts** truncates to an `int` (upstream returns e.g. `1250`, Go too, but
  `5000 * 2**-13` would be fractional upstream). Attempts are always `>= 1`; the golden covers `-1..100`.

- **Dense search on SQLite is exact; Postgres is HNSW (approximate).** `sqlite.Store.DenseSearch` scans every stored
  vector of the workspace and sorts by cosine distance, then id. Postgres uses the HNSW index with
  `hnsw.iterative_scan=relaxed_order`, `ef_search=100`, so on large workspaces it may miss or reorder neighbours
  (and `relaxed_order` may return rows slightly out of distance order). The contract tests use few, well separated
  vectors where both agree. Scores: pgvector sums in float32 with a reassociated loop; Go sums the same float32
  values in float64, so scores agree to ~1e-7, not bit for bit, and two nodes whose distances differ by less than
  that may rank differently.
- **Write serialization on SQLite** is per database (`BEGIN IMMEDIATE`, one writer), not per workspace (advisory
  locks). Same observable result; less write concurrency across workspaces.
- **Timestamps on SQLite** come from the Go clock once per transaction (microseconds, UTC). Postgres uses `now()`
  (transaction start). A new link's `created_at` is kept strictly above every existing link of the workspace so the
  `readSnapshot` link order is identical even if the clock steps back.
- **Ordering ties that upstream leaves to the planner** are fixed in both stores: forget targets follow the input
  id order (upstream: `SELECT id … =ANY(…)` without ORDER BY; affects only `forgotten` in the logged image); noise rows by
  `m.sequence, user_message_id`; the head queue row by `sequence, id`; `readVectors` rows by `id` (upstream: no ORDER BY).
- **`readVectors` element values** are what upstream gets from `embedding::text` + `JSON.parse`: each float32 printed
  as its shortest round-trip decimal and parsed as float64 (`store.ReadVector`), e.g. `0.1`, not
  `float64(float32(0.1))`. Inputs are converted as pgvector does (`strtof` of `JSON.stringify`'s decimal,
  `store.StoreVector`).
- **Up-front input validation.** Upstream routes parse requests with zod before calling the store; Go stores do it
  themselves: non-UUID ids and bad vectors fail with `tree.ErrSchema` before any query (on SQLite nothing else would
  reject them). Text containing U+0000 is rejected (Postgres text/jsonb cannot hold it) and lone surrogates become
  U+FFFD in text columns; JSON columns with `\u0000` or `\udXXX` escapes are rejected — on both stores.
- **`confidence`** is `numeric` on Postgres (read back via `::text` then parsed, like upstream's `Number()`), `REAL`
  on SQLite. Values written are float64 from the ops, so both round-trip exactly.

## Storage

Packages `internal/postgres` and `internal/sqlite` each export `Store` with `QueuedWorkspaces`, `Close` and
`Workspace(id)`, which checks the id (`tree.ErrSchema`, the text of `tree.CheckIDs`) and returns the
workspace's handle as a `store.Workspace` (a nil interface on error). Both handles implement `store.Workspace`: `PutMessage` (this product owns messages; upstream
read the host app's table), `ReadSnapshot`, `TreeVersion`, `ReadSources`, `ApplyOps`, `SetEmbeddings`,
`ReadVectors`, `DenseSearch`, `Enqueue`, `EnqueueBackfill`, `ClaimNext`, `Finish`, `Fail`, `Release`,
`RequeueParked`, `QueueStatus`, `Forget`, and for the service (docs/SERVICE.md) `PutExchange`, `ReadMemo`,
`SaveMemo`, `RecordTurn`, `CompleteTurn` (keyed by `store.TurnKey`). `store.Workspace` is declared once, grouped by
resource, and is the only interface the stores share. Upstream's
`DomainError` codes are sentinels in `store` (`ErrStaleRevision`, `ErrInvalidSource`, `ErrInvalidEvidence`,
`ErrInvalidOperation` wrapping the `*tree.Error`, `ErrStaleClaim`, `ErrUnknownTurn`); zod failures stay
`tree.ErrSchema`. A call cut
short by its context returns an error satisfying `errors.Is(err, ctx.Err())`.

The pure parts of `store.ts` live in package `store` and are shared: `AssembleSnapshot` (readSnapshot row
assembly), `AssembleExchange` (loadExchanges per id), `CheckExpected`, `ApplyBatch` (evidence → texts → applyOps,
error mapping), `PlanWrite` (drop step + `persist` as an ordered row diff), `ForgetTargets`, `ForgetImages`,
`BatchResult`, and the shared column codec (`JSONColumn`, `StoreVector`, `ReadVector`,
`CosineDistance`, `TextColumn`), and the store inputs with their checks (`NewExchange`/`CheckExchange`,
`AgentTurn`/`TurnKey` with `Check`, `CheckReply`). Each store only
runs SQL. Store results use Go types where upstream used JSON: `QueueItem.ClaimedUntil` and
`FailResult.RetryAt` are `time.Time` (UTC; upstream sent ISO strings), `SetEmbeddings` returns the stored and stale
ids (upstream's always-zero `embed_ms` is dropped), and the durations have `time.Duration` forms next to the
golden-pinned millisecond constants (`tree.QueueLease`, `tree.QueueBackoff(n)`, `tree.ClefTimeout`, `tree.AuxTimeout`).

Schema mapping (`internal/postgres/schema.sql` is migration 064 with `IF NOT EXISTS`, no `assistant.` prefix;
`internal/sqlite/schema.sql` translates it):

| Upstream | Postgres here | SQLite |
|---|---|---|
| host `workspaces` | `workspaces(id uuid)` | `TEXT` id |
| host `messages` | `messages(workspace_id, id, conversation_id, task_id, role, sequence, content, synthetic, retention_allowed, response_to_message_id, applied_user_ids uuid[])`, `UNIQUE(workspace_id,conversation_id,id)` for the queue FK | same columns; `applied_user_ids` JSON text array |
| `sourceBatch().retentionAllowed` | `messages.retention_allowed` | same |
| `uuid` | `uuid` | `TEXT` (lowercase) |
| `jsonb` + `jsonb_typeof` CHECKs | same | `TEXT` + `json_valid`/`json_type`/`json_array_length` CHECKs; decoded into the Go types on read |
| `vector(1024)` + HNSW `vector_cosine_ops` | same | `BLOB` of 1024 little-endian float32 (4096 bytes, CHECKed); no index |
| `timestamptz DEFAULT now()` | same | `INTEGER` µs since epoch, written by the store |
| `bigserial` | same | `INTEGER PRIMARY KEY AUTOINCREMENT` (ids never reused, so `TreeVersion` keeps moving) |
| `DEFERRABLE INITIALLY DEFERRED` FKs | same (+ `SET CONSTRAINTS ALL DEFERRED`) | same (`PRAGMA foreign_keys=ON`) |
| trigger `validate_knowledge_member` | same | two `BEFORE INSERT/UPDATE` triggers with `RAISE(ABORT)` |
| trigger `immutable_knowledge_op` | same | `BEFORE UPDATE`/`BEFORE DELETE` triggers |
| `pg_advisory_xact_lock(hashtextextended(ws:knowledge-tree))`, `…:knowledge-queue` | same | `BEGIN IMMEDIATE` (database-wide) |
| `SET LOCAL hnsw.iterative_scan=relaxed_order; hnsw.ef_search=100` | same | exact scan in Go (`store.CosineDistance`, clamped like pgvector) |

Tests: `internal/store/storetest.Run(t, open)` is the contract suite; `postgres` runs it against a throwaway cluster
(`initdb` into a temp dir, free port, one database per subtest cloned from a template) or `TOPICTREE_PG_DSN`, and skips
with a message if neither is available; `sqlite` runs it on a temp file. pgvector for Homebrew `postgresql@17`:
the `pgvector` bottle only ships for `@18/@19`, so build v1.0.0 from source with
`PG_CONFIG=/opt/homebrew/opt/postgresql@17/bin/pg_config make install`.

## Parity beats idiom

- Behaviour must equal upstream. Idiomatic Go is required only as long as behaviour is identical.
- Stable sort (`slices.SortStableFunc`) wherever upstream used `Array.prototype.sort`.
- String length/slicing via `jsstr` (UTF-16 units) wherever upstream sliced or measured.
- JSON that reaches a model or a byte budget is produced by the parity encoder, with struct field order = upstream object-literal order. Plain `encoding/json` elsewhere.
- Do not fix upstream quirks; keep them, add `// upstream:` comment, list under *Known upstream quirks*.
- Translate structure, not syntax: a `.filter().map().slice()` chain becomes a plain loop when that is clearer.
- Kept on purpose (reviewed, not changed): the algorithm entry points of `tree` stay free functions with
  upstream's names and optional trailing parameters (`tree.ApplyOps(s, ops, ctx)`, `tree.Descend(s, q, vec,
  opts...)`, `tree.KeywordRank(s, text, limit...)`, `tree.ClefCandidates`, …), and `store` keeps its flat layout
  with the pure parts of store.ts next to the shared types. Each name maps one-to-one to an upstream function, so a
  diff against upstream stays readable, and every golden case calls them in that shape; reshaping them would churn
  the goldens for no behaviour change. Names that stutter after the package name (`tree.TreeSelection`,
  `store.StoreVector`) are upstream's names kept for that traceability.

## JS → Go parity hazards (must be handled explicitly)

| Upstream behaviour | Go requirement |
|---|---|
| `s.slice(a,b)`, `.length` count UTF-16 code units | `jsstr.Slice`, `jsstr.Len` on UTF-16 units; never byte-slice |
| `[...s].length` counts code points | `utf8.RuneCountInString` |
| `/\s+/u` (JS whitespace set incl. U+FEFF, excl. U+0085) | `jsstr.IsSpace` with the exact ECMAScript set |
| `toLowerCase()` | `jsstr.Lower` (full mapping incl. İ and final sigma; see *Parity gaps*) |
| `Array.prototype.sort` is stable | `slices.SortStableFunc` everywhere |
| `localeCompare` on ids | `jsstr.CompareIDs` (ICU root order for printable ASCII; byte order is **not** equivalent once ids differ in case or contain `-` vs letters at the same position) |
| `[a, b].toSorted()` (no comparator) | `jsstr.CompareUTF16` (code-unit order) |
| `JSON.stringify` key order = insertion order | structs with field order identical to the object literal |
| `JSON.stringify` does not escape `<>&` or U+2028/2029 | custom encoder (Go escapes these); matters for byte budgets and prompt text |
| `x.toFixed(3)` (ties → larger n) | `jsstr.ToFixed` implementing the ECMAScript rule |
| float → string (`Number#toString`) | `jsstr.Marshal` (Go's `'f'`/`'e'` shortest form adjusted to ES rules: `1e+21`, `1e-7`) |
| `a*b + c` | JS never fuses; Go may emit FMA on arm64. Wrap the product in `float64(...)` where a fused result could differ (`Cosine`, `MergeScore`, BM25) |
| JS strings with lone surrogates | WTF-8 inside Go strings (`jsstr.Slice`, `jsstr.Unquote`); `jsstr.ToUTF8` before hashing or counting bytes |
| zod `ZodError` vs `TreeError` | `tree.ErrSchema` (wrapped) vs `*tree.Error`; `applyOps` re-parses ops, so a bad op is a schema error, not a tree error |
| `Math.exp/log/sqrt` | Go `math`; golden float tolerance 1e-12, orderings exact except exact ties |
| `crypto.randomUUID()` | v4 UUID, lowercase |
| zod `.default()` / `.strict()` on ops | apply defaults and reject unknown keys when parsing ops |

## Verification

- `parity/`: bun scripts import the vendored TS, run fixtures, write golden JSON into each package's `testdata/`;
  Go tests compare (`internal/golden`). Regenerating twice must give byte-identical files.
- Growth/retrieval: scripted-LLM scenario replays (see `parity/README.md`). Growth: 25 exchanges covering noise,
  attach, create with parent, the Korean-title rejection → repair round, summary patch + ancestor rewrite, merge
  no (memo) / yes with summary, split at 12 owners, governs and reference links, the sweep at exchange 25 (parent
  theme with a rejected quote → repair), and validation exhaustion → fallback create. Go replays it on SQLite:
  every model request (tool JSON, system, user JSON) and every apply request byte-identical, GrowthLogs, memo and
  final snapshot equal. Retrieval: Clef confident (aux cancelled), Clef uncertain → aux (with a repair round),
  aux timeout → RRF fallback (synctest), Clef failure with a small budget, empty tree → nothing (`ok` false); the
  rendered packet is byte-identical. The tree for these cases is rebuilt from the growth golden's apply requests
  (parity/README.md). Without an embedder (`Retriever.Embed` nil) the responses are pinned by
  `TestRetrieveWithoutEmbed`.
- Store: one contract suite run against SQLite and Postgres. Its core property: after any batch (random batches from
  all op kinds, three fixed seeds, plus forgets), `ReadSnapshot` equals `tree.ApplyOps` on the previous snapshot,
  reordered as the SQL orders rows (`storetest.Canonical`, package `internal/store/storetest`); results, `knowledge_ops` images and `TreeVersion` are
  checked too.
