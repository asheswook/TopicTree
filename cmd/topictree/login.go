package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/auth"
)

const loginUsage = `usage: topictree login <provider> [flags]

growth models (one is enough):
  chatgpt      Sign in with ChatGPT (browser); --probe checks forced tool calls
  claude       your installed Claude Code (claude -p), with its own login
  cliproxy     a CLIProxyAPI you run: --url, --key [--management-key, --provider]
  anthropic    an Anthropic API key (--key or stdin)
  openai       an OpenAI API key (--key or stdin)

embeddings and the judge:
  cloudflare   Workers AI (bge-m3, Clef): wrangler's login or a pasted API token

Then: topictree serve. See docs/LOGIN.md.
`

// cmdEnv is what the login, accounts and logout commands work with.
type cmdEnv struct {
	stdin          *bufio.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
}

// line reads one line from stdin, without the newline.
func (e cmdEnv) line(prompt string) (string, error) {
	fmt.Fprint(e.stderr, prompt)
	s, err := e.stdin.ReadString('\n')
	switch {
	case errors.Is(err, io.EOF) && s == "":
		return "", errors.New("no input on stdin")
	case err != nil && !errors.Is(err, io.EOF):
		return "", err
	}
	return strings.TrimSpace(s), nil
}

// openBrowser prints u and opens it in the browser unless
// $TOPICTREE_NO_BROWSER is set.
func (e cmdEnv) openBrowser(what, u string) error {
	fmt.Fprintf(e.stderr, "%s:\n\n  %s\n\n", what, u)
	if e.getenv("TOPICTREE_NO_BROWSER") != "" {
		return nil
	}
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	if _, err := exec.LookPath(name); err != nil {
		return nil // the URL is printed above
	}
	cmd := exec.Command(name, u)
	if err := cmd.Start(); err != nil {
		return nil // as above
	}
	// open and xdg-open hand the URL over and exit at once.
	go func() { _ = cmd.Wait() }()
	return nil
}

// loginFlags declares the flags every login has.
func loginFlags(name string, e cmdEnv) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("topictree login "+name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	creds := fs.String("credentials", "", "credential store: keychain, secret-tool or file (default: the OS keychain if there is one)")
	return fs, creds
}

func parseLogin(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument %q", fs.Name(), fs.Arg(0))
	}
	return nil
}

// runLogin is topictree login.
func runLogin(ctx context.Context, args []string, e cmdEnv) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprint(e.stderr, loginUsage)
		if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
			return nil
		}
		return errors.New("topictree login: want a provider")
	}
	var err error
	switch args[0] {
	case "chatgpt":
		err = loginChatGPT(ctx, args[1:], e)
	case "claude", "claude-cli":
		err = loginClaude(ctx, args[1:], e)
	case "cliproxy":
		err = loginCLIProxy(ctx, args[1:], e)
	case "anthropic", "openai":
		err = loginAPIKey(ctx, args[0], args[1:], e)
	case "cloudflare":
		err = loginCloudflare(ctx, args[1:], e)
	case "opencode":
		return errors.New("login opencode: not built yet; see docs/LOGIN.md")
	default:
		fmt.Fprint(e.stderr, loginUsage)
		return fmt.Errorf("topictree login: unknown provider %q", args[0])
	}
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("login %s: %w", args[0], err)
	}
	return nil
}

// httpJSON sends a request with an optional JSON body and decodes a 2xx
// JSON answer into out (if non-nil).
func httpJSON(ctx context.Context, client *http.Client, method, url string, header http.Header, body, out any) error {
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = strings.NewReader(string(data))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return &httpStatusError{Status: resp.StatusCode, Body: string(data[:min(len(data), 300)])}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: %w", method, url, err)
	}
	return nil
}

// httpStatusError is a non-2xx answer during a login.
type httpStatusError struct {
	Status int
	Body   string
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

// storeOrErr opens the credential store named by a --credentials flag, else
// by $TOPICTREE_CREDENTIALS, as serve does.
func storeOrErr(kind string, e cmdEnv) (*auth.Store, error) {
	if kind == "" {
		kind = e.getenv("TOPICTREE_CREDENTIALS")
	}
	return credentialStore(kind, e.getenv)
}

// mask shows that a secret is set without showing it.
func mask(s string) string {
	if s == "" {
		return "(none)"
	}
	return "set (" + fmt.Sprint(len(s)) + " chars)"
}
