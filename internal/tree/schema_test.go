package tree

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestSchemaGolden(t *testing.T) {
	data, err := os.ReadFile("../../parity/golden/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Constants map[string]float64
		Backoff   []struct{ Attempts, MS int }
		Cases     []struct {
			Name, Schema, Input string
			Output              *string
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		"KNOWLEDGE_EMBEDDING_DIMENSIONS": KnowledgeEmbeddingDimensions,
		"SUMMARY_MAX_FACTS":              SummaryMaxFacts,
		"SEARCH_LIMIT":                   SearchLimit,
		"CANDIDATE_LIMIT":                CandidateLimit,
		"CLEF_CONFIDENCE":                ClefConfidence,
		"CLEF_TIMEOUT_MS":                ClefTimeoutMS,
		"AUX_TIMEOUT_MS":                 AuxTimeoutMS,
		"QUEUE_LEASE_MS":                 QueueLeaseMS,
		"QUEUE_MAX_ATTEMPTS":             QueueMaxAttempts,
	}
	if !reflect.DeepEqual(golden.Constants, want) {
		t.Fatalf("constants = %v; upstream = %v", want, golden.Constants)
	}
	for _, c := range golden.Backoff {
		if got := QueueBackoffMS(c.Attempts); got != c.MS {
			t.Errorf("QueueBackoffMS(%d) = %d; want %d", c.Attempts, got, c.MS)
		}
	}
	for _, c := range golden.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var got any
			var err error
			switch c.Schema {
			case "op":
				got, err = DecodeOp([]byte(c.Input))
			case "ops":
				got, err = DecodeOps([]byte(c.Input))
			case "apply":
				got, err = DecodeApplyRequest([]byte(c.Input))
			default:
				t.Fatalf("unsupported fixture schema %q", c.Schema)
			}
			if c.Output == nil {
				if err == nil {
					t.Fatal("accepted input rejected by upstream")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(got); err != nil {
				t.Fatal(err)
			}
			if got := string(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})); got != *c.Output {
				t.Fatalf("got:\n%s\nwant:\n%s", got, *c.Output)
			}
		})
	}
}

func TestSchemaTypedOpDefaults(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	o := Op{Op: "create_parent", ID: id, Title: "Parent", MemberIDs: []string{id, id}}
	got, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"op":"create_parent","id":"` + id + `","member_ids":["` + id + `","` + id + `"],"title":"Parent","kind":"topic","aliases":[],"facts":[]}`
	if string(got) != want {
		t.Fatalf("got %s; want %s", got, want)
	}
}
