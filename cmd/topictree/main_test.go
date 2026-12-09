package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

const (
	token        = "test-token"
	workspace    = "00000000-0000-4000-8000-000000000009"
	conversation = "00000000-0000-4000-8000-000000000001"
)

func downJudge(context.Context, tree.ClefRequest) (tree.ClefRaw, error) {
	return tree.ClefRaw{}, errors.New("down")
}

// growthModel creates one node per exchange, titled with the exchange's
// first word.
func growthModel() *scripted.Model {
	return &scripted.Model{
		Script: map[string][]string{
			"tree_attach:*":        {`{"action":"create","owner_id":null,"parent_id":null,"title":"TITLE","kind":"topic","aliases":[],"entities":[],"mentions":[],"rationale":""}`},
			"tree_summary_patch:*": {`{"remove_fact_indexes":[],"facts":[],"add_aliases":[],"rationale":""}`},
			"tree_same_topic:*":    {`{"same_topic":false,"rationale":""}`},
			"tree_link_confirm:*":  {`{"decisions":[]}`},
		},
		Rewrite: func(answer string, data map[string]any) string {
			ex, ok := data["current_exchange"].([]any)
			if !ok {
				return answer
			}
			text, _ := ex[0].(map[string]any)["text"].(string)
			return strings.Replace(answer, "TITLE", strings.Fields(text)[0], 1)
		},
	}
}

// instance is a topictree serve running in-process on a free port.
type instance struct {
	url    string
	cancel context.CancelFunc
	done   chan error
	stderr *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// start runs topictree serve with m and extra flags and waits until it listens.
func start(t *testing.T, m models, extra ...string) *instance {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	args := append([]string{"serve", "--addr", "127.0.0.1:0", "--token", token, "--db", "sqlite://" + filepath.Join(t.TempDir(), "topictree.db"), "--config", writeConfig(t, "{}")}, extra...)
	pr, pw := io.Pipe()
	in := &instance{cancel: cancel, done: make(chan error, 1), stderr: &syncBuffer{}}
	go func() {
		err := runWith(ctx, args, strings.NewReader(""), pw, in.stderr, func(config) (models, error) { return m, nil })
		pw.CloseWithError(errors.New("topictree exited"))
		in.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-in.done; err != nil {
			t.Errorf("run = %v", err)
		}
	})
	lines := bufio.NewScanner(pr)
	for lines.Scan() {
		if _, url, ok := strings.Cut(lines.Text(), "serving on "); ok {
			in.url = strings.Fields(url)[0]
			break
		}
	}
	if in.url == "" {
		t.Fatalf("topictree serve did not start: %v\n%s", lines.Err(), in.stderr)
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }() // keep stdout drained
	return in
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// call sends a JSON request and decodes a JSON answer into out (if non-nil).
func (in *instance) call(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	var r io.Reader
	if s, ok := body.(string); ok {
		r = strings.NewReader(s)
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, in.url+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatalf("%s %s = %d %q: %v", method, path, resp.StatusCode, data, err)
		}
	}
	return resp.StatusCode
}

const base = "/v1/workspaces/" + workspace

func exchange(user, answer string) map[string]any {
	return map[string]any{"conversation_id": conversation, "user": map[string]string{"text": user}, "assistant": []map[string]string{{"text": answer}}}
}

type status struct {
	Queue store.QueueStatus `json:"queue"`
	Nodes int               `json:"nodes"`
}

// waitGrown waits until n exchanges are done; the worker runs on its own.
func (in *instance) waitGrown(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var st status
		in.call(t, "GET", base+"/status", nil, &st)
		if st.Queue.Done >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status = %+v after 20s, want %d done\n%s", st, n, in.stderr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestServeEndToEnd(t *testing.T) {
	in := start(t, models{Embed: scripted.Embedder{Vocab: []string{"kafka", "report"}}.Embed, Judge: retrieval.JudgeFunc(downJudge), Growth: growthModel()})

	// Recall on an empty tree is null.
	var rec struct {
		Text   *string         `json:"text"`
		Timing json.RawMessage `json:"timing"`
	}
	if code := in.call(t, "POST", base+"/recall", map[string]string{"query": "kafka", "conversation_id": conversation}, &rec); code != 200 || rec.Text != nil {
		t.Fatalf("recall on an empty tree = %d %v", code, rec.Text)
	}

	var first, second struct {
		UserMessageID string `json:"user_message_id"`
		Sequence      int    `json:"sequence"`
		Queued        bool   `json:"queued"`
	}
	if code := in.call(t, "POST", base+"/exchanges", exchange("Kafka brokers need three replicas for durability", "Use min.insync.replicas=2 with three brokers."), &first); code != 201 || first.Sequence != 1 || !first.Queued {
		t.Fatalf("exchange = %d %+v", code, first)
	}
	if code := in.call(t, "POST", base+"/exchanges", exchange("Report deadlines move to Friday each quarter", "Noted: quarterly report due Fridays."), &second); code != 201 || second.Sequence != 3 {
		t.Fatalf("exchange = %d %+v", code, second)
	}
	in.waitGrown(t, 2)

	var st status
	in.call(t, "GET", base+"/status", nil, &st)
	if st.Nodes != 2 {
		t.Errorf("status = %+v, want 2 nodes", st)
	}
	var nodes struct {
		Nodes []struct{ ID, Title string } `json:"nodes"`
	}
	in.call(t, "GET", base+"/nodes", nil, &nodes)
	if len(nodes.Nodes) != 2 || nodes.Nodes[0].Title != "Kafka" {
		t.Errorf("nodes = %+v", nodes)
	}
	var node struct {
		Node tree.Node `json:"node"`
	}
	if code := in.call(t, "GET", base+"/nodes/"+nodes.Nodes[0].ID, nil, &node); code != 200 || node.Node.Owners[0] != first.UserMessageID {
		t.Errorf("node = %d %+v", code, node)
	}

	in.call(t, "POST", base+"/recall", map[string]string{"query": "kafka replicas", "conversation_id": conversation}, &rec)
	if rec.Text == nil || !strings.Contains(*rec.Text, "Kafka brokers need three replicas") || !strings.Contains(*rec.Text, "min.insync.replicas=2") {
		t.Fatalf("recall = %v", rec.Text)
	}

	var forgot store.ForgetResult
	in.call(t, "POST", base+"/forget", map[string][]string{"user_message_ids": {first.UserMessageID}}, &forgot)
	if len(forgot.Removed) != 1 {
		t.Errorf("forget = %+v", forgot)
	}
	in.call(t, "POST", base+"/recall", map[string]string{"query": "kafka replicas", "conversation_id": conversation}, &rec)
	if rec.Text != nil && strings.Contains(*rec.Text, "Kafka brokers") {
		t.Errorf("recall after forget still has the exchange: %s", *rec.Text)
	}

	// Edges through the real listener.
	if code := in.call(t, "POST", base+"/recall", `{"query":`, nil); code != 400 {
		t.Errorf("malformed JSON = %d, want 400", code)
	}
	if code := in.call(t, "POST", base+"/exchanges", exchange(strings.Repeat("x", 2<<20), "a"), nil); code != 413 {
		t.Errorf("oversized body = %d, want 413", code)
	}
	req, _ := http.NewRequestWithContext(t.Context(), "GET", in.url+base+"/status", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("no token = %d, want 401", resp.StatusCode)
	}
	var requeued map[string]int
	if code := in.call(t, "POST", base+"/requeue", nil, &requeued); code != 200 || requeued["requeued"] != 0 {
		t.Errorf("requeue = %d %v", code, requeued)
	}

	in.cancel()
	if err := <-in.done; err != nil {
		t.Errorf("run = %v", err)
	}
	in.done <- nil // for the cleanup
}

// Without a growth model, exchanges are stored and queued but not grown, and
// startup says so.
func TestServeRecallOnly(t *testing.T) {
	m, err := newModels(config{Judge: "clef"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Growth != nil || len(m.Notes) != 2 {
		t.Fatalf("newModels without credentials = %+v", m)
	}
	in := start(t, m)
	var st struct {
		Growth bool              `json:"growth"`
		Queue  store.QueueStatus `json:"queue"`
	}
	if code := in.call(t, "POST", base+"/exchanges", exchange("Kafka brokers", "ok"), nil); code != 201 {
		t.Fatalf("exchange = %d", code)
	}
	in.call(t, "GET", base+"/status", nil, &st)
	if st.Growth || st.Queue.Pending != 1 {
		t.Errorf("status = %+v, want growth off and 1 pending", st)
	}
}

// After the signal, run returns within the shutdown timeout even while a
// request and a growth step are stuck.
func TestServeShutdownBounded(t *testing.T) {
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	entered := make(chan struct{}, 8)
	judge := retrieval.JudgeFunc(func(context.Context, tree.ClefRequest) (tree.ClefRaw, error) {
		entered <- struct{}{}
		<-stuck // ignores cancellation, like a call with no deadline
		return tree.ClefRaw{}, errors.New("released")
	})
	var blocking atomic.Bool
	model := growthModel()
	model.Hold = func(ctx context.Context) error {
		if !blocking.Load() {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	in := start(t, models{Embed: scripted.Embedder{Vocab: []string{"kafka"}}.Embed, Judge: judge, Growth: fncall.Model(model)}, "--shutdown-timeout", "300ms")

	// Seed a node so recall reaches the judge, then make growth block.
	in.call(t, "POST", base+"/exchanges", exchange("Kafka brokers need three replicas", "yes"), nil)
	in.waitGrown(t, 1)
	blocking.Store(true)
	// Load: a growth step that blocks until cancelled, and recalls that block
	// until the test ends.
	in.call(t, "POST", base+"/exchanges", exchange("Kafka topics need retention", "yes"), nil)
	for range 3 {
		go func() {
			req, _ := http.NewRequestWithContext(context.Background(), "POST", in.url+base+"/recall",
				strings.NewReader(`{"query":"kafka","conversation_id":"`+conversation+`"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		<-entered
	}
	started := time.Now()
	in.cancel()
	select {
	case err := <-in.done:
		if err != nil {
			t.Errorf("run = %v", err)
		}
		in.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return within 5s of the signal")
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("shutdown took %v, want about the 300ms timeout", took)
	}
	if !strings.Contains(in.stderr.String(), "topictree.shutdown_timeout") {
		t.Errorf("stderr has no shutdown timeout record:\n%s", in.stderr)
	}
}

func TestParseServe(t *testing.T) {
	env := map[string]string{"HOME": "/home/u", "TOPICTREE_TOKEN": "from-env", "TOPICTREE_JUDGE": "none", "CLOUDFLARE_ACCOUNT_ID": "acct"}
	getenv := func(k string) string { return env[k] }
	cfgFile := writeConfig(t, `{"token":"from-file","addr":"127.0.0.1:9999","max-body":2048,"llm":"anthropic","llm-model":"claude-x","llm-key":"k"}`)

	c, err := parseServe([]string{"--config", cfgFile, "--addr", "127.0.0.1:1"}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	// Flags win, then the environment, then the file, then defaults.
	if c.Addr != "127.0.0.1:1" || c.Token != "from-env" || c.Judge != "none" || c.MaxBody != 2048 || c.CFAccount != "acct" ||
		c.LLM != "anthropic" || c.ShutdownTimeout != 10*time.Second || c.DB != "sqlite:///home/u/.local/share/topictree/topictree.db" {
		t.Errorf("parseServe = %+v", c)
	}

	// A missing default config file is fine; a named one is not.
	env["XDG_CONFIG_HOME"] = t.TempDir()
	if _, err := parseServe(nil, io.Discard, getenv); err != nil {
		t.Errorf("missing default config: %v", err)
	}
	if _, err := parseServe([]string{"--config", filepath.Join(t.TempDir(), "nope.json")}, io.Discard, getenv); err == nil {
		t.Error("missing named config: no error")
	}
	// --help does not read any config.
	if _, err := parseServe([]string{"-h", "--config", "/nonexistent"}, io.Discard, getenv); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h = %v, want flag.ErrHelp", err)
	}
	delete(env, "TOPICTREE_TOKEN")
	if _, err := parseServe(nil, io.Discard, getenv); err == nil || !strings.Contains(err.Error(), "token") {
		t.Errorf("no token = %v", err)
	}
	if _, err := parseServe([]string{"--token", "x", "--llm", "openai"}, io.Discard, getenv); err == nil {
		t.Error("--llm without a model: no error")
	}
	if _, err := parseServe([]string{"--token", "x", "--config", writeConfig(t, `{"max-body":"lots"}`)}, io.Discard, getenv); err == nil {
		t.Error("bad config value: no error")
	}
}

func TestRunCommands(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"version"}, nil, &out, io.Discard); err != nil || !strings.HasPrefix(out.String(), "topictree ") {
		t.Errorf("version = %q, %v", out.String(), err)
	}
	if err := run(t.Context(), []string{"bogus"}, nil, io.Discard, io.Discard); err == nil {
		t.Error("unknown command: no error")
	}
	if err := run(t.Context(), nil, nil, io.Discard, io.Discard); err == nil {
		t.Error("no command: no error")
	}
	if err := run(t.Context(), []string{"serve", "-h"}, nil, io.Discard, io.Discard); err != nil {
		t.Errorf("serve -h = %v", err)
	}
}

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:pw@h/db":       "postgres://u:***@h/db",
		"postgres://u@h/db":          "postgres://u@h/db",
		"sqlite:///tmp/topictree.db": "sqlite:///tmp/topictree.db",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// --judge picks the judge; the gate is the judge's default unless
// --judge-confidence overrides it.
func TestNewJudge(t *testing.T) {
	tests := []struct {
		name     string
		judge    string
		gate     float64
		cf       bool
		want     string
		wantGate float64
	}{
		{"clef default gate", "clef", 0, true, "*clef.Client", tree.ClefConfidence},
		{"clef own gate", "clef", 0.6, true, "*clef.Client", 0.6},
		{"clef without credentials", "clef", 0, false, "<nil>", 0},
		{"none", "none", 0, true, "<nil>", 0},
	}
	for _, tt := range tests {
		c := config{Judge: tt.judge, JudgeConfidence: tt.gate}
		if tt.cf {
			c.CFAccount, c.CFToken = "a", "t"
		}
		j, gate, err := newJudge(c, tt.cf)
		if got := fmt.Sprintf("%T", j); err != nil || got != tt.want || gate != tt.wantGate {
			t.Errorf("%s: newJudge = %s, %v, %v; want %s, %v", tt.name, got, gate, err, tt.want, tt.wantGate)
		}
	}
	if _, _, err := newJudge(config{Judge: "jev"}, true); err == nil {
		t.Error("--judge jev: no error (not implemented yet)")
	}
	getenv := func(string) string { return "" }
	for _, args := range [][]string{{"--judge", "jev"}, {"--judge-confidence", "1.5"}, {"--judge-confidence", "-0.1"}} {
		c, err := parseServe(append([]string{"--token", "x", "--config", writeConfig(t, "{}")}, args...), io.Discard, getenv)
		if err == nil {
			_, err = newModels(c)
		}
		if err == nil {
			t.Errorf("serve %v: no error", args)
		}
	}
}

// Every optional model can be off: newJudge and newModels leave an untyped
// nil (not a nil pointer in an interface), and recall still answers, by RRF,
// with clef_error "judge: none".
func TestModelsOffRecall(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "topictree.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ws, err := db.Workspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	x, err := ws.PutExchange(ctx, store.NewExchange{ConversationID: conversation, User: store.ExchangeText{Text: "Kafka brokers need three replicas"}, Assistant: []store.ExchangeText{{Text: "yes"}}, RetentionAllowed: true})
	if err != nil {
		t.Fatal(err)
	}
	node := tree.NewUUID()
	if _, err := ws.ApplyOps(ctx, tree.ApplyRequest{UserMessageID: x.UserMessageID, Ops: []tree.Op{
		{Op: "create_node", ID: node, Kind: string(tree.NodeTopic), Title: "Kafka brokers"},
		{Op: "attach", NodeID: node, UserMessageID: x.UserMessageID},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []config{
		{Judge: "none"},
		{Judge: "clef"},                // no credentials: no judge, no embedder
		{Judge: "none", LLM: "openai"}, // growth needs embeddings: no growth, no aux
	} {
		m, err := newModels(c)
		if err != nil {
			t.Fatal(err)
		}
		if m.Judge != nil || m.Aux != nil || m.Growth != nil || m.Embed != nil || m.grower() != nil {
			t.Fatalf("newModels(%+v) = %+v, want every model nil", c, m)
		}
		rv := m.retriever()
		r, ok, err := rv.Retrieve(ctx, ws, ws.ReadSnapshot, retrieval.Query{Text: "Kafka brokers", MessageID: tree.NewUUID()})
		if err != nil || !ok {
			t.Fatalf("recall with %+v = %v, %v, %v", c, r, ok, err)
		}
		if r.Timing.DecidedBy != "rrf" || r.Timing.ClefError == nil || *r.Timing.ClefError != "judge: none" || r.Timing.Delivered != 1 {
			t.Errorf("recall with %+v: timing %+v", c, r.Timing)
		}
	}
}

// A growth model without an embedder leaves growth off instead of failing
// later in a growth goroutine.
func TestGrowerNeedsEmbed(t *testing.T) {
	if g := (models{Growth: growthModel()}).grower(); g != nil {
		t.Errorf("grower without Embed = %v, want nil", g)
	}
	if g := (models{Growth: growthModel(), Embed: scripted.Embedder{}.Embed}).grower(); g == nil {
		t.Error("grower with Embed and Growth = nil")
	}
}
