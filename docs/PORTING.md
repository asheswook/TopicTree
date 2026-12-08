# Porting Cracker's knowledge tree to Go (as-is)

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
   memory). Same interface, same contract tests.

## Package layout and dependency direction

Code follows the general Go style guide at `~/go-style/` (start with its README; invariants are mandatory). This file adds only port-specific rules, which win over the general guide where they conflict (see *Parity beats idiom*). Packages are nouns, not layers; interfaces are declared by consumers.

```
internal/jsstr        JS-parity string/number/JSON helpers (no deps)
internal/tree/bm25    structure-bm25.ts                                                       → jsstr
internal/tree         pure: types (schema.ts), helpers, rules, candidates, clustering, RRF, selection,
                      ApplyOps/Validate (core.ts), Forget (forget.ts)                         → jsstr, tree/bm25
internal/deliver      deliver.ts                                                              → tree, bm25, jsstr
internal/clef         Clef wire format: request body (clefBody, instructions, `uncertain`), answer validation
                      (ai.ts rawClef) + Workers AI client later                               → tree, jsstr
internal/golden       test-only: loads parity goldens, compares JSON token-by-token          → jsstr
internal/fncall       askTree: one function call + validation-repair rounds; declares the
                      small model interface it needs                                         → (stdlib)
internal/sqlite       store on SQLite (exact cosine top-N in memory for dense search)        → tree
internal/postgres     store on Postgres + pgvector HNSW (upstream SQL)                       → tree
internal/storetest    contract suite run against both stores                                 → tree
internal/growth       knowledge-tree-growth.ts; declares its store/embedder/LLM interfaces    → tree, fncall
internal/retrieval    knowledge-tree-retrieval.ts; declares its store/judge/LLM interfaces    → tree, deliver, fncall
internal/worker       knowledge-tree.ts (claim → grow → finish/fail loop, snapshot cache)     → growth, retrieval
cmd/...               wiring only (main builds concrete stores/clients and passes them in)
```

Pure packages never import I/O packages. `growth`/`retrieval` declare the interfaces they consume; `sqlite.Store`,
`postgres.Store`, `clef.Client` etc. satisfy them implicitly. Upstream's HTTP hop (daemon → control routes)
disappears: each `TreeClient` method maps to a store or model call.

Judge: `retrieval` consumes `Judge(ctx, tree.JudgeRequest) (tree.JudgeAnswer, error)` where the answer is
`{Choice, Confidence, Probabilities}`. Clef is one implementation (package `clef`), Jev another later. Tree core keeps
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

## Parity gaps

Behaviour the Go port does **not** reproduce exactly. Each entry says what differs and why it is accepted.

- **Map key order.** `Snapshot.Sequence`, `Snapshot.Entities`, `ApplyRequest.Expected`, `ClefRaw.Probabilities` and
  the rejected-pair memo are Go maps; `jsstr.Marshal` writes their keys sorted (integer-like keys first), not in JS
  insertion order. The goldens normalise `sequence`/`entities` to sorted order. Nothing in phase 1 measures or
  hashes a serialised snapshot; revisit if a later phase sends a snapshot to a model or a byte budget.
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
- **`ParseAnswer`** returns `MS = 0`; the HTTP client (later phase) measures the call.
- **`QueueBackoffMS` with negative attempts** truncates to an `int` (upstream returns e.g. `1250`, Go too, but
  `5000 * 2**-13` would be fractional upstream). Attempts are always `>= 1`; the golden covers `-1..100`.

## Parity beats idiom

- Behaviour must equal upstream. Idiomatic Go is required only as long as behaviour is identical.
- Stable sort (`slices.SortStableFunc`) wherever upstream used `Array.prototype.sort`.
- String length/slicing via `jsstr` (UTF-16 units) wherever upstream sliced or measured.
- JSON that reaches a model or a byte budget is produced by the parity encoder, with struct field order = upstream object-literal order. Plain `encoding/json` elsewhere.
- Do not fix upstream quirks; keep them, add `// upstream:` comment, list under *Known upstream quirks*.
- Translate structure, not syntax: a `.filter().map().slice()` chain becomes a plain loop when that is clearer.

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
- Growth/retrieval: scripted-LLM scenario replays (fake store/models) recording every LLM request; Go must produce the
  identical request sequence and resulting ops.
- Store: one contract suite run against SQLite and Postgres.
