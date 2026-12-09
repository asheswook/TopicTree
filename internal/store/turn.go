package store

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/asheswook/topictree/internal/tree"
)

// ErrUnknownTurn: no pending or completed turn has the key, or it is older
// than the turn TTL and was dropped.
var ErrUnknownTurn = errors.New("unknown_turn")

// TurnTTL is how long a recorded turn is kept: a reply that arrives later
// finds nothing (ErrUnknownTurn), and stores drop older turns.
const TurnTTL = 24 * time.Hour

// TurnKey identifies an agent turn within a workspace: the agent, its
// session id and its per-turn key (Claude Code's prompt_id, Codex's
// turn_id). Check says which values are valid.
type TurnKey struct {
	Agent, Session, Key string
}

// PendingTurn is what a store reports for a recorded turn.
type PendingTurn struct {
	ConversationID     string
	UserMessageID      string
	AssistantMessageID string
	// Completed reports that a reply has already been stored; the prompt
	// was then left as it was.
	Completed bool
}

// ReplyOutcome says what a reply did to its turn.
type ReplyOutcome string

// Reply outcomes. The rule for repeated replies is "last before claim wins":
// the first reply stores the exchange and queues it (ReplyCreated); a later
// reply replaces the assistant text while the exchange's queue item has not
// been claimed and no growth op refers to it (ReplyUpdated); otherwise it is
// ignored (ReplyIgnored), so nothing already grown changes.
const (
	ReplyCreated ReplyOutcome = "created"
	ReplyUpdated ReplyOutcome = "updated"
	ReplyIgnored ReplyOutcome = "ignored"
)

// CompletedTurn is the result of storing a reply.
type CompletedTurn struct {
	Outcome  ReplyOutcome
	Exchange StoredExchange
}

// AgentTurn is a pending agent turn: the prompt an agent adapter recorded at
// prompt time, waiting for the reply that completes it into an exchange.
type AgentTurn struct {
	TurnKey
	Prompt string
}

// maxTurnID bounds the agent, session and key strings, in bytes.
const maxTurnID = 512

// Check validates the key (tree.ErrSchema): each field is non-empty valid
// UTF-8 of at most 512 bytes without NUL, and the agent is a lower-case
// word.
func (k TurnKey) Check() error {
	for name, v := range map[string]string{"agent": k.Agent, "session_id": k.Session, "turn_key": k.Key} {
		if v == "" || len(v) > maxTurnID || !utf8.ValidString(v) || strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("%w: %s must be 1 to %d bytes of UTF-8 without NUL", tree.ErrSchema, name, maxTurnID)
		}
	}
	for _, r := range k.Agent {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return fmt.Errorf("%w: agent %q: want lower-case letters, digits and -", tree.ErrSchema, k.Agent)
		}
	}
	return nil
}

// ConversationID is the conversation every turn of the key's agent session
// belongs to (tree.ConversationID).
func (k TurnKey) ConversationID() string { return tree.ConversationID(k.Agent, k.Session) }

// Check validates t before a store writes it (tree.ErrSchema): its key, and
// a non-blank prompt storable in a text column.
func (t AgentTurn) Check() error {
	if err := t.TurnKey.Check(); err != nil {
		return err
	}
	if strings.TrimSpace(t.Prompt) == "" {
		return fmt.Errorf("%w: prompt is empty", tree.ErrSchema)
	}
	if _, err := TextColumn(t.Prompt); err != nil {
		return fmt.Errorf("%w: prompt: %v", tree.ErrSchema, err)
	}
	return nil
}

// CheckReply validates a reply to the turn k (tree.ErrSchema): the key, and
// a non-blank text.
func CheckReply(k TurnKey, text string) error {
	if err := k.Check(); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: reply text is empty", tree.ErrSchema)
	}
	return nil
}
