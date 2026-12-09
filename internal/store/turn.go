package store

import (
	"errors"
	"time"
)

// ErrUnknownTurn: no pending or completed turn has the key, or it is older
// than the turn TTL and was dropped.
var ErrUnknownTurn = errors.New("unknown_turn")

// TurnTTL is how long a recorded turn is kept: a reply that arrives later
// finds nothing (ErrUnknownTurn), and stores drop older turns.
const TurnTTL = 24 * time.Hour

// TurnKey identifies an agent turn within a workspace: the agent, its
// session id and its per-turn key (Claude Code's prompt_id, Codex's
// turn_id). tree.CheckTurnKey says which values are valid.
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
