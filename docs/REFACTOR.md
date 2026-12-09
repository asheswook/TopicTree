# Refactor plan: Go-shaped topictree

**Why.** The user reviewed the code and found it Java- or hexagonal-shaped. The causes:

- 11 port interfaces describe the same two store types, and 6 of them carry `nolint`.
- 22 of 24 store methods take `workspace string` as a parameter.
- The `tree` package contains database plumbing.
- `Input` command objects.
- Dependency graphs are patched together after construction.
- Null objects stand in for missing dependencies.

**Basis.**
- The fable architecture critique, revised by the fable review of guide v3. The revision decides between a single dialect store and two stores sharing one interface.
- The go-style guide, `v3.2`, which fable approved as v3.1. v3.2 adds the per-request-handle rule, the shared-codec-package rule and the wrap-helper rule.

## Decisions

1. **Two concrete stores stay.** `sqlite.Store` and `postgres.Store` differ throughout. Measured: 17 of 37 same-named functions differ by more than 30%, in locking, time arithmetic, vector encoding and queue SQL. Folding them into one dialect would mean rewriting about 2,500 lines and would lose verbatim upstream SQL. The guide covers this case under "differences throughout": declare **one shared interface, once**, on a handle type, grouped by resource.
2. **The handle is `Workspace`.** `db.Workspace(id) (*sqlite.Workspace, error)` / `(*postgres.Workspace, error)` validates the id once. It returns the same `ErrSchema` text as `CheckIDs`. The HTTP handler still lowercases the path value before calling `open`. The "bad workspace" contract tests move to `Workspace(bad)`. The per-method checks of the other ids stay. Methods lose the `workspace` parameter. Handles are opened per request, so `server` cannot reach them through a parent interface: Go has no covariant returns. Per guide shapes.md (two backends), `main` passes the server a func bridge: `open func(id string) (store.Workspace, error)`, with an explicit `nil, err` on failure. The database-level call `QueuedWorkspaces` is passed as a second func. `ClaimNext("")`, the empty-workspace claim, is not a handle method. If a non-test caller needs it, it becomes a third database-level func. If none does, delete the branch and its contract test, and record that in PORTING.md. The `server` package declares no `DB` interface.
3. **The shared interface lives in a new `store` package.** It holds the interface, the shared types and the shared codec. Both backends and every consumer import it. It is declared exactly once: `store.Workspace`, the method set of a workspace handle, grouped by resource (tree, messages, queue, turns, vectors, memo). It takes one `nolint:interfacebloat` with the reason "the one shared interface of two real backends" (guide: design.md Dependencies). There is no `store.DB` interface; see decision 2.
4. **Per-consumer ports are deleted.** That is every `Store` interface in `growth`, `retrieval`, `worker`, `server`, `cmd` and `storetest`, plus the duplicate `Embedder` declarations.
5. **Storage plumbing leaves `tree`.** `TextColumn` stays in `tree`, because `tree/exchange.go` and `tree/turn.go` use it as input validation and moving it would create an import cycle. `JSONColumn`, `PlanWrite`, `StoreVector`, `ReadVector`, `ISOTime` and `CosineDistance` move to `store`, alongside the message, queue and turn types and the store sentinels. Both backends import `store`, so it is also the shared codec package from guide shapes.md, and it is why the two backends encode identically. `tree` keeps the pure core and its wire schema (`ApplyRequest`/`ApplyResult`, `ErrSchema`, `CheckIDs`, `NewUUID`, the queue constants checked by goldens).
6. **Dead types are deleted.** These are the 12 HTTP-hop request/result types, plus `Mode` and `Member`.
7. **Required dependencies become constructor parameters; optional ones are func fields with documented nil behaviour.**
   - `growth.New(embed EmbedFunc, model fncall.Model) *Grower`. Growth is off when `Server.Grower == nil`.
   - `retrieval.Retriever{Embed EmbedFunc, Judge Judge, Gate float64, Aux fncall.Model, AuxTimeout time.Duration}`. Every field has a useful nil or zero value.
   - `server.New(open func(string) (store.Workspace, error), queued func(context.Context) ([]string, error), token string) (*Server, error)`. The remaining settings are optional fields with documented zero values. This removes the panic on an empty token.
   - `Judge` stays a one-method interface because Clef is in use and Jev is planned. It gets a `JudgeFunc` adapter. `fncall.Model` gets a `ModelFunc` adapter. Embedding is a plain `func(ctx, []string) ([][]float64, error)`.
   - The typed-nil trap: `newJudge` and the aux constructor return the interface type, and an untyped `nil` when off. A test sets each to off and runs a recall.
   - With `Embed == nil`, dense search is skipped and recall returns the same response as today. Pin this with a test **before** removing `noEmbedder`.
   - Test hooks (`newID`) are unexported.
8. **`worker` folds into `server`.** HTTP is its only consumer. The result is one `Run(ctx)` growth loop, an unexported per-workspace struct and a recall counter, with no post-construction patching.
9. **Null objects are removed.** `noJudge` and `noEmbedder` become nil. With a nil `Judge`, `clef_error` is still `"judge: none"` (it is serialised in recall timing). Add a test for this.
10. **Smaller fixes:**
    - The ctx-aware `wrap` helpers in the stores stay. The guide allows a helper that is called at the return.
    - Long runs of same-typed strings become `store.TurnKey{Agent, Session, Key}`. This is safe only if the SQL bind order is unchanged; the contract suite covers it.
    - `Finish`, `Fail` and `Release` take the `QueueItem`.
    - `(Result, bool, error)` replaces `nil, nil`.
    - The CLI client in `cmd` gets typed methods instead of `map[string]any`.
    - `embed`'s dependency on `clef.RunModel` moves to a small `workersai` package.
    - `PORTING.md` rule 4, "no shared interface package", is rewritten. It was one of the causes.

## Not changing

Everything parity depends on. The full list is the "Do not change" section of the critique and covers:

- `jsstr` semantics
- the `tree` wire format and op re-parse
- stable sorts and the FMA guards
- growth step order and prompts
- retrieval parallelism and timing names
- `fncall`, `deliver` and `clef` texts
- store `ORDER BY` clauses, write and lock order, one timestamp per transaction, both `schema.sql` files
- the HTTP API and adapter contracts
- all goldens and `parity/*.ts`

## Steps

Every step leaves these green:

- `go vet ./...`
- `go test -race ./...` **with the Postgres suite actually running** (a skip counts as a failure)
- one run of the server tests with every optional dependency off
- `bun parity/gen.ts && git diff --exit-code internal/`
- golangci-lint with the guide config

The steps:

1. Delete the dead types. Confirm the 503 mapping is unreachable before deleting it: the Clef path may still reach it.
2. Create `store` and move the plumbing and storage types out of `tree`. Mechanical.
3. Add `Workspace` handles to both stores, then switch every consumer and the contract suite to `store.Workspace`. Delete the per-consumer ports.
4. Replace `growth.Input` and `retrieval.Input` with `Grower` and `Retriever`. Add the `JudgeFunc`/`ModelFunc` adapters and the embed func.
5. Fold `worker` into `server`. Add `server.New`. Remove the null objects and post-construction wiring.
6. Trim `cmd`: typed client, `workersai`.
7. Optional: in `tree`, turn the free functions over `Snapshot` into methods (`s.Node(id)` and so on). This is a large mechanical diff.
8. Update the docs: PORTING, SERVICE, ADAPTERS, JUDGES, README.
