package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/workersai"
)

func id(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// handle returns the store's handle of workspace id.
//
//nolint:ireturn // the store's handle is the shared interface (store.Workspace)
func handle(t *testing.T, st *sqlite.Store, id string) store.Workspace {
	t.Helper()
	w, err := st.Workspace(id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// queuedStore opens workspace in a new store with one queued exchange per
// text.
//
//nolint:ireturn // the store's handle is the shared interface (store.Workspace)
func queuedStore(t *testing.T, texts ...string) store.Workspace {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "tree.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := handle(t, db, workspace)
	for i, text := range texts {
		u, a := id(1000+i), id(2000+i)
		if err := s.PutMessage(ctx, store.Message{ID: u, ConversationID: conversation, Role: tree.RoleUser, Sequence: 10 + 2*i, Content: text, RetentionAllowed: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutMessage(ctx, store.Message{ID: a, ConversationID: conversation, Role: tree.RoleAssistant, Sequence: 11 + 2*i, Content: "답변 " + text, RetentionAllowed: true, ResponseTo: new(u)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Enqueue(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func create(title string) string {
	return `{"action":"create","owner_id":null,"parent_id":null,"title":"` + title + `","kind":"topic","aliases":[],"entities":[],"mentions":[],"rationale":""}`
}

var defaults = map[string][]string{
	"tree_summary_patch:*": {`{"remove_fact_indexes":[],"facts":[],"add_aliases":[],"rationale":""}`},
	"tree_same_topic:*":    {`{"same_topic":false,"rationale":""}`},
	"tree_link_confirm:*":  {`{"decisions":[]}`},
}

// growing returns a server that grows with model and recalls by RRF, and
// the state it keeps for ws.
func growing(t *testing.T, ws store.Workspace, model fncall.Model) (*Server, *space) {
	t.Helper()
	srv, err := New(func(string) (store.Workspace, error) { return ws, nil }, func(context.Context) ([]string, error) { return nil, nil }, token)
	if err != nil {
		t.Fatal(err)
	}
	embed := scripted.Embedder{Vocab: []string{"kafka", "보고서"}}.Embed
	srv.Grower = mustGrower(t, embed, model)
	srv.Retriever = retrieval.Retriever{Embed: embed, Judge: failingJudge{}}
	sp, err := srv.space(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return srv, sp
}

// savedMemos counts SaveMemo calls.
type savedMemos struct {
	store.Workspace
	n atomic.Int32
}

func (s *savedMemos) SaveMemo(ctx context.Context, memo map[string]int) error {
	s.n.Add(1)
	return s.Workspace.SaveMemo(ctx, memo)
}

func TestStepGrowsAndFinishes(t *testing.T) {
	s := &savedMemos{Workspace: queuedStore(t, "Kafka 클러스터 설정을 어떻게 시작할까요?", "안녕")}
	script := map[string][]string{"tree_attach:" + id(1000): {create("Kafka 클러스터")}}
	maps.Copy(script, defaults)
	srv, sp := growing(t, s, &scripted.Model{Script: script})
	ctx := t.Context()
	if wait, _ := srv.step(ctx, sp); wait != 0 {
		t.Fatalf("step after growth waits %v, want 0", wait)
	}
	if wait, _ := srv.step(ctx, sp); wait != 0 {
		t.Fatalf("step after noise waits %v, want 0", wait)
	}
	if wait, idle := srv.step(ctx, sp); wait != idlePoll || !idle {
		t.Fatalf("step on an empty queue = %v, %v; want %v, idle", wait, idle, idlePoll)
	}
	if n := s.n.Load(); n != 2 {
		t.Errorf("memo saved %d times, want 2", n)
	}
	st, err := s.QueueStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Done != 2 || st.Pending+st.Claimed+st.Parked != 0 {
		t.Errorf("queue = %+v, want 2 done", st)
	}
	snap, err := s.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Nodes) != 1 || snap.Nodes[0].Title != "Kafka 클러스터" || len(snap.Processed) != 2 || len(snap.Noise) != 1 {
		t.Errorf("tree = %+v", snap)
	}
	r, ok, err := srv.reference(ctx, sp, retrieval.Query{Text: "Kafka 설정", MessageID: id(7777)})
	if err != nil || !ok {
		t.Fatalf("reference = %v, %v, %v", r, ok, err)
	}
	if r.Timing.DecidedBy != "rrf" || !strings.Contains(r.Text, "Kafka 클러스터") {
		t.Errorf("reference = %+v", r)
	}
}

// staleOnce fails the first apply with a stale revision, as if another
// writer had changed a node.
type staleOnce struct {
	store.Workspace
	failed atomic.Bool
}

func (s *staleOnce) ApplyOps(ctx context.Context, req tree.ApplyRequest) (tree.ApplyResult, error) {
	if s.failed.CompareAndSwap(false, true) {
		return tree.ApplyResult{}, store.ErrStaleRevision
	}
	return s.Workspace.ApplyOps(ctx, req)
}

func TestStepRetriesStaleRevisionOnce(t *testing.T) {
	s := queuedStore(t, "보고서 초안 작성을 도와주세요")
	// One answer per attempt.
	script := map[string][]string{"tree_attach:" + id(1000): {create("보고서"), create("보고서")}}
	maps.Copy(script, defaults)
	model := &scripted.Model{Script: script}
	srv, sp := growing(t, &staleOnce{Workspace: s}, model)
	if wait, _ := srv.step(t.Context(), sp); wait != 0 {
		t.Fatalf("step waits %v, want 0", wait)
	}
	st, _ := s.QueueStatus(t.Context())
	if st.Done != 1 {
		t.Errorf("queue = %+v, want done", st)
	}
	if n := len(model.Requests()); n != 3 {
		// attach (rejected by the store) + attach again + summary patch
		t.Errorf("%d model requests, want 3", n)
	}
}

func TestStepFailurePausesAndRecords(t *testing.T) {
	s := queuedStore(t, "보고서 초안 작성을 도와주세요")
	srv, sp := growing(t, s, &scripted.Model{Hold: func(context.Context) error { return errors.New("provider down") }})
	if wait, _ := srv.step(t.Context(), sp); wait != failurePause {
		t.Fatalf("step after failure waits %v, want %v", wait, failurePause)
	}
	st, _ := s.QueueStatus(t.Context())
	if st.Pending != 1 {
		t.Errorf("queue = %+v, want the item pending for retry", st)
	}
	if sp.memo != nil {
		t.Errorf("memo after a failed growth = %v, want it unchanged", sp.memo)
	}
}

// While a recall is in flight, growth does not claim.
func TestStepBusy(t *testing.T) {
	s := queuedStore(t, "보고서")
	srv, sp := growing(t, s, &scripted.Model{})
	srv.recalls.Add(1)
	if wait, _ := srv.step(t.Context(), sp); wait != tick {
		t.Fatalf("busy step waits %v, want %v", wait, tick)
	}
	st, _ := s.QueueStatus(t.Context())
	if st.Pending != 1 {
		t.Errorf("busy step claimed work: %+v", st)
	}
}

// Run looks for queued workspaces every idlePoll and returns nil when
// cancelled.
func TestRunIdlePolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		srv, err := New(func(string) (store.Workspace, error) { return nil, errors.New("unused") },
			func(context.Context) ([]string, error) { scans.Add(1); return nil, nil }, token)
		if err != nil {
			t.Fatal(err)
		}
		srv.Grower = mustGrower(t, scripted.Embedder{}.Embed, &scripted.Model{})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error)
		go func() { done <- srv.Run(ctx) }()
		time.Sleep(95 * time.Second)
		synctest.Wait()
		if n := scans.Load(); n != 4 { // at 0, 30, 60 and 90 s
			t.Errorf("%d scans in 95 s, want 4", n)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})
}

// versionStore counts snapshot reads and serves a settable version.
type versionStore struct {
	mu       sync.Mutex
	version  string
	reads    int
	versions int
	block    chan struct{}
}

func (v *versionStore) TreeVersion(ctx context.Context) (string, error) {
	v.mu.Lock()
	v.versions++
	block := v.block
	version := v.version
	v.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return version, nil
}

func (v *versionStore) ReadSnapshot(context.Context) (tree.Snapshot, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.reads++
	s := tree.EmptyState()
	s.Processed = []string{v.version}
	return s, nil
}

func TestSnapshotCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &versionStore{version: "1:1"}
		c := &snapshotCache{version: store.TreeVersion, snapshot: store.ReadSnapshot}
		ctx := context.Background()
		get := func() string {
			s, err := c.get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return s.Processed[0]
		}
		if get() != "1:1" || store.reads != 1 {
			t.Fatalf("first get read %d snapshots", store.reads)
		}
		time.Sleep(10 * time.Second)
		get()
		if store.versions != 1 {
			t.Errorf("fresh get revalidated (%d version reads)", store.versions)
		}
		time.Sleep(6 * time.Second)
		get()
		if store.versions != 2 || store.reads != 1 {
			t.Errorf("stale unchanged get: %d version reads, %d snapshot reads; want 2, 1", store.versions, store.reads)
		}
		store.mu.Lock()
		store.version = "2:1"
		store.mu.Unlock()
		c.invalidate()
		if got := get(); got != "2:1" || store.reads != 2 {
			t.Errorf("after invalidate and a new version: %q, %d reads", got, store.reads)
		}

		// Concurrent revalidations share one call.
		store.mu.Lock()
		store.block, store.version = make(chan struct{}), "3:1"
		store.mu.Unlock()
		c.invalidate()
		var wg sync.WaitGroup
		results := make([]string, 5)
		for i := range results {
			wg.Go(func() { results[i] = get() })
		}
		synctest.Wait()
		close(store.block)
		wg.Wait()
		if store.versions != 4 || store.reads != 3 {
			t.Errorf("5 concurrent gets: %d version reads, %d snapshot reads; want 4, 3", store.versions, store.reads)
		}
		for _, r := range results {
			if r != "3:1" {
				t.Errorf("concurrent get = %q", r)
			}
		}
	})
}

// Run drains each queued workspace once at start, again on a wake, persists
// the memo through the store, and returns after cancel with no drain left
// running.
func TestRun(t *testing.T) {
	// settle lets fake time pass, so that writers waiting for SQLite's write
	// lock (its busy handler sleeps) get through, then waits for quiet.
	settle := func() {
		time.Sleep(time.Second)
		synctest.Wait()
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "topictree.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		other := id(8)
		put := func(ws, text string) string {
			x, err := handle(t, st, ws).PutExchange(ctx, store.NewExchange{ConversationID: conversation, User: store.ExchangeText{Text: text}, Assistant: []store.ExchangeText{{Text: "answer"}}, RetentionAllowed: true})
			if err != nil {
				t.Fatal(err)
			}
			return x.UserMessageID
		}
		put(workspace, "How do I configure the Kafka cluster brokers?")
		put(other, "How should the quarterly report be structured?")
		script := map[string][]string{"tree_attach:*": {create("Topic")}}
		maps.Copy(script, defaults)
		srv, err := New(st.Workspace, st.QueuedWorkspaces, token)
		if err != nil {
			t.Fatal(err)
		}
		srv.Grower = mustGrower(t, scripted.Embedder{}.Embed, &scripted.Model{Script: script})
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- srv.Run(runCtx) }()
		settle()

		for _, ws := range []string{workspace, other} {
			q, err := handle(t, st, ws).QueueStatus(ctx)
			if err != nil || q.Done != 1 || q.Pending+q.Claimed != 0 {
				t.Errorf("queue of %s after start = %+v, %v; want 1 done", ws, q, err)
			}
		}
		// Idle drains wait: a new exchange is not grown until a wake or the
		// next poll.
		u := put(workspace, "Which Kafka topic retention should we use?")
		settle()
		if q, _ := handle(t, st, workspace).QueueStatus(ctx); q.Pending != 1 {
			t.Errorf("queue before a wake = %+v, want 1 pending", q)
		}
		srv.wake(workspace)
		settle()
		if q, _ := handle(t, st, workspace).QueueStatus(ctx); q.Done != 2 {
			t.Errorf("queue after a wake = %+v, want 2 done", q)
		}
		snap, err := handle(t, st, workspace).ReadSnapshot(ctx)
		if err != nil || len(snap.Processed) != 2 || snap.Processed[1] != u {
			t.Errorf("processed = %v, %v", snap.Processed, err)
		}
		if _, err := handle(t, st, workspace).ReadMemo(ctx); err != nil {
			t.Errorf("ReadMemo: %v", err)
		}

		// Without a wake, the poll picks new work up.
		put(other, "Should the report include charts for revenue?")
		time.Sleep(idlePoll)
		synctest.Wait()
		if q, _ := handle(t, st, other).QueueStatus(ctx); q.Done != 2 {
			t.Errorf("queue after a poll = %+v, want 2 done", q)
		}

		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})
}

// Cancelling Run while growth is in progress returns promptly and releases
// the claim, so the item is retried soon.
func TestRunCancelReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "topictree.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := handle(t, st, workspace).PutExchange(ctx, store.NewExchange{ConversationID: conversation, User: store.ExchangeText{Text: "How do I configure the Kafka cluster brokers?"}, RetentionAllowed: true}); err != nil {
			t.Fatal(err)
		}
		holding := make(chan struct{}, 1)
		model := &scripted.Model{Hold: func(ctx context.Context) error {
			holding <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}
		srv, err := New(st.Workspace, st.QueuedWorkspaces, token)
		if err != nil {
			t.Fatal(err)
		}
		srv.Grower = mustGrower(t, scripted.Embedder{}.Embed, model)
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- srv.Run(runCtx) }()
		<-holding
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
		q, err := handle(t, st, workspace).QueueStatus(ctx)
		if err != nil || q.Pending != 1 {
			t.Errorf("queue after cancel = %+v, %v; want the claim released", q, err)
		}
	})
}

// New refuses a server without its required arguments.
func TestNew(t *testing.T) {
	open := func(string) (store.Workspace, error) { return nil, errors.New("x") }
	queued := func(context.Context) ([]string, error) { return nil, nil }
	for name, err := range map[string]error{
		"no token":  second(New(open, queued, "")),
		"no open":   second(New(nil, queued, token)),
		"no queued": second(New(open, nil, token)),
	} {
		if err == nil {
			t.Errorf("New with %s: no error", name)
		}
	}
}

func second[T any](_ T, err error) error { return err }

// Workers AI error 3036 (daily allocation used up) pauses all growth until
// 00:00 UTC: the claim is released without counting an attempt, steps wait,
// and status reports the pause.
func TestGrowthPausesOnDailyLimit(t *testing.T) {
	ws := queuedStore(t, "Kafka 클러스터 설정을 어떻게 시작할까요?")
	script := map[string][]string{"tree_attach:" + id(1000): {create("Kafka 클러스터")}}
	maps.Copy(script, defaults)
	srv, sp := growing(t, ws, &scripted.Model{Script: script})
	now := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	srv.clock = func() time.Time { return now }
	limited := func(context.Context, []string) ([][]float64, error) {
		return nil, fmt.Errorf("embed: %w", &workersai.Error{Model: "@cf/baai/bge-m3", Status: 429, Codes: []int{3036}})
	}
	srv.Grower = mustGrower(t, limited, &scripted.Model{Script: script})
	ctx := t.Context()
	srv.step(ctx, sp)
	until, reason := srv.paused()
	if reason != "workers_ai_daily_limit" || !until.Equal(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("paused = %v %q", until, reason)
	}
	q, err := ws.QueueStatus(ctx)
	if err != nil || q.Parked != 0 || q.Claimed != 0 || q.Pending != 1 {
		t.Errorf("queue = %+v, %v; want the item pending again", q, err)
	}
	if wait, idle := srv.step(ctx, sp); idle || wait <= 0 {
		t.Errorf("step while paused = %v, %v", wait, idle)
	}
	f := &fixture{srv: srv, h: srv.Handler()}
	var stat statusResponse
	decodeBody(t, f.do(ctx, "GET", "/v1/workspaces/"+workspace+"/status", ""), &stat)
	if stat.Paused == nil || stat.Paused.Reason != "workers_ai_daily_limit" {
		t.Errorf("status = %+v", stat)
	}
	// After the reset, growth resumes.
	now = now.Add(5 * time.Hour)
	if until, _ := srv.paused(); !until.IsZero() {
		t.Errorf("paused after the reset until %v", until)
	}
}
