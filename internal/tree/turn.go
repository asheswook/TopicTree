package tree

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// AgentTurn is a pending agent turn: the prompt an agent adapter recorded at
// prompt time, waiting for the reply that completes it into an exchange.
// Agent, SessionID and Key identify it within a workspace (Key is the
// agent's per-turn id, such as Claude Code's prompt_id or Codex's turn_id).
type AgentTurn struct {
	Agent     string
	SessionID string
	Key       string
	Prompt    string
}

// maxTurnID bounds the agent, session and key strings, in bytes.
const maxTurnID = 512

// CheckTurnKey validates the identifying fields of a turn (ErrSchema): each
// is non-empty valid UTF-8 of at most 512 bytes without NUL, and the agent
// is a lower-case word.
func CheckTurnKey(agent, session, key string) error {
	for name, v := range map[string]string{"agent": agent, "session_id": session, "turn_key": key} {
		if v == "" || len(v) > maxTurnID || !utf8.ValidString(v) || strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("%w: %s must be 1 to %d bytes of UTF-8 without NUL", ErrSchema, name, maxTurnID)
		}
	}
	for _, r := range agent {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return fmt.Errorf("%w: agent %q: want lower-case letters, digits and -", ErrSchema, agent)
		}
	}
	return nil
}

// CheckTurn validates t before a store writes it (ErrSchema): its key, and
// a non-blank prompt storable in a text column.
func CheckTurn(t AgentTurn) error {
	if err := CheckTurnKey(t.Agent, t.SessionID, t.Key); err != nil {
		return err
	}
	if strings.TrimSpace(t.Prompt) == "" {
		return fmt.Errorf("%w: prompt is empty", ErrSchema)
	}
	if _, err := TextColumn(t.Prompt); err != nil {
		return fmt.Errorf("%w: prompt: %v", ErrSchema, err)
	}
	return nil
}

// ErrUnknownTurn: no pending or completed turn has the key, or it is older
// than the turn TTL and was dropped.
var ErrUnknownTurn = errors.New("unknown_turn")

// TurnTTL is how long a recorded turn is kept: a reply that arrives later
// finds nothing (ErrUnknownTurn), and stores drop older turns.
const TurnTTL = 24 * time.Hour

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

// ConversationID maps an agent session to a conversation id: the
// name-based UUID of the agent and session id, so every adapter call for one
// session lands in one conversation without any lookup.
func ConversationID(agent, session string) string {
	return NameUUID("conversation\x00" + agent + "\x00" + session)
}

// NameUUID returns the version 5 (SHA-1, name-based) UUID of name in this
// product's namespace, 6f1b8a52-3c0e-4f0b-9a57-6b7420000001. The OpenCode
// plugin computes the same function (adapters/opencode).
func NameUUID(name string) string {
	h := sha1.New()
	h.Write(nameNamespace[:])
	h.Write([]byte(name))
	var b [16]byte
	copy(b[:], h.Sum(nil))
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

var nameNamespace = [16]byte{0x6f, 0x1b, 0x8a, 0x52, 0x3c, 0x0e, 0x4f, 0x0b, 0x9a, 0x57, 0x6b, 0x74, 0x20, 0, 0, 0x01}

// CheckReply validates a reply to the turn with the given key (ErrSchema):
// the key as CheckTurnKey, and a non-blank text.
func CheckReply(agent, session, key, text string) error {
	if err := CheckTurnKey(agent, session, key); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: reply text is empty", ErrSchema)
	}
	return nil
}
