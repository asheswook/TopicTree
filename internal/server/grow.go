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
	// the workspace's one drain.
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
	sp := &space{id: id, ws: ws, cache: &snapshotCache{ws: ws}, log: s.log().With("workspace", id)}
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

// Run grows queued exchanges until ctx ends, then waits for every drain to
// return and returns nil. It looks for workspaces with open queue items
// every 30 s and whenever an exchange is stored or requeued, and drains each
// one (one at a time per workspace) until a claim finds nothing to run. When
// ctx ends, growth in progress is cancelled and its claim released. With a
// nil Grower, Run returns nil at once.
func (s *Server) Run(ctx context.Context) error {
	if s.Grower == nil {
		return nil
	}
	var wg sync.WaitGroup
	defer wg.Wait()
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
			if s.claimDrain(id) {
				wg.Go(func() { s.drain(ctx, id) })
			}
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

// claimDrain marks the workspace's drain running and reports whether the
// caller must start it; if one runs already, it is asked to claim again.
func (s *Server) claimDrain(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.drains[id]; running {
		s.drains[id] = true
		return false
	}
	s.drains[id] = false
	return true
}

// drainDone ends the workspace's drain unless it was asked to claim again.
func (s *Server) drainDone(id string) (again bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drains[id] {
		s.drains[id] = false
		return true
	}
	delete(s.drains, id)
	return false
}

func (s *Server) dropDrain(id string) {
	s.mu.Lock()
	delete(s.drains, id)
	s.mu.Unlock()
}

// drain grows the workspace's queue until a claim finds nothing to run (the
// queue is empty, or its head waits for a retry or another lease) or ctx
// ends, waiting between steps as step says.
func (s *Server) drain(ctx context.Context, id string) {
	defer func() {
		if ctx.Err() != nil {
			s.dropDrain(id)
		}
	}()
	sp, err := s.space(id)
	if err != nil {
		// Only a malformed id fails, and retrying it cannot help.
		s.log().Warn("knowledge_tree.supervise_failed", "workspace", id, "error", jsstr.Slice(err.Error(), 0, 200))
		s.dropDrain(id)
		return
	}
	if !sp.memoLoaded {
		memo, err := sp.ws.ReadMemo(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.log().Warn("knowledge_tree.memo_failed", "workspace", id, "error", jsstr.Slice(err.Error(), 0, 200))
				s.drainDone(id) // the next poll tries again
			}
			return
		}
		sp.memo, sp.memoLoaded = memo, true
	}
	for {
		wait, idle := s.step(ctx, sp)
		if ctx.Err() != nil {
			return
		}
		if idle && !s.drainDone(id) {
			return
		}
		if wait == 0 || idle {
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
		err = sp.ws.Finish(ctx, item.UserMessageID, item.ClaimID)
	}
	if err != nil {
		if ctx.Err() != nil {
			release(ctx, sp.ws, item)
			return 0
		}
		reason := jsstr.Slice(err.Error(), 0, 300)
		if v, ok := errors.AsType[*fncall.ValidationExhaustedError](err); ok {
			reason = "validation:" + v.Name
		}
		sp.log.Warn("knowledge_tree.grow_failed", "reason", reason)
		// upstream: .catch(() => undefined); a claim that is no longer held
		// will be reclaimed when its lease ends.
		_, _ = sp.ws.Fail(ctx, item.UserMessageID, item.ClaimID, reason)
		return failurePause
	}
	sp.log.Info("knowledge_tree.grown", "duration_ms", time.Since(started).Milliseconds(),
		"node", result.Node, "created", result.Created, "noise", result.Noise, "llm", result.LLM)
	return 0
}

// release gives back a claim whose growth was cut short by ctx, so the item
// is retried after Release's 60 s instead of after the 10 min lease. Not
// upstream: the daemon kept the lease.
func release(ctx context.Context, ws store.Workspace, item store.QueueItem) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	// Best effort: a claim that cannot be released expires with its lease.
	_ = ws.Release(ctx, item.UserMessageID, item.ClaimID)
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

// reference returns question-time evidence from the workspace's tree, or nil
// when there is none (empty tree, no candidate, or a store failure, which is
// logged). It returns an error only when ctx ended.
func (s *Server) reference(ctx context.Context, sp *space, q retrieval.Query) (*retrieval.Result, error) {
	rv := s.Retriever
	if rv == nil {
		rv = &retrieval.Retriever{}
	}
	r, err := rv.Retrieve(ctx, sp.ws, sp.cache.get, q)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		sp.log.Warn("knowledge_tree.reference_failed", "error", jsstr.Slice(err.Error(), 0, 200))
		return nil, nil
	}
	return r, nil
}
