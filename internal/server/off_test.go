package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/asheswook/topictree/internal/tree"
)

// Every optional dependency off (no embedder, judge, auxiliary model or
// growth): exchanges and turns are stored and queued but not grown, and
// recall still answers from the tree by RRF, recording "judge: none".
func TestOptionalOff(t *testing.T) {
	ctx := t.Context()
	srv, st, _ := newServer(t)
	f := &fixture{srv: srv, h: srv.Handler()}
	if err := srv.Run(ctx); err != nil {
		t.Errorf("Run without a Grower = %v, want nil at once", err)
	}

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
		{Op: tree.OpCreateNode, ID: node, Kind: string(tree.NodeTopic), Title: "Kafka brokers"},
		{Op: tree.OpAttach, NodeID: node, UserMessageID: user1},
	}}); err != nil {
		t.Fatal(err)
	}
	sp, err := srv.space(workspace)
	if err != nil {
		t.Fatal(err)
	}
	sp.cache.invalidate() // as a grown exchange does
	var rec recallResponse
	decodeBody(t, f.do(ctx, "POST", ws+"/recall", `{"query":"Kafka brokers","conversation_id":"`+conversation+`"}`), &rec)
	if rec.Text == nil || !strings.Contains(*rec.Text, "Kafka brokers need three replicas") || rec.Timing.DecidedBy != "rrf" ||
		rec.Timing.ClefError == nil || *rec.Timing.ClefError != "judge: none" || rec.Timing.AuxMS != nil {
		t.Errorf("recall = %+v", rec)
	}
}
