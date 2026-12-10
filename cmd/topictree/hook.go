package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/deliver"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/llm"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// Hook budgets and timeouts (docs/ADAPTERS.md). Each client timeout stays
// below the timeout the installed hook config gives the agent.
const (
	// hookTimeout is the timeout written into the hook configs, in seconds.
	hookTimeout = 10
	// promptTimeout bounds the inject call, below hookTimeout.
	promptTimeout = 8 * time.Second
	// stopTimeout bounds the record call. Stop hooks run async; this only
	// keeps a stuck service from leaving processes behind.
	stopTimeout = 8 * time.Second

	// claudeMaxBytes is the packet budget requested for Claude Code, whose
	// additionalContext is capped at claudeMaxChars characters (longer text
	// is spilled to a file with only a 2,000-character preview).
	claudeMaxBytes = 9000
	claudeMaxChars = 10_000
	// codexMaxBytes is the packet budget requested for Codex (upstream's
	// evidence budget). codexContextLimit is the additionalContextLimit the
	// installed hook sets, in Codex's approximate tokens: above what a
	// 32,000-byte packet costs even in scripts that take a token per
	// character (a 3-byte UTF-8 Hangul syllable), so it is not spilled.
	codexMaxBytes     = 32_000
	codexContextLimit = 16_000
)

// hookUsage lists the hook events.
const hookUsage = `usage: topictree hook <agent> <event> [flags] < event.json

  topictree hook claude user-prompt-submit   Claude Code UserPromptSubmit
  topictree hook claude stop                 Claude Code Stop
  topictree hook codex user-prompt-submit    Codex UserPromptSubmit
  topictree hook codex stop                  Codex Stop

The event JSON is read from stdin. Output is what the agent expects, or
nothing. A hook always exits 0; failures go to $XDG_STATE_HOME/topictree/hook.log.
`

// hookEvent is the union of the stdin fields the hooks read (Claude Code
// and Codex share the names).
type hookEvent struct {
	HookEventName string `json:"hook_event_name"`
	SessionID     string `json:"session_id"`
	// PromptID is Claude Code's turn key, TurnID Codex's.
	PromptID string `json:"prompt_id"`
	TurnID   string `json:"turn_id"`
	Prompt   string `json:"prompt"`
	// LastAssistantMessage is null on Codex when there is no reply text.
	LastAssistantMessage *string `json:"last_assistant_message"`
	StopHookActive       bool    `json:"stop_hook_active"`
}

// hookOutput is the JSON a UserPromptSubmit hook prints to add context.
type hookOutput struct {
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// runHook is topictree hook. It returns an error only for usage errors (unknown
// agent or event, bad flags) so that a misconfigured install is visible;
// every runtime failure is logged and swallowed (fail open).
func runHook(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) error {
	if len(args) < 2 {
		fmt.Fprint(stderr, hookUsage)
		return errors.New("topictree hook: want an agent and an event")
	}
	agent, event := args[0], args[1]
	if getenv(llm.NestedEnv) != "" {
		// A claude -p that topictree serve runs as a growth model: its
		// prompts are topictree's own and must not be recalled or recorded.
		return nil
	}
	prompt := event == "user-prompt-submit"
	if (agent != "claude" && agent != "codex") || (!prompt && event != "stop") {
		fmt.Fprint(stderr, hookUsage)
		return fmt.Errorf("topictree hook: unknown hook %s %s", agent, event)
	}
	var cfg clientConfig
	fs := flag.NewFlagSet("topictree hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := stopTimeout
	if prompt {
		timeout = promptTimeout
	}
	finish := clientFlags(fs, &cfg, timeout, getenv)
	if err := fs.Parse(args[2:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	log := hookLog(getenv)
	defer log.close()
	log.Logger = log.With("agent", agent, "event", event)
	if err := finish(); err != nil {
		log.Error("hook.config", "error", err.Error())
		return nil
	}
	c, err := newClient(cfg)
	if err != nil {
		log.Error("hook.config", "error", err.Error())
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	var in hookEvent
	if err := json.NewDecoder(io.LimitReader(stdin, 32<<20)).Decode(&in); err != nil {
		log.Error("hook.stdin", "error", err.Error())
		return nil
	}
	if prompt {
		out, err := inject(ctx, c, agent, in)
		if err != nil {
			log.Error("hook.inject", "session", in.SessionID, "error", err.Error())
			return nil
		}
		if out != "" {
			// A failed write to the agent's pipe has nowhere to be reported.
			_, _ = io.WriteString(stdout, out)
		}
		return nil
	}
	if err := record(ctx, c, agent, in); err != nil {
		log.Error("hook.record", "session", in.SessionID, "error", err.Error())
	}
	return nil
}

// turnKey is the agent's id for the turn.
func (e hookEvent) turnKey(agent string) string {
	if agent == "codex" {
		return e.TurnID
	}
	return e.PromptID
}

// inject records the prompt as a pending turn and returns the hook output
// with the recall text, or "" when there is nothing to add. Empty prompts
// are skipped. Without a turn key the prompt cannot be paired with its
// reply, so it is recalled for but not recorded.
func inject(ctx context.Context, c *client, agent string, in hookEvent) (string, error) {
	if strings.TrimSpace(in.Prompt) == "" || in.SessionID == "" {
		return "", nil
	}
	budget := claudeMaxBytes
	if agent == "codex" {
		budget = codexMaxBytes
	}
	var text string
	var ok bool
	var err error
	if key := in.turnKey(agent); key != "" {
		text, ok, err = c.turn(ctx, store.TurnKey{Agent: agent, Session: in.SessionID, Key: key}, in.Prompt, budget)
	} else {
		text, ok, err = c.recall(ctx, recallQuery{in.Prompt, tree.ConversationID(agent, in.SessionID), budget})
	}
	if err != nil || !ok {
		return "", err
	}
	if agent == "claude" {
		if text, err = fitChars(text, claudeMaxChars); err != nil {
			return "", err
		}
	}
	var out hookOutput
	out.HookSpecificOutput.HookEventName = "UserPromptSubmit"
	out.HookSpecificOutput.AdditionalContext = text
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

// fitChars returns the packet text unchanged when it is at most limit
// characters (UTF-16 code units, as the agent counts JavaScript string
// length), else the packet re-rendered with trailing items dropped until it
// fits. The packet is never cut inside its JSON.
func fitChars(text string, limit int) (string, error) {
	if jsstr.Len(text) <= limit {
		return text, nil
	}
	var p deliver.TreePacket
	if err := json.Unmarshal([]byte(text), &p); err != nil {
		return "", fmt.Errorf("packet over %d characters and not a packet: %v", limit, err)
	}
	for len(p.Items) > 0 {
		p.Items = p.Items[:len(p.Items)-1]
		if text = deliver.RenderTreePacket(p); jsstr.Len(text) <= limit {
			return text, nil
		}
	}
	return "", fmt.Errorf("packet over %d characters without items", limit)
}

// record sends the turn's reply. Turns without a key, a reply or a session
// are skipped, and so is Claude Code's StopFailure, whose
// last_assistant_message is the API error text, should it be wired to this
// hook.
func record(ctx context.Context, c *client, agent string, in hookEvent) error {
	key := in.turnKey(agent)
	if in.HookEventName == "StopFailure" || in.LastAssistantMessage == nil || strings.TrimSpace(*in.LastAssistantMessage) == "" || key == "" || in.SessionID == "" {
		return nil
	}
	err := c.reply(ctx, store.TurnKey{Agent: agent, Session: in.SessionID, Key: key}, *in.LastAssistantMessage)
	if se, ok := errors.AsType[*statusError](err); ok && se.Status == 404 {
		// The prompt was never recorded (the service was down at prompt
		// time, or the turn is older than the TTL): nothing to pair with.
		return nil
	}
	return err
}

// hookLogger writes the hook log. Records go to $XDG_STATE_HOME/topictree/hook.log
// (default ~/.local/state/topictree/hook.log), or are discarded when the file
// cannot be opened: a hook has nowhere else to report.
type hookLogger struct {
	*slog.Logger
	f *os.File
}

// maxHookLog is the size at which the hook log is moved to hook.log.1.
const maxHookLog = 1 << 20

func hookLog(getenv func(string) string) hookLogger {
	dir := filepath.Join(xdg(getenv, "XDG_STATE_HOME", ".local/state"), "topictree")
	path := filepath.Join(dir, "hook.log")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return hookLogger{Logger: slog.New(slog.DiscardHandler)}
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxHookLog {
		_ = os.Rename(path, path+".1") // best effort: the log grows instead
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return hookLogger{Logger: slog.New(slog.DiscardHandler)}
	}
	return hookLogger{Logger: slog.New(slog.NewTextHandler(f, nil)), f: f}
}

func (l hookLogger) close() {
	if l.f != nil {
		l.f.Close() // log lines are diagnostics; a failed close loses nothing else
	}
}
