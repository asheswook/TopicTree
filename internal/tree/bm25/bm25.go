// Package bm25 is the structure corpus's lexical ranker
// (packages/context/structure-bm25.ts): a BM25 index over word and
// code-point-bigram tokens.
package bm25

import (
	"math"
	"slices"

	"github.com/asheswook/topictree/internal/jsstr"
)

// Tokens lowercases text like toLowerCase, splits it on ECMAScript whitespace
// and emits each word followed by its adjacent pairs of code points.
func Tokens(text string) []string {
	tokens := []string{}
	for _, word := range jsstr.Fields(jsstr.Lower(text)) {
		tokens = append(tokens, word)
		prev := ""
		for p := range jsstr.Points(word) {
			if prev != "" {
				tokens = append(tokens, prev+p)
			}
			prev = p
		}
	}
	return tokens
}

// Doc is one document to index.
type Doc struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type document struct {
	id     string
	length int
	tf     map[string]int
}

// Index is an immutable BM25 index. N, AvgDL and DF mirror upstream's
// read-only fields; do not modify them.
type Index struct {
	N     int
	AvgDL float64
	DF    map[string]int
	docs  []document
}

// New indexes docs; their order decides ties in Scored.
func New(docs []Doc) *Index {
	idx := &Index{N: len(docs), DF: make(map[string]int), docs: make([]document, 0, len(docs))}
	total := 0
	for _, doc := range docs {
		tokens := Tokens(doc.Text)
		tf := make(map[string]int)
		for _, t := range tokens {
			tf[t]++
		}
		for t := range tf {
			idx.DF[t]++
		}
		idx.docs = append(idx.docs, document{id: doc.ID, length: len(tokens), tf: tf})
		total += len(tokens)
	}
	idx.AvgDL = float64(total) / float64(max(idx.N, 1))
	return idx
}

// ScoredDoc is one document's BM25 score and coverage.
type ScoredDoc struct {
	ID       string  `json:"id"`
	Score    float64 `json:"score"`
	Coverage float64 `json:"coverage"`
}

// Scored returns every document by descending score (k1 = 1.2, b = 0.75).
// Coverage is the matched share of the query's IDF mass; unseen query terms
// count against it. Exact score ties put the later document first.
func (idx *Index) Scored(query string) []ScoredDoc {
	type term struct {
		text string
		idf  float64
	}
	var terms []term
	seen := make(map[string]bool)
	mass := 0.0
	for _, t := range Tokens(query) {
		if seen[t] {
			continue
		}
		seen[t] = true
		df := idx.DF[t]
		idf := math.Log(1 + (float64(idx.N-df)+.5)/(float64(df)+.5))
		mass += idf
		terms = append(terms, term{t, idf})
	}
	avg := idx.AvgDL
	if avg == 0 {
		avg = 1
	}
	out := make([]ScoredDoc, 0, idx.N)
	// Build in reverse so the stable sort leaves later documents first on ties.
	for i := len(idx.docs) - 1; i >= 0; i-- {
		d := idx.docs[i]
		score, matched := 0.0, 0.0
		for _, t := range terms {
			tf := float64(d.tf[t.text])
			if tf == 0 {
				continue
			}
			matched += t.idf
			// The conversion stops Go from fusing tf + 1.2*x, which JS never does.
			penalty := float64(1.2 * (.25 + .75*float64(d.length)/avg))
			score += t.idf * tf * 2.2 / (tf + penalty)
		}
		coverage := 0.0
		if mass != 0 {
			coverage = matched / mass
		}
		out = append(out, ScoredDoc{ID: d.id, Score: score, Coverage: coverage})
	}
	slices.SortStableFunc(out, func(a, b ScoredDoc) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return 0
	})
	return out
}

// Rank returns the ids of Scored in order.
func (idx *Index) Rank(query string) []string {
	return RelevantFill(idx.Scored(query), nil)
}

// FillFloor bounds RelevantFill. Recent is carried for upstream parity and
// not used by RelevantFill.
type FillFloor struct {
	Coverage float64 `json:"coverage"`
	Ratio    float64 `json:"ratio"`
	Recent   *int    `json:"recent,omitempty"`
}

// RelevantFill returns all ids when floor is nil, otherwise the ids with a
// positive score, coverage >= floor.Coverage and score >= top*floor.Ratio.
func RelevantFill(scored []ScoredDoc, floor *FillFloor) []string {
	ids := make([]string, 0, len(scored))
	top := 0.0
	if len(scored) > 0 {
		top = scored[0].Score
	}
	for _, d := range scored {
		if floor == nil || (d.Score > 0 && d.Coverage >= floor.Coverage && d.Score >= top*floor.Ratio) {
			ids = append(ids, d.ID)
		}
	}
	return ids
}
