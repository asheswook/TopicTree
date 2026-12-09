package tree

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/golden"
)

func TestSchemaGolden(t *testing.T) {
	var g struct {
		Constants map[string]float64
		Backoff   []struct{ Attempts, MS int }
		Cases     []struct {
			Name, Schema, Input string
			Output              *string
		}
	}
	golden.Load(t, "schema.json", &g)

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
	if diff := cmp.Diff(g.Constants, want); diff != "" {
		t.Errorf("constants mismatch (-upstream +go):\n%s", diff)
	}
	for _, c := range g.Backoff {
		if got := QueueBackoffMS(c.Attempts); got != c.MS {
			t.Errorf("QueueBackoffMS(%d) = %d, want %d", c.Attempts, got, c.MS)
		}
	}
	for _, c := range g.Cases {
		t.Run(c.Name, func(t *testing.T) {
			got, err := decodeAndEncode(c.Schema, []byte(c.Input))
			if c.Output == nil {
				if !errors.Is(err, ErrSchema) {
					t.Errorf("decode %s = %s, %v; want ErrSchema (rejected upstream)", c.Input, got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode %s: %v (accepted upstream)", c.Input, err)
			}
			if got != *c.Output {
				t.Errorf("decode %s\n got  %s\n want %s", c.Input, got, *c.Output)
			}
		})
	}
}

// decodeAndEncode parses input with the named schema and re-encodes the
// parsed value, like JSON.stringify(schema.parse(input)).
func decodeAndEncode(schema string, input []byte) (string, error) {
	switch schema {
	case "op":
		op, err := DecodeOp(input)
		if err != nil {
			return "", err
		}
		b, err := op.MarshalJSON()
		return string(b), err
	case "ops":
		ops, err := DecodeOps(input)
		if err != nil {
			return "", err
		}
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, op := range ops {
			if i > 0 {
				buf.WriteByte(',')
			}
			b, err := op.MarshalJSON()
			if err != nil {
				return "", err
			}
			buf.Write(b)
		}
		buf.WriteByte(']')
		return buf.String(), nil
	case "apply":
		req, err := DecodeApplyRequest(input)
		if err != nil {
			return "", err
		}
		b, err := req.MarshalJSON()
		return string(b), err
	}
	return "", errors.New("unknown fixture schema " + schema)
}

func TestOpMarshalFillsDefaults(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	o := Op{Op: "create_parent", ID: id, Title: "Parent", MemberIDs: []string{id, id}}
	got, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"op":"create_parent","id":"` + id + `","member_ids":["` + id + `","` + id + `"],"title":"Parent","kind":"topic","aliases":[],"facts":[]}`
	if string(got) != want {
		t.Errorf("json.Marshal(%+v) = %s, want %s", o, got, want)
	}
}
