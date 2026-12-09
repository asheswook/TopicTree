package tree

import (
	"math"
	"slices"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree/bm25"
)

// Vec returns the vector of a node, or nil when it has none. A non-nil empty
// vector counts as present (an empty array is truthy upstream).
type Vec func(id string) []float64

// DescentOptions overrides Descend's defaults; nil fields use them.
type DescentOptions struct {
	Theta0 *float64
	Top    *int
}

// DescentScore is one node reached by Descend.
type DescentScore struct {
	ID    string  `json:"id"`
	Depth int     `json:"depth"`
	Cos   float64 `json:"cos"`
}

// Descend walks down from the virtual root: the best two top-level nodes, then
// the best child at each level, while cosine >= Theta(depth). It returns the
// top (default 3) reached nodes by cosine.
func Descend(s Snapshot, query []float64, vec Vec, opts ...DescentOptions) []DescentScore {
	opt := optional(opts, DescentOptions{})
	threshold, top := valueOr(opt.Theta0, Theta0), valueOr(opt.Top, 3)
	tops := []Node{}
	for _, n := range Live(s) {
		if n.ParentID == nil {
			tops = append(tops, n)
		}
	}
	compare := func(a, b DescentScore) int {
		if order := descendingScore(a.Cos, b.Cos); order != 0 {
			return order
		}
		return jsstr.CompareIDs(a.ID, b.ID)
	}
	out := []DescentScore{}
	index := map[string]int{}
	var walk func([]Node, int)
	walk = func(level []Node, depth int) {
		scored := make([]DescentScore, 0, len(level))
		for _, n := range level {
			if v := vec(n.ID); v != nil {
				scored = append(scored, DescentScore{ID: n.ID, Depth: n.Depth, Cos: Cosine(query, v)})
			}
		}
		slices.SortStableFunc(scored, compare)
		beam := 1
		if depth == 0 {
			beam = 2
		}
		for _, x := range sliceEnd(scored, beam) {
			if x.Cos < Theta(depth, threshold) {
				break
			}
			if i, exists := index[x.ID]; exists {
				out[i] = x
			} else {
				index[x.ID] = len(out)
				out = append(out, x)
			}
			walk(Children(s, x.ID), depth+1)
		}
	}
	walk(tops, 0)
	slices.SortStableFunc(out, compare)
	return sliceEnd(out, top)
}

// TitleOverlap is the Jaccard similarity of the title+alias token sets.
func TitleOverlap(a, b Node) float64 {
	words := func(n Node) map[string]bool {
		out := map[string]bool{}
		for _, t := range bm25.Tokens(strings.Join(append([]string{n.Title}, n.Aliases...), " ")) {
			out[t] = true
		}
		return out
	}
	x, y := words(a), words(b)
	if len(x) == 0 || len(y) == 0 {
		return 0
	}
	inter := 0
	for t := range x {
		if y[t] {
			inter++
		}
	}
	return float64(inter) / float64(len(x)+len(y)-inter)
}

// PairScore scores a candidate pair of nodes.
type PairScore struct {
	A       string   `json:"a"`
	B       string   `json:"b"`
	Cos     float64  `json:"cos"`
	Overlap float64  `json:"overlap"`
	Shared  []string `json:"shared"`
	Score   float64  `json:"score"`
}

func pairScore(a, b Node, va, vb []float64) PairScore {
	shared, overlap, cos := SharedEntities(a.Entities, b.Entities), TitleOverlap(a, b), Cosine(va, vb)
	return PairScore{A: a.ID, B: b.ID, Cos: cos, Overlap: overlap, Shared: shared, Score: MergeScore(cos, overlap, len(shared))}
}

func comparableNodes(s Snapshot, a, b Node) bool {
	return a.ID != b.ID && (a.Kind == NodeRule) == (b.Kind == NodeRule) && !Related(s, a.ID, b.ID)
}

// MergeCandidates scores the touched node against every other comparable live
// node and returns merge candidates by score. strict overrides MergeCos.
func MergeCandidates(s Snapshot, touchedID string, vec Vec, strict ...float64) []PairScore {
	out := []PairScore{}
	t, vt := ByID(s, touchedID), vec(touchedID)
	if t == nil || t.Status == NodeMerged || vt == nil {
		return out
	}
	for _, o := range Live(s) {
		vo := vec(o.ID)
		if vo == nil || !comparableNodes(s, *t, o) {
			continue
		}
		p := pairScore(*t, o, vt, vo)
		if IsMergeCandidate(p.Cos, len(p.Shared), optional(strict, MergeCos)) {
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b PairScore) int { return descendingScore(a.Score, b.Score) })
	return out
}

// SweepPairs returns every comparable live pair with cosine >= threshold
// (default SweepCos), by score.
func SweepPairs(s Snapshot, vec Vec, threshold ...float64) []PairScore {
	minCos := optional(threshold, SweepCos)
	ns, out := Live(s), []PairScore{}
	for i, a := range ns {
		for _, b := range ns[i+1:] {
			va, vb := vec(a.ID), vec(b.ID)
			if va == nil || vb == nil || !comparableNodes(s, a, b) {
				continue
			}
			p := pairScore(a, b, va, vb)
			if p.Cos >= minCos {
				out = append(out, p)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b PairScore) int { return descendingScore(a.Score, b.Score) })
	return out
}

// PairKey is the order-independent key of a node pair.
func PairKey(a, b string) string {
	if jsstr.CompareUTF16(a, b) > 0 {
		a, b = b, a
	}
	return a + "|" + b
}

// RevisionSum adds the revisions of a and b (0 for a missing node).
func RevisionSum(s Snapshot, a, b string) int {
	total := 0
	if n := ByID(s, a); n != nil {
		total += n.Revision
	}
	if n := ByID(s, b); n != nil {
		total += n.Revision
	}
	return total
}

// AskedRecently reports whether the caller's rejection memo holds the pair and
// the two nodes have gained fewer than gap (default 3) revisions since.
func AskedRecently(s Snapshot, memo map[string]int, kind, a, b string, gap ...int) bool {
	prior, exists := memo[kind+":"+PairKey(a, b)]
	return exists && RevisionSum(s, a, b)-prior < optional(gap, 3)
}

// Remember records a rejected pair in the caller's memo.
func Remember(s Snapshot, memo map[string]int, kind, a, b string) {
	memo[kind+":"+PairKey(a, b)] = RevisionSum(s, a, b)
}

// AgglomerateOptions bounds Agglomerate; nil fields are unset.
type AgglomerateOptions struct {
	K       *int
	MinSim  *float64
	MaxSize *int
}

// Agglomerate clusters vector indexes with average linkage. It stops at K
// clusters or when the best linkage is below MinSim, and skips merges larger
// than MaxSize. Ties keep the first pair in cluster order.
func Agglomerate(vecs [][]float64, opts ...AgglomerateOptions) [][]int {
	opt := optional(opts, AgglomerateOptions{})
	sim := make([][]float64, len(vecs))
	clusters := make([][]int, len(vecs))
	for i, a := range vecs {
		sim[i] = make([]float64, len(vecs))
		clusters[i] = []int{i}
		for j, b := range vecs {
			if i == j {
				sim[i][j] = 1
			} else {
				sim[i][j] = Cosine(a, b)
			}
		}
	}
	avg := func(a, b []int) float64 {
		total := 0.0
		for _, i := range a {
			for _, j := range b {
				total += sim[i][j]
			}
		}
		return total / float64(len(a)*len(b))
	}
	for opt.K == nil || len(clusters) > *opt.K {
		best, bi, bj := math.Inf(-1), -1, -1
		for i, a := range clusters {
			for j := i + 1; j < len(clusters); j++ {
				b := clusters[j]
				if opt.MaxSize != nil && len(a)+len(b) > *opt.MaxSize {
					continue
				}
				if v := avg(a, b); v > best {
					best, bi, bj = v, i, j
				}
			}
		}
		if bi < 0 || (opt.MinSim != nil && best < *opt.MinSim) {
			break
		}
		merged := slices.Concat(clusters[bi], clusters[bj])
		slices.Sort(merged)
		clusters = slices.Delete(clusters, bj, bj+1)
		clusters = append(slices.Delete(clusters, bi, bi+1), merged)
	}
	slices.SortStableFunc(clusters, func(a, b []int) int { return a[0] - b[0] })
	return clusters
}

func vectorAt(vecs [][]float64, i int) []float64 {
	if i < 0 || i >= len(vecs) {
		return nil
	}
	return vecs[i]
}

// MeanLinkage is the mean pairwise cosine of the indexed vectors, or 1.
func MeanLinkage(vecs [][]float64, idx []int) float64 {
	var total float64
	count := 0
	for a, i := range idx {
		for _, j := range idx[a+1:] {
			total += Cosine(vectorAt(vecs, i), vectorAt(vecs, j))
			count++
		}
	}
	if count == 0 {
		return 1
	}
	return total / float64(count)
}

// Silhouette is the mean silhouette coefficient with cosine distance.
func Silhouette(vecs [][]float64, clusters [][]int) float64 {
	dist := func(i, j int) float64 { return 1 - Cosine(vectorAt(vecs, i), vectorAt(vecs, j)) }
	var total float64
	n := 0
	for ci, c := range clusters {
		for _, i := range c {
			n++
			if len(c) < 2 {
				continue
			}
			a := 0.0
			for _, j := range c {
				if j != i {
					a += dist(i, j)
				}
			}
			a /= float64(len(c) - 1)
			b := math.Inf(1)
			for oi, o := range clusters {
				if oi == ci || len(o) == 0 {
					continue
				}
				sum := 0.0
				for _, j := range o {
					sum += dist(i, j)
				}
				mean := sum / float64(len(o))
				if math.IsNaN(mean) || mean < b {
					b = mean
				}
			}
			m := math.Max(a, b)
			if !math.IsNaN(a) && m > 0 && !math.IsInf(b, 0) {
				total += (b - a) / m
			}
		}
	}
	if n == 0 {
		return 0
	}
	return total / float64(n)
}

// ClusterGap is mean intra-cluster cosine minus mean inter-cluster cosine.
func ClusterGap(vecs [][]float64, clusters [][]int) float64 {
	var intra, inter float64
	var ni, nx int
	for ci, c := range clusters {
		for _, i := range c {
			for oi, o := range clusters {
				for _, j := range o {
					if (ci == oi && j <= i) || (ci != oi && j < i) {
						continue
					}
					sc := Cosine(vectorAt(vecs, i), vectorAt(vecs, j))
					if ci == oi {
						intra += sc
						ni++
					} else {
						inter += sc
						nx++
					}
				}
			}
		}
	}
	if ni > 0 {
		intra /= float64(ni)
	}
	if nx > 0 {
		inter /= float64(nx)
	}
	return intra - inter
}

// SplitOptions overrides ProposeSplit's defaults; nil fields use them.
type SplitOptions struct {
	MinSize       *int
	MinSilhouette *float64
	MinGap        *float64
	Ks            []int
}

// SplitProposal is a proposed partition of a node's exchanges.
type SplitProposal struct {
	K          int     `json:"k"`
	Clusters   [][]int `json:"clusters"`
	Silhouette float64 `json:"silhouette"`
	Gap        float64 `json:"gap"`
}

// ProposeSplit tries k=2..3 average-linkage clusters of at least MinSize
// members (smaller clusters are folded into the closest big one) and returns
// the best by silhouette that passes the gap and silhouette gates, or nil.
func ProposeSplit(vecs [][]float64, opts ...SplitOptions) *SplitProposal {
	opt := optional(opts, SplitOptions{})
	minSize, minSil, minGap := valueOr(opt.MinSize, 3), valueOr(opt.MinSilhouette, 0.1), valueOr(opt.MinGap, 0.08)
	ks := opt.Ks
	if ks == nil {
		ks = []int{2, 3}
	}
	var best *SplitProposal
	for _, k := range ks {
		if len(vecs) < k*minSize {
			continue
		}
		raw := Agglomerate(vecs, AgglomerateOptions{K: &k})
		big := [][]int{}
		for _, c := range raw {
			if len(c) >= minSize {
				big = append(big, c)
			}
		}
		if len(big) < 2 {
			continue
		}
		clusters := make([][]int, len(big))
		for i, c := range big {
			clusters[i] = slices.Clone(c)
		}
		for _, small := range raw {
			if len(small) >= minSize {
				continue
			}
			for _, i := range small {
				bc, bs := 0, math.Inf(-1)
				for ci, c := range big {
					sum := 0.0
					for _, j := range c {
						sum += Cosine(vecs[i], vecs[j])
					}
					if score := sum / float64(len(c)); score > bs {
						bc, bs = ci, score
					}
				}
				clusters[bc] = append(clusters[bc], i)
			}
		}
		for _, c := range clusters {
			slices.Sort(c)
		}
		sil, gap := Silhouette(vecs, clusters), ClusterGap(vecs, clusters)
		if gap >= minGap && (best == nil || sil > best.Silhouette) {
			best = &SplitProposal{K: len(clusters), Clusters: clusters, Silhouette: sil, Gap: gap}
		}
	}
	if best != nil && best.Silhouette >= minSil {
		return best
	}
	return nil
}

// ParentClusterOptions overrides ParentClusters' defaults; nil fields use them.
type ParentClusterOptions struct {
	MinSim  *float64
	MaxSize *int
}

// ParentClusters groups top-level non-rule nodes with vectors into clusters of
// 2..MaxSize members whose mean linkage reaches MinSim (RAPTOR-like).
func ParentClusters(s Snapshot, vec Vec, opts ...ParentClusterOptions) [][]string {
	opt := optional(opts, ParentClusterOptions{})
	minSim, maxSize := valueOr(opt.MinSim, ParentCos), valueOr(opt.MaxSize, 5)
	tops := []string{}
	for _, n := range Live(s) {
		if n.ParentID == nil && n.Kind != NodeRule && vec(n.ID) != nil {
			tops = append(tops, n.ID)
		}
	}
	out := [][]string{}
	if len(tops) < 2 {
		return out
	}
	vecs := make([][]float64, len(tops))
	for i, id := range tops {
		vecs[i] = vec(id)
	}
	for _, c := range Agglomerate(vecs, AgglomerateOptions{MinSim: &minSim, MaxSize: &maxSize}) {
		if len(c) >= 2 && len(c) <= maxSize && MeanLinkage(vecs, c) >= minSim {
			ids := make([]string, len(c))
			for i, idx := range c {
				ids[i] = tops[idx]
			}
			out = append(out, ids)
		}
	}
	return out
}

// LinkPair is a candidate link and the kinds it may take.
type LinkPair struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
	KindOptions []LinkKind `json:"kind_options"`
	Shared      []string   `json:"shared"`
	Cos         float64    `json:"cos"`
}

// HasLink reports a link between a and b in either direction.
func HasLink(s Snapshot, a, b string) bool {
	for _, l := range s.Links {
		if (l.From == a && l.To == b) || (l.From == b && l.To == a) {
			return true
		}
	}
	return false
}

// CrossLinkOptions overrides CrossLinkCandidates' limits; nil fields use them.
type CrossLinkOptions struct {
	MaxRef     *int
	MaxGoverns *int
}

// CrossLinkCandidates proposes reference links to nodes in other branches that
// share uncommon entities with the exchange, plus rule→target governs links.
func CrossLinkCandidates(s Snapshot, nodeID string, exchangeEntities []string, created bool, vec Vec, opts ...CrossLinkOptions) []LinkPair {
	out := []LinkPair{}
	n, vn := ByID(s, nodeID), vec(nodeID)
	if n == nil || n.Status == NodeMerged || vn == nil {
		return out
	}
	opt := optional(opts, CrossLinkOptions{})
	ns := Live(s)
	key := func(e string) string {
		return jsstr.Remove(jsstr.Lower(e), jsstr.IsSpace)
	}
	frequency := map[string]int{}
	for _, x := range ns {
		seen := map[string]bool{}
		for _, e := range x.Entities {
			if k := key(e); !seen[k] {
				seen[k] = true
				frequency[k]++
			}
		}
	}
	root := RootOf(s, n.ID)
	refs := []LinkPair{}
	for _, m := range ns {
		if m.ID == n.ID || RootOf(s, m.ID) == root || HasLink(s, n.ID, m.ID) {
			continue
		}
		shared := SharedEntities(exchangeEntities, m.Entities)
		shared = slices.DeleteFunc(shared, func(e string) bool {
			return float64(frequency[key(e)]) > max(4, float64(len(ns))*0.25)
		})
		v := vec(m.ID)
		if len(shared) > 0 && v != nil {
			refs = append(refs, LinkPair{From: n.ID, To: m.ID, KindOptions: []LinkKind{LinkReference}, Shared: shared, Cos: Cosine(vn, v)})
		}
	}
	slices.SortStableFunc(refs, func(a, b LinkPair) int {
		if count := len(b.Shared) - len(a.Shared); count != 0 {
			return count
		}
		return descendingScore(a.Cos, b.Cos)
	})
	out = append(out, sliceEnd(refs, valueOr(opt.MaxRef, 3))...)
	governs := []LinkPair{}
	addGoverns := func(rule, target Node) {
		vr, vt := vec(rule.ID), vec(target.ID)
		if vr == nil || vt == nil || rule.ID == target.ID || HasLink(s, rule.ID, target.ID) || target.Kind == NodeRule {
			return
		}
		if cos := Cosine(vr, vt); cos >= 0.4 {
			governs = append(governs, LinkPair{From: rule.ID, To: target.ID, KindOptions: []LinkKind{LinkGoverns}, Shared: []string{}, Cos: cos})
		}
	}
	limit := 2
	if n.Kind == NodeRule {
		limit = valueOr(opt.MaxGoverns, 5)
		for _, m := range ns {
			addGoverns(*n, m)
		}
	} else if created {
		for _, r := range ns {
			if r.Kind == NodeRule && r.Status == NodeActive {
				addGoverns(r, *n)
			}
		}
	}
	slices.SortStableFunc(governs, func(a, b LinkPair) int { return descendingScore(a.Cos, b.Cos) })
	out = append(out, sliceEnd(governs, limit)...)
	seen := map[[2]string]bool{}
	unique := out[:0]
	for _, p := range out {
		if k := [2]string{p.From, p.To}; !seen[k] {
			seen[k] = true
			unique = append(unique, p)
		}
	}
	return unique
}

func valueOr[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}
