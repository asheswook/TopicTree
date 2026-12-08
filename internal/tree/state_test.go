package tree

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"knowledgetree/internal/jsstr"
)

func TestStateGolden(t *testing.T) {
	type scenario struct {
		Name, Error, Code string
		State             TreeState
		Want, Evidence    json.RawMessage
		Ops               []Op
		Context           ApplyContext
		IDs               []string
		CurrentSequence   *int
	}
	var g struct {
		Apply, Forget, Validate, Depth []scenario
		Helpers                        []struct {
			Target, Root, Text, Hash                  string
			Embed                                     json.RawMessage
			Ancestors, Descendants, Children, Members []string
			Related, NoiseOnly                        bool
		}
		HelperState      TreeState
		Parent           string
		Live, Candidates []string
		Owners           [][2]string
	}
	b, err := os.ReadFile("../../parity/golden/state.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, f scenario, err error) bool {
		t.Helper()
		if f.Error == "" {
			if err != nil {
				t.Fatal(err)
			}
			return true
		}
		var treeErr *TreeError
		if !errors.As(err, &treeErr) || treeErr.Code != f.Code || treeErr.Error() != f.Error {
			t.Fatalf("error = %v, want TreeError %s (%s)", err, f.Code, f.Error)
		}
		return false
	}
	for _, f := range g.Apply {
		t.Run("apply/"+f.Name, func(t *testing.T) {
			pre := image(f.State)
			checkStateJSON(t, OpEvidence(f.Ops), f.Evidence)
			got, err := ApplyOps(f.State, f.Ops, f.Context)
			if check(t, f, err) {
				checkStateJSON(t, got, f.Want)
			}
			if image(f.State) != pre {
				t.Fatal("ApplyOps modified the input")
			}
		})
	}
	for _, f := range g.Forget {
		t.Run("forget/"+f.Name, func(t *testing.T) {
			pre := image(f.State)
			got, err := ForgetExchanges(f.State, f.IDs)
			if check(t, f, err) {
				checkStateJSON(t, got, f.Want)
			}
			if image(f.State) != pre {
				t.Fatal("ForgetExchanges modified the input")
			}
		})
	}
	for _, f := range g.Validate {
		t.Run("validate/"+f.Name, func(t *testing.T) {
			if f.CurrentSequence == nil {
				check(t, f, ValidateState(f.State))
			} else {
				check(t, f, ValidateState(f.State, *f.CurrentSequence))
			}
		})
	}
	for _, f := range g.Depth {
		t.Run("depth/"+f.Name, func(t *testing.T) {
			if check(t, f, RecomputeDepth(&f.State)) {
				checkStateJSON(t, f.State, f.Want)
			}
		})
	}
	ids := func(ns []Node) []string {
		out := make([]string, 0, len(ns))
		for _, n := range ns {
			out = append(out, n.ID)
		}
		return out
	}
	s := g.HelperState
	assertIDs := func(t *testing.T, what string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v; want %v", what, got, want)
		}
	}
	for _, f := range g.Helpers {
		t.Run("helpers/"+f.Target, func(t *testing.T) {
			assertIDs(t, "ancestors", ids(Ancestors(s, f.Target)), f.Ancestors)
			assertIDs(t, "descendants", ids(Descendants(s, f.Target)), f.Descendants)
			assertIDs(t, "children", ids(Children(s, f.Target)), f.Children)
			if RootOf(s, f.Target) != f.Root || Related(s, f.Target, g.Parent) != f.Related {
				t.Fatal("root or related mismatch")
			}
			if n := ByID(s, f.Target); n != nil {
				assertIDs(t, "members", Members(s, *n), f.Members)
				if NoiseOnly(s, *n) != f.NoiseOnly || NodeText(*n) != f.Text || SHA256Hex(EmbedText(*n)) != f.Hash {
					t.Fatal("noise, node text, or embedding hash mismatch")
				}
				checkStateJSON(t, EmbedText(*n), f.Embed)
			} else if f.Embed != nil {
				t.Fatal("missing node")
			}
		})
	}
	assertIDs(t, "live", ids(Live(s)), g.Live)
	assertIDs(t, "candidates", ids(CandidateNodes(s)), g.Candidates)
	for _, pair := range g.Owners {
		if n := OwnerNodeOf(s, pair[0]); n == nil || n.ID != pair[1] {
			t.Errorf("owner of %s = %v; want %s", pair[0], n, pair[1])
		}
	}
}

func checkStateJSON(t *testing.T, got any, raw json.RawMessage) {
	t.Helper()
	actual, err := jsstr.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Compact(&want, raw); err != nil {
		t.Fatal(err)
	}
	if expected := want.Bytes(); !bytes.Equal(actual, expected) {
		i := 0
		for i < min(len(actual), len(expected)) && actual[i] == expected[i] {
			i++
		}
		start := max(0, i-40)
		t.Fatalf("JSON differs at byte %d: got %q, want %q", i, actual[start:min(i+100, len(actual))], expected[start:min(i+100, len(expected))])
	}
}
