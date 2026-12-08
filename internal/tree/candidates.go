package tree

import (
	"math"
	"slices"
	"strings"

	"knowledgetree/internal/jsstr"
	"knowledgetree/internal/tree/bm25"
)

// Vec returns nil for an unavailable vector; a non-nil empty vector is available.
type Vec func(id string) []float64

type DescentOptions struct {
	Theta0 *float64
	Top    *int
}

type DescentScore struct {
	ID    string  `json:"id"`
	Depth int     `json:"depth"`
	Cos   float64 `json:"cos"`
}

// Descend explores two roots, then the best child at each level, subject to Theta.
func Descend(s TreeState, query []float64, vec Vec, opts ...DescentOptions) []DescentScore {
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
		return strings.Compare(a.ID, b.ID)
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
		for _, x := range sliceLimit(scored, beam) {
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
	return sliceLimit(out, top)
}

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

func comparableNodes(s TreeState, a, b Node) bool {
	return a.ID != b.ID && (a.Kind == "rule") == (b.Kind == "rule") && !Related(s, a.ID, b.ID)
}

func MergeCandidates(s TreeState, touchedID string, vec Vec, strict ...float64) []PairScore {
	out := []PairScore{}
	t, vt := ByID(s, touchedID), vec(touchedID)
	if t == nil || t.Status == "merged" || vt == nil {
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

func SweepPairs(s TreeState, vec Vec, threshold ...float64) []PairScore {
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

func PairKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + "|" + b
}

func RevisionSum(s TreeState, a, b string) int {
	total := 0
	if n := ByID(s, a); n != nil {
		total += n.Revision
	}
	if n := ByID(s, b); n != nil {
		total += n.Revision
	}
	return total
}

// AskedRecently checks the caller's rejection memo until the pair reaches the revision gap.
func AskedRecently(s TreeState, memo map[string]int, kind, a, b string, gap ...int) bool {
	prior, exists := memo[kind+":"+PairKey(a, b)]
	return exists && RevisionSum(s, a, b)-prior < optional(gap, 3)
}

func Remember(s TreeState, memo map[string]int, kind, a, b string) {
	memo[kind+":"+PairKey(a, b)] = RevisionSum(s, a, b)
}

type AgglomerateOptions struct {
	K       *int
	MinSim  *float64
	MaxSize *int
}

// Agglomerate uses average linkage, keeping the first pair in cluster order on ties.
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
		merged := append(clusters[bi], clusters[bj]...)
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

type SplitOptions struct {
	MinSize       *int
	MinSilhouette *float64
	MinGap        *float64
	Ks            []int
}

type SplitProposal struct {
	K          int     `json:"k"`
	Clusters   [][]int `json:"clusters"`
	Silhouette float64 `json:"silhouette"`
	Gap        float64 `json:"gap"`
}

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

type ParentClusterOptions struct {
	MinSim  *float64
	MaxSize *int
}

func ParentClusters(s TreeState, vec Vec, opts ...ParentClusterOptions) [][]string {
	opt := optional(opts, ParentClusterOptions{})
	minSim, maxSize := valueOr(opt.MinSim, ParentCos), valueOr(opt.MaxSize, 5)
	tops := []string{}
	for _, n := range Live(s) {
		if n.ParentID == nil && n.Kind != "rule" && vec(n.ID) != nil {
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

type LinkPair struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
	KindOptions []LinkKind `json:"kind_options"`
	Shared      []string   `json:"shared"`
	Cos         float64    `json:"cos"`
}

func HasLink(s TreeState, a, b string) bool {
	for _, l := range s.Links {
		if (l.From == a && l.To == b) || (l.From == b && l.To == a) {
			return true
		}
	}
	return false
}

type CrossLinkOptions struct {
	MaxRef     *int
	MaxGoverns *int
}

func CrossLinkCandidates(s TreeState, nodeID string, exchangeEntities []string, created bool, vec Vec, opts ...CrossLinkOptions) []LinkPair {
	out := []LinkPair{}
	n, vn := ByID(s, nodeID), vec(nodeID)
	if n == nil || n.Status == "merged" || vn == nil {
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
			refs = append(refs, LinkPair{From: n.ID, To: m.ID, KindOptions: []LinkKind{"reference"}, Shared: shared, Cos: Cosine(vn, v)})
		}
	}
	slices.SortStableFunc(refs, func(a, b LinkPair) int {
		if count := len(b.Shared) - len(a.Shared); count != 0 {
			return count
		}
		return descendingScore(a.Cos, b.Cos)
	})
	out = append(out, sliceLimit(refs, valueOr(opt.MaxRef, 3))...)
	governs := []LinkPair{}
	addGoverns := func(rule, target Node) {
		vr, vt := vec(rule.ID), vec(target.ID)
		if vr == nil || vt == nil || rule.ID == target.ID || HasLink(s, rule.ID, target.ID) || target.Kind == "rule" {
			return
		}
		if cos := Cosine(vr, vt); cos >= 0.4 {
			governs = append(governs, LinkPair{From: rule.ID, To: target.ID, KindOptions: []LinkKind{"governs"}, Shared: []string{}, Cos: cos})
		}
	}
	limit := 2
	if n.Kind == "rule" {
		limit = valueOr(opt.MaxGoverns, 5)
		for _, m := range ns {
			addGoverns(*n, m)
		}
	} else if created {
		for _, r := range ns {
			if r.Kind == "rule" && r.Status == "active" {
				addGoverns(r, *n)
			}
		}
	}
	slices.SortStableFunc(governs, func(a, b LinkPair) int { return descendingScore(a.Cos, b.Cos) })
	out = append(out, sliceLimit(governs, limit)...)
	seen := map[[2]string]bool{}
	return slices.DeleteFunc(out, func(p LinkPair) bool {
		k := [2]string{p.From, p.To}
		duplicate := seen[k]
		seen[k] = true
		return duplicate
	})
}

func valueOr[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}
