package tree

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/asheswook/topictree/internal/golden"
)

type stateScenario struct {
	Name            string
	Error, Code     string
	SchemaError     bool
	State           Snapshot
	Want, Evidence  json.RawMessage
	Ops, RawOps     json.RawMessage
	Context         ApplyContext
	IDs             []string
	CurrentSequence *int
}

// checkOutcome reports whether the scenario expects success; for failures it
// checks the error against the upstream code and message.
func checkOutcome(t *testing.T, f stateScenario, err error) bool {
	t.Helper()
	switch {
	case f.SchemaError:
		if !errors.Is(err, ErrSchema) {
			t.Errorf("error = %v, want ErrSchema (upstream ZodError)", err)
		}
		return false
	case f.Error != "":
		e, ok := errors.AsType[*Error](err)
		if !ok || e.Code != f.Code || e.Error() != f.Error {
			t.Errorf("error = %v, want *Error %s (%s)", err, f.Code, f.Error)
		}
		return false
	case err != nil:
		t.Fatalf("unexpected error: %v", err)
	}
	return true
}

// looseOps decodes ops without validation, giving ApplyOps the kind of stale
// or hand-built op that upstream re-parses and rejects.
func looseOps(t *testing.T, raw json.RawMessage) []Op {
	t.Helper()
	// Same fields and tags as Op, without Op's validating UnmarshalJSON.
	type plain Op
	var in []plain
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("decode raw ops: %v", err)
	}
	out := make([]Op, len(in))
	for i, o := range in {
		out[i] = Op(o)
	}
	return out
}

func TestApplyOpsGolden(t *testing.T) {
	var g struct{ Apply []stateScenario }
	golden.Load(t, "state.json", &g)
	for _, f := range g.Apply {
		t.Run(f.Name, func(t *testing.T) {
			var ops []Op
			if f.RawOps != nil {
				ops = looseOps(t, f.RawOps)
			} else {
				if err := json.Unmarshal(f.Ops, &ops); err != nil {
					t.Fatalf("decode ops (accepted upstream): %v", err)
				}
				golden.Check(t, "OpEvidence", OpEvidence(ops), f.Evidence)
			}
			before := image(f.State)
			got, err := ApplyOps(f.State, ops, f.Context)
			if checkOutcome(t, f, err) {
				golden.Check(t, "ApplyOps", got, f.Want)
			}
			if image(f.State) != before {
				t.Error("ApplyOps modified its input state")
			}
		})
	}
}

func TestForgetExchangesGolden(t *testing.T) {
	var g struct{ Forget []stateScenario }
	golden.Load(t, "state.json", &g)
	for _, f := range g.Forget {
		t.Run(f.Name, func(t *testing.T) {
			before := image(f.State)
			got, err := ForgetExchanges(f.State, f.IDs)
			if checkOutcome(t, f, err) {
				golden.Check(t, "ForgetExchanges", got, f.Want)
			}
			if image(f.State) != before {
				t.Error("ForgetExchanges modified its input state")
			}
		})
	}
}

func TestValidateStateGolden(t *testing.T) {
	var g struct{ Validate, Depth []stateScenario }
	golden.Load(t, "state.json", &g)
	for _, f := range g.Validate {
		t.Run("validate/"+f.Name, func(t *testing.T) {
			var err error
			if f.CurrentSequence == nil {
				err = ValidateState(f.State)
			} else {
				err = ValidateState(f.State, *f.CurrentSequence)
			}
			checkOutcome(t, f, err)
		})
	}
	for _, f := range g.Depth {
		t.Run("depth/"+f.Name, func(t *testing.T) {
			if checkOutcome(t, f, RecomputeDepth(&f.State)) {
				golden.Check(t, "RecomputeDepth", f.State, f.Want)
			}
		})
	}
}

func TestStateHelpersGolden(t *testing.T) {
	var g struct {
		Helpers []struct {
			Target, Root, Text, Hash                  string
			Embed                                     json.RawMessage
			Ancestors, Descendants, Children, Members []string
			Related, NoiseOnly                        bool
		}
		HelperState      Snapshot
		Parent           string
		Live, Candidates []string
		Owners           [][2]string
	}
	golden.Load(t, "state.json", &g)
	ids := func(ns []Node) []string {
		out := make([]string, 0, len(ns))
		for _, n := range ns {
			out = append(out, n.ID)
		}
		return out
	}
	s := g.HelperState
	same := func(what string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", what, got, want)
		}
	}
	for _, f := range g.Helpers {
		same("Ancestors("+f.Target+")", ids(Ancestors(s, f.Target)), f.Ancestors)
		same("Descendants("+f.Target+")", ids(Descendants(s, f.Target)), f.Descendants)
		same("Children("+f.Target+")", ids(Children(s, f.Target)), f.Children)
		if got := RootOf(s, f.Target); got != f.Root {
			t.Errorf("RootOf(%s) = %s, want %s", f.Target, got, f.Root)
		}
		if got := Related(s, f.Target, g.Parent); got != f.Related {
			t.Errorf("Related(%s, %s) = %v, want %v", f.Target, g.Parent, got, f.Related)
		}
		n := ByID(s, f.Target)
		if n == nil {
			if f.Embed != nil {
				t.Errorf("ByID(%s) = nil, want a node", f.Target)
			}
			continue
		}
		same("Members("+f.Target+")", Members(s, *n), f.Members)
		if got := NoiseOnly(s, *n); got != f.NoiseOnly {
			t.Errorf("NoiseOnly(%s) = %v, want %v", f.Target, got, f.NoiseOnly)
		}
		if got := NodeText(*n); got != f.Text {
			t.Errorf("NodeText(%s) = %q, want %q", f.Target, got, f.Text)
		}
		golden.Check(t, "EmbedText("+f.Target+")", EmbedText(*n), f.Embed)
		if got := SHA256Hex(EmbedText(*n)); got != f.Hash {
			t.Errorf("SHA256Hex(EmbedText(%s)) = %s, want %s", f.Target, got, f.Hash)
		}
	}
	same("Live", ids(Live(s)), g.Live)
	same("CandidateNodes", ids(CandidateNodes(s)), g.Candidates)
	for _, pair := range g.Owners {
		got := ""
		if n := OwnerNodeOf(s, pair[0]); n != nil {
			got = n.ID
		}
		if got != pair[1] {
			t.Errorf("OwnerNodeOf(%s) = %q, want %q", pair[0], got, pair[1])
		}
	}
}

func TestErrorMessage(t *testing.T) {
	for _, c := range []struct {
		err  *Error
		want string
	}{
		{&Error{Code: "self_merge"}, "self_merge"},
		{&Error{"parent_cycle", "n1"}, "parent_cycle:n1"},
	} {
		if got := c.err.Error(); got != c.want {
			t.Errorf("%#v.Error() = %q, want %q", c.err, got, c.want)
		}
	}
}

func TestApplyOpsRejectsFieldOutsideVariant(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	ops := []Op{{Op: "drop_node", NodeID: id, Title: "stray"}}
	_, err := ApplyOps(EmptyState(), ops, ApplyContext{UserMessageID: id, Sequence: 1})
	if !errors.Is(err, ErrSchema) {
		t.Errorf("ApplyOps(%+v) error = %v, want ErrSchema (zod .strict rejects unknown keys)", ops, err)
	}
}
