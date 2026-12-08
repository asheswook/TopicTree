// Package bm25 ports the structure corpus's lexical ranker.
package bm25

import (
	"math"
	"slices"

	"knowledgetree/internal/jsstr"
)

// Tokens emits each word followed by its adjacent pairs of Unicode code points.
// Go uses simple lowercasing, not the special-casing rules of JS toLowerCase.
func Tokens(text string) []string {
	text = jsstr.Lower(text)
	tokens := []string{}
	for _, word := range jsstr.Fields(text) {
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

type Doc struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type document struct {
	id     string
	length int
	tf     map[string]int
}

type Index struct {
	N     int
	AvgDL float64
	DF    map[string]int
	docs  []document
}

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

type ScoredDoc struct {
	ID       string  `json:"id"`
	Score    float64 `json:"score"`
	Coverage float64 `json:"coverage"`
}

// Scored ranks by BM25. Coverage includes unseen query terms in the total IDF mass.
// Later input documents win exact score ties.
func (idx *Index) Scored(query string) []ScoredDoc {
	type term struct {
		text string
		idf  float64
	}
	terms := []term{}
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
	for i := len(idx.docs) - 1; i >= 0; i-- {
		d := idx.docs[i]
		score, matched := 0.0, 0.0
		for _, t := range terms {
			tf := float64(d.tf[t.text])
			if tf == 0 {
				continue
			}
			matched += t.idf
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
		default:
			return 0
		}
	})
	return out
}

func (idx *Index) Rank(query string) []string {
	return RelevantFill(idx.Scored(query), nil)
}

type FillFloor struct {
	Coverage float64 `json:"coverage"`
	Ratio    float64 `json:"ratio"`
	Recent   *int    `json:"recent,omitempty"`
}

func RelevantFill(scored []ScoredDoc, floor *FillFloor) []string {
	ids := make([]string, 0, len(scored))
	if len(scored) == 0 {
		return ids
	}
	top := scored[0].Score
	for _, d := range scored {
		if floor == nil || (d.Score > 0 && d.Coverage >= floor.Coverage && d.Score >= top*floor.Ratio) {
			ids = append(ids, d.ID)
		}
	}
	return ids
}
