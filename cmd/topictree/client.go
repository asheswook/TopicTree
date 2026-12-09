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
	"strings"
	"time"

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
