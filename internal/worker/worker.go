// Package worker runs knowledge tree growth for one workspace and serves
// question-time retrieval (upstream knowledge-tree.ts KnowledgeTree): claim
// the next queued exchange → grow (one retry on a stale revision) → finish,
// or fail with a reason; poll an empty queue at most every IdlePoll; pause
// after a failure; never grow while Busy reports a conversation in progress.
//
// The queue lives in the store (Enqueue/ClaimNext/Finish/Fail); there is no
// separate outbox.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/store"
)

// Upstream polling intervals.
const (
	IdlePoll     = 30 * time.Second
	FailurePause = 15 * time.Second
	// Tick is how often the worker checks again while busy or after a
	// claim error (upstream: the daemon's tick).
	Tick = time.Second
)

// Store is the store worker uses. *sqlite.Store and *postgres.Store satisfy it.
//
//nolint:interfacebloat // growth, retrieval, the cache and the queue together
type Store interface {
	growth.Store
	retrieval.Store
	TreeVersion(ctx context.Context, workspace string) (string, error)
	ClaimNext(ctx context.Context, workspace string) (store.QueueItem, bool, error)
	Finish(ctx context.Context, workspace, userMessage, claim string) error
	Fail(ctx context.Context, workspace, userMessage, claim, message string) (store.FailResult, error)
}

// Embedder embeds texts; *embed.Client satisfies it.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float64, error)
}

// Worker grows one workspace's tree. Set the fields, then call Run. Run may
// be called again after it returned, but not concurrently with itself.
// Reference may be called concurrently with Run.
type Worker struct {
	Store     Store
	Embedder  Embedder
	Workspace string
	// Model makes growth decisions.
	Model fncall.Model
	// Judge, JudgeConfidence (its gate; 0 means Clef's upstream gate) and
	// Auxiliary serve Reference; Auxiliary may be nil.
	Judge           retrieval.Judge
	JudgeConfidence float64
	Auxiliary       *retrieval.Auxiliary
	// Busy, if set, reports that a conversation is being answered; growth
	// then waits so question-time retrieval never queues behind tree writes.
	Busy func() bool
	// Log receives one record per grown or failed exchange; nil discards.
	Log *slog.Logger
	// Cache serves Reference; Run invalidates it after growth. Nil means
	// Run creates one.
	Cache *SnapshotCache
	// IdlePoll, FailurePause and Tick default to the package constants.
	IdlePoll, FailurePause, Tick time.Duration

	// Memo is the growth memo (rejected merge pairs, split and parent
	// decisions) loaded by the caller; nil starts empty. Run replaces it after
	// each successful growth; do not use it while Run runs.
	Memo map[string]int
	// SaveMemo, if set, persists the memo after each successful growth
	// (upstream saveMemo); an error fails the queue item.
	SaveMemo func(ctx context.Context, memo map[string]int) error

	// newID, if set, replaces tree.NewUUID for node ids (tests).
	newID     func() string
	cacheOnce sync.Once
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (w *Worker) cache() *SnapshotCache {
	w.cacheOnce.Do(func() {
		if w.Cache == nil {
			w.Cache = &SnapshotCache{Store: w.Store, Workspace: w.Workspace}
		}
	})
	return w.Cache
}

func orDefault(d, def time.Duration) time.Duration {
	if d != 0 {
		return d
	}
	return def
}

// Run grows queued exchanges until ctx ends, then returns nil. Growth and
// store failures are logged and recorded in the queue, not returned. Run
// starts no goroutines that outlive a step.
func (w *Worker) Run(ctx context.Context) error {
	for {
		wait := w.Step(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if wait == 0 {
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// Step does one unit of work and returns how long to wait before the next:
// zero after growing an exchange, IdlePoll when the queue had nothing to run,
// FailurePause after a failed growth, Tick while Busy or when claiming failed.
func (w *Worker) Step(ctx context.Context) time.Duration {
	wait, _ := w.step(ctx)
	return wait
}

// step is Step that also reports whether the claim found nothing to run.
func (w *Worker) step(ctx context.Context) (wait time.Duration, idle bool) {
	w.cache().Warm(ctx)
	if w.Busy != nil && w.Busy() {
		return orDefault(w.Tick, Tick), false
	}
	item, ok, err := w.Store.ClaimNext(ctx, w.Workspace)
	if err != nil {
		if ctx.Err() == nil {
			w.log().Warn("knowledge_tree.tick_failed", "error", jsstr.Slice(err.Error(), 0, 200))
		}
		return orDefault(w.Tick, Tick), false
	}
	if !ok {
		return orDefault(w.IdlePoll, IdlePoll), true
	}
	return w.run(ctx, item), false
}

// run grows one claimed item and finishes or fails it.
func (w *Worker) run(ctx context.Context, item store.QueueItem) time.Duration {
	started := time.Now()
	result, err := w.grow(ctx, item)
	if err == nil {
		w.cache().Invalidate()
		err = w.Store.Finish(ctx, w.Workspace, item.UserMessageID, item.ClaimID)
	}
	if err != nil {
		if ctx.Err() != nil {
			w.release(ctx, item)
			return 0
		}
		reason := jsstr.Slice(err.Error(), 0, 300)
		if v, ok := errors.AsType[*fncall.ValidationExhaustedError](err); ok {
			reason = "validation:" + v.Name
		}
		w.log().Warn("knowledge_tree.grow_failed", "reason", reason)
		// upstream: .catch(() => undefined); a claim that is no longer held
		// will be reclaimed when its lease ends.
		_, _ = w.Store.Fail(ctx, w.Workspace, item.UserMessageID, item.ClaimID, reason)
		return orDefault(w.FailurePause, FailurePause)
	}
	w.log().Info("knowledge_tree.grown", "duration_ms", time.Since(started).Milliseconds(),
		"node", result.Node, "created", result.Created, "noise", result.Noise, "llm", result.LLM)
	return 0
}

// releaseTimeout bounds giving a claim back after Run was cancelled.
const releaseTimeout = 2 * time.Second

// releaser is implemented by stores that can give a claim back.
type releaser interface {
	Release(ctx context.Context, workspace, userMessage, claim string) error
}

// release gives back a claim whose growth was cut short by ctx, so the item
// is retried after Release's 60 s instead of after the 10 min lease. Not
// upstream: the daemon kept the lease.
func (w *Worker) release(ctx context.Context, item store.QueueItem) {
	r, ok := w.Store.(releaser)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	// Best effort: a claim that cannot be released expires with its lease.
	_ = r.Release(ctx, w.Workspace, item.UserMessageID, item.ClaimID)
}

// grow grows one exchange, re-reading the tree and retrying once when another
// writer changed a node it read.
func (w *Worker) grow(ctx context.Context, item store.QueueItem) (growth.Result, error) {
	memo := maps.Clone(w.Memo)
	if memo == nil {
		memo = map[string]int{}
	}
	for attempt := 0; ; attempt++ {
		s, err := w.Store.ReadSnapshot(ctx, w.Workspace)
		if err != nil {
			return growth.Result{}, err
		}
		r, err := growth.Grow(ctx, growth.Input{
			Store: w.Store, Embedder: w.Embedder, Model: w.Model, Workspace: w.Workspace,
			Memo: memo, Snapshot: s, UserMessageID: item.UserMessageID, Sequence: item.Sequence, NewID: w.newID,
		})
		if err != nil && attempt == 0 && errors.Is(err, store.ErrStaleRevision) {
			continue
		}
		if err == nil && w.SaveMemo != nil {
			err = w.SaveMemo(ctx, memo)
		}
		if err == nil {
			// upstream keeps the memo only after a successful growth.
			w.Memo = memo
		}
		return r, err
	}
}

// Reference returns question-time evidence from the tree, or nil when the
// caller must use another path (empty tree, no candidate, or a store
// failure, which is logged). maxBytes 0 means the default budget. It returns
// an error only when ctx ended.
func (w *Worker) Reference(ctx context.Context, query, messageID string, maxBytes int) (*retrieval.Result, error) {
	r, err := retrieval.Retrieve(ctx, retrieval.Input{
		Store: w.Store, Embedder: w.Embedder, Judge: w.Judge, JudgeConfidence: w.JudgeConfidence, Workspace: w.Workspace,
		Query: query, MessageID: messageID, Auxiliary: w.Auxiliary, MaxBytes: maxBytes,
		Snapshot: w.cache().Get,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		w.log().Warn("knowledge_tree.reference_failed", "error", jsstr.Slice(err.Error(), 0, 200))
		return nil, nil
	}
	return r, nil
}
