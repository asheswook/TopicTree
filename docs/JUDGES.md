# Recall judges

At question time, retrieval ranks up to 24 candidate nodes (keyword BM25 and dense search, fused by RRF). It then asks a **judge** and the auxiliary language model in parallel which node holds the evidence (docs/PORTING.md, `internal/retrieval`):

- If the judge picked a candidate with confidence at or above its **gate**, its pick is used and the auxiliary model is cancelled.
- Otherwise the auxiliary model's pick is used. If that fails too, the RRF top 3 are used.

The judge is the fast path; the gate decides how often it is trusted alone.

## Judges

| `--judge` | Client | Default gate | State |
|---|---|---|---|
| `clef` (default) | `internal/clef` (Workers AI `@cf/cloudflare/clef`) | 0.35 (`tree.ClefConfidence`, upstream's deployed gate) | implemented |
| `none` | — | — | removed: `topictree serve` requires a judge (docs/LOGIN.md). `retrieval` still treats a nil `Judge` as "judge: none" for its own tests |
| `jev` | — | to be calibrated | **extension point, not implemented** |

`--judge-confidence` (env `TOPICTREE_JUDGE_CONFIDENCE`, config key `judge-confidence`) overrides the gate of the chosen judge; 0 (the default) means that judge's own default. The gate is `retrieval.Retriever.Gate`; retrieval does not read the package constant, except that a zero gate falls back to `tree.ClefConfidence` so the upstream parity cases run unchanged with the Clef default.

`Timing` keeps upstream's field names (`clef_ms`, `clef_confidence`, `clef_error`) and `decided_by: "clef"` for whichever judge is configured, so recorded timings stay comparable with upstream.

## Contract

A judge is anything with the method of `retrieval.Judge`; a plain function can be wrapped in `retrieval.JudgeFunc`:

```go
type Judge interface {
	Judge(ctx context.Context, req tree.ClefRequest) (tree.ClefRaw, error)
}
```

**Request** (`tree.ClefRequest`, built by retrieval):

- `incoming`: the question, cut to 4,000 UTF-16 units.
- `recent_turns`: up to 4 `{role, text}` turns of the last two exchanges, each text cut to 600 units.
- `candidates`: up to 12 `{option, text}`, where `option` is `context_0`, `context_1`, … in RRF order and `text` is the node card (`tree.ClefCandidateText`). The option id is how the judge names a node; retrieval maps it back with `tree.ClefChoiceIDs`.

**Response** (`tree.ClefRaw`):

- `choice`: one of the request's option ids, or `"uncertain"`.
- `confidence`: in [0, 1], the judge's confidence in `choice`.
- `probabilities`: a map from option id (or `"uncertain"`) to a value in [0, 1]. It may be partial.
- `ms`: the wall time of the call, measured by the client.

The response is raw: the judge applies no gate. Retrieval applies the gate, and an `"uncertain"` choice never decides, whatever its confidence.

**Validation every judge must satisfy** (upstream `ai.ts rawClef` and the route's `ClefRequest.parse`; `clef.CheckRequest` and `clef.ParseAnswer` implement them, and a new judge should reuse them or match them exactly):

1. Check the request before calling out: `incoming` 1..12,000 UTF-16 units; at most 6 recent turns, each role 1..32 units and text at most 1,200; 1..24 (`tree.CandidateLimit`) candidates whose options match `^context_[0-9]{1,2}$`, are distinct, and have texts of 1..1,400 units. A bad request is an error wrapping `tree.ErrSchema`.
2. Reject an answer whose `choice` is not a string, whose `confidence` is not a number in [0, 1], or whose `probabilities` is not an object of numbers in [0, 1] (upstream "Classifier returned an invalid answer"). Keys named `__proto__` are dropped, as zod drops them.
3. Reject an answer whose `choice`, or any probability key, is neither `"uncertain"` nor one of the request's options (upstream "Classifier returned an invalid choice").
4. Every failure (unreachable, timeout, bad status, invalid answer) is a returned error; retrieval records its first 160 units in `clef_error` and falls through to the auxiliary model. Bound the call (Clef: 8 s, `tree.ClefTimeoutMS`) and honour `ctx`: when ctx ends, return an error that satisfies `errors.Is(err, ctx.Err())`.

## Adding Jev

1. A client package, for example `internal/jev`, with a type whose `Judge` method meets the contract above. Its transport is its own concern; reuse `clef.CheckRequest` for rule 1 and validate its answer as in rules 2 and 3.
2. One case in `newJudge` (`cmd/topictree/serve.go`) that builds the client from its flags and returns it with its calibrated default gate. Also add `jev` to the `--judge` usage text and to the table above. If its transport is Workers AI, use `internal/workersai`, as `clef` and `embed` do.

Nothing in retrieval or the server changes.

## Calibrating a gate

Confidence is not comparable across judges. Each judge's distribution is its own, so a gate tuned for Clef means nothing for Jev, and a judge needs its own default.

Upstream calibrated Clef this way (reference/cracker/MEMORY.md, "Lowering the gate to 0.35"): on a labelled offline set of 105 questions, lowering the gate from 0.5 to 0.35 let Clef decide alone on 74 questions instead of 52, and on the 22 questions in the added band Clef's pick matched the auxiliary model's in 21 (95%). Quality was unchanged and about a fifth more turns skipped the auxiliary model.

To calibrate a judge the same way:

1. Build a labelled question set over a grown tree: the question, its recent turns, and the node(s) that hold the evidence. Use real traffic where possible; upstream used about 100 questions.
2. For each question, run the judge and the auxiliary model on the same candidates and record the judge's choice and confidence, the auxiliary pick, and the label.
3. Start from a conservative gate, where the judge decides alone only when it is clearly right. Lower it step by step. For each step, look at the **added band** (questions whose confidence lies between the new and the old gate) and measure how often the judge's pick agrees with the auxiliary model (and with the label).
4. Keep lowering while agreement on the added band stays at or above a target X (upstream accepted 21/22, about 95%) and accuracy on the whole set does not drop. The lowest such gate is the default; record the set, the counts and the date next to the constant, as upstream did in `schema.ts`.

A lower gate saves the auxiliary model's latency and cost on more turns; a higher one trusts the judge less. Recalibrate when the judge model, the candidate cards or the candidate count change.
