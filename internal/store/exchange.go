package store

import (
	"errors"
	"fmt"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree"
)

// ExchangeText is one message of a stored exchange. An empty ID is assigned
// by the store.
type ExchangeText struct {
	ID   string
	Text string
}

// NewExchange is one finished turn of a conversation to store: the user
// message and the assistant messages answering it. This product's clients
// send it after each turn (upstream: the daemon outbox delivering a run).
type NewExchange struct {
	ConversationID   string
	User             ExchangeText
	Assistant        []ExchangeText
	RetentionAllowed bool
}

// CheckExchange validates x before a store writes it and fills in missing
// message ids. Ids must be UUIDs and distinct, texts must be storable in a
// text column (tree.ErrSchema).
func CheckExchange(x NewExchange) (NewExchange, error) {
	x.Assistant = append([]ExchangeText(nil), x.Assistant...)
	if x.User.ID == "" {
		x.User.ID = tree.NewUUID()
	}
	for i := range x.Assistant {
		if x.Assistant[i].ID == "" {
			x.Assistant[i].ID = tree.NewUUID()
		}
	}
	ids := []string{x.ConversationID, x.User.ID}
	for _, a := range x.Assistant {
		ids = append(ids, a.ID)
	}
	if err := tree.CheckIDs(ids...); err != nil {
		return x, err
	}
	// Ids are stored lowercase, as Postgres prints uuids, so a retried
	// request matches whatever case the client used.
	x.ConversationID, x.User.ID = strings.ToLower(x.ConversationID), strings.ToLower(x.User.ID)
	for i := range x.Assistant {
		x.Assistant[i].ID = strings.ToLower(x.Assistant[i].ID)
	}
	ids = ExchangeIDs(x)
	if len(tree.Unique(ids)) != len(ids) {
		return x, fmt.Errorf("%w: exchange message ids are not distinct", tree.ErrSchema)
	}
	for _, t := range append([]ExchangeText{x.User}, x.Assistant...) {
		if _, err := TextColumn(t.Text); err != nil {
			return x, fmt.Errorf("%w: message %s: %v", tree.ErrSchema, t.ID, err)
		}
	}
	return x, nil
}

// ExchangeIDs lists the message ids of a checked exchange, user first.
func ExchangeIDs(x NewExchange) []string {
	ids := []string{x.User.ID}
	for _, a := range x.Assistant {
		ids = append(ids, a.ID)
	}
	return ids
}

// TextColumn is a string as upstream writes it to a Postgres text column:
// lone UTF-16 surrogates become U+FFFD (UTF-8 encoding of a JS string), and a
// U+0000, which Postgres text cannot hold, is an error. Both stores use it so
// that they accept and store the same strings.
func TextColumn(s string) (string, error) {
	if strings.IndexByte(s, 0) >= 0 {
		return "", errors.New("text column: invalid byte sequence 0x00")
	}
	return jsstr.ToUTF8(s), nil
}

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
func ExchangeMessages(x NewExchange, seq int) []Message {
	out := []Message{{ID: x.User.ID, ConversationID: x.ConversationID, Role: tree.RoleUser, Sequence: seq, Content: x.User.Text, RetentionAllowed: x.RetentionAllowed}}
	for i, a := range x.Assistant {
		out = append(out, Message{ID: a.ID, ConversationID: x.ConversationID, Role: tree.RoleAssistant, Sequence: seq + 1 + i, Content: a.Text, RetentionAllowed: x.RetentionAllowed, ResponseTo: new(x.User.ID)})
	}
	return out
}
