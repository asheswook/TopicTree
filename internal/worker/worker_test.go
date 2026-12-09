package worker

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
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

const (
	workspace    = "00000000-0000-4000-8000-000000000009"
	conversation = "00000000-0000-4000-8000-000000000001"
)

func id(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// handle returns the store's handle of workspace id.
func handle(t *testing.T, st *sqlite.Store, id string) *sqlite.Workspace {
	t.Helper()
	w, err := st.Workspace(id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// bridge is the func main passes for opening workspaces of st.
func bridge(st *sqlite.Store) func(string) (store.Workspace, error) {
	return func(id string) (store.Workspace, error) {
		w, err := st.Workspace(id)
		if err != nil {
			return nil, err
		}
		return w, nil
	}
}

// openStore opens workspace in a new store with one queued exchange per text.
func openStore(t *testing.T, texts ...string) *sqlite.Workspace {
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

func newWorker(s store.Workspace, model fncall.Model) *Worker {
	embed := scripted.Embedder{Vocab: []string{"kafka", "보고서"}}.Embed
	return &Worker{Workspace: s, Grower: growth.New(embed, model), Retriever: &retrieval.Retriever{Embed: embed, Judge: failingJudge{}}}
}

func TestStepGrowsAndFinishes(t *testing.T) {
	s := openStore(t, "Kafka 클러스터 설정을 어떻게 시작할까요?", "안녕")
	script := map[string][]string{"tree_attach:" + id(1000): {create("Kafka 클러스터")}}
	maps.Copy(script, defaults)
	w := newWorker(s, &scripted.Model{Script: script})
	saved := 0
	w.SaveMemo = func(context.Context, map[string]int) error { saved++; return nil }
	ctx := t.Context()
	if wait := w.Step(ctx); wait != 0 {
		t.Fatalf("Step after growth waits %v, want 0", wait)
	}
	if wait := w.Step(ctx); wait != 0 {
		t.Fatalf("Step after noise waits %v, want 0", wait)
	}
	if wait := w.Step(ctx); wait != IdlePoll {
		t.Fatalf("Step on an empty queue waits %v, want %v", wait, IdlePoll)
	}
	if saved != 2 {
		t.Errorf("memo saved %d times, want 2", saved)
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
	r, err := w.Reference(ctx, "Kafka 설정", id(7777), 0)
	if err != nil || r == nil {
		t.Fatalf("Reference = %v, %v", r, err)
	}
	if r.Timing.DecidedBy != "rrf" || !strings.Contains(r.Text, "Kafka 클러스터") {
		t.Errorf("Reference = %+v", r)
	}
}

// failingJudge makes Reference fall through to RRF.
type failingJudge struct{}

func (failingJudge) Judge(context.Context, tree.ClefRequest) (tree.ClefRaw, error) {
	return tree.ClefRaw{}, errors.New("down")
}

// staleOnce fails the first apply with a stale revision, as if another
// writer had changed a node.
type staleOnce struct {
	*sqlite.Workspace
	failed atomic.Bool
}

func (s *staleOnce) ApplyOps(ctx context.Context, req tree.ApplyRequest) (tree.ApplyResult, error) {
	if s.failed.CompareAndSwap(false, true) {
		return tree.ApplyResult{}, store.ErrStaleRevision
	}
	return s.Workspace.ApplyOps(ctx, req)
}

func TestStepRetriesStaleRevisionOnce(t *testing.T) {
	s := openStore(t, "보고서 초안 작성을 도와주세요")
	// One answer per attempt.
	script := map[string][]string{"tree_attach:" + id(1000): {create("보고서"), create("보고서")}}
	maps.Copy(script, defaults)
	model := &scripted.Model{Script: script}
	w := newWorker(&staleOnce{Workspace: s}, model)
	if wait := w.Step(t.Context()); wait != 0 {
		t.Fatalf("Step waits %v, want 0", wait)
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
	s := openStore(t, "보고서 초안 작성을 도와주세요")
	model := &scripted.Model{Hold: func(context.Context) error { return errors.New("provider down") }}
	w := newWorker(s, model)
	w.FailurePause = 3 * time.Second
	if wait := w.Step(t.Context()); wait != 3*time.Second {
		t.Fatalf("Step after failure waits %v, want 3s", wait)
	}
	st, _ := s.QueueStatus(t.Context())
	if st.Pending != 1 {
		t.Errorf("queue = %+v, want the item pending for retry", st)
	}
}

func TestStepBusy(t *testing.T) {
	s := openStore(t, "보고서")
	w := newWorker(s, &scripted.Model{})
	w.Busy = func() bool { return true }
	if wait := w.Step(t.Context()); wait != Tick {
		t.Fatalf("busy Step waits %v, want %v", wait, Tick)
	}
	st, _ := s.QueueStatus(t.Context())
	if st.Pending != 1 {
		t.Errorf("busy Step claimed work: %+v", st)
	}
}

// Run polls an empty queue every IdlePoll and returns nil when cancelled.
func TestRunIdlePolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		claims := &countingClaims{}
		w := &Worker{Workspace: claims, Cache: &SnapshotCache{Workspace: claims}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error)
		go func() { done <- w.Run(ctx) }()
		time.Sleep(95 * time.Second)
		synctest.Wait()
		if n := claims.n.Load(); n != 4 { // at 0, 30, 60 and 90 s
			t.Errorf("%d claims in 95 s, want 4", n)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})
}

// countingClaims is an empty store that counts ClaimNext calls.
type countingClaims struct {
	store.Workspace // nil: calling anything else panics
	n               atomic.Int32
}

func (c *countingClaims) ClaimNext(context.Context) (store.QueueItem, bool, error) {
	c.n.Add(1)
	return store.QueueItem{}, false, nil
}

func (c *countingClaims) TreeVersion(context.Context) (string, error) { return "0:0", nil }

func (c *countingClaims) ReadSnapshot(context.Context) (tree.Snapshot, error) {
	return tree.EmptyState(), nil
}

// versionStore counts snapshot reads and serves a settable version.
type versionStore struct {
	store.Workspace // nil: calling anything else panics
	mu              sync.Mutex
	version         string
	reads           int
	versions        int
	block           chan struct{}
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
		c := &SnapshotCache{Workspace: store}
		ctx := context.Background()
		get := func() string {
			s, err := c.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return s.Processed[0]
		}
		if get() != "1:1" || store.reads != 1 {
			t.Fatalf("first Get read %d snapshots", store.reads)
		}
		time.Sleep(10 * time.Second)
		get()
		if store.versions != 1 {
			t.Errorf("fresh Get revalidated (%d version reads)", store.versions)
		}
		time.Sleep(6 * time.Second)
		get()
		if store.versions != 2 || store.reads != 1 {
			t.Errorf("stale unchanged Get: %d version reads, %d snapshot reads; want 2, 1", store.versions, store.reads)
		}
		store.mu.Lock()
		store.version = "2:1"
		store.mu.Unlock()
		c.Invalidate()
		if got := get(); got != "2:1" || store.reads != 2 {
			t.Errorf("after Invalidate and a new version: %q, %d reads", got, store.reads)
		}

		// Concurrent revalidations share one call.
		store.mu.Lock()
		store.block, store.version = make(chan struct{}), "3:1"
		store.mu.Unlock()
		c.Invalidate()
		var wg sync.WaitGroup
		results := make([]string, 5)
		for i := range results {
			wg.Go(func() { results[i] = get() })
		}
		synctest.Wait()
		close(store.block)
		wg.Wait()
		if store.versions != 4 || store.reads != 3 {
			t.Errorf("5 concurrent Gets: %d version reads, %d snapshot reads; want 4, 3", store.versions, store.reads)
		}
		for _, r := range results {
			if r != "3:1" {
				t.Errorf("concurrent Get = %q", r)
			}
		}
	})
}
