package llm_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/llm"
)

var (
	tool     = fncall.Tool{Type: "function", Name: "tree_same_topic", Description: fncall.ToolDescription, Strict: true, Parameters: json.RawMessage(`{"type":"object","properties":{"same_topic":{"type":"boolean"}}}`)}
	messages = []fncall.Message{{Role: "system", Content: "지시"}, {Role: "user", Content: `{"a":1}`}}
)

// server checks the request body against want and answers with reply.
func server(t *testing.T, path string, header map[string]string, want, reply string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("path = %s, want %s", r.URL.Path, path)
		}
		for k, v := range header {
			if got := r.Header.Get(k); got != v {
				t.Errorf("%s = %q, want %q", k, got, v)
			}
		}
		body, _ := io.ReadAll(r.Body)
		var got, w2 any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &w2); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(w2, got); diff != "" {
			t.Errorf("request body (-want +got):\n%s", diff)
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAI(t *testing.T) {
	srv := server(t, "/v1/responses", map[string]string{"Authorization": "Bearer key"},
		`{"model":"gpt-6-luna","input":[{"role":"system","content":"지시"},{"role":"user","content":"{\"a\":1}"}],
		  "tools":[{"type":"function","name":"tree_same_topic","description":"Knowledge tree decision only; no external action.","strict":true,"parameters":{"type":"object","properties":{"same_topic":{"type":"boolean"}}}}],
		  "tool_choice":{"type":"function","name":"tree_same_topic"},"parallel_tool_calls":false,"store":false,"reasoning":{"effort":"medium"}}`,
		`{"output":[{"type":"reasoning"},{"type":"message","content":[{"type":"output_text","text":"생각"}]},{"type":"function_call","name":"tree_same_topic","arguments":"{\"same_topic\":true}"}]}`)
	m := &llm.OpenAI{APIKey: "key", Model: "gpt-6-luna", Effort: "medium", BaseURL: srv.URL + "/v1", HTTP: srv.Client()}
	got, err := m.Respond(t.Context(), messages, tool)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	want := fncall.Response{Calls: []fncall.Call{{Name: "tree_same_topic", Arguments: `{"same_topic":true}`}}, Text: "생각"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Respond (-want +got):\n%s", diff)
	}
}

func TestAnthropic(t *testing.T) {
	srv := server(t, "/v1/messages", map[string]string{"X-Api-Key": "key", "Anthropic-Version": "2023-06-01"},
		`{"model":"claude-haiku-5-5","max_tokens":16384,"system":"지시","messages":[{"role":"user","content":"{\"a\":1}"}],
		  "tools":[{"name":"tree_same_topic","description":"Knowledge tree decision only; no external action.","input_schema":{"type":"object","properties":{"same_topic":{"type":"boolean"}}},"strict":true}],
		  "tool_choice":{"type":"tool","name":"tree_same_topic","disable_parallel_tool_use":true}}`,
		`{"content":[{"type":"text","text":"네"},{"type":"tool_use","id":"t","name":"tree_same_topic","input":{"same_topic":false,"rationale":"x"}}],"stop_reason":"tool_use"}`)
	m := &llm.Anthropic{APIKey: "key", Model: "claude-haiku-5-5", BaseURL: srv.URL + "/v1", HTTP: srv.Client()}
	got, err := m.Respond(t.Context(), messages, tool)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	want := fncall.Response{Calls: []fncall.Call{{Name: "tree_same_topic", Arguments: `{"same_topic":false,"rationale":"x"}`}}, Text: "네"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Respond (-want +got):\n%s", diff)
	}
}

func TestStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"slow down"}`)
	}))
	defer srv.Close()
	m := &llm.OpenAI{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := m.Respond(t.Context(), messages, tool)
	if e, ok := errors.AsType[*llm.StatusError](err); !ok || e.Status != http.StatusTooManyRequests {
		t.Errorf("Respond error = %v, want StatusError 429", err)
	}
}

func TestAuxiliary(t *testing.T) {
	tests := []struct {
		base string
		opt  llm.AuxOptions
		want llm.AuxChoice
	}{
		{"claude-opus-5", llm.AuxOptions{}, llm.AuxChoice{Model: "claude-haiku-5-5", Timeout: 5 * time.Second}},
		{"gpt-6", llm.AuxOptions{}, llm.AuxChoice{Model: "gpt-6-luna", Effort: "medium", Timeout: 8 * time.Second}},
		{"Claude-x", llm.AuxOptions{}, llm.AuxChoice{Model: "gpt-6-luna", Effort: "medium", Timeout: 8 * time.Second}},
		{"claude", llm.AuxOptions{ClaudeModel: "c", Timeout: time.Second}, llm.AuxChoice{Model: "c", Timeout: time.Second}},
		{"o5", llm.AuxOptions{OpenAIModel: "m", OpenAIEffort: "low"}, llm.AuxChoice{Model: "m", Effort: "low", Timeout: 8 * time.Second}},
	}
	for _, tt := range tests {
		if got := llm.Auxiliary(tt.base, tt.opt); got != tt.want {
			t.Errorf("Auxiliary(%q, %+v) = %+v, want %+v", tt.base, tt.opt, got, tt.want)
		}
	}
}
