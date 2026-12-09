package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// The inject and record calls: a prompt becomes a pending turn with recall,
// its reply completes the exchange, a repeated reply updates it until the
// worker claims it, and then is ignored.
func TestTurns(t *testing.T) {
	f := newFixtureJudge(t, failingJudge{})
	ctx := t.Context()
	inject := `{"agent":"claude","session_id":"s-1","turn_key":"p-1","prompt":"Kafka 클러스터 설정을 어떻게 시작할까요?","max_bytes":9000}`
	w := f.do(ctx, "POST", ws+"/turns", inject)
	var turn turnResponse
	decodeBody(t, w, &turn)
	if w.Code != http.StatusOK || turn.Text != nil || turn.ConversationID != tree.ConversationID("claude", "s-1") || turn.Completed {
		t.Fatalf("turns = %d %s", w.Code, w.Body)
	}
	reply := ws + "/turns/claude/s-1/p-1/reply"
	var done replyResponse
	w = f.do(ctx, "PUT", reply, `{"text":"브로커부터 시작하세요."}`)
	decodeBody(t, w, &done)
	if w.Code != http.StatusCreated || done.Outcome != store.ReplyCreated || done.UserMessageID != turn.UserMessageID || !done.Queued {
		t.Fatalf("reply = %d %s", w.Code, w.Body)
	}
	w = f.do(ctx, "PUT", reply, `{"text":"브로커부터 시작하세요. 세 대."}`)
	decodeBody(t, w, &done)
	if w.Code != http.StatusOK || done.Outcome != store.ReplyUpdated {
		t.Errorf("second reply = %d %s", w.Code, w.Body)
	}

	// The worker's script keys on user1; this exchange has another id, so
	// script it under that id too.
	f.worker(t).Grower = growth.New(scripted.Embedder{Vocab: []string{"kafka"}}.Embed, scriptFor(turn.UserMessageID))
	if wait := f.worker(t).Step(ctx); wait != 0 {
		t.Fatalf("Step = %v, want growth", wait)
	}
	w = f.do(ctx, "PUT", reply, `{"text":"late"}`)
	decodeBody(t, w, &done)
	if w.Code != http.StatusOK || done.Outcome != store.ReplyIgnored {
		t.Errorf("reply after growth = %d %s", w.Code, w.Body)
	}

	// The next prompt's recall has the exchange with the updated reply.
	w = f.do(ctx, "POST", ws+"/turns", `{"agent":"claude","session_id":"s-1","turn_key":"p-2","prompt":"Kafka 설정"}`)
	decodeBody(t, w, &turn)
	if turn.Text == nil || !strings.Contains(*turn.Text, "세 대.") || strings.Contains(*turn.Text, "late") || !strings.Contains(*turn.Text, turn.UserMessageID) {
		t.Fatalf("second turn = %d %s", w.Code, w.Body)
	}

	// The node view can include its source exchanges.
	var list struct{ Nodes []nodeSummary }
	decodeBody(t, f.do(ctx, "GET", ws+"/nodes", ""), &list)
	var node nodeResponse
	decodeBody(t, f.do(ctx, "GET", ws+"/nodes/"+list.Nodes[0].ID+"?sources=true", ""), &node)
	if len(node.Sources) != 1 || len(node.Sources[0].Messages) != 2 || !strings.Contains(node.Sources[0].Messages[1].Text, "세 대") {
		t.Errorf("node sources = %+v", node.Sources)
	}

	for _, c := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"unknown turn", "PUT", ws + "/turns/claude/s-1/nope/reply", `{"text":"x"}`, http.StatusNotFound},
		{"empty reply", "PUT", reply, `{"text":""}`, http.StatusBadRequest},
		{"empty prompt", "POST", ws + "/turns", `{"agent":"claude","session_id":"s","turn_key":"k","prompt":""}`, http.StatusBadRequest},
		{"bad agent", "POST", ws + "/turns", `{"agent":"Claude","session_id":"s","turn_key":"k","prompt":"x"}`, http.StatusBadRequest},
		{"negative budget", "POST", ws + "/turns", `{"agent":"claude","session_id":"s","turn_key":"k","prompt":"x","max_bytes":-1}`, http.StatusBadRequest},
	} {
		if w := f.do(ctx, c.method, c.path, c.body); w.Code != c.want {
			t.Errorf("%s: %s %s = %d %s, want %d", c.name, c.method, c.path, w.Code, w.Body, c.want)
		}
	}
}
