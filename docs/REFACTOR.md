# Refactor record: Go-shaped topictree (done)

The code was reviewed as Java- or hexagonal-shaped: eleven per-consumer port interfaces over the same two stores,
`workspace string` as the first parameter of most store methods, storage plumbing in `tree`, `Input` command
objects, dependency graphs patched after construction and null objects for missing dependencies. It was reshaped
against the go-style guide v3.2 (`.golangci.yml` at the repository root is that guide's lint configuration). The
final review's verdict: no longer hexagonal. Behaviour is unchanged throughout: every parity golden is
byte-identical, and the store contract suite runs against SQLite and Postgres.

## What was decided

1. **Two concrete stores, one shared interface.** `sqlite.Store` and `postgres.Store` differ throughout (locking,
   time arithmetic, vector encoding, queue SQL), so they were not folded into one dialect. `store.Workspace` is the
   one interface both implement, declared once in package `store`, grouped by resource, with the guide's
   `interfacebloat` nolint. `(*Store).Workspace(id)` checks the id once and returns that interface (driver style,
   `ireturn` nolint); `server.New(st.Workspace, st.QueuedWorkspaces, token)` takes the method values. All per-consumer
   ports are gone. The cross-workspace `ClaimNext("")` had no caller and was deleted.
2. **`store` holds what the stores share:** storage types, store inputs and their checks (`NewExchange`,
   `AgentTurn`/`TurnKey`), sentinels, the column codec, and the pure parts of upstream store.ts. `tree` is the pure
   core plus its wire schema and ids. Store values use Go types (`time.Time` timestamps; `SetEmbeddings` returns the
   stored and stale ids).
3. **Required dependencies are parameters, optional ones are nil-able fields.** `growth.New(embed, model)` refuses a
   nil embedder or model; `retrieval.Retriever{Embed, Judge, Gate, Aux, AuxTimeout}` works with every field zero
   (no dense search, judge "none" recorded as `clef_error: "judge: none"`, RRF). No null objects; `newJudge` returns
   an untyped nil when off.
4. **`worker` folded into `server`.** `Server.Run` keeps one goroutine per queued workspace that drains on each poll
   or wake; a recall-in-flight counter replaces `Busy`; the snapshot cache reads two funcs. Loop semantics (claim,
   grow, one stale retry, finish/fail/release, memo after success, 30 s / 15 s / 1 s pauses, 15 s cache, bounded
   shutdown) are unchanged.
5. **Smaller shapes:** `Snapshot` accessors are methods (`s.Node(id)`, `s.Live()`, …); `Finish`/`Fail`/`Release`
   take the `QueueItem`; `(Result, bool, error)` instead of `nil, nil`; growth uses error sentinels, typed parallel
   decisions and `tree.Op*` constants; `workersai.Client` is the one Workers AI transport; the CLI client has typed
   methods.
6. **Bugs fixed on the way:** a failed memo read with a wake pending stalled a workspace's growth forever; a growth
   model without an embedder panicked in a growth goroutine. Both have tests.

## What was deferred, and why

- **`tree`'s algorithm entry points stay free functions with upstream's names and optional trailing parameters**
  (`tree.ApplyOps`, `tree.Descend`, `tree.KeywordRank`, …). Each maps one-to-one to an upstream function and every
  golden calls it in that shape; reshaping would churn goldens for no behaviour change (docs/PORTING.md, *Parity
  beats idiom*).
- **`store` was not split into sub-packages or an internal layer.** It is small and flat; splitting it would add
  packages without removing coupling.
- Names that stutter after their package (`store.StoreVector`, `tree.TreeSelection`) keep upstream's names for the
  same traceability.
