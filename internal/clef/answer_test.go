package clef

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/tree"
)

func TestParseAnswerGolden(t *testing.T) {
	var g struct {
		Request tree.ClefRequest
		Cases   []struct {
			Name, Answer, Code, Error string
			Want                      *tree.ClefRaw
		}
	}
	golden.Load(t, "answer.json", &g)
	// Upstream messages for the two failure kinds.
	messages := map[error]string{
		ErrInvalidAnswer: "Classifier returned an invalid answer",
		ErrInvalidChoice: "Classifier returned an invalid choice",
	}
	for _, tc := range g.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			got, err := ParseAnswer([]byte(tc.Answer), g.Request)
			if tc.Want == nil {
				if tc.Code != Code {
					t.Fatalf("golden code = %q, want %q", tc.Code, Code)
				}
				var kind error
				for _, k := range []error{ErrInvalidAnswer, ErrInvalidChoice} {
					if errors.Is(err, k) {
						kind = k
					}
				}
				if kind == nil || messages[kind] != tc.Error {
					t.Errorf("ParseAnswer(%s) error = %v, want the error for %q", tc.Answer, err, tc.Error)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseAnswer(%s): %v", tc.Answer, err)
			}
			if diff := cmp.Diff(*tc.Want, got); diff != "" {
				t.Errorf("ParseAnswer(%s) mismatch (-want +got):\n%s", tc.Answer, diff)
			}
		})
	}
}

func TestParseAnswerIgnoresMS(t *testing.T) {
	req := tree.ClefRequest{Candidates: []tree.ClefCandidate{{Option: "context_0", Text: "x"}}}
	answer, err := json.Marshal(map[string]any{"answers": map[string]any{"context": map[string]any{
		"type": "choice", "choice": "context_0", "confidence": 0.5, "probabilities": map[string]float64{}, "ms": 99,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseAnswer(answer, req)
	if err != nil || got.MS != 0 {
		t.Errorf("ParseAnswer(%s) = %+v, %v; want MS 0 and no error", answer, got, err)
	}
}
