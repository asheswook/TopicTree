package tree

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"testing"

	"knowledgetree/internal/jsstr"
)

type rulesCase struct {
	Want json.RawMessage
}

func checkRulesCases[T any](t *testing.T, f map[string]json.RawMessage, name string, run func(T) any) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		type entry struct {
			rulesCase
		}
		var inputs []T
		var entries []entry
		if err := json.Unmarshal(f[name], &inputs); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(f[name], &entries); err != nil {
			t.Fatal(err)
		}
		for i, input := range inputs {
			checkRulesResult(t, i, run(input), entries[i].Want)
		}
	})
}

func checkRulesResult(t *testing.T, i int, got any, want json.RawMessage) {
	t.Helper()
	gotJSON, err := jsstr.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal(gotJSON, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &b); err != nil {
		t.Fatal(err)
	}
	if !sameRulesValue(a, b) {
		t.Errorf("case %d: got %s, want %s", i, gotJSON, want)
	}
}

func sameRulesValue(got, want any) bool {
	switch a := got.(type) {
	case []any:
		b, ok := want.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !sameRulesValue(a[i], b[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		b, ok := want.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			if w, ok := b[k]; !ok || !sameRulesValue(v, w) {
				return false
			}
		}
		return true
	case float64:
		b, ok := want.(float64)
		return ok && math.Abs(a-b) <= 1e-12
	default:
		return reflect.DeepEqual(got, want)
	}
}

func rulesOptional[T any](v *T) []T {
	if v == nil {
		return nil
	}
	return []T{*v}
}

func rulesJSONString(v any) string {
	b, err := jsstr.Marshal(v)
	if err != nil {
		panic(fmt.Errorf("encode Clef fixture: %w", err))
	}
	return string(b)
}

func TestRulesGolden(t *testing.T) {
	data, err := os.ReadFile("../../parity/golden/rules.json")
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]json.RawMessage
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	var state TreeState
	var vectors map[string][]float64
	var clustering [][]float64
	for _, field := range []struct {
		name string
		dest any
	}{{"state", &state}, {"vectors", &vectors}, {"clustering", &clustering}} {
		if err := json.Unmarshal(f[field.name], field.dest); err != nil {
			t.Fatal(err)
		}
	}
	vec := func(id string) []float64 { return vectors[id] }
	t.Run("seeded tree", func(t *testing.T) {
		var c struct {
			Vectors  map[string][]float64
			Query    []float64
			NodeID   string
			Entities []string
			Want     json.RawMessage
		}
		if err := json.Unmarshal(f["seededTree"], &c); err != nil {
			t.Fatal(err)
		}
		vec := func(id string) []float64 { return c.Vectors[id] }
		checkRulesResult(t, 0, map[string]any{
			"descend": Descend(state, c.Query, vec), "merge": MergeCandidates(state, c.NodeID, vec),
			"sweep": SweepPairs(state, vec), "parents": ParentClusters(state, vec),
			"cross": CrossLinkCandidates(state, c.NodeID, c.Entities, true, vec),
		}, c.Want)
	})
	checkRulesCases(t, f, "theta", func(c struct{ Args []float64 }) any { return Theta(int(c.Args[0]), c.Args[1:]...) })
	checkRulesCases(t, f, "noise", func(c struct{ Text string }) any { return IsNoise(c.Text) })
	checkRulesCases(t, f, "cosine", func(c struct{ A, B []float64 }) any { return Cosine(c.A, c.B) })
	checkRulesCases(t, f, "norm", func(c struct{ Text string }) any { return NormEntity(c.Text) })
	checkRulesCases(t, f, "shared", func(c struct{ A, B []string }) any { return SharedEntities(c.A, c.B) })
	checkRulesCases(t, f, "mergeScore", func(c struct{ Args []float64 }) any { return MergeScore(c.Args[0], c.Args[1], int(c.Args[2])) })
	checkRulesCases(t, f, "mergeCheck", func(c struct{ Args []float64 }) any {
		return IsMergeCandidate(c.Args[0], int(c.Args[1]), c.Args[2:]...)
	})
	checkRulesCases(t, f, "rrf", func(c struct{ Lists [][]string }) any { return RRF(c.Lists) })
	checkRulesCases(t, f, "keyword", func(c struct {
		Text  string
		Limit *int
	}) any {
		return KeywordRank(state, c.Text, rulesOptional(c.Limit)...)
	})
	checkRulesCases(t, f, "structure", func(c struct{ Processed []string }) any {
		s := state
		s.Processed = c.Processed
		return StructureIDs(s)
	})
	checkRulesCases(t, f, "rrfCandidates", func(c struct {
		Keyword, Dense []SearchHit
		Limit          *int
	}) any {
		return RRFCandidates(state, c.Keyword, c.Dense, rulesOptional(c.Limit)...)
	})
	checkRulesCases(t, f, "clefText", func(c struct {
		ID    string
		Chars *int
	}) any {
		return rulesJSONString(ClefCandidateText(state, *ByID(state, c.ID), rulesOptional(c.Chars)...))
	})
	checkRulesCases(t, f, "clefCandidates", func(c struct {
		IDs   []string
		Chars *int
	}) any {
		return rulesJSONString(ClefCandidates(state, c.IDs, rulesOptional(c.Chars)...))
	})
	checkRulesCases(t, f, "clefOption", func(c struct{ Index int }) any { return ClefOption(c.Index) })
	checkRulesCases(t, f, "clefChoice", func(c struct {
		Choice string
		IDs    []string
	}) any {
		return ClefChoiceIDs(c.Choice, c.IDs)
	})
	checkRulesCases(t, f, "selection", func(c struct {
		Input     SelectionInput
		Threshold *float64
	}) any {
		return SelectNodes(c.Input, rulesOptional(c.Threshold)...)
	})
	checkRulesCases(t, f, "descend", func(c struct {
		Query   []float64
		Options DescentOptions
	}) any {
		return Descend(state, c.Query, vec, c.Options)
	})
	checkRulesCases(t, f, "overlap", func(c struct{ A, B string }) any { return TitleOverlap(*ByID(state, c.A), *ByID(state, c.B)) })
	checkRulesCases(t, f, "mergeCandidates", func(c struct {
		ID     string
		Strict *float64
	}) any {
		return MergeCandidates(state, c.ID, vec, rulesOptional(c.Strict)...)
	})
	checkRulesCases(t, f, "sweep", func(c struct{ Threshold *float64 }) any { return SweepPairs(state, vec, rulesOptional(c.Threshold)...) })
	t.Run("pair", func(t *testing.T) {
		var c struct {
			rulesCase
			A, B, Kind, Missing string
		}
		if err := json.Unmarshal(f["pair"], &c); err != nil {
			t.Fatal(err)
		}
		memo := map[string]int{}
		before := AskedRecently(state, memo, c.Kind, c.A, c.B)
		Remember(state, memo, c.Kind, c.A, c.B)
		checkRulesResult(t, 0, map[string]any{
			"memo": memo, "recentBefore": before, "recentAfter": AskedRecently(state, memo, c.Kind, c.B, c.A),
			"recentGapZero": AskedRecently(state, memo, c.Kind, c.A, c.B, 0), "otherKind": AskedRecently(state, memo, "link", c.B, c.A),
			"key": PairKey(c.A, c.B), "revision": RevisionSum(state, c.A, c.Missing),
		}, c.Want)
	})
	checkRulesCases(t, f, "agglomerate", func(c struct {
		Vecs    [][]float64
		Options AgglomerateOptions
	}) any {
		return Agglomerate(c.Vecs, c.Options)
	})
	checkRulesCases(t, f, "linkage", func(c struct{ Idx []int }) any { return MeanLinkage(clustering, c.Idx) })
	checkRulesCases(t, f, "clusterMetrics", func(c struct{ Clusters [][]int }) any {
		return map[string]float64{"silhouette": Silhouette(clustering, c.Clusters), "gap": ClusterGap(clustering, c.Clusters)}
	})
	checkRulesCases(t, f, "split", func(c struct{ Options SplitOptions }) any { return ProposeSplit(clustering, c.Options) })
	checkRulesCases(t, f, "parent", func(c struct{ Options ParentClusterOptions }) any { return ParentClusters(state, vec, c.Options) })
	checkRulesCases(t, f, "link", func(c struct{ A, B string }) any { return HasLink(state, c.A, c.B) })
	checkRulesCases(t, f, "cross", func(c struct {
		NodeID   string
		Entities []string
		Created  bool
		Options  CrossLinkOptions
	}) any {
		return CrossLinkCandidates(state, c.NodeID, c.Entities, c.Created, vec, c.Options)
	})
}
