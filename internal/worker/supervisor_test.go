package worker

import (
	"context"
	"maps"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/tree"
)

// The supervisor drains each queued workspace once at start, again on Wake,
// persists the memo through the store, and Run returns after cancel with no
// drain left running.
func TestSupervisor(t *testing.T) {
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
			x, err := handle(t, st, ws).PutExchange(ctx, tree.NewExchange{ConversationID: conversation, User: tree.ExchangeText{Text: text}, Assistant: []tree.ExchangeText{{Text: "answer"}}, RetentionAllowed: true})
			if err != nil {
				t.Fatal(err)
			}
			return x.UserMessageID
		}
		put(workspace, "How do I configure the Kafka cluster brokers?")
		put(other, "How should the quarterly report be structured?")
		script := map[string][]string{"tree_attach:*": {create("Topic")}}
		maps.Copy(script, defaults)
		model := &scripted.Model{Script: script}
		sup := &Supervisor{Open: bridge(st), Queued: st.QueuedWorkspaces, New: func(string) *Worker {
			return &Worker{Grower: growth.New(scripted.Embedder{}.Embed, model), Retriever: &retrieval.Retriever{Judge: failingJudge{}}}
		}}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- sup.Run(runCtx) }()
		settle()

		for _, ws := range []string{workspace, other} {
			q, err := handle(t, st, ws).QueueStatus(ctx)
			if err != nil || q.Done != 1 || q.Pending+q.Claimed != 0 {
				t.Errorf("queue of %s after start = %+v, %v; want 1 done", ws, q, err)
			}
		}
		// Idle drains have ended: nothing runs until a wake or the next poll.
		sup.mu.Lock()
		running := len(sup.drains)
		sup.mu.Unlock()
		if running != 0 {
			t.Errorf("%d drains running on empty queues, want 0", running)
		}

		u := put(workspace, "Which Kafka topic retention should we use?")
		sup.Wake(workspace)
		settle()
		if q, _ := handle(t, st, workspace).QueueStatus(ctx); q.Done != 2 {
			t.Errorf("queue after Wake = %+v, want 2 done", q)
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
		time.Sleep(IdlePoll)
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
func TestSupervisorCancelReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "topictree.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := handle(t, st, workspace).PutExchange(ctx, tree.NewExchange{ConversationID: conversation, User: tree.ExchangeText{Text: "How do I configure the Kafka cluster brokers?"}, RetentionAllowed: true}); err != nil {
			t.Fatal(err)
		}
		holding := make(chan struct{}, 1)
		model := &scripted.Model{Hold: func(ctx context.Context) error {
			holding <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}
		sup := &Supervisor{Open: bridge(st), Queued: st.QueuedWorkspaces, New: func(string) *Worker {
			return &Worker{Grower: growth.New(scripted.Embedder{}.Embed, model), Retriever: &retrieval.Retriever{Judge: failingJudge{}}}
		}}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- sup.Run(runCtx) }()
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
