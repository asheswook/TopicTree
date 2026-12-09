// Package scripted has the deterministic fakes of the parity scenarios
// (parity/fakes.ts): an embedder and a language model that answers from a
// script. It is imported only by tests.
package scripted

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree"
)

// Embed is fakeEmbed: 10 per occurrence of each vocabulary word in the
// lowercased text, 1 in the last dimension and 1 in a bucket chosen by the
// sum of the text's UTF-16 code units. All values are small integers, so
// float32 storage keeps them exact.
func Embed(vocab []string, text string) []float64 {
	v := make([]float64, tree.KnowledgeEmbeddingDimensions)
	v[1023] = 1
	lower := jsstr.Lower(text)
	for i, word := range vocab {
		v[i] += 10 * float64(strings.Count(lower, word))
	}
	sum := 0
	for _, u := range utf16.Encode([]rune(text)) {
		sum += int(u)
	}
	v[900+sum%97]++
	return v
}

// Embedder embeds with Embed.
type Embedder struct{ Vocab []string }

// Embed returns one vector per text.
func (e Embedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, len(texts))
	for i, t := range texts {
		out[i] = Embed(e.Vocab, t)
	}
	return out, nil
}

// Key is answerKey: the tool name plus the ids the decision is about.
func Key(tool string, data map[string]any) string {
	str := func(v any) string { s, _ := v.(string); return s }
	obj := func(v any) map[string]any { m, _ := v.(map[string]any); return m }
	switch tool {
	case "tree_attach":
		first := obj(data["current_exchange"].([]any)[0])
		return tool + ":" + str(first["message_id"])
	case "tree_summary_patch", "tree_split_confirm":
		return tool + ":" + str(obj(data["node"])["id"])
	case "tree_ancestor_summary":
		return tool + ":" + str(obj(data["ancestor"])["id"])
	case "tree_same_topic":
		return tool + ":" + str(obj(data["a"])["id"]) + "|" + str(obj(data["b"])["id"])
	case "tree_merge_summary":
		return tool + ":" + str(obj(data["keep"])["id"]) + "|" + str(obj(data["absorb"])["id"])
	case "tree_parent_theme":
		var ids []string
		for _, n := range data["nodes"].([]any) {
			ids = append(ids, str(obj(n)["id"]))
		}
		return tool + ":" + strings.Join(ids, "|")
	case "tree_link_confirm":
		return tool + ":" + str(obj(data["current"])["id"])
	case "tree_select":
		return tool + ":" + str(data["query"])
	}
	return tool
}

// Request is one recorded model request, as the parity goldens store it.
type Request struct {
	Tool   string `json:"tool"`
	System string `json:"system"`
	User   string `json:"user"`
	// Key is Key(tool, user data); it is not part of the golden.
	Key string `json:"-"`
}

// Model answers from a script: each key's answers in order, then the
// "tool:*" default forever; with no answer it replies with text only. Answer
// rewrites the chosen answer (for example to fill in ids) and may be nil. Use
// a pointer; it is safe for concurrent use.
type Model struct {
	Script map[string][]string
	// Rewrite, if set, edits an answer given the request data.
	Rewrite func(answer string, data map[string]any) string
	// Hold, if set, is called before answering and may block (for example
	// until ctx ends); a non-nil error is returned as the model's error.
	Hold func(ctx context.Context) error

	mu       sync.Mutex
	used     map[string]int
	requests []Request
}

// Respond implements fncall.Model.
func (m *Model) Respond(ctx context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	b, err := jsstr.Marshal(tool)
	if err != nil {
		return fncall.Response{}, err
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(messages[1].Content), &data); err != nil {
		return fncall.Response{}, err
	}
	key := Key(tool.Name, data)
	m.mu.Lock()
	m.requests = append(m.requests, Request{Tool: string(b), System: messages[0].Content, User: messages[1].Content, Key: key})
	if m.used == nil {
		m.used = map[string]int{}
	}
	var answer string
	found := false
	if list, n := m.Script[key], m.used[key]; n < len(list) {
		m.used[key] = n + 1
		answer, found = list[n], true
	} else if d := m.Script[tool.Name+":*"]; len(d) > 0 {
		answer, found = d[0], true
	}
	m.mu.Unlock()
	if m.Hold != nil {
		if err := m.Hold(ctx); err != nil {
			return fncall.Response{}, err
		}
	}
	if !found {
		return fncall.Response{Text: "모르겠습니다"}, nil
	}
	if id, ok := data["new_node_id"].(string); ok {
		answer = strings.ReplaceAll(answer, "{{new}}", id)
	} else {
		answer = strings.ReplaceAll(answer, "{{new}}", "")
	}
	if m.Rewrite != nil {
		answer = m.Rewrite(answer, data)
	}
	return fncall.Response{Calls: []fncall.Call{{Name: tool.Name, Arguments: answer}}}, nil
}

// Requests returns the requests recorded so far and forgets them.
func (m *Model) Requests() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.requests
	m.requests = nil
	return out
}

// IDs returns a generator of the ids parity/fakes.ts genId produces:
// 00000000-0000-4000-a000-00000000000n for n = 1, 2, ...
func IDs() func() string {
	var mu sync.Mutex
	n := 0
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		n++
		s := strconv.Itoa(n)
		return "00000000-0000-4000-a000-" + strings.Repeat("0", 12-len(s)) + s
	}
}
