package store

import "github.com/asheswook/topictree/internal/tree"

// StoredExchange is the result of storing a NewExchange.
type StoredExchange struct {
	UserMessageID       string
	AssistantMessageIDs []string
	// Sequence is the user message's sequence; the assistant messages follow
	// it directly.
	Sequence int
	// Created is false when the user message was already stored (a retried
	// request); nothing was written then.
	Created bool
	// Queued reports that the user message has an open (pending or claimed)
	// growth queue row after the call.
	Queued bool
}

// ExchangeMessages returns the rows of a checked exchange whose user message
// gets sequence seq: the user message, then each assistant message answering
// it explicitly, in order, with the following sequences.
func ExchangeMessages(x tree.NewExchange, seq int) []Message {
	out := []Message{{ID: x.User.ID, ConversationID: x.ConversationID, Role: tree.RoleUser, Sequence: seq, Content: x.User.Text, RetentionAllowed: x.RetentionAllowed}}
	for i, a := range x.Assistant {
		out = append(out, Message{ID: a.ID, ConversationID: x.ConversationID, Role: tree.RoleAssistant, Sequence: seq + 1 + i, Content: a.Text, RetentionAllowed: x.RetentionAllowed, ResponseTo: new(x.User.ID)})
	}
	return out
}
