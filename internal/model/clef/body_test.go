package clef

import (
	"encoding/json"
	"os"
	"testing"

	"knowledgetree/internal/tree"
)

func TestBodyGolden(t *testing.T) {
	var fixture []struct {
		Name    string
		Request tree.ClefRequest
		Want    string
	}
	raw, err := os.ReadFile("../../../parity/golden/clef.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tc := range fixture {
		t.Run(tc.Name, func(t *testing.T) {
			body, err := Body(tc.Request)
			if err != nil {
				t.Fatal(err)
			}
			got := string(body)
			if got != tc.Want {
				var i int
				for i < min(len(got), len(tc.Want)) && got[i] == tc.Want[i] {
					i++
				}
				t.Fatalf("body differs at byte %d:\n got %q\nwant %q", i, got[max(0, i-16):min(i+48, len(got))], tc.Want[max(0, i-16):min(i+48, len(tc.Want))])
			}
		})
	}
}
