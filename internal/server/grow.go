package server

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/workersai"
)

// Growth runs per workspace as upstream knowledge-tree.ts KnowledgeTree
// does: claim the next queued exchange → grow (one retry on a stale
// revision) → finish, or fail with a reason; poll an empty queue at most
// every idlePoll; pause after a failure; never claim while a recall is in
// flight. The queue lives in the store; there is no separate outbox.

// Upstream polling intervals.
const (
	idlePoll     = 30 * time.Second
	failurePause = 15 * time.Second
	// tick is how often growth checks again while a recall is in flight or
	// after a claim error (upstream: the daemon's tick).
	tick = time.Second
)

// releaseTimeout bounds giving a claim back after Run was cancelled.
const releaseTimeout = 2 * time.Second

// space is one workspace as the server keeps it: its store handle, the
// snapshot cache recall reads, and the growth memo.
type space struct {
	id    string
	ws    store.Workspace
	cache *snapshotCache
	log   *slog.Logger

	// memo is the growth memo (rejected merge pairs, split and parent
	// decisions). It is read from the store before the first drain
	// (memoLoaded), replaced after each successful growth, and used only by
	// the workspace's one goroutine in Run.
	memo       map[string]int
	memoLoaded bool
}

// space returns the workspace's state, creating it on first use. It fails
// only when the workspace id is not a UUID.
func (s *Server) space(id string) (*space, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sp := s.spaces[id]; sp != nil {
		return sp, nil
	}
	ws, err := s.open(id)
	if err != nil {
		return nil, err
	}
	sp := &space{id: id, ws: ws, cache: &snapshotCache{version: ws.TreeVersion, snapshot: ws.ReadSnapshot}, log: s.log().With("workspace", id)}
	s.spaces[id] = sp
	return sp, nil
}

// wake asks Run to drain the workspace's queue now instead of at the next
// poll. It never blocks.
func (s *Server) wake(id string) {
	s.mu.Lock()
	s.woken[id] = true
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default: // a notification is already pending
	}
}

// Run grows queued exchanges until ctx ends, then waits for its goroutines
// and returns nil. It looks for workspaces with open queue items every 30 s
// and whenever an exchange is stored or requeued. Each such workspace gets
// one goroutine for the rest of Run, which drains the workspace's queue
// (one item at a time) until a claim finds nothing to run, then waits for
// the next poll or wake. When ctx ends, growth in progress is cancelled and
// its claim released. With a nil Grower, Run returns nil at once.
func (s *Server) Run(ctx context.Context) error {
	if s.Grower == nil {
		return nil
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	// wakes holds each tended workspace's wake channel (buffer 1: a wake
	// that arrives while the workspace drains makes it drain again).
	wakes := map[string]chan struct{}{}
	poke := func(id string) {
		ch, ok := wakes[id]
		if !ok {
			ch = make(chan struct{}, 1)
			wakes[id] = ch
			wg.Go(func() { s.tend(ctx, id, ch) })
		}
		select {
		case ch <- struct{}{}:
		default: // a wake is already pending
		}
	}
	poll := time.NewTicker(idlePoll)
	defer poll.Stop()
	scan := true
	for {
		var workspaces []string
		if scan {
			found, err := s.queued(ctx)
			if err != nil && ctx.Err() == nil {
				s.log().Warn("knowledge_tree.supervise_failed", "error", jsstr.Slice(err.Error(), 0, 200))
			}
			workspaces = found
		}
		s.mu.Lock()
		workspaces = append(workspaces, slices.Sorted(maps.Keys(s.woken))...)
		clear(s.woken)
		s.mu.Unlock()
		for _, id := range workspaces {
			poke(id)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-poll.C:
			scan = true
		case <-s.notify:
			scan = false
		}
	}
}

// tend drains workspace id each time it is woken, until ctx ends.
func (s *Server) tend(ctx context.Context, id string, wake <-chan struct{}) {
	sp, err := s.space(id)
	if err != nil {
		// Only a malformed id fails, and retrying it cannot help.
		s.log().Warn("knowledge_tree.supervise_failed", "workspace", id, "error", jsstr.Slice(err.Error(), 0, 200))
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		s.drain(ctx, sp)
	}
}

// drain grows the workspace's queue until a claim finds nothing to run (the
// queue is empty, or its head waits for a retry or another lease) or ctx
// ends, waiting between steps as step says. The memo is read from the store
// before the first growth; if that fails, the next poll or wake tries again.
func (s *Server) drain(ctx context.Context, sp *space) {
	if !sp.memoLoaded {
		memo, err := sp.ws.ReadMemo(ctx)
		if err != nil {
			if ctx.Err() == nil {
				sp.log.Warn("knowledge_tree.memo_failed", "error", jsstr.Slice(err.Error(), 0, 200))
			}
			return
		}
		sp.memo, sp.memoLoaded = memo, true
	}
	for {
		wait, idle := s.step(ctx, sp)
		if ctx.Err() != nil || idle {
			return
		}
		if wait == 0 {
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// step does one unit of growth and returns how long to wait before the
// next: zero after growing an exchange, idlePoll when the queue had nothing
// to run (idle), failurePause after a failed growth, tick while a recall is
// in flight or when claiming failed.
func (s *Server) step(ctx context.Context, sp *space) (wait time.Duration, idle bool) {
	sp.cache.warm(ctx)
	if until, _ := s.paused(); !until.IsZero() {
		return until.Sub(s.now()), false
	}
	if s.recalls.Load() > 0 {
		return tick, false
	}
	item, ok, err := sp.ws.ClaimNext(ctx)
	if err != nil {
		if ctx.Err() == nil {
			sp.log.Warn("knowledge_tree.tick_failed", "error", jsstr.Slice(err.Error(), 0, 200))
		}
		return tick, false
	}
	if !ok {
		return idlePoll, true
	}
	return s.run(ctx, sp, item), false
}

// run grows one claimed item and finishes or fails it.
func (s *Server) run(ctx context.Context, sp *space, item store.QueueItem) time.Duration {
	started := time.Now()
	result, err := s.grow(ctx, sp, item)
	if err == nil {
		sp.cache.invalidate()
		err = sp.ws.Finish(ctx, item)
	}
	if err != nil {
		if ctx.Err() != nil {
			release(ctx, sp.ws, item)
			return 0
		}
		if errors.Is(err, workersai.ErrDailyLimit) {
			// The account's free embeddings are used up: every workspace
			// waits for the reset, and the item keeps its attempts.
			until := s.pause(workersai.DailyReset(s.now()), "workers_ai_daily_limit")
			sp.log.Warn("knowledge_tree.growth_paused", "reason", "workers_ai_daily_limit", "until", until)
			release(ctx, sp.ws, item)
			return until.Sub(s.now())
		}
		reason := jsstr.Slice(err.Error(), 0, 300)
		if v, ok := errors.AsType[*fncall.ValidationExhaustedError](err); ok {
			reason = "validation:" + v.Name
		}
		sp.log.Warn("knowledge_tree.grow_failed", "reason", reason)
		// upstream: .catch(() => undefined); a claim that is no longer held
		// will be reclaimed when its lease ends.
		_, _ = sp.ws.Fail(ctx, item, reason)
		return failurePause
	}
	sp.log.Info("knowledge_tree.grown", "duration_ms", time.Since(started).Milliseconds(),
		"node", result.Node, "created", result.Created, "noise", result.Noise, "llm", result.LLM)
	return 0
}

// pause stops every workspace's growth until until (keeping a later pause
// already set) and returns the pause in force.
func (s *Server) pause(until time.Time, reason string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until.After(s.pausedUntil) {
		s.pausedUntil, s.pauseReason = until, reason
	}
	return s.pausedUntil
}

// paused returns the growth pause in force, or the zero time.
func (s *Server) paused() (until time.Time, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pausedUntil.After(s.now()) {
		return time.Time{}, ""
	}
	return s.pausedUntil, s.pauseReason
}

func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// release gives back a claim whose growth was cut short by ctx, so the item
// is retried after Release's 60 s instead of after the 10 min lease. Not
// upstream: the daemon kept the lease.
func release(ctx context.Context, ws store.Workspace, item store.QueueItem) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	// Best effort: a claim that cannot be released expires with its lease.
	_ = ws.Release(ctx, item)
}

// grow grows one exchange, re-reading the tree and retrying once when another
// writer changed a node it read. The memo is saved, then kept, only after a
// successful growth (upstream); a save error fails the item.
func (s *Server) grow(ctx context.Context, sp *space, item store.QueueItem) (growth.Result, error) {
	memo := maps.Clone(sp.memo)
	if memo == nil {
		memo = map[string]int{}
	}
	for attempt := 0; ; attempt++ {
		snap, err := sp.ws.ReadSnapshot(ctx)
		if err != nil {
			return growth.Result{}, err
		}
		r, err := s.Grower.Grow(ctx, sp.ws, snap, memo, item.UserMessageID, item.Sequence)
		if err != nil && attempt == 0 && errors.Is(err, store.ErrStaleRevision) {
			continue
		}
		if err == nil {
			err = sp.ws.SaveMemo(ctx, memo)
		}
		if err == nil {
			sp.memo = memo
		}
		return r, err
	}
}

// reference returns question-time evidence from the workspace's tree; ok is
// false when there is none (empty tree, no candidate, or a store failure,
// which is logged). It returns an error only when ctx ended.
func (s *Server) reference(ctx context.Context, sp *space, q retrieval.Query) (r retrieval.Result, ok bool, err error) {
	r, ok, err = s.Retriever.Retrieve(ctx, sp.ws, sp.cache.get, q)
	if err != nil {
		if ctx.Err() != nil {
			return retrieval.Result{}, false, err
		}
		sp.log.Warn("knowledge_tree.reference_failed", "error", jsstr.Slice(err.Error(), 0, 200))
		return retrieval.Result{}, false, nil
	}
	return r, ok, nil
}
