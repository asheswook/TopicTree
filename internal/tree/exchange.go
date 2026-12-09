package tree

import (
	"fmt"
	"strings"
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
// text column (ErrSchema).
func CheckExchange(workspace string, x NewExchange) (NewExchange, error) {
	x.Assistant = append([]ExchangeText(nil), x.Assistant...)
	if x.User.ID == "" {
		x.User.ID = NewUUID()
	}
	for i := range x.Assistant {
		if x.Assistant[i].ID == "" {
			x.Assistant[i].ID = NewUUID()
		}
	}
	ids := []string{workspace, x.ConversationID, x.User.ID}
	for _, a := range x.Assistant {
		ids = append(ids, a.ID)
	}
	if err := CheckIDs(ids...); err != nil {
		return x, err
	}
	// Ids are stored lowercase, as Postgres prints uuids, so a retried
	// request matches whatever case the client used.
	x.ConversationID, x.User.ID = strings.ToLower(x.ConversationID), strings.ToLower(x.User.ID)
	for i := range x.Assistant {
		x.Assistant[i].ID = strings.ToLower(x.Assistant[i].ID)
	}
	ids = append(ids[:1], ExchangeIDs(x)...)
	if len(Unique(ids[1:])) != len(ids)-1 {
		return x, fmt.Errorf("%w: exchange message ids are not distinct", ErrSchema)
	}
	for _, t := range append([]ExchangeText{x.User}, x.Assistant...) {
		if _, err := TextColumn(t.Text); err != nil {
			return x, fmt.Errorf("%w: message %s: %v", ErrSchema, t.ID, err)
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
