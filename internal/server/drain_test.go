package server

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// flakyMemo fails the first ReadMemo after holding it until released.
type flakyMemo struct {
	*sqlite.Workspace
	entered, release chan struct{}
	failed           bool
}

func (f *flakyMemo) ReadMemo(ctx context.Context) (map[string]int, error) {
	if !f.failed {
		f.failed = true
		f.entered <- struct{}{}
		<-f.release
		return nil, errors.New("memo read failed")
	}
	return f.Workspace.ReadMemo(ctx)
}

// A memo read that fails while a wake is pending must not stop the
// workspace from growing later.
func TestDrainRecoversFromMemoError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "topictree.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		ws := &flakyMemo{Workspace: handle(t, st, workspace), entered: make(chan struct{}), release: make(chan struct{})}
		if _, err := ws.PutExchange(ctx, tree.NewExchange{ConversationID: conversation, User: tree.ExchangeText{Text: "How do I configure the Kafka cluster brokers?"}, Assistant: []tree.ExchangeText{{Text: "answer"}}, RetentionAllowed: true}); err != nil {
			t.Fatal(err)
		}
		srv, err := New(func(string) (store.Workspace, error) { return ws, nil }, st.QueuedWorkspaces, token)
		if err != nil {
			t.Fatal(err)
		}
		script := map[string][]string{"tree_attach:*": {create("Topic")}}
		maps.Copy(script, defaults)
		srv.Grower = growth.New(scripted.Embedder{}.Embed, &scripted.Model{Script: script})
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- srv.Run(runCtx) }()

		<-ws.entered // the first drain is reading the memo
		srv.wake(workspace)
		synctest.Wait()
		close(ws.release) // the read fails with the wake pending

		// The next poll (or wake) must grow the exchange.
		time.Sleep(idlePoll + time.Second)
		synctest.Wait()
		if q, err := ws.QueueStatus(ctx); err != nil || q.Done != 1 {
			t.Errorf("queue after a failed memo read and a poll = %+v, %v; want 1 done", q, err)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
}
