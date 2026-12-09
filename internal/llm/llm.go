// Package llm has thin clients for the OpenAI Responses API and the Anthropic
// Messages API. Both implement fncall.Model with one forced function call.
//
// They use net/http directly: each needs one POST and a few response fields,
// which is less code than adapting an SDK's request types, and it keeps the
// tool's JSON schema bytes exactly as fncall produced them.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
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
	// Effort is the reasoning effort; "" sends none.
	Effort string
	// BaseURL defaults to https://api.openai.com/v1.
	BaseURL string
	HTTP    *http.Client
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
	Input             []fncall.Message  `json:"input"`
	Tools             []openAITool      `json:"tools"`
	ToolChoice        map[string]string `json:"tool_choice"`
	ParallelToolCalls bool              `json:"parallel_tool_calls"`
	Store             bool              `json:"store"`
	Reasoning         map[string]string `json:"reasoning,omitempty"`
}

type openAIResponse struct {
	Output []struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}

// Respond forces one call of tool.
func (o *OpenAI) Respond(ctx context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	req := openAIRequest{
		Model: o.Model, Input: messages,
		Tools:      []openAITool{{Type: "function", Name: tool.Name, Description: tool.Description, Strict: tool.Strict, Parameters: tool.Parameters}},
		ToolChoice: map[string]string{"type": "function", "name": tool.Name},
	}
	if o.Effort != "" {
		req.Reasoning = map[string]string{"effort": o.Effort}
	}
	base := o.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	var resp openAIResponse
	if err := post(ctx, o.HTTP, base+"/responses", http.Header{"Authorization": {"Bearer " + o.APIKey}}, req, &resp); err != nil {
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
	Tools      []anthropicTool    `json:"tools"`
	ToolChoice map[string]any     `json:"tool_choice"`
}

type anthropicResponse struct {
	Content []struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
		Text  string          `json:"text"`
	} `json:"content"`
}

// Respond forces one call of tool. System messages are joined into the
// system prompt; the tool input object is returned as the call's arguments,
// byte for byte.
func (a *Anthropic) Respond(ctx context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	req := anthropicRequest{
		Model: a.Model, MaxTokens: a.MaxTokens,
		Tools:      []anthropicTool{{Name: tool.Name, Description: tool.Description, InputSchema: tool.Parameters, Strict: tool.Strict}},
		ToolChoice: map[string]any{"type": "tool", "name": tool.Name, "disable_parallel_tool_use": true},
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
