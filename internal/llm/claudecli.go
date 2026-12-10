package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
)

// NestedEnv is set in the environment of every agent CLI topictree runs.
// topictree hook does nothing when it is set, so the CLI's own topictree
// hooks do not record a growth call as an exchange (which would queue more
// growth).
const NestedEnv = "TOPICTREE_NESTED"

// ClaudeCLITimeout bounds one claude -p call: a process start, a session
// and one model turn take several seconds, far more than an API call.
const ClaudeCLITimeout = 60 * time.Second

// ClaudeCLI runs the user's installed claude binary (Claude Code) once per
// decision, signed in with Claude Code's own login:
//
//	claude -p --model M --output-format json --json-schema SCHEMA --tools "" --max-turns 1
//	       --no-session-persistence --strict-mcp-config --system-prompt SYSTEM
//
// (--strict-mcp-config without --mcp-config starts no MCP servers.)
// with the user message on stdin, and reads structured_output from the JSON
// result. topictree never reads Claude Code's credentials. --bare is not
// used: it requires an API key.
type ClaudeCLI struct {
	// Binary is the path of claude.
	Binary string
	Model  string
	// Timeout bounds one call; 0 means ClaudeCLITimeout.
	Timeout time.Duration
	// Dir is the working directory; "" means os.TempDir(), so no project's
	// CLAUDE.md is loaded.
	Dir string
}

// claudeResult is claude -p --output-format json's output.
type claudeResult struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
}

// Respond runs claude once. With a tool, the schema goes to --json-schema
// and structured_output becomes the call's arguments; a result without it
// (the model declined) is returned as text with no call, which fncall
// rejects and repairs. A tool with no Name asks for plain text. When ctx
// ends or the timeout passes, claude's whole process group is killed.
func (c *ClaudeCLI) Respond(ctx context.Context, messages []fncall.Message, tool fncall.Tool) (fncall.Response, error) {
	var system, user []string
	for _, m := range messages {
		if m.Role == "system" {
			system = append(system, m.Content)
		} else {
			user = append(user, m.Content)
		}
	}
	args := []string{"-p", "--model", c.Model, "--output-format", "json"}
	if tool.Name != "" {
		schema, err := cliSchema(tool.Parameters)
		if err != nil {
			return fncall.Response{}, err
		}
		args = append(args, "--json-schema", schema)
	}
	args = append(args, "--tools", "", "--max-turns", "1", "--no-session-persistence", "--strict-mcp-config")
	if len(system) > 0 {
		args = append(args, "--system-prompt", strings.Join(system, "\n\n"))
	}
	out, err := c.run(ctx, args, strings.Join(user, "\n\n"))
	if err != nil {
		return fncall.Response{}, err
	}
	var r claudeResult
	if err := json.Unmarshal(bytes.TrimSpace(out), &r); err != nil {
		return fncall.Response{}, fmt.Errorf("claude: decode result: %w: %.200s", err, out)
	}
	if r.IsError {
		return fncall.Response{}, fmt.Errorf("claude: %s: %.300s", r.Subtype, r.Result)
	}
	resp := fncall.Response{Text: r.Result}
	if tool.Name != "" && len(r.StructuredOutput) > 0 && !bytes.Equal(r.StructuredOutput, []byte("null")) {
		resp.Calls = []fncall.Call{{Name: tool.Name, Arguments: string(r.StructuredOutput)}}
	}
	return resp, nil
}

// cliSchema drops the top-level "$schema" key: claude's validator has no
// draft 2020-12 meta-schema and rejects any schema that names it
// (Claude Code 2.1.322: "no schema with key or ref").
func cliSchema(params json.RawMessage) (string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(params, &m); err != nil {
		return "", fmt.Errorf("claude: tool schema: %w", err)
	}
	if _, ok := m["$schema"]; !ok {
		return string(params), nil
	}
	delete(m, "$schema")
	b, err := json.Marshal(m)
	return string(b), err
}

// Version runs claude --version.
func (c *ClaudeCLI) Version(ctx context.Context) (string, error) {
	out, err := c.run(ctx, []string{"--version"}, "")
	return strings.TrimSpace(string(out)), err
}

// run runs claude with args and stdin and returns its stdout.
func (c *ClaudeCLI) run(ctx context.Context, args []string, stdin string) ([]byte, error) {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = ClaudeCLITimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	cmd.Dir = c.Dir
	if cmd.Dir == "" {
		cmd.Dir = os.TempDir()
	}
	cmd.Env = append(os.Environ(), NestedEnv+"=1")
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	killGroup(cmd)
	// Bounds the wait for pipes held open by a grandchild after the kill.
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		// The caller's cancellation or deadline, or our timeout: the
		// process group was killed.
		return nil, fmt.Errorf("claude: %w", ctx.Err())
	}
	if err != nil {
		return nil, fmt.Errorf("claude: %w: %.300s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
