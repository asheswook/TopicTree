package jsstr_test

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/jsstr"
)

type stringsGolden struct {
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
	Lower []struct {
		Text, Want string // JSON string literals, so lone surrogates survive
	}
	CompareIDs []struct {
		A, B string
		Want int
	}
	CompareUTF16 []struct {
		A, B string // JSON string literals
		Want int
	}
	JSON struct {
		Numbers           []string
		Text, Stringified string
	}
}

func load(t *testing.T) stringsGolden {
	t.Helper()
	var g stringsGolden
	golden.Load(t, "strings.json", &g)
	return g
}

func unquote(t *testing.T, literal string) string {
	t.Helper()
	s, err := jsstr.Unquote([]byte(literal))
	if err != nil {
		t.Fatalf("Unquote(%s): %v", literal, err)
	}
	return s
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := jsstr.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal(%#v): %v", v, err)
	}
	return string(b)
}

func TestLength(t *testing.T) {
	for _, c := range load(t).Lengths {
		if got := jsstr.Len(c.Text); got != c.Units {
			t.Errorf("Len(%q) = %d, want %d", c.Text, got, c.Units)
		}
		if got := jsstr.PointCount(c.Text); got != c.Points {
			t.Errorf("PointCount(%q) = %d, want %d", c.Text, got, c.Points)
		}
	}
}

func TestSlice(t *testing.T) {
	for _, c := range load(t).Slices {
		var end []int
		if c.End != nil {
			end = []int{*c.End}
		}
		// Marshal shows a cut surrogate as \udXXX, exactly like JSON.stringify.
		if got := marshal(t, jsstr.Slice(c.Text, c.Start, end...)); got != c.Stringified {
			t.Errorf("Slice(%q, %d, %v) = %s, want %s", c.Text, c.Start, end, got, c.Stringified)
		}
	}
}

func TestSpace(t *testing.T) {
	g := load(t)
	for _, c := range g.Spaces {
		if got := jsstr.IsSpace(c.Point); got != c.Space {
			t.Errorf("IsSpace(%U) = %v, want %v", c.Point, got, c.Space)
		}
	}
	for _, c := range g.Splits {
		if got := jsstr.SplitSpace(c.Text); !slices.Equal(got, c.Split) {
			t.Errorf("SplitSpace(%q) = %q, want %q", c.Text, got, c.Split)
		}
		if got := jsstr.Fields(c.Text); !slices.Equal(got, c.Fields) {
			t.Errorf("Fields(%q) = %q, want %q", c.Text, got, c.Fields)
		}
		if got := jsstr.TrimSpace(c.Text); got != c.Trim {
			t.Errorf("TrimSpace(%q) = %q, want %q", c.Text, got, c.Trim)
		}
	}
}

func TestToFixed(t *testing.T) {
	for _, c := range load(t).Fixed {
		if got := jsstr.ToFixed(parseNumber(t, c.Number), c.Digits); got != c.Result {
			t.Errorf("ToFixed(%s, %d) = %q, want %q", c.Number, c.Digits, got, c.Result)
		}
	}
}

func TestLower(t *testing.T) {
	for _, c := range load(t).Lower {
		text := unquote(t, c.Text)
		if got := marshal(t, jsstr.Lower(text)); got != c.Want {
			t.Errorf("Lower(%s) = %s, want %s", c.Text, got, c.Want)
		}
	}
}

func TestCompare(t *testing.T) {
	g := load(t)
	for _, c := range g.CompareIDs {
		if got := jsstr.CompareIDs(c.A, c.B); got != c.Want {
			t.Errorf("CompareIDs(%q, %q) = %d, want %d", c.A, c.B, got, c.Want)
		}
	}
	for _, c := range g.CompareUTF16 {
		if got := jsstr.CompareUTF16(unquote(t, c.A), unquote(t, c.B)); got != c.Want {
			t.Errorf("CompareUTF16(%s, %s) = %d, want %d", c.A, c.B, got, c.Want)
		}
	}
}

func TestMarshal(t *testing.T) {
	g := load(t).JSON
	type nested struct {
		Z []string `json:"z"`
		A []int    `json:"a"`
		M *bool    `json:"m"`
	}
	// Integer-like keys come first, as JS enumerates them.
	value := struct {
		Nine   string    `json:"9"`
		Text   string    `json:"text"`
		Two    string    `json:"2"`
		Floats []float64 `json:"floats"`
		Nested nested    `json:"nested"`
		Absent string    `json:"absent,omitempty"`
	}{
		Nine: "nine", Text: g.Text, Two: "two",
		Nested: nested{Z: []string{jsstr.Slice("😀", 0, 1), jsstr.Slice("😀", 1)}, A: []int{}},
	}
	for _, number := range g.Numbers {
		value.Floats = append(value.Floats, parseNumber(t, number))
	}
	if got := marshal(t, value); got != g.Stringified {
		t.Errorf("Marshal = %s\nwant %s", got, g.Stringified)
	}
}

func TestUnquoteRoundTrip(t *testing.T) {
	for _, literal := range []string{`"plain"`, `"\ud83d"`, `"a\udc00b"`, `"\ud83d\ude00"`, `"\u0041\n\"\\\/"`, `"\ud800\ud800"`} {
		s := unquote(t, literal)
		var want string
		if err := json.Unmarshal([]byte(literal), &want); err != nil {
			t.Fatal(err)
		}
		if got := marshal(t, s); jsstr.ToUTF8(s) != want {
			t.Errorf("Unquote(%s) = %s; UTF-8 form %q, want %q", literal, got, jsstr.ToUTF8(s), want)
		}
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
