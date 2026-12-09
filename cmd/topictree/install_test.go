package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// installEnv is a temporary HOME; no real user config is touched.
func installEnv(t *testing.T) map[string]string {
	t.Helper()
	home := t.TempDir()
	return map[string]string{"HOME": home, "CODEX_HOME": filepath.Join(home, ".codex")}
}

func install(t *testing.T, env map[string]string, now time.Time, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runInstall(args, &out, io.Discard, func(k string) string { return env[k] }, now); err != nil {
		t.Fatalf("topictree install %v: %v", args, err)
	}
	return out.String()
}

func files(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return v
}

// --print (the default) writes nothing.
func TestInstallPrintWritesNothing(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "opencode"} {
		env := installEnv(t)
		out := install(t, env, time.Now(), agent, "--print")
		if got := files(t, env["HOME"]); len(got) != 0 {
			t.Errorf("topictree install %s wrote %v", agent, got)
		}
		if !strings.Contains(out, "==> ") || !strings.Contains(out, "--write") {
			t.Errorf("topictree install %s output:\n%s", agent, out)
		}
	}
}

func TestInstallClaude(t *testing.T) {
	env := installEnv(t)
	out := install(t, env, time.Now(), "claude", "--write")
	root := filepath.Join(env["HOME"], ".local/share/topictree/claude-marketplace")
	want := []string{".claude-plugin/marketplace.json", "plugins/topictree/.claude-plugin/plugin.json", "plugins/topictree/.mcp.json", "plugins/topictree/hooks/hooks.json"}
	if got := files(t, root); !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if !strings.Contains(out, "claude plugin marketplace add "+root) || !strings.Contains(out, "claude plugin install topictree@topictree-local") {
		t.Errorf("output:\n%s", out)
	}
	hooks := readJSON(t, filepath.Join(root, "plugins/topictree/hooks/hooks.json"))["hooks"].(map[string]any)
	submit := hooks["UserPromptSubmit"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	stop := hooks["Stop"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if submit["command"] != "topictree" || !slices.Equal(toStrings(submit["args"]), []string{"hook", "claude", "user-prompt-submit"}) || submit["timeout"] != float64(hookTimeout) || submit["async"] != nil {
		t.Errorf("UserPromptSubmit handler = %v", submit)
	}
	if stop["async"] != true || !slices.Equal(toStrings(stop["args"]), []string{"hook", "claude", "stop"}) {
		t.Errorf("Stop handler = %v", stop)
	}
	mcpCfg := readJSON(t, filepath.Join(root, "plugins/topictree/.mcp.json"))["mcpServers"].(map[string]any)["topictree"].(map[string]any)
	if mcpCfg["command"] != "topictree" || !slices.Equal(toStrings(mcpCfg["args"]), []string{"mcp"}) {
		t.Errorf(".mcp.json topictree = %v", mcpCfg)
	}
	// Idempotent: a second run changes nothing and makes no backups.
	if out := install(t, env, time.Now(), "claude", "--write"); strings.Count(out, "unchanged") != 4 {
		t.Errorf("second install:\n%s", out)
	}
	if got := files(t, root); !slices.Equal(got, want) {
		t.Errorf("files after the second install = %v", got)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// Codex: existing hooks and config are kept, topictree's entries are added once,
// and each changed file is backed up first.
func TestInstallCodexMerge(t *testing.T) {
	env := installEnv(t)
	dir := env["CODEX_HOME"]
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	userHooks := `{
  "description": "mine",
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "python3 ~/.codex/hooks/notify.py", "timeout": 5}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "guard"}]}]
  }
}
`
	userConfig := `model = "gpt-6.2-codex"   # my model

[mcp_servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]

[mcp_servers.topictree]
command = "/old/topictree"
args = ["mcp", "--old"]

[mcp_servers.topictree.env]
OLD = "1"

[profiles.fast]
model = "gpt-6.2-mini"
`
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("hooks.json", userHooks)
	write("config.toml", userConfig)

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	out := install(t, env, now, "codex", "--write", "--bin", "/opt/topictree bin/topictree")
	if !strings.Contains(out, "/hooks") {
		t.Errorf("output has no /hooks trust instruction:\n%s", out)
	}
	for _, name := range []string{"hooks.json", "config.toml"} {
		backup, err := os.ReadFile(filepath.Join(dir, name+".topictree-backup-20261209T100000Z"))
		if err != nil {
			t.Fatalf("backup of %s: %v", name, err)
		}
		if want := map[string]string{"hooks.json": userHooks, "config.toml": userConfig}[name]; string(backup) != want {
			t.Errorf("backup of %s = %q", name, backup)
		}
	}

	doc := readJSON(t, filepath.Join(dir, "hooks.json"))
	if doc["description"] != "mine" {
		t.Errorf("description lost: %v", doc)
	}
	hooks := doc["hooks"].(map[string]any)
	if len(hooks["PreToolUse"].([]any)) != 1 {
		t.Errorf("PreToolUse changed: %v", hooks["PreToolUse"])
	}
	stop := hooks["Stop"].([]any)
	if len(stop) != 2 || !strings.Contains(stop[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"].(string), "notify.py") {
		t.Fatalf("Stop = %v, want the user's hook then topictree's", stop)
	}
	ourStop := stop[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if ourStop["command"] != `'/opt/topictree bin/topictree' hook codex stop` || ourStop["async"] != true {
		t.Errorf("topictree Stop handler = %v", ourStop)
	}
	submit := hooks["UserPromptSubmit"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if submit["command"] != `'/opt/topictree bin/topictree' hook codex user-prompt-submit` || submit["timeout"] != float64(hookTimeout) || submit["additionalContextLimit"] != float64(codexContextLimit) {
		t.Errorf("topictree UserPromptSubmit handler = %v", submit)
	}

	config, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	wantConfig := `model = "gpt-6.2-codex"   # my model

[mcp_servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]

[mcp_servers.topictree]
command = "/opt/topictree bin/topictree"
args = ["mcp"]

[profiles.fast]
model = "gpt-6.2-mini"
`
	if string(config) != wantConfig {
		t.Errorf("config.toml =\n%s\nwant\n%s", config, wantConfig)
	}

	// Idempotent: the second run changes nothing and makes no new backup.
	out = install(t, env, now.Add(time.Hour), "codex", "--write", "--bin", "/opt/topictree bin/topictree")
	if strings.Count(out, "unchanged") != 2 {
		t.Errorf("second install:\n%s", out)
	}
	if got := files(t, dir); len(got) != 4 {
		t.Errorf("files = %v, want the two configs and two backups", got)
	}
}

// Codex on a fresh CODEX_HOME: both files are created, no backups.
func TestInstallCodexFresh(t *testing.T) {
	env := installEnv(t)
	install(t, env, time.Now(), "codex", "--write")
	dir := env["CODEX_HOME"]
	if got := files(t, dir); !slices.Equal(got, []string{"config.toml", "hooks.json"}) {
		t.Errorf("files = %v", got)
	}
	config, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if string(config) != "[mcp_servers.topictree]\ncommand = \"topictree\"\nargs = [\"mcp\"]\n" {
		t.Errorf("config.toml = %q", config)
	}
	// A hooks.json that is not JSON is left alone.
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runInstall([]string{"codex", "--write"}, io.Discard, io.Discard, func(k string) string { return env[k] }, time.Now()); err == nil {
		t.Error("install over a broken hooks.json: no error")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hooks.json")); string(b) != "{oops" {
		t.Errorf("broken hooks.json was changed to %q", b)
	}
}

func TestInstallOpencode(t *testing.T) {
	env := installEnv(t)
	install(t, env, time.Now(), "opencode", "--write")
	dir := filepath.Join(env["HOME"], ".config/opencode/plugins/topictree")
	if got := files(t, dir); !slices.Equal(got, []string{"package.json", "src/index.ts"}) {
		t.Errorf("files = %v", got)
	}
	if pkg := readJSON(t, filepath.Join(dir, "package.json")); pkg["name"] != "opencode-topictree" {
		t.Errorf("package.json = %v", pkg)
	}
}

func TestInstallUsage(t *testing.T) {
	env := installEnv(t)
	for _, args := range [][]string{nil, {"vim"}, {"--write"}, {"codex", "--print", "--write"}} {
		if err := runInstall(args, io.Discard, io.Discard, func(k string) string { return env[k] }, time.Now()); err == nil {
			t.Errorf("topictree install %v: no error", args)
		}
	}
}

func TestMergeTOMLTable(t *testing.T) {
	for _, c := range []struct{ old, want string }{
		{"", "[a.b]\nx = 1\n"},
		{"top = 1", "top = 1\n\n[a.b]\nx = 1\n"},
		{"[a.b]\nx = 2\n[c]\ny = 3\n", "[a.b]\nx = 1\n\n[c]\ny = 3\n"},
		{"[ a . b ] # note\nx = 2\n", "[a.b]\nx = 1\n"},
		{"[a.bc]\nz = 1\n", "[a.bc]\nz = 1\n\n[a.b]\nx = 1\n"},
	} {
		if got := string(mergeTOMLTable([]byte(c.old), "a.b", "x = 1\n")); got != c.want {
			t.Errorf("mergeTOMLTable(%q) = %q, want %q", c.old, got, c.want)
		}
	}
}
