package storetest

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

func testReadSources(t *testing.T, b Backend) {
	f := newFixture(t, b)
	task := tree.NewUUID()
	long := strings.Repeat("x", 60_001)
	u1 := f.user(long)
	a1 := f.answer(u1, "answer one", true)
	f.answer(u1, "not retained", false)
	u2 := f.put(store.Message{Role: tree.RoleUser, TaskID: &task, Content: "task question", RetentionAllowed: true})
	a3 := f.put(store.Message{Role: tree.RoleAssistant, TaskID: &task, Content: "task answer", RetentionAllowed: true})
	synthetic := f.put(store.Message{Role: tree.RoleUser, TaskID: &task, Content: "synthetic", Synthetic: true, RetentionAllowed: true})
	a4 := f.put(store.Message{Role: tree.RoleAssistant, TaskID: &task, Content: "after synthetic", RetentionAllowed: true})
	u3 := f.put(store.Message{Role: tree.RoleUser, TaskID: &task, Content: "next task question", RetentionAllowed: true})
	a5 := f.put(store.Message{Role: tree.RoleAssistant, TaskID: &task, Content: "next task answer", RetentionAllowed: true})
	a6 := f.put(store.Message{Role: tree.RoleAssistant, Content: "applied", RetentionAllowed: true, AppliedUserIDs: []string{u1}})
	f.put(store.Message{Role: tree.RoleAssistant, ConversationID: tree.NewUUID(), Content: "other conversation", RetentionAllowed: true, ResponseTo: &u1})
	denied := f.put(store.Message{Role: tree.RoleUser, Content: "denied"})
	f.answer(denied, "answer to denied", true)
	missing := tree.NewUUID()

	msg := func(id, role string) tree.SourceMessage {
		return tree.SourceMessage{MessageID: id, Role: role, Sequence: f.seq[id], Text: f.text[id]}
	}
	src := func(id string, allowed bool, msgs ...tree.SourceMessage) tree.ExchangeSource {
		return tree.ExchangeSource{UserMessageID: id, ConversationID: &f.conv, Sequence: new(f.seq[id]), Allowed: allowed, Messages: msgs}
	}
	first := msg(u1, tree.RoleUser)
	first.Text = long[:60_000]
	gone := func(id string) tree.ExchangeSource {
		return tree.ExchangeSource{UserMessageID: id, Messages: []tree.SourceMessage{}}
	}
	want := []tree.ExchangeSource{
		src(u1, true, first, msg(a1, tree.RoleAssistant), msg(a6, tree.RoleAssistant)),
		src(u2, true, msg(u2, tree.RoleUser), msg(a3, tree.RoleAssistant), msg(a4, tree.RoleAssistant)),
		src(synthetic, false),
		src(u3, true, msg(u3, tree.RoleUser), msg(a5, tree.RoleAssistant)),
		src(denied, false),
		gone(missing),
		gone(a1),
		src(u1, true, first, msg(a1, tree.RoleAssistant), msg(a6, tree.RoleAssistant)),
	}
	got, err := f.s.ReadSources(f.ctx(), f.ws, []string{u1, u2, synthetic, u3, denied, missing, a1, u1})
	if err != nil {
		t.Fatalf("ReadSources: %v", err)
	}
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("ReadSources mismatch (-want +got):\n%s", diff)
	}

	// At most 16 answers are read, counted before retention filtering.
	g := newFixture(t, b)
	u := g.user("many answers")
	var answers []tree.SourceMessage
	for i := range 17 {
		a := g.answer(u, "answer "+strings.Repeat("!", i), i != 0)
		if i != 0 && i < 16 {
			answers = append(answers, tree.SourceMessage{MessageID: a, Role: tree.RoleAssistant, Sequence: g.seq[a], Text: g.text[a]})
		}
	}
	got, err = g.s.ReadSources(g.ctx(), g.ws, []string{u})
	if err != nil {
		t.Fatalf("ReadSources: %v", err)
	}
	if len(got) != 1 || len(got[0].Messages) != 16 {
		t.Fatalf("ReadSources(17 answers) = %+v, want the user message and 15 answers", got)
	}
	if diff := cmp.Diff(answers, got[0].Messages[1:]); diff != "" {
		t.Errorf("ReadSources answers mismatch (-want +got):\n%s", diff)
	}

	if _, err := f.s.ReadSources(f.ctx(), f.ws, []string{"not-a-uuid"}); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("ReadSources(bad id) error = %v, want ErrSchema", err)
	}
}

func testApplySuccess(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("I moved to Berlin in 2020")
	a1 := f.answer(u1, "Berlin is great", true)
	A, B := tree.NewUUID(), tree.NewUUID()
	at := attach(A, u1)
	at.Entities = []string{"Berlin", "2020"}
	res, _ := f.apply(u1, []tree.Op{
		createNode(A, "Berlin", nil), at,
		patch(A, fact("Lives in Berlin", u1, u1, "moved to Berlin"), fact("Assistant liked it", u1, a1, "is great")),
	}, nil)
	if res.Revisions[A] != 2 || res.Logged != 3 {
		t.Errorf("ApplyOps result = %+v, want revision 2 for %s and 3 log entries", res, A)
	}

	u2 := f.user("hi")
	noise := attach(A, u2)
	noise.Noise = true
	res, _ = f.apply(u2, []tree.Op{noise}, map[string]int{A: res.Revisions[A]})

	u3 := f.user("Paris trip next week")
	mention := attach(B, u3)
	mention.Mentions = []string{A}
	f.apply(u3, []tree.Op{createNode(B, "Paris", nil), mention}, map[string]int{A: res.Revisions[A]})

	s := f.snapshot()
	if diff := cmp.Diff([]string{u2}, s.Noise); diff != "" {
		t.Errorf("Noise mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string][]string{u1: {"Berlin", "2020"}, u3: {}}, s.Entities, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Entities mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{u1, u2, u3}, s.Processed); diff != "" {
		t.Errorf("Processed mismatch (-want +got):\n%s", diff)
	}
	if n := tree.ByID(s, A); n == nil || !cmp.Equal(n.Mentions, []string{u3}) || !cmp.Equal(n.Owners, []string{u1, u2}) {
		t.Errorf("node A = %+v, want owners [u1 u2] and mention u3", n)
	}
}

func testApplyRejections(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("the quick brown fox")
	u2 := f.user("jumps over the lazy dog")
	a2 := f.answer(u2, "an answer to two", true)
	synthetic := f.put(store.Message{Role: tree.RoleUser, Content: "synthetic", Synthetic: true, RetentionAllowed: true})
	A := tree.NewUUID()
	res, _ := f.apply(u1, []tree.Op{createNode(A, "Fox", nil), attach(A, u1)}, nil)
	rev := res.Revisions[A]
	title := tree.Op{Op: "set_title", NodeID: A, Title: "Renamed"}

	t.Run("stale_revision", func(t *testing.T) {
		f.t = t
		f.reject(u2, []tree.Op{title}, map[string]int{A: rev + 1}, store.ErrStaleRevision)
		f.reject(u2, []tree.Op{title}, map[string]int{tree.NewUUID(): 0}, store.ErrStaleRevision)
	})
	t.Run("invalid_source", func(t *testing.T) {
		f.t = t
		for _, id := range []string{a2, synthetic, tree.NewUUID()} {
			f.reject(id, []tree.Op{title}, nil, store.ErrInvalidSource)
		}
	})
	t.Run("invalid_evidence", func(t *testing.T) {
		f.t = t
		// a2 belongs to exchange u2, not u1.
		f.reject(u1, []tree.Op{patch(A, fact("x", u1, a2, "answer"))}, nil, store.ErrInvalidEvidence)
		f.reject(u1, []tree.Op{patch(A, fact("x", tree.NewUUID(), u1, "quick"))}, nil, store.ErrInvalidEvidence)
		f.reject(u1, []tree.Op{patch(A, fact("x", synthetic, synthetic, "synthetic"))}, nil, store.ErrInvalidEvidence)
	})
	t.Run("invalid_operation", func(t *testing.T) {
		f.t = t
		for _, c := range []struct {
			user string
			ops  []tree.Op
			code string
		}{
			{u2, []tree.Op{attach(tree.NewUUID(), u2)}, "attach_to_nonlive"},
			{u2, []tree.Op{attach(A, u1)}, "attach_foreign_exchange"},
			{u1, []tree.Op{patch(A, fact("x", u1, u1, "slow"))}, "quote_not_in_source"},
			{u2, []tree.Op{patch(A, fact("x", u2, u2, "lazy"))}, "invalid_or_future_evidence"},
			{u2, []tree.Op{drop(A)}, "drop_nonempty_node"},
		} {
			err := f.rejectErr(c.user, c.ops, nil, store.ErrInvalidOperation)
			if e, ok := errors.AsType[*tree.Error](err); !ok || e.Code != c.code {
				t.Errorf("ApplyOps(%s) error = %v, want *tree.Error %s", c.ops[0].Op, err, c.code)
			}
		}
	})
	t.Run("schema", func(t *testing.T) {
		f.t = t
		f.reject(u2, []tree.Op{{Op: "set_title", NodeID: A, Title: ""}}, nil, tree.ErrSchema)
		f.reject(u2, nil, nil, tree.ErrSchema)
		f.reject(u2, []tree.Op{{Op: "set_title", NodeID: "nope", Title: "x"}}, nil, tree.ErrSchema)
		if _, err := f.s.ApplyOps(f.ctx(), "nope", tree.ApplyRequest{UserMessageID: u2, Ops: []tree.Op{title}}); !errors.Is(err, tree.ErrSchema) {
			t.Errorf("ApplyOps(bad workspace) error = %v, want ErrSchema", err)
		}
	})
	f.t = t
	// The rejected batches left nothing behind: the next valid batch applies.
	f.apply(u2, []tree.Op{title}, map[string]int{A: rev})
}

func testQuoteRetention(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("public text here")
	kept := f.answer(u1, "kept answer", true)
	dropped := f.answer(u1, "dropped answer", false)
	A := tree.NewUUID()
	f.apply(u1, []tree.Op{createNode(A, "Text", nil), attach(A, u1)}, nil)

	f.reject(u1, []tree.Op{patch(A, fact("x", u1, dropped, "dropped"))}, nil, store.ErrInvalidEvidence)
	f.apply(u1, []tree.Op{patch(A, fact("x", u1, kept, "kept"))}, nil)

	// A user message whose retention is denied can be owned but not quoted.
	denied := f.put(store.Message{Role: tree.RoleUser, Content: "denied text"})
	f.apply(denied, []tree.Op{attach(A, denied)}, nil)
	f.reject(denied, []tree.Op{patch(A, fact("x", denied, denied, "denied"))}, nil, store.ErrInvalidEvidence)
	// Every quote of a batch is checked, including one a later op removes.
	f.reject(u1, []tree.Op{patch(A, fact("y", u1, u1, "missing")), {Op: "set_summary", NodeID: A, Facts: []tree.Fact{}}}, nil, store.ErrInvalidOperation)
}

func testDropNodeCascade(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("alpha beta gamma")
	A, B, C := tree.NewUUID(), tree.NewUUID(), tree.NewUUID()
	at := attach(A, u1)
	at.Mentions = []string{B}
	f.apply(u1, []tree.Op{
		createNode(A, "A", nil), createNode(B, "B", nil), createNode(C, "C", nil), at,
		link(B, A, tree.LinkReference, ev(u1, u1, "alpha")), link(A, B, tree.LinkBranch, ev(u1, u1, "beta")),
		merge(C, B),
	}, nil)
	u2 := f.user("drop it")
	f.apply(u2, []tree.Op{drop(B)}, nil)
	s := f.snapshot()
	if len(s.Nodes) != 1 || s.Nodes[0].ID != A || len(s.Links) != 0 {
		t.Errorf("after drop_node: nodes %v, links %v; want only node A and no links", s.Nodes, s.Links)
	}
}

func testMergeLinks(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("one two three four")
	A, B, C, D, E := tree.NewUUID(), tree.NewUUID(), tree.NewUUID(), tree.NewUUID(), tree.NewUUID()
	e := ev(u1, u1, "two")
	f.apply(u1, []tree.Op{
		createNode(A, "A", nil), createNode(B, "B", nil), createNode(C, "C", nil), createNode(D, "D", nil), createNode(E, "E", &A),
		attach(A, u1),
		link(A, C, tree.LinkBranch, e), link(C, A, tree.LinkPartOf, e), link(A, B, tree.LinkReference, e),
		link(B, D, tree.LinkReference, e), link(D, A, tree.LinkReference, ev(u1, u1, "four")),
	}, nil)
	u2 := f.user("merge them")
	f.apply(u2, []tree.Op{merge(A, B)}, nil)
	s := f.snapshot()
	for _, l := range s.Links {
		if l.From == A || l.To == A {
			t.Errorf("link %+v still points at the merged node", l)
		}
	}
	if len(s.Links) != 3 {
		t.Errorf("links = %+v, want B->C branch, C->B part_of and one B-D reference", s.Links)
	}
	if n := tree.ByID(s, E); n == nil || n.ParentID == nil || *n.ParentID != B {
		t.Errorf("child E = %+v, want parent B", n)
	}
}

func testDescendantDepth(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("root")
	R, A, B, C, X := tree.NewUUID(), tree.NewUUID(), tree.NewUUID(), tree.NewUUID(), tree.NewUUID()
	f.apply(u1, []tree.Op{createNode(R, "R", nil), createNode(A, "A", &R), createNode(B, "B", &A), createNode(C, "C", &B), attach(R, u1)}, nil)
	before := f.snapshot()
	u2 := f.user("move")
	f.apply(u2, []tree.Op{setParent(A, nil)}, nil)
	u3 := f.user("move again")
	f.apply(u3, []tree.Op{createNode(X, "X", nil), setParent(A, &X)}, nil)
	s := f.snapshot()
	for id, depth := range map[string]int{X: 0, A: 1, B: 2, C: 3} {
		n := tree.ByID(s, id)
		if n == nil || n.Depth != depth {
			t.Errorf("node %s = %+v, want depth %d", id, n, depth)
			continue
		}
		// B and C were not changed by an op: only their depth moved.
		if old := tree.ByID(before, id); old != nil && id != A && n.Revision != old.Revision {
			t.Errorf("node %s revision %d -> %d, want unchanged", id, old.Revision, n.Revision)
		}
	}
}

func testOpsAppendOnly(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("log me")
	synthetic := f.put(store.Message{Role: tree.RoleUser, Content: "synthetic", Synthetic: true})
	A := tree.NewUUID()
	f.apply(u1, []tree.Op{createNode(A, "A", nil), attach(A, u1)}, nil)
	rows, s := f.ops(), f.snapshot()
	for _, q := range []string{
		"UPDATE knowledge_ops SET op='x' WHERE workspace_id='" + f.ws + "'",
		"DELETE FROM knowledge_ops WHERE workspace_id='" + f.ws + "'",
		"INSERT INTO knowledge_node_members(workspace_id,node_id,user_message_id,role) VALUES('" + f.ws + "','" + A + "','" + synthetic + "','mention')",
	} {
		if err := b.Exec(f.ctx(), q); err == nil {
			t.Errorf("Exec(%s) succeeded, want the schema to reject it", q)
		}
	}
	if diff := cmp.Diff(rows, f.ops()); diff != "" {
		t.Errorf("op rows changed (-before +after):\n%s", diff)
	}
	if diff := cmp.Diff(s, f.snapshot()); diff != "" {
		t.Errorf("snapshot changed (-before +after):\n%s", diff)
	}
}
