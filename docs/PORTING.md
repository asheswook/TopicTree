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
                      (ai.ts rawClef) + Workers AI client later                               → tree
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

Goldens live in `<package>/testdata/*.json`, produced by `parity/gen.ts`.

## Known upstream quirks

Behaviour kept on purpose even if it looks wrong. Each entry: location, behaviour, why kept.

(none recorded yet)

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
| `toLowerCase()` | `strings.ToLower` (differences only for special-casing chars; documented) |
| `Array.prototype.sort` is stable | `slices.SortStableFunc` everywhere |
| `localeCompare` on ids | ids are lowercase UUIDs → byte compare is equivalent |
| `JSON.stringify` key order = insertion order | structs with field order identical to the object literal |
| `JSON.stringify` does not escape `<>&` or U+2028/2029 | custom encoder (Go escapes these); matters for byte budgets and prompt text |
| `x.toFixed(3)` (ties → larger n) | `jsstr.ToFixed` implementing the ECMAScript rule |
| float → string (`Number#toString`) | Go `encoding/json` float formatting already follows ES6 |
| `Math.exp/log/sqrt` | Go `math`; golden float tolerance 1e-12, orderings exact except exact ties |
| `crypto.randomUUID()` | v4 UUID, lowercase |
| zod `.default()` / `.strict()` on ops | apply defaults and reject unknown keys when parsing ops |

## Verification

- `parity/`: bun scripts import the vendored TS, run fixtures, write golden JSON; Go tests compare.
- Growth/retrieval: scripted-LLM scenario replays (fake store/models) recording every LLM request; Go must produce the
  identical request sequence and resulting ops.
- Store: one contract suite run against SQLite and Postgres.
