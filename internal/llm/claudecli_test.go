package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/llm"
)

// fakeClaude writes a claude executable that records its argv (one per
// line), stdin and environment flag in dir, then prints the next canned
// reply (reply.1, reply.2, … ; the last one repeats). A reply of "SLEEP"
// sleeps instead, in a child process too, so the kill must take the group.
func fakeClaude(t *testing.T, replies ...string) (bin, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir = t.TempDir()
	for i, r := range replies {
		if err := os.WriteFile(filepath.Join(dir, "reply."+string(rune('1'+i))), []byte(r), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
d="` + dir + `"
n=$(( $(cat "$d/count" 2>/dev/null || echo 0) + 1 ))
echo $n > "$d/count"
: > "$d/argv.$n"
for a in "$@"; do printf '%s\n' "$a" >> "$d/argv.$n"; done
cat > "$d/stdin.$n"
echo "$TOPICTREE_NESTED" > "$d/env.$n"
f="$d/reply.$n"
[ -f "$f" ] || f=$(ls "$d"/reply.* | sort | tail -1)
if [ "$(cat "$f")" = SLEEP ]; then
  sh -c 'sleep 30; echo late > "'$d'/late"' &
  echo $! > "$d/child"
  sleep 30
  exit 0
fi
cat "$f"
`
	bin = filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

var sameTopic = fncall.Tool{Type: "function", Name: "tree_same_topic", Description: fncall.ToolDescription, Strict: true,
	Parameters: json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"same_topic":{"type":"boolean"},"rationale":{"type":"string"}},"required":["same_topic","rationale"],"additionalProperties":false}`)}

func TestClaudeCLI(t *testing.T) {
	bin, dir := fakeClaude(t, `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"same_topic":true,"rationale":"r"}}`)
	m := &llm.ClaudeCLI{Binary: bin, Model: "claude-haiku-5-5"}
	got, err := m.Respond(t.Context(), messages, sameTopic)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if len(got.Calls) != 1 || got.Calls[0].Name != "tree_same_topic" || got.Calls[0].Arguments != `{"same_topic":true,"rationale":"r"}` {
		t.Errorf("Respond = %+v", got)
	}
	argv := readLines(t, filepath.Join(dir, "argv.1"))
	want := []string{"-p", "--model", "claude-haiku-5-5", "--output-format", "json", "--json-schema",
		// claude rejects "$schema" (draft 2020-12), so it is dropped.
		`{"additionalProperties":false,"properties":{"same_topic":{"type":"boolean"},"rationale":{"type":"string"}},"required":["same_topic","rationale"],"type":"object"}`,
		"--tools", "", "--max-turns", "1", "--no-session-persistence", "--strict-mcp-config", "--system-prompt", "지시"}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv =\n%q\nwant\n%q", argv, want)
	}
	for _, a := range argv {
		if a == "--bare" {
			t.Error("--bare passed")
		}
	}
	if stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.1")); string(stdin) != `{"a":1}` {
		t.Errorf("stdin = %q", stdin)
	}
	if env := readLines(t, filepath.Join(dir, "env.1")); env[0] != "1" {
		t.Errorf("TOPICTREE_NESTED = %q, want 1", env)
	}
}

// No structured_output (the model declined) is an answer with no call:
// fncall rejects it and asks again with the reason.
func TestClaudeCLIDeclineRepair(t *testing.T) {
	bin, dir := fakeClaude(t,
		`{"type":"result","subtype":"success","is_error":false,"result":"I would rather not."}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"same_topic":false,"rationale":"different"}}`)
	m := &llm.ClaudeCLI{Binary: bin, Model: "claude-haiku-5-5"}
	type answer struct {
		SameTopic bool   `json:"same_topic"`
		Rationale string `json:"rationale"`
	}
	schema := fncall.Object(fncall.Field{Name: "same_topic", Schema: fncall.Boolean()}, fncall.Field{Name: "rationale", Schema: fncall.String()})
	got, err := fncall.Ask(t.Context(), m, fncall.Spec[answer]{Name: "tree_same_topic", Schema: schema, Instruction: "Decide.", Data: map[string]int{"a": 1}})
	if err != nil || got.SameTopic || got.Rationale != "different" {
		t.Fatalf("Ask = %+v, %v", got, err)
	}
	argv := readLines(t, filepath.Join(dir, "argv.2"))
	if sys := argv[len(argv)-1]; !strings.Contains(sys, "Previous output rejected. Correct it: invalid_call") {
		t.Errorf("repair round system prompt = %q", sys)
	}
}

func TestClaudeCLIErrors(t *testing.T) {
	bin, _ := fakeClaude(t, `{"type":"result","subtype":"error_max_turns","is_error":true,"result":"limit"}`)
	if _, err := (&llm.ClaudeCLI{Binary: bin, Model: "m"}).Respond(t.Context(), messages, sameTopic); err == nil || !strings.Contains(err.Error(), "error_max_turns") {
		t.Errorf("is_error result = %v", err)
	}
	bin, _ = fakeClaude(t, `not json`)
	if _, err := (&llm.ClaudeCLI{Binary: bin, Model: "m"}).Respond(t.Context(), messages, sameTopic); err == nil {
		t.Error("garbage output: no error")
	}
	if _, err := (&llm.ClaudeCLI{Binary: filepath.Join(t.TempDir(), "nope"), Model: "m"}).Respond(t.Context(), messages, sameTopic); err == nil {
		t.Error("missing binary: no error")
	}
}

// The timeout, and the caller's cancellation, kill claude and its children.
func TestClaudeCLIKill(t *testing.T) {
	bin, dir := fakeClaude(t, "SLEEP")
	m := &llm.ClaudeCLI{Binary: bin, Model: "m", Timeout: 1500 * time.Millisecond}
	start := time.Now()
	_, err := m.Respond(t.Context(), messages, sameTopic)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Respond past the timeout = %v, want DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("Respond took %v", took)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(1500*time.Millisecond, cancel)
	m.Timeout = 0
	if _, err := m.Respond(ctx, messages, sameTopic); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Respond = %v, want Canceled", err)
	}
	// The child of the first run was killed with the group.
	data, err := os.ReadFile(filepath.Join(dir, "child"))
	if err != nil {
		t.Fatal(err)
	}
	pid := strings.TrimSpace(string(data))
	if p, err := os.FindProcess(atoi(pid)); err == nil && p.Signal(sigZero()) == nil {
		t.Errorf("child %s still running", pid)
	}
}
