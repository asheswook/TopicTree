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

Fixtures are deterministic: fixed UUIDs and a seeded LCG (`lcg` in `strings.ts`) for vectors, both 4-dimensional
and 1024-dimensional.

Comparison (`internal/golden`): the Go result is encoded with `jsstr.Marshal` and compared token by token with the
upstream `JSON.stringify` output, so strings, ids, order and escapes are exact, and numbers allow a relative 1e-12.
Delivery packets and Clef bodies are compared as exact bytes. `orderV3`'s timing is not compared. Invalid ops are
checked for rejection (`tree.ErrSchema`), not for Zod's message text. See `docs/PORTING.md` for parity gaps.
