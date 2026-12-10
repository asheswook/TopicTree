package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/deliver"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
	"github.com/asheswook/topictree/internal/llm"
	"github.com/asheswook/topictree/internal/tree"
)

// Sample stdin payloads with the fields of docs/ADAPTERS.md, as the agents
// send them (extra fields included).
const (
	claudePrompt = `{"session_id":"abc123","prompt_id":"550e8400-e29b-41d4-a716-446655440000","transcript_path":"/home/u/.claude/projects/x/t.jsonl",
		"cwd":"/home/u/proj","permission_mode":"default","hook_event_name":"UserPromptSubmit","prompt":"How many Kafka replicas?"}`
	claudeStop = `{"session_id":"abc123","prompt_id":"550e8400-e29b-41d4-a716-446655440000","transcript_path":"/t.jsonl","cwd":"/home/u/proj",
		"permission_mode":"default","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"Three brokers.","background_tasks":[],"session_crons":[]}`
	codexPrompt = `{"session_id":"019a-thread","turn_id":"turn-7","transcript_path":null,"cwd":"/home/u/proj","hook_event_name":"UserPromptSubmit",
		"model":"gpt-6.2-codex","permission_mode":"default","prompt":"How many Kafka replicas?"}`
	codexStop = `{"session_id":"019a-thread","turn_id":"turn-7","transcript_path":null,"cwd":"/home/u/proj","hook_event_name":"Stop",
		"model":"gpt-6.2-codex","stop_hook_active":false,"last_assistant_message":"Three brokers."}`
)

// fakeService records the requests a hook makes and answers them.
type fakeService struct {
	mu       sync.Mutex
	requests []fakeRequest
	answer   func(r fakeRequest) (int, string)
}

type fakeRequest struct {
	Method, Path, Auth string
	Body               map[string]any
}

func (f *fakeService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req fakeRequest
	req.Method, req.Path, req.Auth = r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization")
	if err := json.NewDecoder(r.Body).Decode(&req.Body); err != nil && err != io.EOF {
		http.Error(w, err.Error(), 400)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	status, body := 200, `{"text":null}`
	if f.answer != nil {
		status, body = f.answer(req)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body) // the hook under test sees a short body as an error, which these tests cover
}

func (f *fakeService) got() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

// hookEnv is the environment of a hook run: a temp state dir for the log,
// no config file, and the service's address and token.
func hookEnv(t *testing.T, addr string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	return map[string]string{"HOME": dir, "XDG_STATE_HOME": filepath.Join(dir, "state"), "XDG_CONFIG_HOME": filepath.Join(dir, "config"),
		"TOPICTREE_ADDR": addr, "TOPICTREE_TOKEN": "tok", "TOPICTREE_WORKSPACE": workspace, "USER": "ann"}
}

// runHookWith runs topictree hook with the given stdin and environment and returns
// its stdout.
func runHookWith(t *testing.T, env map[string]string, stdin string, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := runHook(t.Context(), args, strings.NewReader(stdin), &out, &errOut, func(k string) string { return env[k] }); err != nil {
		t.Fatalf("topictree hook %v = %v (stderr %q)", args, err, errOut.String())
	}
	if errOut.Len() > 0 {
		t.Errorf("topictree hook %v wrote to stderr: %q", args, errOut.String())
	}
	return out.String()
}

func hookLogText(t *testing.T, env map[string]string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(env["XDG_STATE_HOME"], "topictree", "hook.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// Golden: each hook's stdin is mapped to the expected service call, and the
// service's answer to the expected stdout.
func TestHookGolden(t *testing.T) {
	packet := `{"kind":"knowledge_tree_reference","items":[{"text":"Use \"three\" brokers"}]}`
	fake := &fakeService{answer: func(r fakeRequest) (int, string) {
		if r.Method == "PUT" {
			return 201, `{"outcome":"created"}`
		}
		b, _ := json.Marshal(map[string]any{"text": packet})
		return 200, string(b)
	}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	wantOut := `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"{\"kind\":\"knowledge_tree_reference\",\"items\":[{\"text\":\"Use \\\"three\\\" brokers\"}]}"}}` + "\n"
	ws := "/v1/workspaces/" + workspace
	for _, c := range []struct {
		name, stdin string
		args        []string
		wantStdout  string
		wantReq     fakeRequest
	}{
		{"claude prompt", claudePrompt, []string{"claude", "user-prompt-submit"}, wantOut, fakeRequest{"POST", ws + "/turns", "Bearer tok",
			map[string]any{"agent": "claude", "session_id": "abc123", "turn_key": "550e8400-e29b-41d4-a716-446655440000", "prompt": "How many Kafka replicas?", "max_bytes": float64(9000)}}},
		{"claude stop", claudeStop, []string{"claude", "stop"}, "", fakeRequest{"PUT", ws + "/turns/claude/abc123/550e8400-e29b-41d4-a716-446655440000/reply", "Bearer tok",
			map[string]any{"text": "Three brokers."}}},
		{"codex prompt", codexPrompt, []string{"codex", "user-prompt-submit"}, wantOut, fakeRequest{"POST", ws + "/turns", "Bearer tok",
			map[string]any{"agent": "codex", "session_id": "019a-thread", "turn_key": "turn-7", "prompt": "How many Kafka replicas?", "max_bytes": float64(32000)}}},
		{"codex stop", codexStop, []string{"codex", "stop"}, "", fakeRequest{"PUT", ws + "/turns/codex/019a-thread/turn-7/reply", "Bearer tok",
			map[string]any{"text": "Three brokers."}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := len(fake.got())
			env := hookEnv(t, srv.URL)
			if got := runHookWith(t, env, c.stdin, c.args...); got != c.wantStdout {
				t.Errorf("stdout = %q, want %q", got, c.wantStdout)
			}
			reqs := fake.got()[before:]
			if len(reqs) != 1 {
				t.Fatalf("requests = %+v, want one", reqs)
			}
			if diff := cmp.Diff(c.wantReq, reqs[0]); diff != "" {
				t.Errorf("request mismatch (-want +got):\n%s", diff)
			}
			if log := hookLogText(t, env); log != "" {
				t.Errorf("hook log = %q, want empty", log)
			}
		})
	}
}

// Skips: no call is made and nothing is printed.
func TestHookSkips(t *testing.T) {
	fake := &fakeService{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	for _, c := range []struct {
		name, stdin string
		args        []string
	}{
		{"empty prompt", `{"session_id":"s","prompt_id":"p","prompt":"   "}`, []string{"claude", "user-prompt-submit"}},
		{"codex null reply", `{"session_id":"s","turn_id":"t","last_assistant_message":null}`, []string{"codex", "stop"}},
		{"claude no reply", `{"session_id":"s","prompt_id":"p"}`, []string{"claude", "stop"}},
		{"stop without key", `{"session_id":"s","last_assistant_message":"x"}`, []string{"claude", "stop"}},
		{"stop failure", `{"session_id":"s","prompt_id":"p","hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"API Error: Rate limit reached"}`, []string{"claude", "stop"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := runHookWith(t, hookEnv(t, srv.URL), c.stdin, c.args...); got != "" {
				t.Errorf("stdout = %q, want nothing", got)
			}
		})
	}
	// Inside a claude -p that topictree serve runs as a growth model.
	nested := hookEnv(t, srv.URL)
	nested[llm.NestedEnv] = "1"
	for _, c := range []struct{ stdin, event string }{{claudePrompt, "user-prompt-submit"}, {claudeStop, "stop"}} {
		if got := runHookWith(t, nested, c.stdin, "claude", c.event); got != "" {
			t.Errorf("nested %s: stdout = %q", c.event, got)
		}
	}
	if reqs := fake.got(); len(reqs) != 0 {
		t.Errorf("requests = %+v, want none", reqs)
	}
	// A prompt without a turn key is recalled for, not recorded.
	runHookWith(t, hookEnv(t, srv.URL), `{"session_id":"s","prompt":"q"}`, "claude", "user-prompt-submit")
	if reqs := fake.got(); len(reqs) != 1 || !strings.HasSuffix(reqs[0].Path, "/recall") || reqs[0].Body["conversation_id"] != tree.ConversationID("claude", "s") {
		t.Errorf("requests = %+v, want one recall", reqs)
	}
}

// Fail open: with the service down, slow, erroring or misconfigured, every
// hook exits 0 with no output, and the failure is in the hook log.
func TestHookFailOpen(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	failing := httptest.NewServer(&fakeService{answer: func(fakeRequest) (int, string) { return 500, `{"error":"internal error"}` }})
	defer failing.Close()
	garbage := httptest.NewServer(&fakeService{answer: func(fakeRequest) (int, string) { return 200, `{"text":` }})
	defer garbage.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()

	for _, c := range []struct {
		name string
		addr string
		env  map[string]string
		args []string
	}{
		{"down", down.URL, nil, nil},
		{"slow", slow.URL, map[string]string{"TOPICTREE_TIMEOUT": "200ms"}, nil},
		{"500", failing.URL, nil, nil},
		{"bad json", garbage.URL, nil, []string{"user-prompt-submit"}},
		{"no token", failing.URL, map[string]string{"TOPICTREE_TOKEN": ""}, nil},
		{"bad workspace", failing.URL, map[string]string{"TOPICTREE_WORKSPACE": "nope"}, nil},
		{"bad stdin", failing.URL, map[string]string{"stdin": "not json"}, nil},
	} {
		for _, hook := range [][2]string{{"claude", "user-prompt-submit"}, {"claude", "stop"}, {"codex", "user-prompt-submit"}, {"codex", "stop"}} {
			if c.args != nil && hook[1] != c.args[0] {
				continue // a stop hook does not read the answer's body
			}
			t.Run(c.name+"/"+hook[0]+"-"+hook[1], func(t *testing.T) {
				env := hookEnv(t, c.addr)
				stdin := map[string]string{"claude": claudePrompt, "codex": codexPrompt}[hook[0]]
				if hook[1] == "stop" {
					stdin = map[string]string{"claude": claudeStop, "codex": codexStop}[hook[0]]
				}
				for k, v := range c.env {
					if k == "stdin" {
						stdin = v
						continue
					}
					env[k] = v
				}
				started := time.Now()
				if got := runHookWith(t, env, stdin, hook[0], hook[1]); got != "" {
					t.Errorf("stdout = %q, want nothing", got)
				}
				if took := time.Since(started); took > 3*time.Second {
					t.Errorf("hook took %v", took)
				}
				if !strings.Contains(hookLogText(t, env), "level=ERROR") {
					t.Errorf("hook log has no error record: %q", hookLogText(t, env))
				}
			})
		}
	}

	// A reply to a turn the service never saw (404) is not an error.
	missing := httptest.NewServer(&fakeService{answer: func(fakeRequest) (int, string) { return 404, `{"error":"unknown_turn"}` }})
	defer missing.Close()
	env := hookEnv(t, missing.URL)
	runHookWith(t, env, claudeStop, "claude", "stop")
	if log := hookLogText(t, env); log != "" {
		t.Errorf("hook log after a 404 = %q, want empty", log)
	}

	// Usage errors are reported: the install is wrong.
	for _, args := range [][]string{{"claude"}, {"gemini", "stop"}, {"claude", "stop-failure"}} {
		if err := runHook(t.Context(), args, strings.NewReader("{}"), io.Discard, io.Discard, func(string) string { return "" }); err == nil {
			t.Errorf("topictree hook %v: no error", args)
		}
	}
}

// The default client timeouts stay below the hook timeout the install
// writes, so the agent never kills a hook mid-call.
func TestHookTimeouts(t *testing.T) {
	if promptTimeout >= hookTimeout*time.Second || stopTimeout >= 30*time.Second {
		t.Errorf("client timeouts %v/%v not below the hook timeouts %ds/30s", promptTimeout, stopTimeout, hookTimeout)
	}
}

// Claude's budget: a packet over 10,000 characters loses trailing items,
// whole, and stays a valid packet.
func TestFitChars(t *testing.T) {
	p := deliver.TreePacket{Kind: "knowledge_tree_reference", Header: "h", MessageID: "m", Selection: "rrf", Nodes: []deliver.TreePacketNode{}}
	for i := range 6 {
		// 4-byte UTF-8 runes count as 2 UTF-16 units each.
		p.Items = append(p.Items, deliver.TreePacketItem{UserMessageID: fmt.Sprint(i), Lane: "ranked", Text: strings.Repeat("😀", 1000)})
	}
	text := deliver.RenderTreePacket(p)
	if jsstr.Len(text) <= claudeMaxChars {
		t.Fatalf("test packet is only %d characters", jsstr.Len(text))
	}
	got, err := fitChars(text, claudeMaxChars)
	if err != nil {
		t.Fatal(err)
	}
	var back deliver.TreePacket
	if err := json.Unmarshal([]byte(got), &back); err != nil {
		t.Fatalf("fitted packet is not JSON: %v", err)
	}
	if n := jsstr.Len(got); n > claudeMaxChars || len(back.Items) != 4 || back.Items[3].UserMessageID != "3" {
		t.Errorf("fitted packet: %d characters, %d items", n, len(back.Items))
	}
	if same, _ := fitChars("short", claudeMaxChars); same != "short" {
		t.Errorf("fitChars(short) = %q", same)
	}
	if _, err := fitChars(strings.Repeat("x", claudeMaxChars+1), claudeMaxChars); err == nil {
		t.Error("fitChars(non-packet over the limit): no error")
	}
}

// End to end through run(): topictree serve in-process, the Claude hooks against
// it, growth by the scripted model, and the next prompt's injection has the
// exchange, within Claude's budget. Stop fires twice (a continuation), and a
// StopFailure-like event with no prompt id is ignored.
func TestHookEndToEnd(t *testing.T) {
	in := start(t, models{Embed: scripted.Embedder{Vocab: []string{"kafka"}}.Embed, Judge: retrieval.JudgeFunc(downJudge), Growth: growthModel()})
	env := hookEnv(t, in.url)
	env["TOPICTREE_TOKEN"] = token
	for k, v := range env {
		t.Setenv(k, v) // run reads the real environment
	}
	t.Setenv("TOPICTREE_CONFIG", "")
	hook := func(stdin string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(context.Background(), append([]string{"hook"}, args...), strings.NewReader(stdin), &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	event := func(fields map[string]any) string {
		b, _ := json.Marshal(fields)
		return string(b)
	}

	// Turn 1: nothing to recall yet.
	if out := hook(event(map[string]any{"session_id": "s1", "prompt_id": "p1", "prompt": "Kafka brokers need three replicas for durability"}), "claude", "user-prompt-submit"); out != "" {
		t.Errorf("first injection = %q, want nothing", out)
	}
	// Stop fires again for a continuation. Whether the second reply replaces
	// the first depends on whether growth claimed the exchange in
	// between (last before claim wins; deterministic cases are in the store
	// and server tests); either way there is one exchange.
	hook(event(map[string]any{"session_id": "s1", "prompt_id": "p1", "last_assistant_message": "Use min.insync.replicas=2."}), "claude", "stop")
	hook(event(map[string]any{"session_id": "s1", "prompt_id": "p1", "stop_hook_active": true, "last_assistant_message": "Use min.insync.replicas=2 with three brokers."}), "claude", "stop")
	in.waitGrown(t, 1)
	// Later replies to a grown turn change nothing (here one that looks like
	// a StopFailure's error text).
	hook(event(map[string]any{"session_id": "s1", "prompt_id": "p1", "last_assistant_message": "API Error: Rate limit reached"}), "claude", "stop")

	// Turn 2: the injection carries the exchange, as Claude's
	// hookSpecificOutput, under 10,000 characters.
	out := hook(event(map[string]any{"session_id": "s1", "prompt_id": "p2", "prompt": "how many kafka replicas?"}), "claude", "user-prompt-submit")
	var got hookOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("injection %q: %v", out, err)
	}
	ctxText := got.HookSpecificOutput.AdditionalContext
	if got.HookSpecificOutput.HookEventName != "UserPromptSubmit" || !strings.Contains(ctxText, "Kafka brokers need three replicas") ||
		!strings.Contains(ctxText, "Use min.insync.replicas=2") || strings.Contains(ctxText, "Rate limit") || jsstr.Len(ctxText) > claudeMaxChars {
		t.Errorf("injection = %s", out)
	}
	var st status
	in.call(t, "GET", "/v1/workspaces/"+workspace+"/status", nil, &st)
	if st.Queue.Done != 1 || st.Queue.Pending != 0 {
		t.Errorf("status = %+v, want one exchange grown and nothing else queued", st)
	}

	// Claude's budget holds with a large tree: many long exchanges.
	for i := range 6 {
		key := fmt.Sprint("big", i)
		hook(event(map[string]any{"session_id": "s1", "prompt_id": key, "prompt": "Kafka " + strings.Repeat("partition rebalancing detail ", 120)}), "claude", "user-prompt-submit")
		hook(event(map[string]any{"session_id": "s1", "prompt_id": key, "last_assistant_message": strings.Repeat("Kafka answer ", 200)}), "claude", "stop")
	}
	in.waitGrown(t, 7)
	out = hook(event(map[string]any{"session_id": "s1", "prompt_id": "p3", "prompt": "kafka partition rebalancing"}), "claude", "user-prompt-submit")
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("injection %q: %v", out, err)
	}
	if n := jsstr.Len(got.HookSpecificOutput.AdditionalContext); n == 0 || n > claudeMaxChars {
		t.Errorf("large injection is %d characters, want 1..%d", n, claudeMaxChars)
	}
	if log := hookLogText(t, env); log != "" {
		t.Errorf("hook log = %q", log)
	}
}

// The hooks read serve's config file: addr and token come from it, the
// serve-only keys are ignored, and flags and TOPICTREE_ variables win over it.
func TestHookSharedConfig(t *testing.T) {
	fake := &fakeService{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	env := hookEnv(t, "")
	delete(env, "TOPICTREE_ADDR")
	delete(env, "TOPICTREE_TOKEN")
	delete(env, "TOPICTREE_WORKSPACE")
	cfg := filepath.Join(env["XDG_CONFIG_HOME"], "topictree", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"token":"from-file","addr":%q,"llm":"anthropic","llm-model":"m","max-body":2048}`, strings.TrimPrefix(srv.URL, "http://"))
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	runHookWith(t, env, claudePrompt, "claude", "user-prompt-submit")
	reqs := fake.got()
	if len(reqs) != 1 || reqs[0].Auth != "Bearer from-file" || !strings.HasPrefix(reqs[0].Path, "/v1/workspaces/"+defaultWorkspace(func(k string) string { return env[k] })+"/") {
		t.Fatalf("requests = %+v", reqs)
	}
	env["TOPICTREE_TOKEN"] = "from-env"
	runHookWith(t, env, claudePrompt, "claude", "user-prompt-submit", "--workspace", workspace)
	if r := fake.got()[1]; r.Auth != "Bearer from-env" || !strings.Contains(r.Path, workspace) {
		t.Errorf("request = %+v", r)
	}
	if log := hookLogText(t, env); log != "" {
		t.Errorf("hook log = %q", log)
	}
}
