package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

type scenario struct {
	Cases []struct {
		Name  string `json:"name"`
		Query string `json:"query"`
		Judge struct {
			Choice     string  `json:"choice"`
			Confidence float64 `json:"confidence"`
			Error      string  `json:"error"`
		} `json:"judge"`
		Aux         string              `json:"aux"`
		Script      map[string][]string `json:"script"`
		MaxBytes    int                 `json:"maxBytes"`
		Empty       bool                `json:"empty"`
		ClefRequest json.RawMessage     `json:"clef_request"`
		AuxRequests []scripted.Request  `json:"aux_requests"`
		Result      *struct {
			Text           string   `json:"text"`
			DecidedBy      string   `json:"decided_by"`
			ClefConfidence *float64 `json:"clef_confidence"`
			ClefError      *string  `json:"clef_error"`
			Candidates     int      `json:"candidates"`
			Delivered      int      `json:"delivered"`
			Bytes          int      `json:"bytes"`
		} `json:"result"`
	} `json:"cases"`
}

type growthScenario struct {
	Workspace    string   `json:"workspace"`
	Conversation string   `json:"conversation"`
	Vocab        []string `json:"vocab"`
	Messages     []struct {
		ID       string `json:"id"`
		Role     string `json:"role"`
		Sequence int    `json:"sequence"`
		Text     string `json:"text"`
		Exchange string `json:"exchange"`
	} `json:"messages"`
	Script map[string][]string `json:"script"`
	Steps  []struct {
		UserMessageID string `json:"user_message_id"`
		Sequence      int    `json:"sequence"`
	} `json:"steps"`
}

// grownDB replays the growth scenario into a SQLite file, which gives the
// same tree and embeddings the TypeScript retrieval cases use, and returns
// the file's path; the store is closed.
func grownDB(t *testing.T, g growthScenario, empty bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tree.db")
	ctx := t.Context()
	s, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer s.Close()
	ws, err := s.Workspace(g.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range g.Messages {
		msg := store.Message{ID: m.ID, ConversationID: g.Conversation, Role: m.Role, Sequence: m.Sequence, Content: m.Text, RetentionAllowed: true}
		if m.Role == tree.RoleAssistant {
			msg.ResponseTo = new(m.Exchange)
		}
		if err := ws.PutMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	if empty {
		return path
	}
	model, newID, memo := &scripted.Model{Script: g.Script}, scripted.IDs(), map[string]int{}
	for _, step := range g.Steps {
		snap, err := ws.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := growth.Grow(ctx, growth.Input{
			Workspace: ws, Embedder: scripted.Embedder{Vocab: g.Vocab}, Model: model,
			Memo: memo, Snapshot: snap, UserMessageID: step.UserMessageID, Sequence: step.Sequence, NewID: newID,
		}); err != nil {
			t.Fatalf("grow %s: %v", step.UserMessageID, err)
		}
	}
	return path
}

// openCopy opens workspace ws of a private copy of the database file at path.
func openCopy(t *testing.T, path, ws string) *sqlite.Workspace {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "tree.db")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(context.Background(), dst)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	w, err := s.Workspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// judge answers with a fixed raw Clef answer and records the request.
type judge struct {
	choice     string
	confidence float64
	err        error

	mu  sync.Mutex
	req *tree.ClefRequest
}

// Judge takes 7 ms, as the recorded answer says. Inside a synctest bubble
// this lets every other goroutine (the auxiliary model) run until it blocks
// first, as upstream's single-threaded event loop does before the Clef
// response arrives.
func (j *judge) Judge(_ context.Context, req tree.ClefRequest) (tree.ClefRaw, error) {
	time.Sleep(7 * time.Millisecond)
	j.mu.Lock()
	j.req = &req
	j.mu.Unlock()
	if j.err != nil {
		return tree.ClefRaw{}, j.err
	}
	return tree.ClefRaw{Choice: j.choice, Confidence: j.confidence, Probabilities: map[string]float64{}, MS: 7}, nil
}

// block waits until the call is cancelled, like a model that never answers.
func block(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestScenario(t *testing.T) {
	var sc scenario
	golden.Load(t, "retrieval.json", &sc)
	var g growthScenario
	golden.Load(t, filepath.Join("..", "..", "growth", "testdata", "growth.json"), &g)
	grown, empty := grownDB(t, g, false), grownDB(t, g, true)
	for _, c := range sc.Cases {
		t.Run(c.Name, func(t *testing.T) {
			path := grown
			if c.Empty {
				path = empty
			}
			store := openCopy(t, path, g.Workspace)
			j := &judge{choice: c.Judge.Choice, confidence: c.Judge.Confidence}
			if c.Judge.Error != "" {
				j.err = errors.New(c.Judge.Error)
			}
			var model *scripted.Model
			in := retrieval.Input{
				Workspace: store, Embedder: scripted.Embedder{Vocab: g.Vocab}, Judge: j,
				Query: c.Query, MessageID: "00000000-0000-4000-8000-000000007777", MaxBytes: c.MaxBytes,
			}
			switch c.Aux {
			case "hang":
				model = &scripted.Model{Hold: block}
				in.Auxiliary = &retrieval.Auxiliary{Model: model, Timeout: 30 * time.Millisecond}
			case "answer":
				model = &scripted.Model{Script: c.Script, Rewrite: pickReport}
				in.Auxiliary = &retrieval.Auxiliary{Model: model, Timeout: 5 * time.Second}
			}
			var r *retrieval.Result
			var err error
			// Timeouts run on synctest's fake clock; the store is a local
			// SQLite file, which synctest supports.
			synctest.Test(t, func(t *testing.T) {
				r, err = retrieval.Retrieve(context.Background(), in)
			})
			if err != nil {
				t.Fatalf("Retrieve: %v", err)
			}
			if c.Result == nil {
				if r != nil {
					t.Fatalf("Retrieve = %+v, want nil", r)
				}
				return
			}
			if r == nil {
				t.Fatal("Retrieve = nil, want a packet")
			}
			if r.Text != c.Result.Text {
				t.Errorf("packet mismatch:\n%s", golden.Diff([]byte(r.Text), []byte(c.Result.Text)))
			}
			type timing struct {
				DecidedBy             string
				ClefConfidence        *float64
				ClefError             *string
				Candidates, Delivered int
				Bytes                 int
			}
			want := timing{c.Result.DecidedBy, c.Result.ClefConfidence, c.Result.ClefError, c.Result.Candidates, c.Result.Delivered, c.Result.Bytes}
			got := timing{r.Timing.DecidedBy, r.Timing.ClefConfidence, r.Timing.ClefError, r.Timing.Candidates, r.Timing.Delivered, r.Timing.Bytes}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("timing mismatch (-want +got):\n%s", diff)
			}
			if j.req == nil {
				t.Fatal("judge was not asked")
			}
			golden.Check(t, "clef request", *j.req, c.ClefRequest)
			var requests []scripted.Request
			if model != nil {
				requests = model.Requests()
			}
			if len(requests) != len(c.AuxRequests) {
				t.Fatalf("%d auxiliary requests, want %d", len(requests), len(c.AuxRequests))
			}
			for i := range requests {
				requests[i].Key = ""
				if diff := cmp.Diff(c.AuxRequests[i], requests[i]); diff != "" {
					t.Errorf("auxiliary request %d mismatch (-want +got):\n%s", i, diff)
				}
			}
		})
	}
}

// pickReport fills {{pick}} with the first node whose title mentions 보고서.
func pickReport(answer string, data map[string]any) string {
	pick := ""
	for _, n := range data["nodes"].([]any) {
		node := n.(map[string]any)
		if strings.Contains(node["title"].(string), "보고서") {
			pick = node["id"].(string)
			break
		}
	}
	return strings.ReplaceAll(answer, "{{pick}}", pick)
}

func TestExchangeEvidence(t *testing.T) {
	ms := []tree.SourceMessage{{Role: "user", Text: strings.Repeat("가", 900)}, {Role: "assistant", Text: "a"}, {Role: "assistant", Text: strings.Repeat("b", 2000)}}
	got := retrieval.ExchangeEvidence(ms, retrieval.ExchangeEvidenceChars)
	want := "user: " + strings.Repeat("가", 800) + "\nassistant: a\n" + strings.Repeat("b", 1598) + "…"
	if got != want {
		t.Errorf("ExchangeEvidence = %q…, want %q…", got[:40], want[:40])
	}
	if got := retrieval.ExchangeEvidence(ms[:2], 2400); got != "user: "+strings.Repeat("가", 800)+"\nassistant: a" {
		t.Errorf("short reply was cut: %q", got)
	}
}

// The confidence gate is the judge's, passed in Input: the recorded cases
// decide differently when the gate moves across the judge's confidence.
func TestJudgeConfidence(t *testing.T) {
	var sc scenario
	golden.Load(t, "retrieval.json", &sc)
	var g growthScenario
	golden.Load(t, filepath.Join("..", "..", "growth", "testdata", "growth.json"), &g)
	grown := grownDB(t, g, false)
	byName := map[string]int{}
	for i, c := range sc.Cases {
		byName[c.Name] = i
	}
	tests := []struct {
		name string
		gate float64
		want string
	}{
		{"clef confident", 0, "clef"},                                     // 0.9 ≥ 0.35, the default gate
		{"clef confident", 0.95, "rrf"},                                   // 0.9 below a stricter gate; no auxiliary model
		{"clef low confidence, aux times out, rrf fallback", 0, "rrf"},    // 0.2 < 0.35
		{"clef low confidence, aux times out, rrf fallback", 0.2, "clef"}, // a looser gate admits it
	}
	for _, tt := range tests {
		c := sc.Cases[byName[tt.name]]
		in := retrieval.Input{
			Workspace: openCopy(t, grown, g.Workspace), Embedder: scripted.Embedder{Vocab: g.Vocab}, Query: c.Query,
			Judge: &judge{choice: c.Judge.Choice, confidence: c.Judge.Confidence}, JudgeConfidence: tt.gate,
		}
		var r *retrieval.Result
		var err error
		synctest.Test(t, func(t *testing.T) {
			r, err = retrieval.Retrieve(context.Background(), in)
		})
		if err != nil || r == nil {
			t.Fatalf("%s, gate %v: Retrieve = %v, %v", tt.name, tt.gate, r, err)
		}
		if r.Timing.DecidedBy != tt.want {
			t.Errorf("%s, gate %v: decided by %s, want %s", tt.name, tt.gate, r.Timing.DecidedBy, tt.want)
		}
	}
}
