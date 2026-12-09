package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	opencode "knowledgetree/adapters/opencode"
)

const installUsage = `usage: kt install <claude|codex|opencode> [--write] [--bin kt]

Prints the user-level agent configuration for kt (hooks and MCP). With
--write, writes it: existing files are merged (kt's entries are replaced,
everything else is kept) and backed up first as <file>.kt-backup-<time>.
`

// installFile is one file kt install writes.
type installFile struct {
	Path string
	// Data is the full content. With Merge set, it is computed from the
	// file's current content (nil when the file does not exist).
	Data  []byte
	Merge func(old []byte) ([]byte, error)
}

// runInstall is kt install. It never touches a file without --write.
func runInstall(args []string, stdout, stderr io.Writer, getenv func(string) string, now time.Time) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprint(stderr, installUsage)
		return errors.New("kt install: want claude, codex or opencode")
	}
	agent := args[0]
	fs := flag.NewFlagSet("kt install "+agent, flag.ContinueOnError)
	fs.SetOutput(stderr)
	write := fs.Bool("write", false, "write the files (default: print them)")
	printOnly := fs.Bool("print", false, "print the files without writing (the default)")
	bin := fs.String("bin", "kt", "kt command the agent runs (a name on PATH or an absolute path)")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *write && *printOnly {
		return errors.New("kt install: --print and --write contradict each other")
	}
	home := getenv("HOME")
	if home == "" {
		return errors.New("kt install: $HOME is not set")
	}
	var files []installFile
	var notes []string
	switch agent {
	case "claude":
		files, notes = claudeInstall(xdg(getenv, "XDG_DATA_HOME", ".local/share"), *bin)
	case "codex":
		dir := getenv("CODEX_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".codex")
		}
		files, notes = codexInstall(dir, *bin)
	case "opencode":
		var err error
		files, notes, err = opencodeInstall(xdg(getenv, "XDG_CONFIG_HOME", ".config"), *bin)
		if err != nil {
			return err
		}
	default:
		fmt.Fprint(stderr, installUsage)
		return fmt.Errorf("kt install: unknown agent %q", agent)
	}
	for _, f := range files {
		data, err := f.content()
		if err != nil {
			return err
		}
		if !*write {
			fmt.Fprintf(stdout, "==> %s\n%s", f.Path, data)
			if !bytes.HasSuffix(data, []byte("\n")) {
				fmt.Fprintln(stdout)
			}
			continue
		}
		status, err := writeInstalled(f.Path, data, now)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "kt: %s %s\n", status, f.Path)
	}
	if !*write {
		fmt.Fprintln(stdout, "\n(not written; run again with --write)")
	}
	for _, n := range notes {
		fmt.Fprintln(stdout, n)
	}
	return nil
}

// content is the file's new content.
func (f installFile) content() ([]byte, error) {
	if f.Merge == nil {
		return f.Data, nil
	}
	old, err := os.ReadFile(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		old, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := f.Merge(old)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Path, err)
	}
	return data, nil
}

// writeInstalled writes data to path unless it already holds exactly that.
// An existing file is first copied to path.kt-backup-<time>. It returns what
// it did: "unchanged", "created" or "updated".
func writeInstalled(path string, data []byte, now time.Time) (string, error) {
	old, err := os.ReadFile(path)
	switch {
	case err == nil && bytes.Equal(old, data):
		return "unchanged", nil
	case err == nil:
		backup := path + ".kt-backup-" + now.UTC().Format("20060102T150405Z")
		if err := os.WriteFile(backup, old, 0o600); err != nil {
			return "", fmt.Errorf("back up %s: %w", path, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	// Write a temporary file and rename it, so an agent never reads half a
	// config.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".kt-*")
	if err != nil {
		return "", err
	}
	_, err = tmp.Write(data)
	if err1 := tmp.Close(); err1 != nil && err == nil {
		err = err1
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name()) // best effort: a stray temp file is harmless
		return "", err
	}
	if old == nil {
		return "created", nil
	}
	return "updated", nil
}

func jsonFile(v any) []byte {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(err) // unreachable: the install files are maps and slices of strings
	}
	return append(b, '\n')
}

// ---------- Claude Code ----------

// claudeMarketplace is the name of the local marketplace kt install claude
// writes; the plugin installs as kt@kt-local.
const claudeMarketplace = "kt-local"

// claudeInstall is a local plugin marketplace holding the kt plugin: hooks
// (exec form, so no shell quoting), the MCP server, and the manifest.
func claudeInstall(dataHome, bin string) ([]installFile, []string) {
	root := filepath.Join(dataHome, "kt", "claude-marketplace")
	plugin := filepath.Join(root, "plugins", "kt")
	hooks := map[string]any{
		"description": "kt: recall from the knowledge tree before each prompt, record each exchange after it",
		"hooks": map[string]any{
			"UserPromptSubmit": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": bin, "args": []string{"hook", "claude", "user-prompt-submit"}, "timeout": hookTimeout,
			}}}},
			"Stop": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": bin, "args": []string{"hook", "claude", "stop"}, "async": true, "timeout": 30,
			}}}},
		},
	}
	files := []installFile{
		{Path: filepath.Join(root, ".claude-plugin", "marketplace.json"), Data: jsonFile(map[string]any{
			"name": claudeMarketplace, "owner": map[string]string{"name": "kt"},
			"plugins": []any{map[string]string{"name": "kt", "source": "./plugins/kt", "description": "Knowledge tree memory for Claude Code"}},
		})},
		{Path: filepath.Join(plugin, ".claude-plugin", "plugin.json"), Data: jsonFile(map[string]any{
			"name": "kt", "version": "0.5.0", "description": "Knowledge tree memory: recall before each prompt, record each exchange, MCP tools",
			"license": "MIT",
		})},
		{Path: filepath.Join(plugin, "hooks", "hooks.json"), Data: jsonFile(hooks)},
		{Path: filepath.Join(plugin, ".mcp.json"), Data: jsonFile(map[string]any{
			"mcpServers": map[string]any{"kt": map[string]any{"command": bin, "args": []string{"mcp"}}},
		})},
	}
	notes := []string{
		"",
		"Then add the marketplace and install the plugin:",
		"  claude plugin marketplace add " + root,
		"  claude plugin install kt@" + claudeMarketplace,
		"Hooks run only in folders you have trusted. kt hook and kt mcp read the",
		"token and address from $KT_TOKEN/$KT_ADDR or ~/.config/kt/config.json.",
	}
	return files, notes
}

// ---------- Codex ----------

// codexHookMarker identifies kt's handlers in hooks.json, so a merge
// replaces them instead of adding duplicates.
const codexHookMarker = " hook codex "

func codexInstall(dir, bin string) ([]installFile, []string) {
	quoted := bin
	if strings.ContainsAny(bin, " \t'\"$\\") {
		quoted = "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
	}
	ours := map[string]map[string]any{
		"UserPromptSubmit": {"type": "command", "command": quoted + codexHookMarker + "user-prompt-submit", "timeout": hookTimeout, "additionalContextLimit": codexContextLimit},
		"Stop":             {"type": "command", "command": quoted + codexHookMarker + "stop", "async": true, "timeout": 30},
	}
	files := []installFile{
		{Path: filepath.Join(dir, "hooks.json"), Merge: func(old []byte) ([]byte, error) { return mergeCodexHooks(old, ours) }},
		{Path: filepath.Join(dir, "config.toml"), Merge: func(old []byte) ([]byte, error) {
			return mergeTOMLTable(old, "mcp_servers.kt", fmt.Sprintf("command = %s\nargs = [\"mcp\"]\n", tomlString(bin))), nil
		}},
	}
	notes := []string{
		"",
		"Codex runs a new or changed hook only after you trust it: start codex,",
		"open /hooks and trust the two kt hooks (again after each kt install that",
		"changes them). kt hook and kt mcp read the token and address from",
		"$KT_TOKEN/$KT_ADDR or ~/.config/kt/config.json.",
	}
	return files, notes
}

// mergeCodexHooks adds kt's handlers to a hooks.json, replacing earlier kt
// handlers and keeping every other key, event and handler. Keys are written
// in sorted order.
func mergeCodexHooks(old []byte, ours map[string]map[string]any) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(old)) > 0 {
		if err := json.Unmarshal(old, &doc); err != nil {
			return nil, fmt.Errorf("not JSON, not merging: %v", err)
		}
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if doc["hooks"] != nil && !ok {
		return nil, errors.New(`"hooks" is not an object, not merging`)
	}
	if hooks == nil {
		hooks = map[string]any{}
	}
	for _, event := range slices.Sorted(maps.Keys(ours)) {
		groups, _ := hooks[event].([]any) // a malformed event list is replaced
		var kept []any
		for _, g := range groups {
			if !isKTGroup(g) {
				kept = append(kept, g)
			}
		}
		hooks[event] = append(kept, map[string]any{"hooks": []any{ours[event]}})
	}
	doc["hooks"] = hooks
	return jsonFile(doc), nil
}

// isKTGroup reports whether a matcher group holds only kt handlers.
func isKTGroup(g any) bool {
	group, ok := g.(map[string]any)
	if !ok {
		return false
	}
	handlers, ok := group["hooks"].([]any)
	if !ok || len(handlers) == 0 {
		return false
	}
	for _, h := range handlers {
		m, ok := h.(map[string]any)
		cmd, _ := m["command"].(string)
		if !ok || !strings.Contains(cmd, codexHookMarker) {
			return false
		}
	}
	return true
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	b, err := json.Marshal(s) // JSON string escapes are valid TOML basic-string escapes
	if err != nil {
		panic(err) // unreachable: a string always encodes
	}
	return string(b)
}

// mergeTOMLTable replaces the [name] table of a TOML file with body, or
// appends it, keeping every other line (comments included). The table runs
// from its header to the next table header that is not one of its own
// sub-tables ([name.x]); those are removed with it. It works on lines and
// assumes headers start their line, as Codex writes them.
func mergeTOMLTable(old []byte, name, body string) []byte {
	header := "[" + name + "]"
	var out []string
	in := false
	found := false
	for line := range strings.Lines(string(old)) {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			key := strings.TrimSpace(strings.Trim(strings.SplitN(t, "#", 2)[0], " []"))
			key = strings.Join(strings.Fields(strings.ReplaceAll(key, " . ", ".")), "")
			switch {
			case key == name:
				in, found = true, true
				out = append(out, header+"\n"+body)
				continue
			case strings.HasPrefix(key, name+"."):
				in = true
				continue
			case in:
				in = false
				out = append(out, "\n") // keep a blank line before the next table
			}
		}
		if !in {
			out = append(out, line)
		}
	}
	s := strings.Join(out, "")
	if !found {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		if s != "" {
			s += "\n"
		}
		s += header + "\n" + body
	} else if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return []byte(s)
}

// ---------- OpenCode ----------

// opencodeInstall writes the plugin into OpenCode's global plugin directory,
// which OpenCode discovers on its own (no opencode.json change). The kt
// command for MCP is passed through the plugin's options file.
func opencodeInstall(configHome, bin string) ([]installFile, []string, error) {
	dir := filepath.Join(configHome, "opencode", "plugins", "kt")
	var files []installFile
	for _, name := range []string{"package.json", "src/index.ts"} {
		data, err := opencode.Files.ReadFile(name)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, installFile{Path: filepath.Join(dir, filepath.FromSlash(name)), Data: data})
	}
	notes := []string{
		"",
		"OpenCode loads plugins from " + filepath.Dir(dir) + " on start.",
		"The plugin reads the token and address from $KT_TOKEN/$KT_ADDR or",
		"~/.config/kt/config.json, and adds the kt MCP server (" + bin + " mcp).",
	}
	if bin != "kt" {
		notes = append(notes, "Set KT_BIN="+bin+" in OpenCode's environment so the plugin starts that binary.")
	}
	return files, notes, nil
}
