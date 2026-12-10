package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/auth"
	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/llm"
)

// loginEnv is a command environment over a temp config dir (so the file
// store is the test's) with no browser.
type loginEnv struct {
	cmdEnv
	out, err *bytes.Buffer
	dir      string
}

func newLoginEnv(t *testing.T, stdin string) *loginEnv {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{"XDG_CONFIG_HOME": dir, "HOME": dir, "TOPICTREE_NO_BROWSER": "1"}
	e := &loginEnv{out: &bytes.Buffer{}, err: &bytes.Buffer{}, dir: dir}
	e.cmdEnv = cmdEnv{stdin: bufio.NewReader(strings.NewReader(stdin)), stdout: e.out, stderr: e.err, getenv: func(k string) string { return env[k] }}
	return e
}

func (e *loginEnv) store(t *testing.T) *auth.Store {
	t.Helper()
	st, err := credentialStore("file", e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestAccountsEmptyAndLogout(t *testing.T) {
	e := newLoginEnv(t, "")
	if err := runAccounts(t.Context(), []string{"--credentials", "file"}, e.cmdEnv); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "nothing connected") {
		t.Errorf("accounts on an empty store = %q", e.out)
	}
	if err := runLogout(t.Context(), []string{"anthropic", "--credentials", "file"}, e.cmdEnv); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("logout of nothing = %v", err)
	}
	st := e.store(t)
	if err := st.Put(t.Context(), provAnthropic, auth.Credential{Key: "sk-ant-SECRET", Connected: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Put(t.Context(), provCloudflare, auth.Credential{Key: "cf-SECRET", Account: "acc1"}); err != nil {
		t.Fatal(err)
	}
	e.out.Reset()
	if err := runAccounts(t.Context(), []string{"--credentials", "file"}, e.cmdEnv); err != nil {
		t.Fatal(err)
	}
	if out := e.out.String(); strings.Contains(out, "SECRET") || !strings.Contains(out, "anthropic") || !strings.Contains(out, "acc1") || !strings.Contains(out, "claude-haiku-5-5") {
		t.Errorf("accounts = %q", out)
	}
	if err := runLogout(t.Context(), []string{"anthropic", "--credentials", "file"}, e.cmdEnv); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(t.Context(), provAnthropic); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("after logout: %v", err)
	}
}

func TestLoginAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok := r.URL.Path == "/v1/models" && (r.Header.Get("X-Api-Key") == "good" || r.Header.Get("Authorization") == "Bearer good")
		if !ok {
			http.Error(w, `{"error":"invalid x-api-key"}`, http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-haiku-5-5"}]}`)
	}))
	defer srv.Close()
	for _, p := range []string{"anthropic", "openai"} {
		e := newLoginEnv(t, "good\n") // key from stdin
		if err := runLogin(t.Context(), []string{p, "--credentials", "file", "--api-url", srv.URL + "/v1"}, e.cmdEnv); err != nil {
			t.Fatalf("login %s: %v", p, err)
		}
		c, err := e.store(t).Get(t.Context(), p)
		if err != nil || c.Key != "good" || c.URL != srv.URL+"/v1" {
			t.Errorf("%s stored = %+v, %v", p, c, err)
		}
		e = newLoginEnv(t, "")
		if err := runLogin(t.Context(), []string{p, "--credentials", "file", "--api-url", srv.URL + "/v1", "--key", "bad"}, e.cmdEnv); err == nil {
			t.Errorf("%s with a bad key: no error", p)
		}
		if _, err := e.store(t).Get(t.Context(), p); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("%s: a bad key was stored", p)
		}
	}
}

// fakeProxy is a CLIProxyAPI: /v1/models with a client key, and the
// management OAuth and credential routes with the management key.
func fakeProxy(t *testing.T, models string) (*httptest.Server, *atomic.Int32) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models" && r.Header.Get("Authorization") == "Bearer client":
			_, _ = io.WriteString(w, models)
		case strings.HasPrefix(r.URL.Path, "/v8/management/") && r.Header.Get("Authorization") != "Bearer mgmt":
			http.Error(w, `{"error":"invalid management key"}`, http.StatusUnauthorized)
		case r.URL.Path == "/v8/management/oauth/auth-url":
			if r.URL.Query().Get("provider") != "claude" || r.URL.Query().Get("is_webui") != "true" {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"status":"ok","url":"https://claude.ai/oauth/authorize?x=1","state":"st1"}`)
		case r.URL.Path == "/v8/management/oauth/status" && r.URL.Query().Get("state") == "st1":
			if polls.Add(1) < 2 {
				_, _ = io.WriteString(w, `{"status":"wait"}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		case r.URL.Path == "/v8/management/credentials":
			_, _ = io.WriteString(w, `{"files":[{"provider":"claude","email":"u@example.com","status":"active"}]}`)
		default:
			http.Error(w, "no", http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &polls
}

func TestLoginCLIProxy(t *testing.T) {
	srv, polls := fakeProxy(t, `{"data":[{"id":"claude-haiku-5-5","owned_by":"anthropic"},{"id":"gpt-6-luna","owned_by":"openai"}]}`)
	e := newLoginEnv(t, "")
	err := runLogin(t.Context(), []string{"cliproxy", "--credentials", "file", "--url", srv.URL, "--key", "client", "--management-key", "mgmt", "--provider", "claude"}, e.cmdEnv)
	if err != nil {
		t.Fatalf("login cliproxy: %v\n%s", err, e.err)
	}
	c, err := e.store(t).Get(t.Context(), provCLIProxy)
	if err != nil || c.URL != srv.URL || c.Key != "client" || c.Model != "claude-haiku-5-5" || c.API != "messages" || c.ManagementKey != "" {
		t.Errorf("stored = %+v, %v", c, err)
	}
	if polls.Load() != 2 || !strings.Contains(e.err.String(), "https://claude.ai/oauth/authorize") || !strings.Contains(e.out.String(), "u@example.com") {
		t.Errorf("polls %d, stderr %q, stdout %q", polls.Load(), e.err, e.out)
	}

	// A GPT-only proxy gets the GPT preset over the Responses API.
	gpt, _ := fakeProxy(t, `{"data":[{"id":"gpt-6-luna"}]}`)
	e = newLoginEnv(t, "client\n")
	if err := runLogin(t.Context(), []string{"cliproxy", "--credentials", "file", "--url", gpt.URL}, e.cmdEnv); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.store(t).Get(t.Context(), provCLIProxy); c.Model != "gpt-6-luna" || c.API != "responses" {
		t.Errorf("gpt proxy stored = %+v", c)
	}
}

// Nothing listening, or a wrong key: a clean error and nothing stored.
func TestLoginCLIProxyFails(t *testing.T) {
	srv, _ := fakeProxy(t, `{"data":[]}`)
	for _, args := range [][]string{
		{"--url", "http://127.0.0.1:1", "--key", "x"},
		{"--url", srv.URL, "--key", "wrong"},
		{"--url", srv.URL, "--key", "client"}, // no models
		{"--url", "ftp://x", "--key", "x"},
		{"--url", srv.URL, "--key", "client", "--provider", "claude"}, // no management key
	} {
		e := newLoginEnv(t, "")
		err := runLogin(t.Context(), append([]string{"cliproxy", "--credentials", "file"}, args...), e.cmdEnv)
		if err == nil {
			t.Errorf("login cliproxy %v: no error", args)
		}
		if _, err := e.store(t).Get(t.Context(), provCLIProxy); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("login cliproxy %v stored a credential", args)
		}
	}
}

func TestLoginCloudflare(t *testing.T) {
	var embedded atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cf-token" {
			http.Error(w, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`, http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/accounts":
			_, _ = io.WriteString(w, `{"success":true,"result":[{"id":"a1","name":"One"},{"id":"a2","name":"Two"}]}`)
		case "/accounts/a2/ai/run/@cf/baai/bge-m3":
			embedded.Add(1)
			vec := make([]float64, 1024)
			b, _ := json.Marshal(map[string]any{"success": true, "result": map[string]any{"data": [][]float64{vec}}})
			_, _ = w.Write(b)
		case "/accounts/a1/ai/run/@cf/baai/bge-m3":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":5035,"message":"paid plan"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	e := newLoginEnv(t, "cf-token\n2\n") // token, then account 2
	if err := runLogin(t.Context(), []string{"cloudflare", "--credentials", "file", "--no-wrangler", "--api-url", srv.URL}, e.cmdEnv); err != nil {
		t.Fatalf("login cloudflare: %v\n%s", err, e.err)
	}
	c, err := e.store(t).Get(t.Context(), provCloudflare)
	if err != nil || c.Account != "a2" || c.Key != "cf-token" || embedded.Load() != 1 {
		t.Errorf("stored = %+v, %v (embeds %d)", c, err, embedded.Load())
	}
	if !strings.Contains(e.err.String(), "dash.cloudflare.com") || !strings.Contains(e.err.String(), "Workers AI") {
		t.Errorf("stderr = %q", e.err)
	}
	// 5035 is reported at login.
	e = newLoginEnv(t, "")
	err = runLogin(t.Context(), []string{"cloudflare", "--credentials", "file", "--no-wrangler", "--api-url", srv.URL, "--token", "cf-token", "--account", "a1"}, e.cmdEnv)
	if err == nil || !strings.Contains(err.Error(), "5035") {
		t.Errorf("login on a free account = %v", err)
	}
}

// fakeClaudeBin writes a claude that answers --version and one structured
// call.
func fakeClaudeBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
case "$1" in --version) echo "9.9.9 (Claude Code)"; exit 0;; esac
cat > /dev/null
echo '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"answer":"yes","count":3}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestLoginClaude(t *testing.T) {
	bin := fakeClaudeBin(t)
	e := newLoginEnv(t, "")
	if err := runLogin(t.Context(), []string{"claude", "--credentials", "file", "--bin", bin}, e.cmdEnv); err != nil {
		t.Fatalf("login claude: %v", err)
	}
	c, err := e.store(t).Get(t.Context(), provClaudeCLI)
	if err != nil || c.Binary != bin {
		t.Errorf("stored = %+v, %v", c, err)
	}
	e = newLoginEnv(t, "")
	if err := runLogin(t.Context(), []string{"claude", "--credentials", "file", "--bin", filepath.Join(t.TempDir(), "none")}, e.cmdEnv); err == nil || !strings.Contains(err.Error(), "is not installed") {
		t.Errorf("login claude without claude = %v", err)
	}
}

// The probe tells a route that honours a forced strict call from one that
// does not.
func TestProbeForcedCall(t *testing.T) {
	for _, tt := range []struct {
		name   string
		events string
		status int
		forced bool
	}{
		{"forced", `data: {"type":"response.completed","response":{"output":[{"type":"function_call","name":"topictree_probe","arguments":"{\"answer\":\"yes\",\"count\":3}"}]}}` + "\n\n", 200, true},
		{"text instead", `data: {"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"yes, 3"}]}]}}` + "\n\n", 200, false},
		{"bad arguments", `data: {"type":"response.completed","response":{"output":[{"type":"function_call","name":"topictree_probe","arguments":"{\"answer\":\"maybe\"}"}]}}` + "\n\n", 200, false},
		{"rejected", `{"error":{"message":"tool_choice is not supported"}}`, 400, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if tc, _ := body["tool_choice"].(map[string]any); tc["name"] != "topictree_probe" || body["stream"] != true || body["store"] != false {
				t.Errorf("%s: request = %v", tt.name, body)
			}
			w.WriteHeader(tt.status)
			_, _ = io.WriteString(w, tt.events)
		}))
		forced, detail, err := probeForcedCall(t.Context(), &llm.OpenAI{APIKey: "k", Model: "gpt-6-luna", BaseURL: srv.URL, HTTP: srv.Client(), Stream: true})
		srv.Close()
		if err != nil || forced != tt.forced {
			t.Errorf("%s: probe = %v (%s), %v; want %v", tt.name, forced, detail, err, tt.forced)
		}
	}
}

func TestPickGrowth(t *testing.T) {
	for _, tt := range []struct {
		asked string
		names []string
		want  string
		err   bool
	}{
		{"", nil, "", false},
		{"", []string{"claude-cli"}, "claude-cli", false},
		{"", []string{"chatgpt", "anthropic"}, "", true},
		{"anthropic", []string{"chatgpt", "anthropic"}, "anthropic", false},
		{"openai", []string{"chatgpt"}, "", true},
		{"codex-cli", []string{"chatgpt"}, "", true},
		{"opencode", nil, "", true},
	} {
		got, err := pickGrowth(tt.asked, tt.names)
		if got != tt.want || (err != nil) != tt.err {
			t.Errorf("pickGrowth(%q, %v) = %q, %v", tt.asked, tt.names, got, err)
		}
	}
}

// newModels builds every route from stored credentials, applies overrides,
// and for claude-cli prefers a faster connected route for recall's
// auxiliary call.
func TestNewModelsFromStore(t *testing.T) {
	ctx := t.Context()
	getenv := tempEnv(t)
	st, err := credentialStore("file", getenv)
	if err != nil {
		t.Fatal(err)
	}
	base := config{Judge: "clef", Credentials: "file", getenv: getenv}

	// Only Workers AI: the growth model is missing, named with its command.
	if err := st.Put(ctx, provCloudflare, auth.Credential{Account: "a", Key: "t"}); err != nil {
		t.Fatal(err)
	}
	_, err = newModels(ctx, base)
	if mm, ok := errors.AsType[*missingModelsError](err); !ok || len(mm.Missing) != 1 || !strings.Contains(err.Error(), "topictree login chatgpt") {
		t.Fatalf("newModels without growth = %v", err)
	}

	routes := map[string]auth.Credential{
		provChatGPT:   {OAuth: &auth.OAuth{AccessToken: "x"}, TextJSON: true},
		provClaudeCLI: {Binary: "/usr/local/bin/claude"},
		provCLIProxy:  {URL: "http://127.0.0.1:8317", Key: "k", Model: "claude-haiku-5-5", API: "messages"},
		provAnthropic: {Key: "k"},
		provOpenAI:    {Key: "k"},
	}
	want := map[string][2]string{ // growth type, aux type
		provChatGPT:   {"*llm.OpenAI", "*llm.OpenAI"},
		provClaudeCLI: {"*llm.ClaudeCLI", "*llm.ClaudeCLI"},
		provCLIProxy:  {"*llm.Anthropic", "*llm.Anthropic"},
		provAnthropic: {"*llm.Anthropic", "*llm.Anthropic"},
		provOpenAI:    {"*llm.OpenAI", "*llm.OpenAI"},
	}
	for p, cred := range routes {
		if err := st.Put(ctx, p, cred); err != nil {
			t.Fatal(err)
		}
		c := base
		c.Growth = p
		m, err := newModels(ctx, c)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if got := [2]string{typeName(m.Growth), typeName(m.Aux)}; got != want[p] {
			t.Errorf("%s: models %v, want %v", p, got, want[p])
		}
		if err := st.Delete(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// chatgpt after a negative probe: JSON text, streaming.
	if err := st.Put(ctx, provChatGPT, routes[provChatGPT]); err != nil {
		t.Fatal(err)
	}
	m, err := newModels(ctx, base) // the only one: picked without --growth
	if err != nil {
		t.Fatal(err)
	}
	if o := m.Growth.(*llm.OpenAI); !o.Stream || !o.NoForce || o.Model != "gpt-6-luna" || o.Effort != "medium" {
		t.Errorf("chatgpt growth = %+v", o)
	}
	// Overrides.
	c := base
	c.GrowthModel, c.AuxModel, c.Effort = "gpt-x", "gpt-y", "high"
	m, err = newModels(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if g, a := m.Growth.(*llm.OpenAI), m.Aux.(*llm.OpenAI); g.Model != "gpt-x" || g.Effort != "high" || a.Model != "gpt-y" {
		t.Errorf("overrides: growth %+v aux %+v", g, a)
	}
	// Two connected and no choice: an error naming both.
	if err := st.Put(ctx, provClaudeCLI, routes[provClaudeCLI]); err != nil {
		t.Fatal(err)
	}
	if _, err := newModels(ctx, base); err == nil || !strings.Contains(err.Error(), "chatgpt, claude-cli") {
		t.Errorf("ambiguous = %v", err)
	}
	// claude-cli grows; the faster chatgpt route answers recall.
	c = base
	c.Growth = provClaudeCLI
	m, err = newModels(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if typeName(m.Growth) != "*llm.ClaudeCLI" || typeName(m.Aux) != "*llm.OpenAI" || m.AuxTimeout != llm.AuxOpenAITimeout {
		t.Errorf("claude-cli with chatgpt: growth %s aux %s (%v)", typeName(m.Growth), typeName(m.Aux), m.AuxTimeout)
	}
}

func typeName(m fncall.Model) string {
	switch m.(type) {
	case *llm.OpenAI:
		return "*llm.OpenAI"
	case *llm.Anthropic:
		return "*llm.Anthropic"
	case *llm.ClaudeCLI:
		return "*llm.ClaudeCLI"
	case nil:
		return "<nil>"
	}
	return "?"
}
