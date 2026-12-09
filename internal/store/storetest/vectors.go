package storetest

import (
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// unit returns a vector with x on axis 0 and y on axis 1.
func unit(x, y float64) []float64 {
	v := make([]float64, tree.KnowledgeEmbeddingDimensions)
	v[0], v[1] = x, y
	return v
}

// angle returns the unit vector at deg degrees in the plane of axes 0 and 1.
func angle(deg float64) []float64 {
	r := deg * math.Pi / 180
	return unit(math.Cos(r), math.Sin(r))
}

// embedded is what SetEmbeddings reports.
type embedded struct{ Stored, Stale []string }

func (f *fixture) embed(items ...store.NodeVector) embedded {
	f.t.Helper()
	stored, stale, err := f.s.SetEmbeddings(f.ctx(), items)
	if err != nil {
		f.t.Fatalf("SetEmbeddings: %v", err)
	}
	return embedded{stored, stale}
}

func (f *fixture) item(id string, v []float64) store.NodeVector {
	f.t.Helper()
	n := f.snapshot().Node(id)
	if n == nil {
		f.t.Fatalf("node %s not found", id)
	}
	return store.NodeVector{NodeID: id, SHA256: tree.SHA256Hex(tree.EmbedText(*n)), Vector: v}
}

func testEmbeddings(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("embed me")
	A, B, C := tree.NewUUID(), tree.NewUUID(), tree.NewUUID()
	f.apply(u1, []tree.Op{createNode(A, "A", nil), createNode(B, "B", nil), createNode(C, "C", nil), attach(A, u1), merge(C, A)}, nil)

	v := make([]float64, tree.KnowledgeEmbeddingDimensions)
	for i := range v {
		v[i] = 0.1 + float64(i)/7 - 1e-9
	}
	itemA, itemB, itemC := f.item(A, v), f.item(B, unit(1, 0)), f.item(C, unit(0, 1))
	wrong := itemB
	wrong.SHA256 = tree.SHA256Hex("old text")
	missing := store.NodeVector{NodeID: tree.NewUUID(), SHA256: itemA.SHA256, Vector: v}
	version := f.version()
	res := f.embed(itemA, wrong, itemC, missing)
	want := embedded{Stored: []string{A}, Stale: []string{B, C, missing.NodeID}}
	if diff := cmp.Diff(want, res); diff != "" {
		t.Errorf("SetEmbeddings mismatch (-want +got):\n%s", diff)
	}
	if v := f.version(); v != version {
		t.Errorf("TreeVersion moved %q -> %q on SetEmbeddings, want unchanged", version, v)
	}
	if n := f.snapshot().Node(A); n == nil || n.EmbeddedSHA256 == nil || *n.EmbeddedSHA256 != itemA.SHA256 {
		t.Errorf("node A = %+v, want embedded_sha256 %s", n, itemA.SHA256)
	}

	// Stored values are float32, read back as their shortest decimal.
	got, err := f.s.ReadVectors(f.ctx(), nil)
	if err != nil {
		t.Fatalf("ReadVectors: %v", err)
	}
	stored, err := store.StoreVector(v)
	if err != nil {
		t.Fatalf("StoreVector: %v", err)
	}
	wantVec := []store.StoredVector{{ID: A, SHA256: itemA.SHA256, Vector: store.ReadVector(stored)}}
	if diff := cmp.Diff(wantVec, got); diff != "" {
		t.Errorf("ReadVectors mismatch (-want +got):\n%s", diff)
	}
	if got[0].Vector[0] != 0.1 {
		t.Errorf("ReadVectors element 0 = %v, want 0.1 (float32 of 0.1-1e-9, printed shortest)", got[0].Vector[0])
	}

	f.embed(itemB)
	for _, c := range []struct {
		ids  []string
		want []string
	}{{nil, sorted(A, B)}, {[]string{}, nil}, {[]string{B, C, tree.NewUUID()}, []string{B}}} {
		got, err := f.s.ReadVectors(f.ctx(), c.ids)
		if err != nil {
			t.Fatalf("ReadVectors(%v): %v", c.ids, err)
		}
		var gotIDs []string
		for _, v := range got {
			gotIDs = append(gotIDs, v.ID)
		}
		if diff := cmp.Diff(c.want, gotIDs, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("ReadVectors(%v) ids mismatch (-want +got):\n%s", c.ids, diff)
		}
	}

	// After the text changes, the old vector stays but a new one for the old
	// hash is stale.
	u2 := f.user("rename")
	f.apply(u2, []tree.Op{{Op: tree.OpSetTitle, NodeID: B, Title: "B2"}}, nil)
	if res := f.embed(itemB); !cmp.Equal(res.Stale, []string{B}) {
		t.Errorf("SetEmbeddings(old hash) = %+v, want B stale", res)
	}

	for _, bad := range [][]float64{unit(1, 0)[:10], unit(math.NaN(), 0), unit(math.Inf(1), 0), unit(1e39, 0)} {
		item := f.item(A, bad)
		if _, _, err := f.s.SetEmbeddings(f.ctx(), []store.NodeVector{item}); err == nil {
			t.Errorf("SetEmbeddings(bad vector %v...) succeeded, want an error", bad[:2])
		}
	}
	if _, _, err := f.s.SetEmbeddings(f.ctx(), []store.NodeVector{{NodeID: "x", Vector: v}}); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("SetEmbeddings(bad id) error = %v, want ErrSchema", err)
	}
}

func sorted(xs ...string) []string {
	slices.Sort(xs)
	return xs
}

// testDenseSearch uses few, well separated vectors, where HNSW with
// ef_search 100 is exact, so both stores must give the same ranking.
func testDenseSearch(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("search")
	ids := ids(7)
	var ops []tree.Op
	for i, id := range ids {
		ops = append(ops, createNode(id, "node "+string(rune('a'+i)), nil))
	}
	ops = append(ops, attach(ids[0], u1), merge(ids[6], ids[0]))
	f.apply(u1, ops, nil)
	// ids[1] and ids[2] share a vector: a tie broken by id. ids[5] has no
	// vector; ids[6] is merged, so SetEmbeddings refuses it.
	degrees := map[string]float64{ids[0]: 10, ids[1]: 30, ids[2]: 30, ids[3]: 60, ids[4]: 170}
	var items []store.NodeVector
	for _, id := range ids[:5] {
		items = append(items, f.item(id, angle(degrees[id])))
	}
	items = append(items, f.item(ids[6], angle(0)))
	if res := f.embed(items...); len(res.Stored) != 5 || !cmp.Equal(res.Stale, []string{ids[6]}) {
		t.Fatalf("SetEmbeddings = %+v, want 5 stored and the merged node stale", res)
	}
	query := angle(0)
	want := []string{ids[0], ids[1], ids[2], ids[3], ids[4]}
	for _, limit := range []int{48, 3, 0} {
		got, err := f.s.DenseSearch(f.ctx(), query, limit)
		if err != nil {
			t.Fatalf("DenseSearch: %v", err)
		}
		w := want[:min(limit, len(want))]
		var gotIDs []string
		for _, h := range got {
			gotIDs = append(gotIDs, h.ID)
		}
		if diff := cmp.Diff(w, gotIDs, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("DenseSearch(limit %d) ids mismatch (-want +got):\n%s", limit, diff)
		}
		for _, h := range got {
			if s := math.Cos(degrees[h.ID] * math.Pi / 180); math.Abs(h.Score-s) > 1e-6 {
				t.Errorf("DenseSearch score of %s = %v, want %v", h.ID, h.Score, s)
			}
		}
	}
	// Exact ties at the same distance are ordered by id.
	got, err := f.s.DenseSearch(f.ctx(), angle(30), 2)
	if err != nil {
		t.Fatalf("DenseSearch: %v", err)
	}
	if len(got) != 2 || got[0].ID != ids[1] || got[1].ID != ids[2] || got[0].Score != got[1].Score {
		t.Errorf("DenseSearch(tie) = %+v, want %s then %s with equal scores", got, ids[1], ids[2])
	}
	// Another workspace's vectors are never returned.
	g := newFixture(t, b)
	if got, err := g.s.DenseSearch(g.ctx(), query, 48); err != nil || len(got) != 0 {
		t.Errorf("DenseSearch(other workspace) = %v, %v; want no hits", got, err)
	}
	if _, err := f.s.DenseSearch(f.ctx(), query[:3], 48); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("DenseSearch(short vector) error = %v, want ErrSchema", err)
	}
	// A zero vector has no cosine: upstream's finite() parse rejects the row.
	if _, err := f.s.DenseSearch(f.ctx(), unit(0, 0), 48); err == nil {
		t.Errorf("DenseSearch(zero query) succeeded, want an error for the NaN scores")
	}
}
