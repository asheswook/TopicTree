package storetest

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// testRandomBatches is the round-trip property: for random batches (and
// forgets) built from every op kind, applying through the store and reading
// the snapshot back gives exactly the pure result. Batches the pure core
// rejects are sent too, and must be rejected with the same code.
func testRandomBatches(t *testing.T, b Backend) {
	for _, seed := range []uint64{1, 2, 3} {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			g := &generator{f: newFixture(t, b), rnd: rand.New(rand.NewPCG(seed, 0)), answers: map[string]string{}, kinds: map[string]int{}}
			g.run(60)
		})
	}
}

type generator struct {
	f       *fixture
	rnd     *rand.Rand
	answers map[string]string // user message -> assistant answer
	words   int
	applied int
	refused int
	kinds   map[string]int // op kinds of applied batches
}

// uuid is a v4 UUID drawn from the generator's source, so a seed always
// builds the same batches.
func (g *generator) uuid() string {
	b := make([]byte, 16)
	for i := range b {
		b[i] = byte(g.rnd.Uint32())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (g *generator) run(steps int) {
	t := g.f.t
	for step := range steps {
		u := g.exchange()
		prev := g.f.snapshot()
		ops := g.batch(prev, u)
		if _, err := g.f.pure(prev, u, ops); err != nil {
			e, ok := errors.AsType[*tree.Error](err)
			if !ok {
				t.Fatalf("step %d: generator built an out-of-schema batch: %v", step, err)
			}
			got := g.f.rejectErr(u, ops, nil, store.ErrInvalidOperation)
			if ge, ok := errors.AsType[*tree.Error](got); !ok || ge.Code != e.Code {
				t.Errorf("step %d: store error %v, pure error %v", step, got, err)
			}
			g.refused++
			ops = g.fallback(prev, u)
		}
		g.f.apply(u, ops, g.expected(prev, ops))
		g.applied++
		for _, op := range ops {
			g.kinds[op.Op]++
		}
		if step%7 == 6 {
			g.forget(g.f.snapshot())
		}
	}
	if g.refused == 0 || g.applied < steps {
		t.Errorf("generator applied %d and refused %d batches; want both paths exercised", g.applied, g.refused)
	}
	for _, kind := range []string{"create_node", "attach", "patch_summary", "set_summary", "add_link", "merge", "set_parent", "set_title", "set_kind", "set_status", "create_parent"} {
		if g.kinds[kind] == 0 {
			t.Errorf("no applied batch had a %s op (applied kinds: %v)", kind, g.kinds)
		}
	}
	t.Logf("applied %d, refused %d, kinds %v", g.applied, g.refused, g.kinds)
}

// exchange stores a new user message, usually with an answer.
func (g *generator) exchange() string {
	words := make([]string, 6)
	for i := range words {
		g.words++
		words[i] = fmt.Sprintf("w%d", g.words)
	}
	u := g.f.put(store.Message{ID: g.uuid(), Role: tree.RoleUser, Content: strings.Join(words, " "), RetentionAllowed: true})
	if g.rnd.IntN(3) > 0 {
		g.answers[u] = g.f.put(store.Message{ID: g.uuid(), Role: tree.RoleAssistant, Content: "re " + strings.Join(words[2:], " "), RetentionAllowed: true, ResponseTo: &u})
	}
	return u
}

func (g *generator) pick(xs []string) string { return xs[g.rnd.IntN(len(xs))] }

func liveIDs(s tree.Snapshot) []string {
	var out []string
	for _, n := range tree.Live(s) {
		out = append(out, n.ID)
	}
	return out
}

// evidence quotes one word of a processed exchange's user message or answer.
func (g *generator) evidence(s tree.Snapshot) (tree.Evidence, bool) {
	if len(s.Processed) == 0 {
		return tree.Evidence{}, false
	}
	u := g.pick(s.Processed)
	msg := u
	if a, ok := g.answers[u]; ok && g.rnd.IntN(2) == 0 {
		msg = a
	}
	words := strings.Fields(g.f.text[msg])
	return ev(u, msg, g.pick(words)), true
}

func (g *generator) facts(s tree.Snapshot, n int) []tree.Fact {
	out := []tree.Fact{}
	for i := range n {
		e, ok := g.evidence(s)
		if !ok {
			break
		}
		out = append(out, tree.Fact{Text: fmt.Sprint("fact ", g.words, i), Evidence: []tree.Evidence{e}})
	}
	return out
}

// batch builds 1 to 4 random ops, usually including the attach of u.
func (g *generator) batch(s tree.Snapshot, u string) []tree.Op {
	var ops []tree.Op
	live := liveIDs(s)
	var created []string
	if g.rnd.IntN(4) > 0 || len(live) == 0 {
		id := g.uuid()
		var parent *string
		if len(live) > 0 && g.rnd.IntN(2) == 0 {
			parent = new(g.pick(live))
		}
		ops = append(ops, createNode(id, fmt.Sprint("node ", g.words), parent))
		created = append(created, id)
	}
	nodes := append(slices.Clone(live), created...)
	if g.rnd.IntN(5) > 0 {
		at := attach(g.pick(nodes), u)
		at.Noise = g.rnd.IntN(6) == 0
		if !at.Noise {
			at.Entities = []string{fmt.Sprint("E", g.rnd.IntN(5)), fmt.Sprint("E", g.rnd.IntN(5))}
			if len(nodes) > 1 && g.rnd.IntN(2) == 0 {
				at.Mentions = []string{g.pick(nodes)}
			}
		}
		ops = append(ops, at)
	}
	for range g.rnd.IntN(3) + 1 {
		if op, ok := g.randomOp(s, nodes); ok {
			ops = append(ops, op)
		}
	}
	return ops
}

func (g *generator) randomOp(s tree.Snapshot, nodes []string) (tree.Op, bool) {
	if len(nodes) == 0 {
		return tree.Op{}, false
	}
	n := g.pick(nodes)
	switch g.rnd.IntN(12) {
	case 0, 1:
		op := patch(n, g.facts(s, g.rnd.IntN(3)+1)...)
		if cur := tree.ByID(s, n); cur != nil && len(cur.Summary) > 0 && g.rnd.IntN(3) == 0 {
			op.Remove = []int{g.rnd.IntN(len(cur.Summary))}
		}
		op.Aliases = []string{fmt.Sprint("alias ", g.rnd.IntN(4))}
		return op, true
	case 2:
		return tree.Op{Op: "set_summary", NodeID: n, Facts: g.facts(s, g.rnd.IntN(3))}, true
	case 3, 4:
		e, ok := g.evidence(s)
		if !ok {
			return tree.Op{}, false
		}
		kinds := []tree.LinkKind{tree.LinkBranch, tree.LinkPartOf, tree.LinkReference, tree.LinkReference, tree.LinkGoverns}
		l := link(n, g.pick(nodes), kinds[g.rnd.IntN(len(kinds))], e)
		l.Confidence = float64(g.rnd.IntN(11)) / 10
		return l, true
	case 5:
		return merge(n, g.pick(nodes)), true
	case 6:
		var parent *string
		if g.rnd.IntN(3) > 0 {
			parent = new(g.pick(nodes))
		}
		return setParent(n, parent), true
	case 7:
		return tree.Op{Op: "set_title", NodeID: n, Title: fmt.Sprint("title ", g.rnd.IntN(100)), Aliases: []string{"x"}}, true
	case 8:
		kinds := []tree.NodeKind{tree.NodeTopic, tree.NodeRule, tree.NodeEvent}
		return tree.Op{Op: "set_kind", NodeID: n, Kind: string(kinds[g.rnd.IntN(3)])}, true
	case 9:
		status := tree.NodeActive
		if g.rnd.IntN(2) == 0 {
			status = tree.NodeArchived
		}
		return tree.Op{Op: "set_status", NodeID: n, Status: status}, true
	case 10:
		return drop(n), true
	default:
		return tree.Op{Op: "create_parent", ID: g.uuid(), MemberIDs: []string{n, g.pick(nodes)}, Title: "parent", Facts: g.facts(s, 1)}, true
	}
}

// fallback is a batch that always applies: a new node owning u.
func (g *generator) fallback(_ tree.Snapshot, u string) []tree.Op {
	id := g.uuid()
	return []tree.Op{createNode(id, "fallback", nil), attach(id, u)}
}

// expected names the current revision of up to two nodes the batch uses.
func (g *generator) expected(s tree.Snapshot, ops []tree.Op) map[string]int {
	out := map[string]int{}
	for _, op := range ops {
		for _, id := range []string{op.NodeID, op.From, op.Into} {
			if n := tree.ByID(s, id); n != nil && len(out) < 2 {
				out[id] = n.Revision
			}
		}
	}
	return out
}

func (g *generator) forget(prev tree.Snapshot) {
	t := g.f.t
	if len(prev.Processed) == 0 {
		return
	}
	targets := []string{g.pick(prev.Processed)}
	want, err := tree.ForgetExchanges(prev, targets)
	if err != nil {
		t.Fatalf("pure ForgetExchanges: %v", err)
	}
	logged := len(g.f.ops())
	got, err := g.f.s.Forget(g.f.ctx(), g.f.ws, targets)
	if err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if diff := cmp.Diff(store.ForgetResult{Touched: want.Touched, Removed: tree.Unique(want.Removed)}, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Forget result mismatch (-want +got):\n%s", diff)
	}
	g.f.checkSnapshot(prev, want.State)
	rows := g.f.ops()[logged:]
	if len(rows) != 1 {
		t.Fatalf("Forget wrote %d op rows, want 1", len(rows))
	}
	before, after := store.ForgetImages(prev, want, targets)
	checkOpRow(t, rows[0], "forget", nil, before, after)
}
