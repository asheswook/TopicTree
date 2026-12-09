package tree

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/jsstr"
)

// checkRulesCases runs every fixture of f[name] through run and compares the
// result with the fixture's "want".
func checkRulesCases[T any](t *testing.T, f map[string]json.RawMessage, name string, run func(T) any) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		var inputs []T
		var wants []struct{ Want json.RawMessage }
		if err := json.Unmarshal(f[name], &inputs); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(f[name], &wants); err != nil {
			t.Fatal(err)
		}
		for i, input := range inputs {
			golden.Check(t, fmt.Sprintf("%s[%d] %+v", name, i, input), run(input), wants[i].Want)
		}
	})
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
	var f map[string]json.RawMessage
	golden.Load(t, "rules.json", &f)
	var state Snapshot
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
	t.Run("dense 1024", func(t *testing.T) {
		var c struct {
			Vectors [][]float64
			IDs     []string
			Query   []float64
			Want    json.RawMessage
		}
		if err := json.Unmarshal(f["dense"], &c); err != nil {
			t.Fatal(err)
		}
		if len(c.Query) != KnowledgeEmbeddingDimensions {
			t.Fatalf("dense query has %d dimensions, want %d", len(c.Query), KnowledgeEmbeddingDimensions)
		}
		table := map[string][]float64{}
		for i, id := range c.IDs {
			table[id] = c.Vectors[i]
		}
		vec := func(id string) []float64 { return table[id] }
		cosines := make([]float64, len(c.Vectors))
		for i, v := range c.Vectors {
			cosines[i] = Cosine(c.Query, v)
		}
		clusters := Agglomerate(c.Vectors, AgglomerateOptions{K: new(4)})
		golden.Check(t, "dense", struct {
			Cosine         []float64      `json:"cosine"`
			Descend        []DescentScore `json:"descend"`
			Merge          []PairScore    `json:"merge"`
			Sweep          []PairScore    `json:"sweep"`
			Parents        [][]string     `json:"parents"`
			Cross          []LinkPair     `json:"cross"`
			Agglomerate    [][]int        `json:"agglomerate"`
			AgglomerateMin [][]int        `json:"agglomerateMin"`
			Silhouette     float64        `json:"silhouette"`
			Gap            float64        `json:"gap"`
			Linkage        float64        `json:"linkage"`
			Split          *SplitProposal `json:"split"`
			SplitK4        *SplitProposal `json:"splitK4"`
		}{
			Cosine:         cosines,
			Descend:        Descend(state, c.Query, vec, DescentOptions{Top: new(8), Theta0: new(0.0)}),
			Merge:          MergeCandidates(state, c.IDs[0], vec, 0),
			Sweep:          SweepPairs(state, vec, 0),
			Parents:        ParentClusters(state, vec, ParentClusterOptions{MinSim: new(0.0)}),
			Cross:          CrossLinkCandidates(state, c.IDs[3], []string{"common", "Alpha.One"}, true, vec, CrossLinkOptions{MaxGoverns: new(8)}),
			Agglomerate:    clusters,
			AgglomerateMin: Agglomerate(c.Vectors, AgglomerateOptions{MinSim: new(0.2), MaxSize: new(5)}),
			Silhouette:     Silhouette(c.Vectors, clusters),
			Gap:            ClusterGap(c.Vectors, clusters),
			Linkage:        MeanLinkage(c.Vectors, []int{0, 1, 2, 3, 12}),
			Split:          ProposeSplit(c.Vectors),
			SplitK4:        ProposeSplit(c.Vectors, SplitOptions{Ks: []int{2, 3, 4}, MinSize: new(2)}),
		}, c.Want)
	})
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
		golden.Check(t, "seeded tree", struct {
			Descend []DescentScore `json:"descend"`
			Merge   []PairScore    `json:"merge"`
			Sweep   []PairScore    `json:"sweep"`
			Parents [][]string     `json:"parents"`
			Cross   []LinkPair     `json:"cross"`
		}{
			Descend(state, c.Query, vec), MergeCandidates(state, c.NodeID, vec), SweepPairs(state, vec),
			ParentClusters(state, vec), CrossLinkCandidates(state, c.NodeID, c.Entities, true, vec),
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
	t.Run("descend ties", func(t *testing.T) {
		var c struct {
			State       Snapshot
			Want, Sweep json.RawMessage
		}
		if err := json.Unmarshal(f["descendTies"], &c); err != nil {
			t.Fatal(err)
		}
		golden.Check(t, "Descend with exact ties", Descend(c.State, []float64{1, 0}, func(string) []float64 { return []float64{2, 0} }, DescentOptions{Top: new(20), Theta0: new(0.0)}), c.Want)
		golden.Check(t, "SweepPairs with exact ties", SweepPairs(c.State, func(string) []float64 { return []float64{1, 0} }, 0), c.Sweep)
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
			A, B, Kind, Missing string
			Want                json.RawMessage
		}
		if err := json.Unmarshal(f["pair"], &c); err != nil {
			t.Fatal(err)
		}
		memo := map[string]int{}
		before := AskedRecently(state, memo, c.Kind, c.A, c.B)
		Remember(state, memo, c.Kind, c.A, c.B)
		golden.Check(t, "pair memo", struct {
			Memo          map[string]int `json:"memo"`
			RecentBefore  bool           `json:"recentBefore"`
			RecentAfter   bool           `json:"recentAfter"`
			RecentGapZero bool           `json:"recentGapZero"`
			OtherKind     bool           `json:"otherKind"`
			Key           string         `json:"key"`
			Revision      int            `json:"revision"`
		}{
			memo, before, AskedRecently(state, memo, c.Kind, c.B, c.A), AskedRecently(state, memo, c.Kind, c.A, c.B, 0),
			AskedRecently(state, memo, "link", c.B, c.A), PairKey(c.A, c.B), RevisionSum(state, c.A, c.Missing),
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
		return struct {
			Silhouette float64 `json:"silhouette"`
			Gap        float64 `json:"gap"`
		}{Silhouette(clustering, c.Clusters), ClusterGap(clustering, c.Clusters)}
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
