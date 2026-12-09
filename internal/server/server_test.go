package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

const (
	token        = "secret"
	workspace    = "00000000-0000-4000-8000-000000000009"
	conversation = "00000000-0000-4000-8000-000000000001"
	user1        = "00000000-0000-4000-8000-000000001000"
)

// failingJudge makes recall fall through to RRF.
type failingJudge struct{}

func (failingJudge) Judge(context.Context, tree.ClefRequest) (tree.ClefRaw, error) {
	return tree.ClefRaw{}, errors.New("down")
}

// blockingJudge signals entered and then blocks until ctx ends.
type blockingJudge struct{ entered chan struct{} }

func (j blockingJudge) Judge(ctx context.Context, _ tree.ClefRequest) (tree.ClefRaw, error) {
	j.entered <- struct{}{}
	<-ctx.Done()
	return tree.ClefRaw{}, ctx.Err()
}

type fixture struct {
	path  string
	srv   *Server
	store *sqlite.Workspace
	h     http.Handler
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

// newServer opens a fresh store and returns a server on it with no optional
// dependency set.
func newServer(t *testing.T) (*Server, *sqlite.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "topictree.db")
	st, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv, err := New(bridge(st), st.QueuedWorkspaces, token)
	if err != nil {
		t.Fatal(err)
	}
	return srv, st, path
}

// newFixtureJudge is a server whose recall asks judge and whose growth files
// user1's exchange under "Kafka 클러스터". Growth runs only when a test
// steps it.
func newFixtureJudge(t *testing.T, judge retrieval.Judge) *fixture {
	return newFixtureGrowing(t, judge, user1)
}

// newFixtureGrowing is newFixtureJudge whose growth files the exchange of
// user ("*": any exchange) under "Kafka 클러스터".
func newFixtureGrowing(t *testing.T, judge retrieval.Judge, user string) *fixture {
	t.Helper()
	srv, st, path := newServer(t)
	embed := scripted.Embedder{Vocab: []string{"kafka"}}.Embed
	srv.Grower = mustGrower(t, embed, scriptFor(user))
	srv.Retriever = &retrieval.Retriever{Embed: embed, Judge: judge}
	srv.MaxBody = 4096
	w, err := st.Workspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{path: path, srv: srv, store: w, h: srv.Handler()}
}

// scriptFor is a growth model that files the exchange of user under a new
// node "Kafka 클러스터".
func scriptFor(user string) *scripted.Model {
	return &scripted.Model{Script: map[string][]string{
		"tree_attach:" + user:  {`{"action":"create","owner_id":null,"parent_id":null,"title":"Kafka 클러스터","kind":"topic","aliases":[],"entities":[],"mentions":[],"rationale":""}`},
		"tree_summary_patch:*": {`{"remove_fact_indexes":[],"facts":[],"add_aliases":[],"rationale":""}`},
	}}
}

// mustGrower is growth.New for tests.
func mustGrower(t *testing.T, embed tree.EmbedFunc, model fncall.Model) *growth.Grower {
	t.Helper()
	g, err := growth.New(embed, model)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// step runs one growth step on the fixture's workspace.
func (f *fixture) step(t *testing.T) time.Duration {
	t.Helper()
	sp, err := f.srv.space(workspace)
	if err != nil {
		t.Fatal(err)
	}
	wait, _ := f.srv.step(t.Context(), sp)
	return wait
}

// do sends a request with the token and returns the response.
func (f *fixture) do(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
}

const ws = "/v1/workspaces/" + workspace

func exchangeBody(user, text string) string {
	b, _ := json.Marshal(map[string]any{
		"conversation_id": conversation,
		"user":            map[string]string{"id": user, "text": text},
		"assistant":       []map[string]string{{"text": "답변: " + text}},
	})
	return string(b)
}

func TestErrors(t *testing.T) {
	f := newFixtureJudge(t, failingJudge{})
	ctx := t.Context()
	for _, c := range []struct {
		name, method, path, body string
		auth                     string
		want                     int
	}{
		{"no token", "GET", ws + "/status", "", "-", http.StatusUnauthorized},
		{"wrong token", "GET", ws + "/status", "", "Bearer nope", http.StatusUnauthorized},
		{"healthz needs no token", "GET", "/healthz", "", "-", http.StatusOK},
		{"malformed json", "POST", ws + "/recall", `{"query":`, "", http.StatusBadRequest},
		{"unknown field", "POST", ws + "/recall", `{"query":"q","conversation_id":"` + conversation + `","x":1}`, "", http.StatusBadRequest},
		{"trailing data", "POST", ws + "/recall", `{"query":"q","conversation_id":"` + conversation + `"} {}`, "", http.StatusBadRequest},
		{"empty query", "POST", ws + "/recall", `{"query":" ","conversation_id":"` + conversation + `"}`, "", http.StatusBadRequest},
		{"bad conversation", "POST", ws + "/recall", `{"query":"q","conversation_id":"c1"}`, "", http.StatusBadRequest},
		{"bad workspace", "GET", "/v1/workspaces/nope/status", "", "", http.StatusBadRequest},
		{"too large", "POST", ws + "/exchanges", exchangeBody(user1, strings.Repeat("x", 5000)), "", http.StatusRequestEntityTooLarge},
		{"empty user text", "POST", ws + "/exchanges", exchangeBody(user1, ""), "", http.StatusBadRequest},
		{"wrong method", "GET", ws + "/recall", "", "", http.StatusMethodNotAllowed},
		{"unknown node", "GET", ws + "/nodes/" + user1, "", "", http.StatusNotFound},
		{"bad node id", "GET", ws + "/nodes/x", "", "", http.StatusBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(ctx, c.method, c.path, strings.NewReader(c.body))
			switch c.auth {
			case "":
				r.Header.Set("Authorization", "Bearer "+token)
			case "-":
			default:
				r.Header.Set("Authorization", c.auth)
			}
			w := httptest.NewRecorder()
			f.h.ServeHTTP(w, r)
			if w.Code != c.want {
				t.Errorf("%s %s = %d %s, want %d", c.method, c.path, w.Code, w.Body, c.want)
			}
			if c.want >= 400 && c.want != http.StatusMethodNotAllowed {
				var body errorBody
				decodeBody(t, w, &body)
				if body.Error == "" {
					t.Errorf("error body = %s, want an error message", w.Body)
				}
			}
		})
	}
	// A conflicting message id is a 409.
	if w := f.do(ctx, "POST", ws+"/exchanges", exchangeBody(user1, "질문")); w.Code != http.StatusCreated {
		t.Fatalf("exchange = %d %s", w.Code, w.Body)
	}
	conflict := `{"conversation_id":"` + conversation + `","user":{"text":"x"},"assistant":[{"id":"` + user1 + `","text":"y"}]}`
	if w := f.do(ctx, "POST", ws+"/exchanges", conflict); w.Code != http.StatusConflict {
		t.Errorf("conflicting exchange = %d %s, want 409", w.Code, w.Body)
	}
}

func TestRecallEmptyTree(t *testing.T) {
	f := newFixtureJudge(t, failingJudge{})
	w := f.do(t.Context(), "POST", ws+"/recall", `{"query":"Kafka 설정","conversation_id":"`+conversation+`"}`)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"text":null}` {
		t.Errorf("recall on an empty tree = %d %s, want 200 {\"text\":null}", w.Code, w.Body)
	}
}

// The flow through the handlers with the worker stepped by hand: store,
// grow, recall, status, nodes, forget.
func TestExchangeGrowRecallForget(t *testing.T) {
	f := newFixtureJudge(t, failingJudge{})
	ctx := t.Context()
	w := f.do(ctx, "POST", ws+"/exchanges", exchangeBody(user1, "Kafka 클러스터 설정을 어떻게 시작할까요?"))
	var stored exchangeResponse
	decodeBody(t, w, &stored)
	if w.Code != http.StatusCreated || stored.UserMessageID != user1 || stored.Sequence != 1 || !stored.Queued || len(stored.AssistantMessageIDs) != 1 {
		t.Fatalf("exchange = %d %s", w.Code, w.Body)
	}
	if w := f.do(ctx, "POST", ws+"/exchanges", exchangeBody(user1, "again")); w.Code != http.StatusOK {
		t.Errorf("retried exchange = %d %s, want 200", w.Code, w.Body)
	}
	if wait := f.step(t); wait != 0 {
		t.Fatalf("Step = %v, want growth", wait)
	}

	var st statusResponse
	decodeBody(t, f.do(ctx, "GET", ws+"/status", ""), &st)
	if st.Queue.Done != 1 || st.Nodes != 1 || !st.Growth {
		t.Errorf("status = %+v", st)
	}
	var list struct{ Nodes []nodeSummary }
	decodeBody(t, f.do(ctx, "GET", ws+"/nodes", ""), &list)
	if len(list.Nodes) != 1 || list.Nodes[0].Title != "Kafka 클러스터" || list.Nodes[0].Owners != 1 {
		t.Fatalf("nodes = %+v", list)
	}
	var one nodeResponse
	decodeBody(t, f.do(ctx, "GET", ws+"/nodes/"+list.Nodes[0].ID, ""), &one)
	if one.Node.ID != list.Nodes[0].ID || len(one.Node.Owners) != 1 || one.Node.Owners[0] != user1 {
		t.Errorf("node = %+v", one)
	}

	var rec recallResponse
	w = f.do(ctx, "POST", ws+"/recall", `{"query":"Kafka 설정","conversation_id":"`+conversation+`"}`)
	decodeBody(t, w, &rec)
	if rec.Text == nil || !strings.Contains(*rec.Text, "Kafka 클러스터 설정을 어떻게 시작할까요?") || !strings.Contains(*rec.Text, "답변: Kafka") || rec.Timing.DecidedBy != "rrf" {
		t.Fatalf("recall = %d %s", w.Code, w.Body)
	}

	var forgot store.ForgetResult
	decodeBody(t, f.do(ctx, "POST", ws+"/forget", `{"user_message_ids":["`+strings.ToUpper(user1)+`"]}`), &forgot)
	if len(forgot.Removed) != 1 {
		t.Errorf("forget = %+v, want the node removed", forgot)
	}
	w = f.do(ctx, "POST", ws+"/recall", `{"query":"Kafka 설정","conversation_id":"`+conversation+`"}`)
	if strings.TrimSpace(w.Body.String()) != `{"text":null}` {
		t.Errorf("recall after forget = %s, want text null", w.Body)
	}
}

func TestRequeue(t *testing.T) {
	f := newFixtureJudge(t, failingJudge{})
	ctx := t.Context()
	f.do(ctx, "POST", ws+"/exchanges", exchangeBody(user1, "보고서 초안"))
	for range tree.QueueMaxAttempts {
		item, ok, err := f.store.ClaimNext(ctx)
		if err != nil || !ok {
			t.Fatalf("ClaimNext = %v, %v", ok, err)
		}
		if _, err := f.store.Fail(ctx, item, "x"); err != nil {
			t.Fatal(err)
		}
		f.makeDue(t)
	}
	var st statusResponse
	decodeBody(t, f.do(ctx, "GET", ws+"/status", ""), &st)
	if st.Queue.Parked != 1 {
		t.Fatalf("status = %+v, want parked", st)
	}
	var got map[string]int
	decodeBody(t, f.do(ctx, "POST", ws+"/requeue", ""), &got)
	if got["requeued"] != 1 {
		t.Errorf("requeue = %v, want 1", got)
	}
	decodeBody(t, f.do(ctx, "GET", ws+"/status", ""), &st)
	if st.Queue.Pending != 1 {
		t.Errorf("status after requeue = %+v", st)
	}
}

// A recall whose client goes away writes no response, and while it runs the
// worker does not claim.
func TestRecallCancelledAndBusy(t *testing.T) {
	judge := blockingJudge{entered: make(chan struct{})}
	f := newFixtureJudge(t, judge)
	ctx := t.Context()
	f.do(ctx, "POST", ws+"/exchanges", exchangeBody(user1, "Kafka 클러스터 설정을 어떻게 시작할까요?"))
	f.step(t)
	f.do(ctx, "POST", ws+"/exchanges", exchangeBody("00000000-0000-4000-8000-000000001001", "Kafka 토픽은?"))

	reqCtx, cancel := context.WithCancel(ctx)
	r := httptest.NewRequestWithContext(reqCtx, "POST", ws+"/recall", strings.NewReader(`{"query":"Kafka 설정","conversation_id":"`+conversation+`"}`))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	var wg sync.WaitGroup
	wg.Go(func() { f.h.ServeHTTP(w, r) })
	<-judge.entered
	if f.srv.recalls.Load() != 1 {
		t.Error("no recall in flight during a recall")
	}
	if wait := f.step(t); wait != tick {
		t.Errorf("step during a recall waits %v, want %v (busy)", wait, tick)
	}
	cancel()
	wg.Wait()
	if w.Body.Len() != 0 || len(w.Header()) != 0 || w.Flushed {
		t.Errorf("cancelled recall wrote %d %v %q", w.Code, w.Header(), w.Body)
	}
	if n := f.srv.recalls.Load(); n != 0 {
		t.Errorf("%d recalls in flight after the recall", n)
	}
	q, err := f.store.QueueStatus(ctx)
	if err != nil || q.Pending != 1 {
		t.Errorf("queue = %+v, %v; want the second exchange still pending", q, err)
	}
}

// makeDue makes every queue row's retry due now.
func (f *fixture) makeDue(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `UPDATE knowledge_tree_queue SET retry_at=0`); err != nil {
		t.Fatal(err)
	}
}
