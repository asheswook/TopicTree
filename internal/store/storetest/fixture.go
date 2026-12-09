package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// fixture is one workspace of a store under test. It remembers every message
// it wrote so that results can be recomputed with the pure tree package.
type fixture struct {
	t    *testing.T
	b    Backend
	s    store.Workspace
	ws   string
	conv string
	next int
	seq  map[string]int
	text map[string]string
}

// newFixture opens a new workspace of b.
func newFixture(t *testing.T, b Backend) *fixture {
	t.Helper()
	f := &fixture{t: t, b: b, ws: tree.NewUUID(), conv: tree.NewUUID(), next: 1, seq: map[string]int{}, text: map[string]string{}}
	s, err := b.Open(f.ws)
	if err != nil {
		t.Fatalf("Workspace(%s): %v", f.ws, err)
	}
	f.s = s
	return f
}

// ctx is the context of the test currently using the fixture.
func (f *fixture) ctx() context.Context { return f.t.Context() }

// put stores m in the fixture's workspace, filling id, conversation and the
// next sequence when they are zero.
func (f *fixture) put(m store.Message) string {
	f.t.Helper()
	if m.ID == "" {
		m.ID = tree.NewUUID()
	}
	if m.ConversationID == "" {
		m.ConversationID = f.conv
	}
	if m.Sequence == 0 {
		m.Sequence = f.next
	}
	f.next = max(f.next, m.Sequence) + 1
	if err := f.s.PutMessage(f.ctx(), m); err != nil {
		f.t.Fatalf("PutMessage(%+v): %v", m, err)
	}
	f.seq[m.ID], f.text[m.ID] = m.Sequence, m.Content
	return m.ID
}

// user stores a retained real user message.
func (f *fixture) user(content string) string {
	return f.put(store.Message{Role: tree.RoleUser, Content: content, RetentionAllowed: true})
}

// answer stores an assistant message answering user explicitly.
func (f *fixture) answer(user, content string, retained bool) string {
	return f.put(store.Message{Role: tree.RoleAssistant, Content: content, RetentionAllowed: retained, ResponseTo: &user})
}

func (f *fixture) snapshot() tree.Snapshot {
	f.t.Helper()
	s, err := f.s.ReadSnapshot(f.ctx())
	if err != nil {
		f.t.Fatalf("ReadSnapshot: %v", err)
	}
	return s
}

func (f *fixture) version() string {
	f.t.Helper()
	v, err := f.s.TreeVersion(f.ctx())
	if err != nil {
		f.t.Fatalf("TreeVersion: %v", err)
	}
	return v
}

func (f *fixture) ops() []OpRow {
	f.t.Helper()
	rows, err := f.b.Ops(f.ctx(), f.ws)
	if err != nil {
		f.t.Fatalf("Ops: %v", err)
	}
	return rows
}

// pure applies ops to prev with the pure core, as the store should.
func (f *fixture) pure(prev tree.Snapshot, user string, ops []tree.Op) (tree.Applied, error) {
	return tree.ApplyOps(prev, ops, tree.ApplyContext{UserMessageID: user, Sequence: f.seq[user], Texts: f.text})
}

// apply applies a batch that must succeed and checks the property: the stored
// snapshot equals the pure result, the result and log rows match it, and the
// tree version moved.
func (f *fixture) apply(user string, ops []tree.Op, expected map[string]int) (tree.ApplyResult, tree.Applied) {
	f.t.Helper()
	prev, version, logged := f.snapshot(), f.version(), len(f.ops())
	want, err := f.pure(prev, user, ops)
	if err != nil {
		f.t.Fatalf("pure ApplyOps: %v (the test batch must be valid)", err)
	}
	got, err := f.s.ApplyOps(f.ctx(), tree.ApplyRequest{UserMessageID: user, Ops: ops, Expected: expected})
	if err != nil {
		f.t.Fatalf("ApplyOps: %v", err)
	}
	if diff := cmp.Diff(store.BatchResult(want), got, cmpopts.EquateEmpty()); diff != "" {
		f.t.Errorf("ApplyOps result mismatch (-want +got):\n%s", diff)
	}
	f.checkSnapshot(prev, want.State)
	rows := f.ops()[logged:]
	if len(rows) != len(want.Log) {
		f.t.Fatalf("ApplyOps wrote %d op rows, want %d", len(rows), len(want.Log))
	}
	for i, e := range want.Log {
		checkOpRow(f.t, rows[i], e.Op, &e.UserMessageID, e.Before, e.After)
	}
	if v := f.version(); v == version {
		f.t.Errorf("TreeVersion = %q after a batch, want it to move", v)
	}
	return got, want
}

func (f *fixture) checkSnapshot(prev, state tree.Snapshot) {
	f.t.Helper()
	want := Canonical(prev, state, f.seq)
	if diff := cmp.Diff(want, f.snapshot(), cmpopts.EquateEmpty()); diff != "" {
		f.t.Errorf("ReadSnapshot mismatch with the pure result (-want +got):\n%s", diff)
	}
}

// reject applies a batch that must fail with target, and checks that nothing
// changed.
func (f *fixture) reject(user string, ops []tree.Op, expected map[string]int, target error) {
	f.t.Helper()
	_ = f.rejectErr(user, ops, expected, target) // already checked against target
}

// rejectErr is reject returning the error, for callers that inspect it.
func (f *fixture) rejectErr(user string, ops []tree.Op, expected map[string]int, target error) error {
	f.t.Helper()
	prev, version := f.snapshot(), f.version()
	_, err := f.s.ApplyOps(f.ctx(), tree.ApplyRequest{UserMessageID: user, Ops: ops, Expected: expected})
	if !errors.Is(err, target) {
		f.t.Errorf("ApplyOps error = %v, want %v", err, target)
	}
	if diff := cmp.Diff(prev, f.snapshot(), cmpopts.EquateEmpty()); diff != "" {
		f.t.Errorf("rejected batch changed the snapshot (-before +after):\n%s", diff)
	}
	if v := f.version(); v != version {
		f.t.Errorf("rejected batch moved TreeVersion %q -> %q", version, v)
	}
	return err
}

func checkOpRow(t *testing.T, row OpRow, op string, user *string, before, after any) {
	t.Helper()
	if row.Op != op {
		t.Errorf("op row = %q, want %q", row.Op, op)
	}
	if (row.UserMessageID == nil) != (user == nil) || (user != nil && *row.UserMessageID != *user) {
		t.Errorf("op row %s user_message_id = %v, want %v", op, row.UserMessageID, user)
	}
	for _, side := range []struct {
		name string
		got  json.RawMessage
		want any
	}{{"before", row.Before, before}, {"after", row.After, after}} {
		w, err := store.JSONColumn(side.want)
		if err != nil {
			t.Fatalf("encode %s: %v", side.name, err)
		}
		if diff := cmp.Diff(decode(t, []byte(w)), decode(t, side.got)); diff != "" {
			t.Errorf("op row %s %s mismatch (-want +got):\n%s", op, side.name, diff)
		}
	}
}

func decode(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

// ---------- op builders ----------

func createNode(id, title string, parent *string) tree.Op {
	return tree.Op{Op: tree.OpCreateNode, ID: id, Kind: string(tree.NodeTopic), Title: title, ParentID: parent}
}

func attach(node, user string) tree.Op {
	return tree.Op{Op: tree.OpAttach, NodeID: node, UserMessageID: user}
}

func fact(text, user, message, quote string) tree.Fact {
	return tree.Fact{Text: text, Evidence: []tree.Evidence{{UserMessageID: user, MessageID: message, Quote: quote}}}
}

func patch(node string, facts ...tree.Fact) tree.Op {
	return tree.Op{Op: tree.OpPatchSummary, NodeID: node, Facts: facts}
}

func link(from, to string, kind tree.LinkKind, ev tree.Evidence) tree.Op {
	return tree.Op{Op: tree.OpAddLink, From: from, To: to, Kind: string(kind), Evidence: []tree.Evidence{ev}, Confidence: 0.5}
}

func merge(from, into string) tree.Op { return tree.Op{Op: tree.OpMerge, From: from, Into: into} }

func setParent(node string, parent *string) tree.Op {
	return tree.Op{Op: tree.OpSetParent, NodeID: node, ParentID: parent}
}

func drop(node string) tree.Op { return tree.Op{Op: tree.OpDropNode, NodeID: node} }

func ev(user, message, quote string) tree.Evidence {
	return tree.Evidence{UserMessageID: user, MessageID: message, Quote: quote}
}

// ids returns n fresh UUIDs in ascending order.
func ids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = tree.NewUUID()
	}
	slices.Sort(out)
	return out
}
