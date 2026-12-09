package store

import "time"

// StoredVector is a node's stored embedding and the hash of the text it embeds.
type StoredVector struct {
	ID     string
	SHA256 string
	Vector []float64
}

// QueueItem is a claimed growth queue row. ClaimedUntil is when the lease
// ends; Postgres reports it to the microsecond, SQLite to the microsecond of
// the Go clock.
type QueueItem struct {
	UserMessageID  string
	ConversationID string
	Sequence       int
	Attempts       int
	ClaimID        string
	ClaimedUntil   time.Time
}

// QueueStatus counts a workspace's queue rows by state.
type QueueStatus struct {
	Pending int `json:"pending"`
	Claimed int `json:"claimed"`
	Done    int `json:"done"`
	Parked  int `json:"parked"`
}
