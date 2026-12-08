package bm25

import (
	"encoding/json"
	"maps"
	"math"
	"os"
	"reflect"
	"testing"

	"knowledgetree/internal/jsstr"
)

func TestBM25Golden(t *testing.T) {
	data, err := os.ReadFile("../../../parity/golden/bm25.json")
	if err != nil {
		t.Fatal(err)
	}
	type fillCase struct {
		Floor *FillFloor
		IDs   []string
	}
	var golden struct {
		Tokens []struct {
			Text     string
			Expected []string
		}
		LoneTokenJSON string
		Indexes       []struct {
			Docs    []Doc
			N       int
			AvgDL   float64
			DF      map[string]int
			Queries []struct {
				Query string
				Score []ScoredDoc
				Rank  []string
				Fills []fillCase
			}
		}
		Fill struct {
			Scored   []ScoredDoc
			Variants []fillCase
		}
		Substantive []struct {
			Source   Source
			Expected bool
		}
		Cache []struct {
			Corpus Corpus
			Query  string
			Prior  []Source
			Hit    bool
			Scored []ScoredDoc
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range golden.Tokens {
		if got := Tokens(c.Text); !reflect.DeepEqual(got, c.Expected) {
			t.Errorf("Tokens(%q) = %q, want %q", c.Text, got, c.Expected)
		}
	}
	high, low := jsstr.Slice("😀", 0, 1), jsstr.Slice("😀", 1)
	if got, err := jsstr.Marshal(Tokens("A" + high + "X " + low + "B")); err != nil || string(got) != golden.LoneTokenJSON {
		t.Errorf("Tokens with unpaired surrogates = %q, %v, want %q", got, err, golden.LoneTokenJSON)
	}
	for _, c := range golden.Indexes {
		idx := New(c.Docs)
		if idx.N != c.N || !near(idx.AvgDL, c.AvgDL) || !maps.Equal(idx.DF, c.DF) {
			t.Errorf("New(%v) stats = %v, %v, %v; want %v, %v, %v", c.Docs, idx.N, idx.AvgDL, idx.DF, c.N, c.AvgDL, c.DF)
		}
		for _, q := range c.Queries {
			scored := idx.Scored(q.Query)
			if !sameScores(scored, q.Score) {
				t.Errorf("Scored(%q) = %v, want %v", q.Query, scored, q.Score)
			}
			if got := idx.Rank(q.Query); !reflect.DeepEqual(got, q.Rank) {
				t.Errorf("Rank(%q) = %q, want %q", q.Query, got, q.Rank)
			}
			for _, f := range q.Fills {
				if got := RelevantFill(scored, f.Floor); !reflect.DeepEqual(got, f.IDs) {
					t.Errorf("RelevantFill(%q, %+v) = %q, want %q", q.Query, f.Floor, got, f.IDs)
				}
			}
		}
	}
	for _, f := range golden.Fill.Variants {
		if got := RelevantFill(golden.Fill.Scored, f.Floor); !reflect.DeepEqual(got, f.IDs) {
			t.Errorf("RelevantFill(%+v) = %q, want %q", f.Floor, got, f.IDs)
		}
	}
	for _, c := range golden.Substantive {
		if got := Substantive(c.Source); got != c.Expected {
			t.Errorf("Substantive(%s, %q) = %v, want %v", c.Source.Kind, c.Source.Content, got, c.Expected)
		}
	}
	var cache CorpusCache
	var last *Index
	for i, c := range golden.Cache {
		if got := PriorSources(c.Corpus); !reflect.DeepEqual(got, c.Prior) {
			t.Errorf("PriorSources fixture %d = %v, want %v", i, got, c.Prior)
		}
		idx := cache.Index(c.Corpus)
		if hit := last == idx; hit != c.Hit {
			t.Errorf("cache fixture %d hit = %v, want %v", i, hit, c.Hit)
		}
		if got := idx.Scored(c.Query); !sameScores(got, c.Scored) {
			t.Errorf("cache fixture %d Scored(%q) = %v, want %v", i, c.Query, got, c.Scored)
		}
		last = idx
	}
}

func near(a, b float64) bool {
	return math.Abs(a-b) <= 1e-12
}

func sameScores(a, b []ScoredDoc) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || !near(a[i].Score, b[i].Score) || !near(a[i].Coverage, b[i].Coverage) {
			return false
		}
	}
	return true
}
