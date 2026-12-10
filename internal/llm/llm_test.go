package llm_test

import (
	"context"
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

// The Sign in with ChatGPT route: streaming, store:false, system text in
// instructions, a bearer token from Token, and the answer read from the
// event stream up to response.completed.
func TestOpenAIStream(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer fresh" || r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"output\":[]}}\n\n"+
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"tree_same_topic\",\"arguments\":\"{\\\"same_topic\\\":true}\"}}\n\n"+
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n"+
			"data: {\"type\":\"never.read\"}\n\n")
	}))
	defer srv.Close()
	m := &llm.OpenAI{Token: func(context.Context) (string, error) { return "fresh", nil }, Model: "gpt-6-luna", Effort: "medium", BaseURL: srv.URL + "/v1", HTTP: srv.Client(), Stream: true}
	got, err := m.Respond(t.Context(), messages, tool)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if diff := cmp.Diff(fncall.Response{Calls: []fncall.Call{{Name: "tree_same_topic", Arguments: `{"same_topic":true}`}}}, got); diff != "" {
		t.Errorf("Respond (-want +got):\n%s", diff)
	}
	if body["stream"] != true || body["store"] != false || body["instructions"] != "지시" || body["max_output_tokens"] != nil || body["temperature"] != nil {
		t.Errorf("request body = %v", body)
	}
	if in := body["input"].([]any); len(in) != 1 {
		t.Errorf("input = %v, want the user message only", in)
	}

	// A failed response is an error; a stream that ends early is too.
	for _, events := range []string{
		"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\"}}}\n\n",
		"data: {\"type\":\"response.created\"}\n\n",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, events) }))
		m := &llm.OpenAI{Model: "m", BaseURL: srv.URL, HTTP: srv.Client(), Stream: true}
		if _, err := m.Respond(t.Context(), messages, tool); err == nil {
			t.Errorf("Respond with %q: no error", events)
		}
		srv.Close()
	}
}

// A route that cannot force a call says so before any request.
func TestOpenAINoForce(t *testing.T) {
	m := &llm.OpenAI{NoForce: true, BaseURL: "http://127.0.0.1:1"}
	if _, err := m.Respond(t.Context(), messages, tool); !errors.Is(err, fncall.ErrNoForcedCall) {
		t.Errorf("Respond = %v, want ErrNoForcedCall", err)
	}
}
