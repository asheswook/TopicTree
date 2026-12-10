package fncall_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/retrieval"
)

type round struct {
	Calls []fncall.Call `json:"calls"`
	Text  string        `json:"text"`
}

type goldens struct {
	Schemas    map[string]string `json:"schemas"`
	Validation []struct {
		Tool   string `json:"tool"`
		Text   string `json:"text"`
		Error  string `json:"error"`
		Syntax bool   `json:"syntax"`
	} `json:"validation"`
	Asks []struct {
		Name        string          `json:"name"`
		Tool        string          `json:"tool"`
		Rounds      int             `json:"rounds"`
		Check       string          `json:"check"`
		Data        json.RawMessage `json:"data"`
		Instruction string          `json:"instruction"`
		Replies     []round         `json:"replies"`
		Requests    []struct {
			Messages []fncall.Message `json:"messages"`
			Tool     string           `json:"tool"`
		} `json:"requests"`
		Result    json.RawMessage `json:"result"`
		Exhausted *struct {
			Name, Reason, Message string
		} `json:"exhausted"`
	} `json:"asks"`
}

func schemas() map[string]*fncall.Schema {
	all := growth.Schemas()
	all["tree_select"] = retrieval.SelectionSchema
	return all
}

func TestSchemas(t *testing.T) {
	var g goldens
	golden.Load(t, "fncall.json", &g)
	all := schemas()
	if len(all) != len(g.Schemas) {
		t.Errorf("%d schemas, want %d", len(all), len(g.Schemas))
	}
	for name, want := range g.Schemas {
		got, err := all[name].JSONSchema()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s JSON schema:\n got %s\nwant %s", name, got, want)
		}
	}
}

func TestValidation(t *testing.T) {
	var g goldens
	golden.Load(t, "fncall.json", &g)
	all := schemas()
	for _, c := range g.Validation {
		err := all[c.Tool].ValidateJSON(c.Text)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != c.Error {
			t.Errorf("%s %.80q:\n got %s\nwant %s", c.Tool, c.Text, got, c.Error)
		}
	}
}

// replay answers with recorded replies and records the requests.
type replay struct {
	replies  []round
	requests []fncall.Message
	tools    []fncall.Tool
	n        int
}

func (r *replay) Respond(_ context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	r.requests = append(r.requests, messages...)
	r.tools = append(r.tools, tool)
	var reply round
	if r.n < len(r.replies) {
		reply = r.replies[r.n]
	}
	r.n++
	return fncall.Response{Calls: reply.Calls, Text: reply.Text}, nil
}

// answer holds tree_select and tree_same_topic answers; fields are in the
// schemas' key order, so jsstr.Marshal writes what zod's parse returned.
type answer struct {
	NodeIDs    []string `json:"node_ids,omitzero"`
	SameTopic  *bool    `json:"same_topic,omitzero"`
	Confidence *float64 `json:"confidence,omitzero"`
	Rationale  *string  `json:"rationale,omitzero"`
}

func TestAsk(t *testing.T) {
	var g goldens
	golden.Load(t, "fncall.json", &g)
	all := schemas()
	for _, c := range g.Asks {
		t.Run(c.Name, func(t *testing.T) {
			m := &replay{replies: c.Replies}
			var data bytes.Buffer
			if err := json.Compact(&data, c.Data); err != nil {
				t.Fatal(err)
			}
			spec := fncall.Spec[answer]{Name: c.Tool, Schema: all[c.Tool], Instruction: c.Instruction, Data: json.RawMessage(data.Bytes()), Rounds: c.Rounds}
			if c.Check != "" {
				spec.Check = func(v answer) error {
					for _, id := range v.NodeIDs {
						if id != "a" {
							return errors.New("noncandidate_selection")
						}
					}
					return nil
				}
			}
			got, err := fncall.Ask(t.Context(), m, spec)
			if c.Exhausted != nil {
				v, ok := errors.AsType[*fncall.ValidationExhaustedError](err)
				if !ok {
					t.Fatalf("Ask error = %v, want ValidationExhaustedError", err)
				}
				if v.Name != c.Exhausted.Name || v.Reason != c.Exhausted.Reason || v.Error() != c.Exhausted.Message {
					t.Errorf("exhausted = %q, want %q", v.Error(), c.Exhausted.Message)
				}
			} else {
				if err != nil {
					t.Fatalf("Ask: %v", err)
				}
				golden.Check(t, "result", got, c.Result)
			}
			if len(m.tools) != len(c.Requests) {
				t.Fatalf("%d requests, want %d", len(m.tools), len(c.Requests))
			}
			for i, want := range c.Requests {
				tool, err := json.Marshal(m.tools[i])
				if err != nil {
					t.Fatal(err)
				}
				if diff := golden.Diff(tool, []byte(want.Tool)); diff != "" {
					t.Errorf("request %d tool: %s", i, diff)
				}
				if diff := cmp.Diff(want.Messages, m.requests[2*i:2*i+2]); diff != "" {
					t.Errorf("request %d messages (-want +got):\n%s", i, diff)
				}
			}
		})
	}
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := fncall.Ask(ctx, &replay{}, fncall.Spec[answer]{Name: "tree_select", Schema: retrieval.SelectionSchema})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Ask with a cancelled context = %v, want context.Canceled", err)
	}
}

// textRoute cannot force a call: it returns ErrNoForcedCall for any tool,
// then answers tool-less requests with texts in order.
type textRoute struct {
	texts    []string
	requests [][]fncall.Message
	tools    []fncall.Tool
}

func (r *textRoute) Respond(_ context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	r.tools = append(r.tools, tool)
	if tool.Name != "" {
		return fncall.Response{}, fncall.ErrNoForcedCall
	}
	r.requests = append(r.requests, messages)
	n := len(r.requests) - 1
	if n >= len(r.texts) {
		return fncall.Response{}, nil
	}
	return fncall.Response{Text: r.texts[n]}, nil
}

// A model that cannot force a call is asked for JSON text with the schema in
// the instructions; the text is validated, and repaired, like a call.
func TestAskTextFallback(t *testing.T) {
	m := &textRoute{texts: []string{
		"I think they are the same.",                                    // no object: invalid_call
		"```json\n{\"same_topic\":\"yes\",\"rationale\":\"r\"}\n```",    // schema error
		"Here: {\"same_topic\":true,\"rationale\":\"same subject\"} ok", // accepted
	}}
	spec := fncall.Spec[answer]{Name: "tree_same_topic", Schema: growth.Schemas()["tree_same_topic"], Instruction: "Decide.", Data: map[string]int{"a": 1}}
	got, err := fncall.Ask(t.Context(), m, spec)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if got.SameTopic == nil || !*got.SameTopic || *got.Rationale != "same subject" {
		t.Errorf("Ask = %+v", got)
	}
	if len(m.tools) != 4 || m.tools[0].Name != "tree_same_topic" || m.tools[1].Name != "" {
		t.Errorf("tools = %+v, want one forced attempt then three text rounds", m.tools)
	}
	sys := m.requests[0][0].Content
	if !strings.Contains(sys, "exactly one JSON object") || !strings.Contains(sys, `"same_topic"`) || strings.Contains(sys, "Previous output rejected") {
		t.Errorf("first text round system = %q", sys)
	}
	if !strings.Contains(m.requests[1][0].Content, "Previous output rejected. Correct it: invalid_call") {
		t.Errorf("second round system = %q", m.requests[1][0].Content)
	}
	if !strings.Contains(m.requests[2][0].Content, "Previous output rejected") {
		t.Errorf("third round system = %q", m.requests[2][0].Content)
	}

	// All rounds rejected: ValidationExhaustedError, as for calls.
	_, err = fncall.Ask(t.Context(), &textRoute{}, spec)
	if _, ok := errors.AsType[*fncall.ValidationExhaustedError](err); !ok {
		t.Errorf("Ask with empty answers = %v", err)
	}
}
