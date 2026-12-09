package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/worker"
)

// Every optional dependency off (no embedder, judge, auxiliary model or
// growth): exchanges and turns are stored and queued but not grown, and
// recall still answers from the tree by RRF, recording "judge: none".
func TestOptionalOff(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "topictree.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	open := func(id string) (store.Workspace, error) {
		w, err := st.Workspace(id)
		if err != nil {
			return nil, err
		}
		return w, nil
	}
	srv := &Server{Open: open, Token: token}
	srv.Workers = &worker.Supervisor{Open: open, Queued: st.QueuedWorkspaces, New: func(string) *worker.Worker {
		return &worker.Worker{Retriever: &retrieval.Retriever{}, Busy: srv.Busy}
	}}
	f := &fixture{srv: srv, h: srv.Handler(), workers: srv.Workers}

	if w := f.do(ctx, "POST", ws+"/recall", `{"query":"Kafka","conversation_id":"`+conversation+`"}`); strings.TrimSpace(w.Body.String()) != `{"text":null}` {
		t.Errorf("recall on an empty tree = %d %s", w.Code, w.Body)
	}
	w := f.do(ctx, "POST", ws+"/exchanges", exchangeBody(user1, "Kafka brokers need three replicas"))
	if w.Code != http.StatusCreated {
		t.Fatalf("exchange = %d %s", w.Code, w.Body)
	}
	inject := `{"agent":"claude","session_id":"s-1","turn_key":"p-1","prompt":"Kafka topics?"}`
	if w := f.do(ctx, "POST", ws+"/turns", inject); w.Code != http.StatusOK {
		t.Fatalf("turns = %d %s", w.Code, w.Body)
	}
	if w := f.do(ctx, "PUT", ws+"/turns/claude/s-1/p-1/reply", `{"text":"retention"}`); w.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", w.Code, w.Body)
	}
	var stat statusResponse
	decodeBody(t, f.do(ctx, "GET", ws+"/status", ""), &stat)
	if stat.Growth || stat.Queue.Pending != 2 || stat.Nodes != 0 {
		t.Errorf("status = %+v, want growth off, 2 pending, no nodes", stat)
	}

	// Seed a node by hand, as growth would; recall then finds it.
	h, err := st.Workspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	node := tree.NewUUID()
	if _, err := h.ApplyOps(ctx, tree.ApplyRequest{UserMessageID: user1, Ops: []tree.Op{
		{Op: "create_node", ID: node, Kind: string(tree.NodeTopic), Title: "Kafka brokers"},
		{Op: "attach", NodeID: node, UserMessageID: user1},
	}}); err != nil {
		t.Fatal(err)
	}
	f.worker(t).Cache.Invalidate() // as a grown exchange does
	var rec recallResponse
	decodeBody(t, f.do(ctx, "POST", ws+"/recall", `{"query":"Kafka brokers","conversation_id":"`+conversation+`"}`), &rec)
	if rec.Text == nil || !strings.Contains(*rec.Text, "Kafka brokers need three replicas") || rec.Timing.DecidedBy != "rrf" ||
		rec.Timing.ClefError == nil || *rec.Timing.ClefError != "judge: none" || rec.Timing.AuxMS != nil {
		t.Errorf("recall = %+v", rec)
	}
}
