package bm25

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/jsstr"
)

type fillCase struct {
	Floor *FillFloor
	IDs   json.RawMessage
}

func TestGolden(t *testing.T) {
	var g struct {
		Tokens []struct {
			Text     string
			Expected json.RawMessage
		}
		LoneTokenJSON string
		Indexes       []struct {
			Docs    []Doc
			N       int
			AvgDL   float64
			DF      map[string]int
			Queries []struct {
				Query string
				Score json.RawMessage
				Rank  json.RawMessage
				Fills []fillCase
			}
		}
		Fill struct {
			Scored   []ScoredDoc
			Variants []fillCase
		}
		Empty json.RawMessage
	}
	golden.Load(t, "bm25.json", &g)

	for _, c := range g.Tokens {
		golden.Check(t, "Tokens("+c.Text+")", Tokens(c.Text), c.Expected)
	}
	high, low := jsstr.Slice("😀", 0, 1), jsstr.Slice("😀", 1)
	golden.Check(t, "Tokens with lone surrogates", Tokens("A"+high+"X "+low+"B"), json.RawMessage(g.LoneTokenJSON))

	for _, c := range g.Indexes {
		idx := New(c.Docs)
		if idx.N != c.N {
			t.Errorf("New(%v).N = %d, want %d", c.Docs, idx.N, c.N)
		}
		golden.Check(t, "AvgDL", idx.AvgDL, mustJSON(t, c.AvgDL))
		if diff := cmp.Diff(c.DF, idx.DF); diff != "" {
			t.Errorf("New(%v).DF mismatch (-want +got):\n%s", c.Docs, diff)
		}
		for _, q := range c.Queries {
			scored := idx.Scored(q.Query)
			golden.Check(t, "Scored("+q.Query+")", scored, q.Score)
			golden.Check(t, "Rank("+q.Query+")", idx.Rank(q.Query), q.Rank)
			for _, f := range q.Fills {
				golden.Check(t, "RelevantFill("+q.Query+")", RelevantFill(scored, f.Floor), f.IDs)
			}
		}
	}
	for _, f := range g.Fill.Variants {
		golden.Check(t, "RelevantFill(fixed scores)", RelevantFill(g.Fill.Scored, f.Floor), f.IDs)
	}
	golden.Check(t, "RelevantFill(empty)", RelevantFill(nil, &FillFloor{}), g.Empty)
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
