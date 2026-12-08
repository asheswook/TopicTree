package tree

import "math"

// Limits and timeouts from schema.ts.
const (
	KnowledgeEmbeddingDimensions = 1024
	SummaryMaxFacts              = 24
	SearchLimit                  = 48
	CandidateLimit               = 24
	// ClefConfidence is the confidence at or above which Clef decides alone.
	ClefConfidence   = 0.35
	ClefTimeoutMS    = 8000
	AuxTimeoutMS     = 5000
	QueueLeaseMS     = 10 * 60 * 1000
	QueueMaxAttempts = 8
)

// QueueBackoffMS is the retry wait after the n-th failed attempt
// (n = attempts already started, >= 1).
func QueueBackoffMS(attempts int) int {
	return int(min(300_000, 5_000*math.Pow(2, float64(min(attempts, 6)))))
}

// Mode is the knowledge tree rollout mode of a run.
type Mode string

const (
	ModeOff    Mode = "off"
	ModeShadow Mode = "shadow"
	ModeOn     Mode = "on"
)

// Evidence cites an exact quote of a message in an exchange.
type Evidence struct {
	UserMessageID string `json:"user_message_id"`
	MessageID     string `json:"message_id"`
	Quote         string `json:"quote"`
}

// Fact is one summary fact with 1 to 4 pieces of evidence.
type Fact struct {
	Text     string     `json:"text"`
	Evidence []Evidence `json:"evidence"`
}

// NodeKind is the kind of a node.
type NodeKind string

// NodeStatus is the lifecycle state of a node.
type NodeStatus string

const (
	NodeTopic NodeKind = "topic"
	NodeRule  NodeKind = "rule"
	NodeEvent NodeKind = "event"

	NodeActive   NodeStatus = "active"
	NodeArchived NodeStatus = "archived"
	NodeMerged   NodeStatus = "merged"
)

// Node is a tree node. Owners and Mentions are the user message ids of its
// member exchanges. ParentID, MergedInto and EmbeddedSHA256 are nil for null.
type Node struct {
	ID              string     `json:"id"`
	ParentID        *string    `json:"parent_id"`
	Kind            NodeKind   `json:"kind"`
	Title           string     `json:"title"`
	Aliases         []string   `json:"aliases"`
	Summary         []Fact     `json:"summary"`
	Entities        []string   `json:"entities"`
	Owners          []string   `json:"owners"`
	Mentions        []string   `json:"mentions"`
	Status          NodeStatus `json:"status"`
	MergedInto      *string    `json:"merged_into"`
	Depth           int        `json:"depth"`
	Revision        int        `json:"revision"`
	EmbeddedSHA256  *string    `json:"embedded_sha256"`
	CreatedSequence int        `json:"created_sequence"`
	UpdatedSequence int        `json:"updated_sequence"`
}

// Member is one node membership row.
type Member struct {
	NodeID        string `json:"node_id"`
	UserMessageID string `json:"user_message_id"`
	Role          string `json:"role"`
}

// LinkKind is the kind of a link between two nodes.
type LinkKind string

const (
	LinkBranch    LinkKind = "branch"
	LinkPartOf    LinkKind = "part_of"
	LinkReference LinkKind = "reference"
	LinkGoverns   LinkKind = "governs"
)

// Link connects two live nodes.
type Link struct {
	From       string     `json:"from"`
	To         string     `json:"to"`
	Kind       LinkKind   `json:"kind"`
	Evidence   []Evidence `json:"evidence"`
	Confidence float64    `json:"confidence"`
	Revision   int        `json:"revision"`
}

// Snapshot is the whole workspace tree (upstream also calls it TreeState).
// Processed lists every exchange (user message id) that has exactly one owner,
// in message sequence order; Sequence maps those ids to their message
// sequence; Noise is a subset of Processed; Entities holds the named targets
// of each exchange.
//
// Sequence and Entities are Go maps, so their JSON key order is sorted rather
// than upstream's insertion order.
type Snapshot struct {
	Nodes     []Node              `json:"nodes"`
	Links     []Link              `json:"links"`
	Processed []string            `json:"processed"`
	Sequence  map[string]int      `json:"sequence"`
	Noise     []string            `json:"noise"`
	Entities  map[string][]string `json:"entities"`
}

// SplitPart is one new child created by a split operation.
type SplitPart struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Kind    NodeKind `json:"kind"`
	Aliases []string `json:"aliases"`
	Facts   []Fact   `json:"facts"`
	Owners  []string `json:"owners"`
}

// Op is one tree operation. It holds the fields of all 13 variants
// (create_node, attach, patch_summary, set_summary, merge, split,
// create_parent, add_link, set_status, set_kind, set_parent, set_title,
// drop_node); Op.Op selects the variant and its JSON shape. Kind is a node kind
// except for add_link, where it is a link kind. A nil Summary on merge means
// the field was omitted, which differs from an explicit empty summary.
//
// The json tags name each field's wire key; encoding and decoding go through
// MarshalJSON and UnmarshalJSON, which use only the variant's keys. A non-zero
// field outside the variant is treated like an unknown key and rejected.
type Op struct {
	Op            string      `json:"op"`
	ID            string      `json:"id"`
	NodeID        string      `json:"node_id"`
	UserMessageID string      `json:"user_message_id"`
	From          string      `json:"from"`
	Into          string      `json:"into"`
	To            string      `json:"to"`
	ParentID      *string     `json:"parent_id"`
	Kind          string      `json:"kind"`
	Title         string      `json:"title"`
	Aliases       []string    `json:"aliases"`
	Entities      []string    `json:"entities"`
	Mentions      []string    `json:"mentions"`
	MemberIDs     []string    `json:"member_ids"`
	Noise         bool        `json:"noise"`
	Remove        []int       `json:"remove"`
	Facts         []Fact      `json:"facts"`
	Summary       []Fact      `json:"summary"`
	Parts         []SplitPart `json:"parts"`
	Evidence      []Evidence  `json:"evidence"`
	Confidence    float64     `json:"confidence"`
	Status        NodeStatus  `json:"status"`
}

type ApplyRequest struct {
	UserMessageID string         `json:"user_message_id"`
	Ops           []Op           `json:"ops"`
	Expected      map[string]int `json:"expected"`
}

type ApplyResult struct {
	Revisions map[string]int `json:"revisions"`
	Touched   []string       `json:"touched"`
	Logged    int            `json:"logged"`
}

type SearchRequest struct {
	Text string `json:"text"`
}

type SearchHit struct {
	ID    string  `json:"id"`
	Score float64 `json:"score"`
}

type SearchResult struct {
	Ranking  []SearchHit `json:"ranking"`
	EmbedMS  float64     `json:"embed_ms"`
	SearchMS float64     `json:"search_ms"`
}

type EmbedItem struct {
	NodeID string `json:"node_id"`
	Text   string `json:"text"`
	SHA256 string `json:"sha256"`
}

type EmbedRequest struct {
	Items []EmbedItem `json:"items"`
}

type EmbedTextsRequest struct {
	Texts []string `json:"texts"`
}

type EmbedTextsResult struct {
	Vectors [][]float64 `json:"vectors"`
	EmbedMS float64     `json:"embed_ms"`
}

type VectorsRequest struct {
	// nil means all live embedded nodes; an empty slice means no nodes.
	NodeIDs []string `json:"node_ids,omitzero"`
}

type StoredVector struct {
	ID     string    `json:"id"`
	SHA256 string    `json:"sha256"`
	Vector []float64 `json:"vector"`
}

type VectorsResult struct {
	Vectors []StoredVector `json:"vectors"`
}

type EmbedResult struct {
	Stored  []string `json:"stored"`
	Stale   []string `json:"stale"`
	EmbedMS float64  `json:"embed_ms"`
}

type Turn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type ClefCandidate struct {
	Option string `json:"option"`
	Text   string `json:"text"`
}

type ClefRequest struct {
	Incoming    string          `json:"incoming"`
	RecentTurns []Turn          `json:"recent_turns"`
	Candidates  []ClefCandidate `json:"candidates"`
}

type ClefRaw struct {
	Choice        string             `json:"choice"`
	Confidence    float64            `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
	MS            float64            `json:"ms"`
}

type TreeSelection struct {
	NodeIDs    []string `json:"node_ids"`
	Confidence float64  `json:"confidence"`
	Rationale  string   `json:"rationale"`
}

type SourcesRequest struct {
	UserMessageIDs []string `json:"user_message_ids"`
}

type SourceMessage struct {
	MessageID string `json:"message_id"`
	Role      string `json:"role"`
	Sequence  int    `json:"sequence"`
	Text      string `json:"text"`
}

type ExchangeSource struct {
	UserMessageID  string          `json:"user_message_id"`
	ConversationID *string         `json:"conversation_id"`
	Sequence       *int            `json:"sequence"`
	Allowed        bool            `json:"allowed"`
	Messages       []SourceMessage `json:"messages"`
}

type SourcesResult struct {
	Exchanges []ExchangeSource `json:"exchanges"`
}

type QueueItem struct {
	UserMessageID  string `json:"user_message_id"`
	ConversationID string `json:"conversation_id"`
	Sequence       int    `json:"sequence"`
	Attempts       int    `json:"attempts"`
	ClaimID        string `json:"claim_id"`
	ClaimedUntil   string `json:"claimed_until"`
}

type EnqueueRequest struct {
	UserMessageID string `json:"user_message_id"`
}

type FinishRequest struct {
	UserMessageID string `json:"user_message_id"`
	ClaimID       string `json:"claim_id"`
}

type FailRequest struct {
	UserMessageID string `json:"user_message_id"`
	ClaimID       string `json:"claim_id"`
	Error         string `json:"error"`
}

type QueueStatus struct {
	Pending int `json:"pending"`
	Claimed int `json:"claimed"`
	Done    int `json:"done"`
	Parked  int `json:"parked"`
}
