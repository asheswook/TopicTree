# Parity fixtures

`bun parity/gen.ts` bundles the read-only TypeScript under `reference/` with this directory's Zod (and stubs for
two modules that are not vendored, see `stubs/`), runs every fixture and writes the goldens into
`internal/<package>/testdata/*.json`. Nothing is written under `reference/`.

Setup once: `npm ci --prefix parity` (add `--offline` if the package is cached).

Check the port:

    bun parity/gen.ts && git diff --exit-code internal/   # regenerating is byte-identical
    go vet ./... && go test -race ./...

| File | Golden | Go package |
|---|---|---|
| `strings.ts` | `strings.json` | `internal/jsstr` |
| `strings.ts` | `bm25.json` | `internal/tree/bm25` |
| `schema.ts` | `schema.json` | `internal/tree` (op decoding) |
| `rules.ts` | `rules.json` | `internal/tree` (rules, candidates, clustering, RRF, Clef helpers) |
| `state.ts` | `state.json` | `internal/tree` (applyOps, validateState, forget, helpers) |
| `delivery.ts` | `delivery.json` | `internal/deliver` |
| `delivery.ts` | `body.json`, `answer.json`, `constants.json` | `internal/clef` |
| `fncall.ts` | `fncall.json` | `internal/fncall` (tool JSON schemas, zod error texts, askTree rounds) |
| `growth.ts` + `fakes.ts` | `growth.json` | `internal/growth` (scenario replay on SQLite) |
| `retrieval.ts` + `fakes.ts` | `retrieval.json` | `internal/retrieval` (scenario replay on SQLite) |

The growth scenario runs the vendored `growExchange` over 25 scripted exchanges with a fake tree client
(`FakeStore`: in-memory snapshot + pure `applyOps`, row order as the SQL stores read it back), a fake embedder
(`fakeEmbed`: vocabulary counts, integer-valued so float32 storage is exact) and a scripted model (`answerer`: answers
by tool and decision ids, `{{new}}` = the proposed node id). `crypto.randomUUID` is replaced by a counter
(`genId`). The golden records, per exchange, every model request (tool JSON, system text, user JSON), every apply
request, the GrowthLog, then the memo and the final snapshot. `internal/growth` replays the same script with
`internal/scripted` against the real SQLite store (node ids from a counter, set through the package's
`export_test.go`). `internal/retrieval` rebuilds the same grown tree without running growth: it replays the
golden's recorded apply requests and stores each node's `fakeEmbed` vector, then checks the result against the
golden's final snapshot before running its cases. The growth LLM schemas are module-private upstream; `gen.ts`
appends an `export` line to that module while bundling (the vendored file is not changed).

Fixtures are deterministic: fixed UUIDs and a seeded LCG (`lcg` in `strings.ts`) for vectors, both 4-dimensional
and 1024-dimensional.

Comparison (`internal/golden`): the Go result is encoded with `jsstr.Marshal` and compared token by token with the
upstream `JSON.stringify` output, so strings, ids, order and escapes are exact, and numbers allow a relative 1e-12.
Delivery packets and Clef bodies are compared as exact bytes. `orderV3`'s timing is not compared. Invalid ops are
checked for rejection (`tree.ErrSchema`), not for Zod's message text. See `docs/PORTING.md` for parity gaps.
