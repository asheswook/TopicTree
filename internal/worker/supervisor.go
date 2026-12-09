package worker

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/store"
)

// Supervisor keeps one Worker per workspace and runs a workspace's worker
// while its queue has open items: Run looks for such workspaces every Poll
// and whenever Wake is called, starts a drain for each one that is not
// running, and the drain ends once a claim finds nothing to run. Workers are
// kept after their drain ends; Worker returns them for question time.
//
// Set Open, Queued and New, then call Run once. Worker and Wake may be
// called at any time from any goroutine, also when Run is not running (then
// nothing grows).
type Supervisor struct {
	// Open returns the store's handle of a workspace.
	Open func(id string) (store.Workspace, error)
	// Queued lists the workspaces with open queue items (the store's
	// QueuedWorkspaces).
	Queued func(ctx context.Context) ([]string, error)
	// New returns the worker for a workspace. The supervisor sets its
	// Workspace (from Open), Cache, Memo (from the workspace, before the
	// first drain) and SaveMemo (to the workspace) when they are unset.
	New func(workspace string) *Worker
	// Poll is how often Run looks for queued workspaces; 0 means IdlePoll.
	Poll time.Duration
	// Log receives drain failures; nil discards.
	Log *slog.Logger

	// mu guards workers, drains and woken.
	mu      sync.Mutex
	workers map[string]*Worker
	// drains holds the running drains; a true value asks the drain to claim
	// again before it ends (Wake arrived while it was finishing).
	drains map[string]bool
	woken  map[string]bool
	notify chan struct{}
}

// Worker returns the workspace's worker, creating it on first use. It fails
// only when Open does.
func (s *Supervisor) Worker(workspace string) (*Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.workers[workspace]; w != nil {
		return w, nil
	}
	w := s.New(workspace)
	if w.Workspace == nil {
		ws, err := s.Open(workspace)
		if err != nil {
			return nil, err
		}
		w.Workspace = ws
	}
	if w.Cache == nil {
		w.Cache = &SnapshotCache{Workspace: w.Workspace}
	}
	if s.workers == nil {
		s.workers = map[string]*Worker{}
	}
	s.workers[workspace] = w
	return w, nil
}

// Wake asks Run to drain the workspace's queue now instead of at the next
// poll. It never blocks.
func (s *Supervisor) Wake(workspace string) {
	s.mu.Lock()
	if s.woken == nil {
		s.woken = map[string]bool{}
	}
	s.woken[workspace] = true
	notify := s.wakeChan()
	s.mu.Unlock()
	select {
	case notify <- struct{}{}:
	default: // a notification is already pending
	}
}

// wakeChan returns the notification channel. REQUIRES: s.mu held.
func (s *Supervisor) wakeChan() chan struct{} {
	if s.notify == nil {
		s.notify = make(chan struct{}, 1)
	}
	return s.notify
}

func (s *Supervisor) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Run supervises until ctx ends, then waits for every drain to return and
// returns nil. A drain stops when ctx ends: its worker's growth is cancelled
// and the claim released.
func (s *Supervisor) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	s.mu.Lock()
	notify := s.wakeChan()
	s.mu.Unlock()
	poll := time.NewTicker(orDefault(s.Poll, IdlePoll))
	defer poll.Stop()
	scan := true
	for {
		var workspaces []string
		if scan {
			found, err := s.Queued(ctx)
			if err != nil && ctx.Err() == nil {
				s.log().Warn("knowledge_tree.supervise_failed", "error", jsstr.Slice(err.Error(), 0, 200))
			}
			workspaces = found
		}
		s.mu.Lock()
		workspaces = append(workspaces, sortedKeys(s.woken)...)
		clear(s.woken)
		s.mu.Unlock()
		for _, ws := range workspaces {
			if s.claimDrain(ws) {
				wg.Go(func() { s.drain(ctx, ws) })
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-poll.C:
			scan = true
		case <-notify:
			scan = false
		}
	}
}

func sortedKeys(m map[string]bool) []string { return slices.Sorted(maps.Keys(m)) }

// claimDrain marks the workspace's drain running and reports whether the
// caller must start it; if one runs already, it is asked to claim again.
func (s *Supervisor) claimDrain(workspace string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drains == nil {
		s.drains = map[string]bool{}
	}
	if _, running := s.drains[workspace]; running {
		s.drains[workspace] = true
		return false
	}
	s.drains[workspace] = false
	return true
}

// drainDone ends the workspace's drain unless it was asked to claim again.
func (s *Supervisor) drainDone(workspace string) (again bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drains[workspace] {
		s.drains[workspace] = false
		return true
	}
	delete(s.drains, workspace)
	return false
}

// drain runs the workspace's worker until a claim finds nothing to run (the
// queue is empty, or its head waits for a retry or another lease) or ctx
// ends. It waits between steps as Run does.
func (s *Supervisor) drain(ctx context.Context, workspace string) {
	defer func() {
		if ctx.Err() != nil {
			s.mu.Lock()
			delete(s.drains, workspace)
			s.mu.Unlock()
		}
	}()
	w, err := s.Worker(workspace)
	if err != nil {
		// Only a malformed id fails, and retrying it cannot help.
		s.log().Warn("knowledge_tree.supervise_failed", "workspace", workspace, "error", jsstr.Slice(err.Error(), 0, 200))
		s.mu.Lock()
		delete(s.drains, workspace)
		s.mu.Unlock()
		return
	}
	if w.SaveMemo == nil {
		w.SaveMemo = w.Workspace.SaveMemo
	}
	if w.Memo == nil {
		memo, err := w.Workspace.ReadMemo(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.log().Warn("knowledge_tree.memo_failed", "workspace", workspace, "error", jsstr.Slice(err.Error(), 0, 200))
				s.drainDone(workspace) // the next poll tries again
			}
			return
		}
		w.Memo = memo
	}
	for {
		wait, idle := w.step(ctx)
		if ctx.Err() != nil {
			return
		}
		if idle && !s.drainDone(workspace) {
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
