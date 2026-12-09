package growth_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	gocmp "github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// Scenario is the golden written by parity/growth.ts.
type Scenario struct {
	Workspace    string              `json:"workspace"`
	Conversation string              `json:"conversation"`
	Vocab        []string            `json:"vocab"`
	Messages     []Message           `json:"messages"`
	Script       map[string][]string `json:"script"`
	Steps        []struct {
		UserMessageID string             `json:"user_message_id"`
		Sequence      int                `json:"sequence"`
		Log           json.RawMessage    `json:"log"`
		Requests      []scripted.Request `json:"requests"`
		Applies       []json.RawMessage  `json:"applies"`
	} `json:"steps"`
	Memo     json.RawMessage `json:"memo"`
	Snapshot json.RawMessage `json:"snapshot"`
}

// Message is one scenario message.
type Message struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	Sequence int    `json:"sequence"`
	Text     string `json:"text"`
	Exchange string `json:"exchange"`
}

// recorder records the apply requests growth sends to the store.
type recorder struct {
	store.Workspace
	mu      sync.Mutex
	applies []tree.ApplyRequest
}

func (r *recorder) ApplyOps(ctx context.Context, req tree.ApplyRequest) (tree.ApplyResult, error) {
	r.mu.Lock()
	r.applies = append(r.applies, req)
	r.mu.Unlock()
	return r.Workspace.ApplyOps(ctx, req)
}

// openStore opens the scenario's workspace in a SQLite store holding its
// messages.
//
//nolint:ireturn // the store's handle is the shared interface (store.Workspace)
func openStore(t *testing.T, sc Scenario) store.Workspace {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "tree.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := db.Workspace(sc.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range sc.Messages {
		msg := store.Message{ID: m.ID, ConversationID: sc.Conversation, Role: m.Role, Sequence: m.Sequence, Content: m.Text, RetentionAllowed: true}
		if m.Role == tree.RoleAssistant {
			msg.ResponseTo = new(m.Exchange)
		}
		if err := s.PutMessage(t.Context(), msg); err != nil {
			t.Fatalf("PutMessage: %v", err)
		}
	}
	return s
}

func logJSON(r growth.Result) jsstr.Object {
	ops := jsstr.Object{}
	for _, c := range r.Ops {
		ops.Set(c.Name, c.N)
	}
	return jsstr.Object{{Key: "node", Value: r.Node}, {Key: "created", Value: r.Created}, {Key: "noise", Value: r.Noise}, {Key: "ops", Value: ops}, {Key: "llm", Value: r.LLM}}
}

// sortRequests orders requests by content. Decisions growth asks
// concurrently (summary patch and ancestor rewrites, merge questions, parent
// themes) reach the model in any order, so each step's requests are compared
// as a multiset.
func sortRequests(rs []scripted.Request) []scripted.Request {
	rs = slices.Clone(rs)
	slices.SortStableFunc(rs, func(a, b scripted.Request) int {
		return cmp.Or(cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.User, b.User), cmp.Compare(a.System, b.System))
	})
	return rs
}

func TestScenario(t *testing.T) {
	var sc Scenario
	golden.Load(t, "growth.json", &sc)
	store := &recorder{Workspace: openStore(t, sc)}
	model := &scripted.Model{Script: sc.Script}
	g := mustNew(t, scripted.Embedder{Vocab: sc.Vocab}.Embed, model)
	growth.SetNewID(g, scripted.IDs())
	memo := map[string]int{}
	for i, step := range sc.Steps {
		snapshot, err := store.ReadSnapshot(t.Context())
		if err != nil {
			t.Fatalf("step %d: ReadSnapshot: %v", i, err)
		}
		store.applies = nil
		r, err := g.Grow(t.Context(), store, snapshot, memo, step.UserMessageID, step.Sequence)
		if err != nil {
			t.Fatalf("step %d: Grow: %v", i, err)
		}
		golden.Check(t, fmt.Sprintf("step %d log", i), logJSON(r), step.Log)

		got, want := sortRequests(model.Requests()), sortRequests(step.Requests)
		if len(got) != len(want) {
			t.Errorf("step %d: %d model requests, want %d", i, len(got), len(want))
		}
		for j := range min(len(got), len(want)) {
			key := got[j].Key
			got[j].Key = ""
			if diff := gocmp.Diff(want[j], got[j]); diff != "" {
				t.Errorf("step %d request %d (%s) mismatch (-want +got):\n%s", i, j, key, diff)
			}
		}
		if len(store.applies) != len(step.Applies) {
			t.Errorf("step %d: %d apply requests, want %d", i, len(store.applies), len(step.Applies))
		}
		for j := range min(len(store.applies), len(step.Applies)) {
			b, err := store.applies[j].MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			if diff := golden.Diff(b, step.Applies[j]); diff != "" {
				t.Errorf("step %d apply %d:\n%s", i, j, diff)
			}
		}
		// The tree growth keeps locally equals what the store holds.
		stored, err := store.ReadSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		local, _ := jsstr.Marshal(withoutSHA(r.State))
		remote, _ := jsstr.Marshal(withoutSHA(stored))
		if string(local) != string(remote) {
			t.Errorf("step %d: local tree differs from the stored tree:\n%s", i, golden.Diff(local, remote))
		}
	}
	golden.Check(t, "memo", memo, sc.Memo)
	final, err := store.ReadSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	golden.Check(t, "snapshot", final, sc.Snapshot)
}

// withoutSHA clears embedding hashes and orders rows like the store, so
// growth's local tree can be compared with the stored one.
func withoutSHA(s tree.Snapshot) tree.Snapshot {
	s = s.Clone()
	for i := range s.Nodes {
		s.Nodes[i].EmbeddedSHA256 = nil
	}
	slices.SortStableFunc(s.Nodes, func(a, b tree.Node) int {
		return cmp.Or(cmp.Compare(a.CreatedSequence, b.CreatedSequence), cmp.Compare(a.ID, b.ID))
	})
	slices.SortStableFunc(s.Links, func(a, b tree.Link) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.Kind, b.Kind))
	})
	return s
}

func TestAlreadyAndExcluded(t *testing.T) {
	var sc Scenario
	golden.Load(t, "growth.json", &sc)
	store := openStore(t, sc)
	ctx := t.Context()
	g := mustNew(t, scripted.Embedder{Vocab: sc.Vocab}.Embed, &scripted.Model{Script: sc.Script})
	growth.SetNewID(g, scripted.IDs())

	// An unknown exchange is excluded.
	r, err := g.Grow(ctx, store, tree.EmptyState(), nil, "00000000-0000-4000-8000-000000009999", 1)
	if err != nil || r.Ops.Get("excluded") != 1 || r.Node != "" {
		t.Errorf("unknown exchange: %+v, %v", r, err)
	}

	step := sc.Steps[0]
	if _, err := g.Grow(ctx, store, tree.EmptyState(), nil, step.UserMessageID, step.Sequence); err != nil {
		t.Fatal(err)
	}
	snap, err := store.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r, err = g.Grow(ctx, store, snap, nil, step.UserMessageID, step.Sequence)
	if err != nil || r.Ops.Get("already") != 1 || r.Node == "" || r.LLM != 0 {
		t.Errorf("processed exchange: %+v, %v", r, err)
	}
}

// failingModel fails every call.
type failingModel struct{ err error }

func (m failingModel) Respond(context.Context, []fncall.Message, fncall.Tool) (fncall.Response, error) {
	return fncall.Response{}, m.err
}

func TestModelErrorAndCancel(t *testing.T) {
	var sc Scenario
	golden.Load(t, "growth.json", &sc)
	store := openStore(t, sc)
	step := sc.Steps[0]
	down := errors.New("provider down")
	embed := scripted.Embedder{Vocab: sc.Vocab}.Embed
	grow := func(ctx context.Context, model fncall.Model) error {
		_, err := mustNew(t, embed, model).Grow(ctx, store, tree.EmptyState(), nil, step.UserMessageID, step.Sequence)
		return err
	}
	if err := grow(t.Context(), failingModel{down}); !errors.Is(err, down) {
		t.Errorf("Grow with a failing model = %v, want %v", err, down)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := grow(ctx, failingModel{context.Canceled}); !errors.Is(err, context.Canceled) {
		t.Errorf("Grow with a cancelled context = %v, want context.Canceled", err)
	}
	st, err := store.ReadSnapshot(t.Context())
	if err != nil || len(st.Nodes) != 0 {
		t.Errorf("failed growth changed the tree: %d nodes, %v", len(st.Nodes), err)
	}
}

func TestHangulRatio(t *testing.T) {
	// The Korean-title check applies when more than 30% of letters are Hangul.
	tests := []struct {
		text string
		want float64
	}{{"", 0}, {"123 !!", 0}, {"가나ab", 0.5}, {"Kafka 설정", 2.0 / 7}, {"ㄱㄴ가", 1.0 / 3}}
	for _, tt := range tests {
		if got := growth.HangulRatio(tt.text); got != tt.want {
			t.Errorf("HangulRatio(%q) = %v, want %v", tt.text, got, tt.want)
		}
	}
}

func mustNew(t *testing.T, embed growth.EmbedFunc, model fncall.Model) *growth.Grower {
	t.Helper()
	g, err := growth.New(embed, model)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// New refuses a Grower without an embedder or a model.
func TestNewRequired(t *testing.T) {
	embed := scripted.Embedder{}.Embed
	if _, err := growth.New(nil, &scripted.Model{}); err == nil {
		t.Error("New without an embedder: no error")
	}
	if _, err := growth.New(embed, nil); err == nil {
		t.Error("New without a model: no error")
	}
}
