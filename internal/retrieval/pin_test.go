package retrieval_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/retrieval"
)

// Without Embed, dense search contributes nothing and recall ranks by
// keywords alone. The responses are pinned (decision, counts, bytes and a
// hash of the packet); they were recorded with the always-failing embedder
// serve used before Embed could be nil, and a nil Embed gives the same.
func TestRetrieveWithoutEmbed(t *testing.T) {
	var sc scenario
	golden.Load(t, "retrieval.json", &sc)
	var g growthScenario
	golden.Load(t, filepath.Join("..", "..", "growth", "testdata", "growth.json"), &g)
	grown := grownDB(t, g, false)
	want := map[string]string{
		"clef confident":                                   "clef 12 3 1000 81f36d8ffa62dfe4c62fac25d018b5fc7d0ab92bffffa455f471869397b64557",
		"clef uncertain, aux decides":                      "rrf 12 6 1838 600e0a9a91da81720a871398342cfc1479b71b0a7703acee8688eca962ba2bbe",
		"clef low confidence, aux times out, rrf fallback": "rrf 12 4 1458 929eb80f844b93a60164e4fc036379de9ec790b2bd639e25f2fc85a4bb9d8e90",
		"clef fails, no aux, small budget":                 "rrf 12 4 1421 632bd3f773f330405734aed3809204adea36ce48be99c724242ebc9cce371535",
	}
	for _, c := range sc.Cases {
		if c.Empty {
			continue
		}
		rv := &retrieval.Retriever{Judge: &judge{choice: c.Judge.Choice, confidence: c.Judge.Confidence}}
		ws := openCopy(t, grown, g.Workspace)
		var r retrieval.Result
		var ok bool
		var err error
		synctest.Test(t, func(t *testing.T) {
			r, ok, err = rv.Retrieve(context.Background(), ws, ws.ReadSnapshot, retrieval.Query{Text: c.Query, MessageID: "00000000-0000-4000-8000-000000007777", MaxBytes: c.MaxBytes})
		})
		if err != nil || !ok {
			t.Fatalf("%s: Retrieve = %v, %v, %v", c.Name, r, ok, err)
		}
		got := fmt.Sprintf("%s %d %d %d %x", r.Timing.DecidedBy, r.Timing.Candidates, r.Timing.Delivered, r.Timing.Bytes, sha256.Sum256([]byte(r.Text)))
		if got != want[c.Name] {
			t.Errorf("%s: Retrieve without Embed = %s, want %s", c.Name, got, want[c.Name])
		}
	}
}

// The zero Retriever (no embedder, judge or auxiliary model) still answers,
// by RRF, and records the missing judge as "judge: none".
func TestRetrieveNothingConfigured(t *testing.T) {
	var g growthScenario
	golden.Load(t, filepath.Join("..", "..", "growth", "testdata", "growth.json"), &g)
	ws := openCopy(t, grownDB(t, g, false), g.Workspace)
	var rv retrieval.Retriever
	r, ok, err := rv.Retrieve(t.Context(), ws, ws.ReadSnapshot, retrieval.Query{Text: "Kafka 파티션", MessageID: "00000000-0000-4000-8000-000000007777"})
	if err != nil || !ok {
		t.Fatalf("Retrieve = %v, %v, %v", r, ok, err)
	}
	if r.Timing.DecidedBy != "rrf" || r.Timing.ClefError == nil || *r.Timing.ClefError != "judge: none" || r.Timing.AuxMS != nil || r.Timing.ClefMS != nil {
		t.Errorf("timing = %+v, want rrf with clef_error \"judge: none\" and no aux", r.Timing)
	}
}
