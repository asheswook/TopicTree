package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/auth"
	"github.com/asheswook/topictree/internal/chatgpt"
	"github.com/asheswook/topictree/internal/embed"
	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/llm"
	"github.com/asheswook/topictree/internal/workersai"
)

// ---------- chatgpt ----------

func loginChatGPT(ctx context.Context, args []string, e cmdEnv) error {
	fs, creds := loginFlags("chatgpt", e)
	probe := fs.Bool("probe", false, "check with one live request whether this route honours a forced function call with a strict schema, and record the answer")
	issuer := fs.String("issuer", chatgpt.DefaultIssuer, "OpenID issuer")
	apiURL := fs.String("api-url", "https://api.openai.com/v1", "Responses API root")
	model := fs.String("model", presets[provChatGPT].Growth, "model the probe uses")
	if err := parseLogin(fs, args); err != nil {
		return err
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	c := &chatgpt.Client{Issuer: *issuer}
	cred, err := st.Get(ctx, provChatGPT)
	signedIn := err == nil && cred.OAuth != nil
	if err != nil && !errors.Is(err, auth.ErrNotFound) {
		return err
	}
	if !*probe || !signedIn {
		o, err := chatgpt.Login(ctx, c, st, func(u string) error { return e.openBrowser("Sign in with ChatGPT in your browser", u) })
		if err != nil {
			return err
		}
		fmt.Fprintf(e.stdout, "chatgpt: signed in as %s (client %s); stored in %s\n", orUnknown(chatgpt.Email(o)), o.ClientID, st.Backend())
	}
	if !*probe {
		fmt.Fprintln(e.stdout, "Run topictree login chatgpt --probe once to check forced tool calls on this route.")
		return nil
	}
	tokens := &chatgpt.Tokens{Client: c, Store: st}
	forced, detail, err := probeForcedCall(ctx, &llm.OpenAI{Token: tokens.Access, Model: *model, BaseURL: *apiURL, Stream: true, HTTP: &http.Client{Timeout: 2 * time.Minute}})
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	if _, err := st.Update(ctx, provChatGPT, func(c auth.Credential) (auth.Credential, error) {
		c.TextJSON = !forced
		return c, nil
	}); err != nil {
		return err
	}
	if forced {
		fmt.Fprintf(e.stdout, "probe: forced tool_choice with a strict schema works on this route (%s).\n", detail)
	} else {
		fmt.Fprintf(e.stdout, "probe: forced tool_choice does not work on this route (%s).\nGrowth will ask for schema-validated JSON text instead, with the same repair rounds.\n", detail)
	}
	return nil
}

// probeSchema is the probe's strict tool schema.
var probeSchema = fncall.Object(
	fncall.Field{Name: "answer", Schema: fncall.Enum("yes", "no")},
	fncall.Field{Name: "count", Schema: fncall.Int().Min(0).Max(10)},
)

// probeForcedCall sends one request that forces a call of a strict-schema
// tool. forced reports whether the answer was exactly one valid call. A
// rejection of the request itself (HTTP 400) or an answer with no valid
// call means the route does not honour it; other failures are errors.
func probeForcedCall(ctx context.Context, m fncall.Model) (forced bool, detail string, err error) {
	params, err := probeSchema.JSONSchema()
	if err != nil {
		return false, "", err
	}
	tool := fncall.Tool{Type: "function", Name: "topictree_probe", Description: fncall.ToolDescription, Strict: true, Parameters: params}
	msgs := []fncall.Message{
		{Role: "system", Content: "Call topictree_probe exactly once."},
		{Role: "user", Content: `Is the sky blue on a clear day? How many words are in "one two three"?`},
	}
	r, err := m.Respond(ctx, msgs, tool)
	if se, ok := errors.AsType[*llm.StatusError](err); ok && se.Status == http.StatusBadRequest {
		return false, "the request was rejected: " + se.Body, nil
	}
	if err != nil {
		return false, "", err
	}
	if len(r.Calls) != 1 || r.Calls[0].Name != tool.Name {
		return false, fmt.Sprintf("the answer had %d calls and text %.80q", len(r.Calls), r.Text), nil
	}
	if err := probeSchema.ValidateJSON(r.Calls[0].Arguments); err != nil {
		return false, "the call's arguments did not match the schema: " + err.Error(), nil
	}
	return true, "arguments " + r.Calls[0].Arguments, nil
}

func orUnknown(s string) string {
	if s == "" {
		return "(no email claim)"
	}
	return s
}

// ---------- claude (claude -p) ----------

func loginClaude(ctx context.Context, args []string, e cmdEnv) error {
	fs, creds := loginFlags("claude", e)
	bin := fs.String("bin", "claude", "the claude command (a name on PATH or a path)")
	model := fs.String("model", "", "growth model (default "+presets[provClaudeCLI].Growth+")")
	if err := parseLogin(fs, args); err != nil {
		return err
	}
	path, err := exec.LookPath(*bin)
	if err != nil {
		return fmt.Errorf("claude (Claude Code) is not installed (%w); install it and sign in with claude, then run this again", err)
	}
	if path, err = filepath.Abs(path); err != nil {
		return err
	}
	m := *model
	if m == "" {
		m = presets[provClaudeCLI].Growth
	}
	cli := &llm.ClaudeCLI{Binary: path, Model: m}
	v, err := cli.Version(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stderr, "claude %s at %s; checking one call with %s (this takes a few seconds)…\n", v, path, m)
	if err := verifyModel(ctx, cli); err != nil {
		return fmt.Errorf("claude -p call failed (is Claude Code signed in? run claude once): %w", err)
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	if err := st.Put(ctx, provClaudeCLI, auth.Credential{Binary: path, Model: *model, Connected: time.Now()}); err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "claude-cli: connected (claude %s, model %s); stored in %s\nEach growth step runs claude -p once: expect several seconds per decision.\n", v, m, st.Backend())
	return nil
}

// verifyModel asks m for one structured answer through fncall, which works
// on routes with forced calls and with JSON-text fallback alike.
func verifyModel(ctx context.Context, m fncall.Model) error {
	type answer struct {
		Answer string `json:"answer"`
		Count  int    `json:"count"`
	}
	_, err := fncall.Ask(ctx, m, fncall.Spec[answer]{
		Name: "topictree_probe", Schema: probeSchema, Rounds: 2,
		Instruction: `Answer: is the sky blue on a clear day, and how many words are in "one two three"?`,
		Data:        map[string]string{"check": "login"},
	})
	return err
}

// ---------- cliproxy ----------

// cliproxyModel is one entry of the proxy's /v1/models.
type cliproxyModel struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by"`
}

func loginCLIProxy(ctx context.Context, args []string, e cmdEnv) error {
	fs, creds := loginFlags("cliproxy", e)
	base := fs.String("url", "http://127.0.0.1:8317", "the proxy's base URL")
	key := fs.String("key", "", "a client API key of the proxy (default: read from stdin)")
	mgmt := fs.String("management-key", "", "the proxy's management key (only to start a provider login)")
	provider := fs.String("provider", "", "start this provider's login through the proxy (claude, codex, …); needs --management-key")
	model := fs.String("model", "", "growth model (default: the preset of the proxy's model family)")
	if err := parseLogin(fs, args); err != nil {
		return err
	}
	u, err := url.Parse(*base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return fmt.Errorf("--url %q: want http(s)://host:port", *base)
	}
	root := strings.TrimSuffix(u.String(), "/")
	if *provider != "" && *mgmt == "" {
		return errors.New("--provider needs --management-key")
	}
	if *key == "" {
		if *key, err = e.line("CLIProxyAPI client key: "); err != nil {
			return err
		}
	}
	client := &http.Client{Timeout: 15 * time.Second}
	if *provider != "" {
		if err := cliproxyOAuth(ctx, client, root, *mgmt, *provider, e); err != nil {
			return err
		}
	}
	var list struct {
		Data []cliproxyModel `json:"data"`
	}
	if err := httpJSON(ctx, client, "GET", root+"/v1/models", http.Header{"Authorization": {"Bearer " + *key}}, nil, &list); err != nil {
		return fmt.Errorf("cannot list the proxy's models at %s/v1/models: %w", root, err)
	}
	if len(list.Data) == 0 {
		return fmt.Errorf("the proxy at %s serves no models: sign in to a provider through it first (--management-key and --provider)", root)
	}
	ids := make([]string, len(list.Data))
	for i, m := range list.Data {
		ids[i] = m.ID
	}
	growth := *model
	if growth == "" {
		growth = cliproxyPick(ids, *provider)
	}
	if !slices.Contains(ids, growth) {
		fmt.Fprintf(e.stderr, "warning: the proxy does not list %s; its models are: %s\n", growth, strings.Join(ids, ", "))
	}
	if *mgmt != "" {
		if err := cliproxyCredentials(ctx, client, root, *mgmt, e); err != nil {
			fmt.Fprintf(e.stderr, "warning: cannot list the proxy's credentials: %v\n", err)
		}
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	api := "responses"
	if familyOf(growth) == familyClaude {
		api = "messages"
	}
	if err := st.Put(ctx, provCLIProxy, auth.Credential{URL: root, Key: *key, Model: growth, API: api, Connected: time.Now()}); err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "cliproxy: connected to %s (%d models); growth %s via /v1/%s; stored in %s\n", root, len(ids), growth, api, st.Backend())
	return nil
}

// cliproxyPick chooses the growth model among the proxy's: the family of
// the provider just signed in (claude → Claude; codex → GPT), else the Claude
// preset if served, else the GPT preset if served, else any claude-* model's
// family.
func cliproxyPick(ids []string, provider string) string {
	claude, gpt := presets[provCLIProxy+"/"+familyClaude].Growth, presets[provCLIProxy+"/"+familyGPT].Growth
	switch provider {
	case "claude", "anthropic":
		return claude
	case "codex", "openai":
		return gpt
	}
	switch {
	case slices.Contains(ids, claude):
		return claude
	case slices.Contains(ids, gpt):
		return gpt
	}
	for _, id := range ids {
		if familyOf(id) == familyClaude {
			return claude
		}
	}
	return gpt
}

// cliproxyOAuth starts provider's login through the proxy's management API
// and waits for it: auth-url (is_webui, so the proxy listens for the
// browser's callback), the browser, then oauth/status until ok or error.
func cliproxyOAuth(ctx context.Context, client *http.Client, root, mgmt, provider string, e cmdEnv) error {
	h := http.Header{"Authorization": {"Bearer " + mgmt}}
	var start struct {
		Status, URL, State, Error string
	}
	q := url.Values{"provider": {provider}, "is_webui": {"true"}}
	if err := httpJSON(ctx, client, "GET", root+"/v8/management/oauth/auth-url?"+q.Encode(), h, nil, &start); err != nil {
		return fmt.Errorf("start %s login through the proxy: %w", provider, err)
	}
	if start.URL == "" || start.State == "" {
		return fmt.Errorf("start %s login through the proxy: no url or state in the answer", provider)
	}
	if err := e.openBrowser("Sign in to "+provider+" for the proxy in your browser", start.URL); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		var st struct {
			Status, Error string
		}
		if err := httpJSON(ctx, client, "GET", root+"/v8/management/oauth/status?state="+url.QueryEscape(start.State), h, nil, &st); err != nil {
			return fmt.Errorf("login status: %w", err)
		}
		switch st.Status {
		case "ok":
			fmt.Fprintf(e.stderr, "%s login through the proxy: done\n", provider)
			return nil
		case "error":
			return fmt.Errorf("%s login through the proxy failed: %s", provider, st.Error)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s login through the proxy: no answer within 5 minutes", provider)
		}
		t := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// cliproxyCredentials prints the proxy's credentials (no secrets: the
// management API returns none).
func cliproxyCredentials(ctx context.Context, client *http.Client, root, mgmt string, e cmdEnv) error {
	var list struct {
		Files []struct {
			Provider, Type, Label, Email, Status string
		} `json:"files"`
	}
	if err := httpJSON(ctx, client, "GET", root+"/v8/management/credentials", http.Header{"Authorization": {"Bearer " + mgmt}}, nil, &list); err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "proxy credentials (%d):\n", len(list.Files))
	for _, f := range list.Files {
		p, label := f.Provider, f.Label
		if p == "" {
			p = f.Type
		}
		if label == "" {
			label = f.Email
		}
		fmt.Fprintf(e.stdout, "  %-12s %-30s %s\n", p, label, f.Status)
	}
	return nil
}

// ---------- anthropic, openai (API keys) ----------

func loginAPIKey(ctx context.Context, provider string, args []string, e cmdEnv) error {
	fs, creds := loginFlags(provider, e)
	key := fs.String("key", "", "API key (default: read from stdin)")
	apiURL := fs.String("api-url", "", "API root (default the provider's)")
	model := fs.String("model", "", "growth model (default "+presets[provider].Growth+")")
	if err := parseLogin(fs, args); err != nil {
		return err
	}
	var err error
	if *key == "" {
		if *key, err = e.line(provider + " API key: "); err != nil {
			return err
		}
	}
	if *key == "" {
		return errors.New("no API key")
	}
	// GET /models checks the key without spending tokens.
	root, h := "https://api.openai.com/v1", http.Header{"Authorization": {"Bearer " + *key}}
	if provider == provAnthropic {
		root, h = "https://api.anthropic.com/v1", http.Header{"X-Api-Key": {*key}, "Anthropic-Version": {"2023-06-01"}}
	}
	if *apiURL != "" {
		root = strings.TrimSuffix(*apiURL, "/")
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := httpJSON(ctx, &http.Client{Timeout: 15 * time.Second}, "GET", root+"/models", h, nil, &list); err != nil {
		return fmt.Errorf("the key did not work: %w", err)
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	if err := st.Put(ctx, provider, auth.Credential{Key: *key, URL: *apiURL, Model: *model, Connected: time.Now()}); err != nil {
		return err
	}
	m := *model
	if m == "" {
		m = presets[provider].Growth
	}
	fmt.Fprintf(e.stdout, "%s: key verified (%d models); growth %s; stored in %s\n", provider, len(list.Data), m, st.Backend())
	return nil
}

// ---------- cloudflare ----------

// cloudflareTokenPage is where an API token is created. The Workers AI
// permission group's template key is not documented, so the page is opened
// without a template and the user picks the permission.
const cloudflareTokenPage = "https://dash.cloudflare.com/profile/api-tokens"

func loginCloudflare(ctx context.Context, args []string, e cmdEnv) error {
	fs, creds := loginFlags("cloudflare", e)
	token := fs.String("token", "", "API token (default: wrangler's, else read from stdin)")
	account := fs.String("account", "", "account id (default: the token's only account, or a choice)")
	apiURL := fs.String("api-url", workersai.DefaultBaseURL, "Cloudflare API root")
	noWrangler := fs.Bool("no-wrangler", false, "do not use wrangler's login")
	if err := parseLogin(fs, args); err != nil {
		return err
	}
	var wrangler string
	var err error
	if *token == "" && !*noWrangler {
		if p, err := exec.LookPath("wrangler"); err == nil {
			if t, err := wranglerToken(ctx, p); err == nil {
				*token, wrangler = t, p
				fmt.Fprintln(e.stderr, "Using wrangler's login (wrangler auth token).")
			} else {
				fmt.Fprintf(e.stderr, "wrangler is installed but gave no token (%v); using an API token instead.\n", err)
			}
		}
	}
	if *token == "" {
		if err := e.openBrowser("Create an API token in the Cloudflare dashboard", cloudflareTokenPage); err != nil {
			return err
		}
		fmt.Fprintln(e.stderr, `Choose "Create Token", then the "Workers AI" template (or a custom token with
Account · Workers AI · Read and Edit), limit it to your account, create it,
and paste it here.`)
		if *token, err = e.line("Cloudflare API token: "); err != nil {
			return err
		}
		if *token == "" {
			return errors.New("no token")
		}
	}
	client := &http.Client{Timeout: 20 * time.Second}
	root := strings.TrimSuffix(*apiURL, "/")
	if *account == "" {
		var list struct {
			Result []struct {
				ID, Name string
			} `json:"result"`
		}
		if err := httpJSON(ctx, client, "GET", root+"/accounts?per_page=50", http.Header{"Authorization": {"Bearer " + *token}}, nil, &list); err != nil {
			return fmt.Errorf("list the token's accounts: %w (pass --account if the token cannot list them)", err)
		}
		switch len(list.Result) {
		case 0:
			return errors.New("the token can see no account; pass --account")
		case 1:
			*account = list.Result[0].ID
			fmt.Fprintf(e.stderr, "Account: %s (%s)\n", list.Result[0].Name, *account)
		default:
			for i, a := range list.Result {
				fmt.Fprintf(e.stderr, "  %d) %s (%s)\n", i+1, a.Name, a.ID)
			}
			choice, err := e.line("Account number: ")
			if err != nil {
				return err
			}
			var n int
			if _, err := fmt.Sscan(choice, &n); err != nil || n < 1 || n > len(list.Result) {
				return fmt.Errorf("account %q: want 1 to %d", choice, len(list.Result))
			}
			*account = list.Result[n-1].ID
		}
	}
	ai := workersai.Client{Account: *account, Token: *token, BaseURL: root, HTTP: &http.Client{Timeout: embed.Timeout}}
	if _, err := (&embed.Client{AI: ai}).Embed(ctx, []string{"ok"}); err != nil {
		switch {
		case errors.Is(err, workersai.ErrPaidPlan):
			return fmt.Errorf("bge-m3 needs the Workers Paid plan on this account (error 5035): %w", err)
		case errors.Is(err, workersai.ErrDailyLimit):
			fmt.Fprintln(e.stderr, "warning: the account's daily free Workers AI allocation is used up (3036); growth will wait for the reset at 00:00 UTC.")
		default:
			return fmt.Errorf("one-token bge-m3 call failed: %w", err)
		}
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	cred := auth.Credential{Account: *account, Key: *token, URL: *apiURL, Connected: time.Now()}
	if *apiURL == workersai.DefaultBaseURL {
		cred.URL = ""
	}
	if wrangler != "" {
		// wrangler refreshes its OAuth token; serve asks it each time.
		cred.Key, cred.Binary = "", wrangler
	}
	if err := st.Put(ctx, provCloudflare, cred); err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "cloudflare: account %s verified with bge-m3; stored in %s\n", *account, st.Backend())
	return nil
}

// wranglerToken runs wrangler auth token.
func wranglerToken(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "auth", "token", "--json").Output()
	if err != nil {
		out, err = exec.CommandContext(ctx, bin, "auth", "token").Output()
		if err != nil {
			return "", err
		}
	}
	var j struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(out, &j) == nil && j.Token != "" {
		return j.Token, nil
	}
	lines := strings.Fields(string(out))
	if len(lines) == 0 {
		return "", errors.New("wrangler printed no token")
	}
	return lines[len(lines)-1], nil
}

// wranglerTokens returns wrangler's token, asking wrangler again after five
// minutes (it refreshes its OAuth token itself).
func wranglerTokens(bin string) func(context.Context) (string, error) {
	var mu sync.Mutex
	var token string
	var at time.Time
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if token != "" && time.Since(at) < 5*time.Minute {
			return token, nil
		}
		t, err := wranglerToken(ctx, bin)
		if err != nil {
			return "", fmt.Errorf("wrangler auth token: %w", err)
		}
		token, at = t, time.Now()
		return token, nil
	}
}
