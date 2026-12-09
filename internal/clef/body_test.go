package clef

import (
	"testing"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/tree"
)

func TestBodyGolden(t *testing.T) {
	var fixture []struct {
		Name    string
		Request tree.ClefRequest
		Want    string
	}
	golden.Load(t, "body.json", &fixture)
	for _, tc := range fixture {
		t.Run(tc.Name, func(t *testing.T) {
			body, err := Body(tc.Request)
			if err != nil {
				t.Fatalf("Body: %v", err)
			}
			if got := string(body); got != tc.Want {
				i := 0
				for i < min(len(got), len(tc.Want)) && got[i] == tc.Want[i] {
					i++
				}
				t.Errorf("Body differs at byte %d:\n got %q\nwant %q", i, got[max(0, i-16):min(i+48, len(got))], tc.Want[max(0, i-16):min(i+48, len(tc.Want))])
			}
		})
	}
}

func TestConstants(t *testing.T) {
	var c struct{ Uncertain string }
	golden.Load(t, "constants.json", &c)
	if Uncertain != c.Uncertain {
		t.Errorf("Uncertain = %q, want %q", Uncertain, c.Uncertain)
	}
}
