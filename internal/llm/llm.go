// Package llm has thin clients for the OpenAI Responses API and the Anthropic
// Messages API. Both implement fncall.Model with one forced function call.
//
// They use net/http directly: each needs one POST and a few response fields,
// which is less code than adapting an SDK's request types, and it keeps the
// tool's JSON schema bytes exactly as fncall produced them.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
)

// Auxiliary model defaults (upstream auxiliary-model.ts).
const (
	AuxClaudeModel   = "claude-haiku-5-5"
	AuxOpenAIModel   = "gpt-6-luna"
	AuxOpenAIEffort  = "medium"
	AuxClaudeTimeout = 5 * time.Second
	AuxOpenAITimeout = 8 * time.Second
)

// AuxChoice is the auxiliary model for a run's model.
type AuxChoice struct {
	Model string
	// Effort is the reasoning effort ("" for none).
	Effort  string
	Timeout time.Duration
}

// AuxOptions overrides the defaults of Auxiliary; zero fields use them.
type AuxOptions struct {
	ClaudeModel, OpenAIModel, OpenAIEffort string
	// Timeout overrides both family timeouts.
	Timeout time.Duration
}

// Auxiliary picks the small model of the same family as base: a model whose
// name starts with "claude" gets the Claude model (5 s), anything else the
// OpenAI model with medium reasoning (8 s).
func Auxiliary(base string, opt AuxOptions) AuxChoice {
	or := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}
	c := AuxChoice{Model: or(opt.OpenAIModel, AuxOpenAIModel), Effort: or(opt.OpenAIEffort, AuxOpenAIEffort), Timeout: AuxOpenAITimeout}
	if strings.HasPrefix(base, "claude") {
		c = AuxChoice{Model: or(opt.ClaudeModel, AuxClaudeModel), Timeout: AuxClaudeTimeout}
	}
	if opt.Timeout != 0 {
		c.Timeout = opt.Timeout
	}
	return c
}

// post sends body as JSON and decodes a 2xx JSON answer into out.
func post(ctx context.Context, client *http.Client, url string, header http.Header, body any, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	r.Header = header.Clone()
	r.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return &StatusError{Status: resp.StatusCode, Body: string(data[:min(len(data), 500)])}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// StatusError is a non-2xx answer from a model API.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

// OpenAI calls the Responses API (POST {BaseURL}/responses).
type OpenAI struct {
	APIKey, Model string
	// Token, if set, returns the bearer token for each request instead of
	// APIKey (a Sign in with ChatGPT access token, refreshed as needed).
	Token func(ctx context.Context) (string, error)
	// Effort is the reasoning effort; "" sends none.
	Effort string
	// BaseURL defaults to https://api.openai.com/v1.
	BaseURL string
	HTTP    *http.Client
	// Stream asks for server-sent events and reads them to
	// response.completed, and moves system messages into "instructions".
	// The Sign in with ChatGPT route requires both (with store:false, which
	// every request sends).
	Stream bool
	// NoForce marks a route that cannot force a function call: Respond
	// returns fncall.ErrNoForcedCall for a tool, and fncall asks for JSON
	// text instead.
	NoForce bool
}

type openAITool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Strict      bool            `json:"strict"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAIRequest struct {
	Model             string            `json:"model"`
	Instructions      string            `json:"instructions,omitempty"`
	Input             []fncall.Message  `json:"input"`
	Tools             []openAITool      `json:"tools,omitempty"`
	ToolChoice        map[string]string `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool             `json:"parallel_tool_calls,omitempty"`
	Store             bool              `json:"store"`
	Stream            bool              `json:"stream,omitempty"`
	Reasoning         map[string]string `json:"reasoning,omitempty"`
}

type openAIItem struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type openAIResponse struct {
	Output []openAIItem `json:"output"`
}

// Respond forces one call of tool, or, for a tool with no Name, asks for a
// text answer with no tools.
func (o *OpenAI) Respond(ctx context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	if o.NoForce && tool.Name != "" {
		return fncall.Response{}, fncall.ErrNoForcedCall
	}
	req := openAIRequest{Model: o.Model, Input: messages, Stream: o.Stream}
	if tool.Name != "" {
		no := false
		req.Tools = []openAITool{{Type: "function", Name: tool.Name, Description: tool.Description, Strict: tool.Strict, Parameters: tool.Parameters}}
		req.ToolChoice = map[string]string{"type": "function", "name": tool.Name}
		req.ParallelToolCalls = &no
	}
	if o.Stream {
		var system []string
		req.Input = nil
		for _, m := range messages {
			if m.Role == "system" {
				system = append(system, m.Content)
				continue
			}
			req.Input = append(req.Input, m)
		}
		req.Instructions = strings.Join(system, "\n\n")
	}
	if o.Effort != "" {
		req.Reasoning = map[string]string{"effort": o.Effort}
	}
	base := o.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	key := o.APIKey
	if o.Token != nil {
		var err error
		if key, err = o.Token(ctx); err != nil {
			return fncall.Response{}, fmt.Errorf("openai: %w", err)
		}
	}
	header := http.Header{"Authorization": {"Bearer " + key}}
	var resp openAIResponse
	var err error
	if o.Stream {
		header.Set("Accept", "text/event-stream")
		resp, err = postStream(ctx, o.HTTP, base+"/responses", header, req)
	} else {
		err = post(ctx, o.HTTP, base+"/responses", header, req, &resp)
	}
	if err != nil {
		return fncall.Response{}, fmt.Errorf("openai: %w", err)
	}
	var out fncall.Response
	for _, item := range resp.Output {
		switch item.Type {
		case "function_call":
			out.Calls = append(out.Calls, fncall.Call{Name: item.Name, Arguments: item.Arguments})
		case "message":
			for _, c := range item.Content {
				if c.Type == "output_text" {
					out.Text += c.Text
				}
			}
		}
	}
	return out, nil
}

// postStream sends body and reads the Responses event stream until
// response.completed. The completed response's output is used; when it is
// empty (some routes send it bare), the items from response.output_item.done
// are.
func postStream(ctx context.Context, client *http.Client, url string, header http.Header, body any) (openAIResponse, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return openAIResponse{}, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return openAIResponse{}, err
	}
	r.Header = header.Clone()
	r.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(r)
	if err != nil {
		return openAIResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)) // best effort, for the message
		return openAIResponse{}, &StatusError{Status: resp.StatusCode, Body: string(data[:min(len(data), 500)])}
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	var items []openAIItem
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" || line == "[DONE]" {
			continue
		}
		var ev struct {
			Type     string          `json:"type"`
			Item     openAIItem      `json:"item"`
			Response openAIResponse  `json:"response"`
			Error    json.RawMessage `json:"error"`
			Message  string          `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return openAIResponse{}, fmt.Errorf("decode event: %w", err)
		}
		switch ev.Type {
		case "response.output_item.done":
			items = append(items, ev.Item)
		case "response.completed":
			if len(ev.Response.Output) == 0 {
				ev.Response.Output = items
			}
			return ev.Response, nil
		case "response.failed", "response.incomplete", "error":
			return openAIResponse{}, &StreamError{Event: ev.Type, Detail: jsonDetail(line)}
		}
	}
	if err := sc.Err(); err != nil {
		return openAIResponse{}, err
	}
	return openAIResponse{}, errors.New("event stream ended before response.completed")
}

// jsonDetail cuts an event to 500 bytes for an error message.
func jsonDetail(s string) string { return s[:min(len(s), 500)] }

// StreamError is a response.failed, response.incomplete or error event.
type StreamError struct {
	Event, Detail string
}

func (e *StreamError) Error() string { return e.Event + ": " + e.Detail }

// Anthropic calls the Messages API (POST {BaseURL}/messages).
type Anthropic struct {
	APIKey, Model string
	// MaxTokens defaults to 16384.
	MaxTokens int
	// BaseURL defaults to https://api.anthropic.com/v1.
	BaseURL string
	HTTP    *http.Client
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
	Strict      bool            `json:"strict"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicRequest struct {
	Model      string             `json:"model"`
	MaxTokens  int                `json:"max_tokens"`
	System     string             `json:"system,omitempty"`
	Messages   []anthropicMessage `json:"messages"`
	Tools      []anthropicTool    `json:"tools,omitempty"`
	ToolChoice map[string]any     `json:"tool_choice,omitempty"`
}

type anthropicResponse struct {
	Content []struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
		Text  string          `json:"text"`
	} `json:"content"`
}

// Respond forces one call of tool (a tool with no Name asks for text). System
// messages are joined into the system prompt; the tool input object is
// returned as the call's arguments, byte for byte.
func (a *Anthropic) Respond(ctx context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	req := anthropicRequest{Model: a.Model, MaxTokens: a.MaxTokens}
	if tool.Name != "" {
		req.Tools = []anthropicTool{{Name: tool.Name, Description: tool.Description, InputSchema: tool.Parameters, Strict: tool.Strict}}
		req.ToolChoice = map[string]any{"type": "tool", "name": tool.Name, "disable_parallel_tool_use": true}
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = 16384
	}
	var system []string
	for _, m := range messages {
		if m.Role == "system" {
			system = append(system, m.Content)
			continue
		}
		req.Messages = append(req.Messages, anthropicMessage(m))
	}
	req.System = strings.Join(system, "\n\n")
	base := a.BaseURL
	if base == "" {
		base = "https://api.anthropic.com/v1"
	}
	header := http.Header{"X-Api-Key": {a.APIKey}, "Anthropic-Version": {"2023-06-01"}}
	var resp anthropicResponse
	if err := post(ctx, a.HTTP, base+"/messages", header, req, &resp); err != nil {
		return fncall.Response{}, fmt.Errorf("anthropic: %w", err)
	}
	var out fncall.Response
	for _, b := range resp.Content {
		switch b.Type {
		case "tool_use":
			out.Calls = append(out.Calls, fncall.Call{Name: b.Name, Arguments: string(b.Input)})
		case "text":
			out.Text += b.Text
		}
	}
	return out, nil
}
