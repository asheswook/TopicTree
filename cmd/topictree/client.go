package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// clientConfig is how the commands that talk to a running topictree serve (hook,
// mcp) find it. The flags follow serve's rules: command line, then
// TOPICTREE_<FLAG>, then the config file, then the default. The config file is the
// one serve reads, so a single "addr" and "token" serve both.
type clientConfig struct {
	// Addr is serve's listen address (host:port; an unspecified host means
	// this machine) or a base URL (http://host:port).
	Addr      string
	Token     string
	Workspace string
	Timeout   time.Duration
}

// clientFlags declares the client flags on fs and returns a function that
// overlays the environment and config file after fs.Parse and checks the
// result.
func clientFlags(fs *flag.FlagSet, c *clientConfig, timeout time.Duration, getenv func(string) string) func() error {
	configPath := fs.String("config", "", "config file (JSON object keyed by flag name; default $XDG_CONFIG_HOME/topictree/config.json)")
	fs.StringVar(&c.Addr, "addr", "127.0.0.1:7477", "topictree serve address (host:port) or base URL")
	fs.StringVar(&c.Token, "token", "", "topictree serve bearer token (required)")
	fs.StringVar(&c.Workspace, "workspace", "", "workspace UUID (default: one per user, derived from $USER)")
	fs.DurationVar(&c.Timeout, "timeout", timeout, "bound on each call to topictree serve")
	return func() error {
		if err := overlay(fs, *configPath, getenv); err != nil {
			return err
		}
		if c.Workspace == "" {
			c.Workspace = defaultWorkspace(getenv)
		}
		c.Workspace = strings.ToLower(c.Workspace)
		switch {
		case c.Token == "":
			return errors.New("no bearer token: set --token, $TOPICTREE_TOKEN or \"token\" in the config file")
		case tree.CheckIDs(c.Workspace) != nil:
			return fmt.Errorf("--workspace %q is not a UUID", c.Workspace)
		case c.Timeout <= 0:
			return errors.New("--timeout must be positive")
		}
		return nil
	}
}

// defaultWorkspace is the per-user workspace: the name-based UUID of $USER
// (else $LOGNAME, else "default"). The OpenCode plugin derives the same id.
func defaultWorkspace(getenv func(string) string) string {
	user := getenv("USER")
	if user == "" {
		user = getenv("LOGNAME")
	}
	if user == "" {
		user = "default"
	}
	return tree.NameUUID("workspace\x00" + user)
}

// baseURL turns Addr into the service's base URL.
func (c clientConfig) baseURL() (string, error) {
	if strings.HasPrefix(c.Addr, "http://") || strings.HasPrefix(c.Addr, "https://") {
		return strings.TrimSuffix(c.Addr, "/"), nil
	}
	host, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return "", fmt.Errorf("--addr %q: %v", c.Addr, err)
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

// client calls one workspace of a topictree serve.
type client struct {
	base      string // base URL of the workspace's routes
	token     string
	http      *http.Client
	workspace string
}

func newClient(c clientConfig) (*client, error) {
	base, err := c.baseURL()
	if err != nil {
		return nil, err
	}
	return &client{
		base:      base + "/v1/workspaces/" + c.Workspace,
		token:     c.Token,
		http:      &http.Client{Timeout: c.Timeout},
		workspace: c.Workspace,
	}, nil
}

// statusError is a response from the service with a status other than 2xx.
type statusError struct {
	Status  int
	Message string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("topictree serve: %d %s", e.Status, e.Message)
}

// call sends in (if non-nil) as JSON to path under the workspace and decodes
// a 2xx answer into out (if non-nil). Other statuses are a *statusError.
func (c *client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct{ Error string }
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &statusError{Status: resp.StatusCode, Message: e.Error}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("topictree serve: %s %s: %v", method, path, err)
	}
	return nil
}

// The typed calls, one per route the hook and the MCP server use. Request
// bodies are the server's request types (internal/server), field for field.

// recallQuery is one recall: the question, the conversation it belongs to
// and the injection budget in bytes (0: the service's default).
type recallQuery struct {
	Text           string `json:"query"`
	ConversationID string `json:"conversation_id"`
	MaxBytes       int    `json:"max_bytes"`
}

// packet is the answer of recall and turns: the reference packet, or null.
type packet struct {
	Text *string `json:"text"`
}

func (p packet) result() (string, bool) {
	if p.Text == nil {
		return "", false
	}
	return *p.Text, true
}

// recall asks for the reference packet for q; ok is false when nothing
// matched.
func (c *client) recall(ctx context.Context, q recallQuery) (text string, ok bool, err error) {
	var out packet
	if err := c.call(ctx, "POST", "/recall", q, &out); err != nil {
		return "", false, err
	}
	text, ok = out.result()
	return text, ok, nil
}

// turn records prompt as the pending turn k and returns its recall packet;
// ok is false when nothing matched.
func (c *client) turn(ctx context.Context, k store.TurnKey, prompt string, maxBytes int) (text string, ok bool, err error) {
	in := struct {
		Agent     string `json:"agent"`
		SessionID string `json:"session_id"`
		TurnKey   string `json:"turn_key"`
		Prompt    string `json:"prompt"`
		MaxBytes  int    `json:"max_bytes"`
	}{k.Agent, k.Session, k.Key, prompt, maxBytes}
	var out packet
	if err := c.call(ctx, "POST", "/turns", in, &out); err != nil {
		return "", false, err
	}
	text, ok = out.result()
	return text, ok, nil
}

// reply completes the recorded turn k with the assistant's reply.
func (c *client) reply(ctx context.Context, k store.TurnKey, text string) error {
	path := "/turns/" + url.PathEscape(k.Agent) + "/" + url.PathEscape(k.Session) + "/" + url.PathEscape(k.Key) + "/reply"
	in := struct {
		Text string `json:"text"`
	}{text}
	return c.call(ctx, "PUT", path, in, nil)
}

// forget removes exchanges and returns the server's answer as it is.
func (c *client) forget(ctx context.Context, ids []string) (json.RawMessage, error) {
	in := struct {
		UserMessageIDs []string `json:"user_message_ids"`
	}{ids}
	var out json.RawMessage
	err := c.call(ctx, "POST", "/forget", in, &out)
	return out, err
}

// status returns the workspace status as the server sends it.
func (c *client) status(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, "GET", "/status", nil, &out)
	return out, err
}

// node returns one node with its sources as the server sends it.
func (c *client) node(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, "GET", "/nodes/"+url.PathEscape(strings.ToLower(id))+"?sources=true", nil, &out)
	return out, err
}

// nodes returns the node list as the server sends it.
func (c *client) nodes(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, "GET", "/nodes", nil, &out)
	return out, err
}
