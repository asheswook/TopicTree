package store

// StoredVector is a node's stored embedding and the hash of the text it embeds.
type StoredVector struct {
	ID     string    `json:"id"`
	SHA256 string    `json:"sha256"`
	Vector []float64 `json:"vector"`
}

// EmbedResult lists the nodes whose vectors SetEmbeddings stored and the
// stale ones it skipped.
type EmbedResult struct {
	Stored  []string `json:"stored"`
	Stale   []string `json:"stale"`
	EmbedMS float64  `json:"embed_ms"`
}

// QueueItem is a claimed growth queue row.
type QueueItem struct {
	UserMessageID  string `json:"user_message_id"`
	ConversationID string `json:"conversation_id"`
	Sequence       int    `json:"sequence"`
	Attempts       int    `json:"attempts"`
	ClaimID        string `json:"claim_id"`
	ClaimedUntil   string `json:"claimed_until"`
}

// QueueStatus counts a workspace's queue rows by state.
type QueueStatus struct {
	Pending int `json:"pending"`
	Claimed int `json:"claimed"`
	Done    int `json:"done"`
	Parked  int `json:"parked"`
}
