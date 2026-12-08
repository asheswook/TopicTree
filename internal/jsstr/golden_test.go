package jsstr

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"testing"
)

func TestStringsGolden(t *testing.T) {
	data, err := os.ReadFile("../../parity/golden/strings.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Lengths []struct {
			Text          string
			Units, Points int
		}
		Slices []struct {
			Text        string
			Start       int
			End         *int
			Stringified string
		}
		Spaces []struct {
			Point rune
			Space bool
		}
		Splits []struct {
			Text, Trim    string
			Split, Fields []string
		}
		Fixed []struct {
			Number, Result string
			Digits         int
		}
		JSON struct {
			Numbers           []string
			Text, Stringified string
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range golden.Lengths {
		if got := Len(c.Text); got != c.Units {
			t.Errorf("Len(%q) = %d, want %d", c.Text, got, c.Units)
		}
		if got := PointCount(c.Text); got != c.Points {
			t.Errorf("PointCount(%q) = %d, want %d", c.Text, got, c.Points)
		}
	}
	for _, c := range golden.Slices {
		var end []int
		if c.End != nil {
			end = []int{*c.End}
		}
		got, err := Marshal(Slice(c.Text, c.Start, end...))
		if err != nil || string(got) != c.Stringified {
			t.Errorf("stringify Slice(%q, %d, %v) = %q, %v, want %q", c.Text, c.Start, end, got, err, c.Stringified)
		}
	}
	for _, c := range golden.Spaces {
		if got := IsSpace(c.Point); got != c.Space {
			t.Errorf("IsSpace(%U) = %v, want %v", c.Point, got, c.Space)
		}
	}
	for _, c := range golden.Splits {
		if got := SplitSpace(c.Text); !slices.Equal(got, c.Split) {
			t.Errorf("SplitSpace(%q) = %q, want %q", c.Text, got, c.Split)
		}
		if got := Fields(c.Text); !slices.Equal(got, c.Fields) {
			t.Errorf("Fields(%q) = %q, want %q", c.Text, got, c.Fields)
		}
		if got := TrimSpace(c.Text); got != c.Trim {
			t.Errorf("TrimSpace(%q) = %q, want %q", c.Text, got, c.Trim)
		}
	}
	for _, c := range golden.Fixed {
		if got := ToFixed(parseNumber(t, c.Number), c.Digits); got != c.Result {
			t.Errorf("ToFixed(%s, %d) = %q, want %q", c.Number, c.Digits, got, c.Result)
		}
	}
	type nested struct {
		Z []string `json:"z"`
		A []int    `json:"a"`
		M *bool    `json:"m"`
	}
	value := struct {
		Nine   string    `json:"9"`
		Text   string    `json:"text"`
		Two    string    `json:"2"`
		Floats []float64 `json:"floats"`
		Nested nested    `json:"nested"`
		Absent string    `json:"absent,omitempty"`
	}{
		Nine: "nine", Text: golden.JSON.Text, Two: "two",
		Nested: nested{Z: []string{Slice("😀", 0, 1), Slice("😀", 1)}, A: []int{}},
	}
	for _, number := range golden.JSON.Numbers {
		value.Floats = append(value.Floats, parseNumber(t, number))
	}
	got, err := Marshal(value)
	if err != nil || string(got) != golden.JSON.Stringified {
		t.Errorf("Marshal = %q, %v, want %q", got, err, golden.JSON.Stringified)
	}
}

func parseNumber(t *testing.T, text string) float64 {
	t.Helper()
	x, err := strconv.ParseFloat(text, 64)
	if err != nil {
		t.Fatal(err)
	}
	return x
}
