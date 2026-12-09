package fncall_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
