package tree

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/jsstr"
)

// This file holds the pure parts of upstream store.ts that both stores
// (packages postgres and sqlite) share: error codes, row assembly for
// readSnapshot and loadExchanges, and the row diff of persist.

// Errors returned by the stores for upstream's DomainError codes. Each text is
// the upstream code. ErrInvalidOperation also wraps the *Error that caused it.
// Ops outside the schema fail with ErrSchema, as upstream lets ZodError pass.
var (
	// ErrStaleRevision: an expected node revision did not match.
	ErrStaleRevision = errors.New("stale_revision")
	// ErrInvalidSource: the id is not a real (non-synthetic) user message of
	// the workspace.
	ErrInvalidSource = errors.New("invalid_source")
	// ErrInvalidEvidence: evidence does not cite a retained message of its
	// exchange.
	ErrInvalidEvidence = errors.New("invalid_evidence")
	// ErrInvalidOperation: the pure ops rejected the batch.
	ErrInvalidOperation = errors.New("invalid_operation")
	// ErrStaleClaim: the queue claim is no longer held.
	ErrStaleClaim = errors.New("stale_claim")
)

// Message roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Membership roles.
const (
	RoleOwner   = "owner"
	RoleMention = "mention"
)

// Queue states.
const (
	QueuePending = "pending"
	QueueClaimed = "claimed"
	QueueDone    = "done"
	QueueParked  = "parked"
)

// Message is one stored conversation message. Upstream reads these from the
// host application's messages table; this product owns them.
//
// An assistant message answers a user message of the same conversation that
// precedes it when ResponseTo names it, when AppliedUserIDs contains it, or,
// with neither set, when both have the same TaskID (nil equals nil) and the
// assistant message comes before the next real user message of that task.
// RetentionAllowed is the retention decision (upstream sourceBatch's
// retentionAllowed); only retained text can be read or quoted.
type Message struct {
	ID               string
	ConversationID   string
	TaskID           *string
	Role             string
	Sequence         int
	Content          string
	Synthetic        bool
	RetentionAllowed bool
	ResponseTo       *string
	AppliedUserIDs   []string
}

// EnqueueResult reports whether Enqueue created a queue row, and its state.
type EnqueueResult struct {
	Created bool   `json:"created"`
	State   string `json:"state"`
}

// FailResult is the queue state after a failed attempt: QueuePending with a
// retry time, or QueueParked once QueueMaxAttempts attempts were made.
type FailResult struct {
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
	RetryAt  string `json:"retry_at"`
}

// ForgetResult lists the surviving nodes a forget changed and the nodes it
// deleted.
type ForgetResult struct {
	Touched []string `json:"touched"`
	Removed []string `json:"removed"`
}

// ForgetBefore and ForgetAfter are the images logged for a forget operation.
type ForgetBefore struct {
	Forgotten []string `json:"forgotten"`
	Nodes     []Node   `json:"nodes"`
}

type ForgetAfter struct {
	Nodes   []Node   `json:"nodes"`
	Removed []string `json:"removed"`
}

// NewUUID returns a random lowercase version 4 UUID, like crypto.randomUUID.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error (Go 1.24+).
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// SequencedMember is a membership row joined with its message sequence.
type SequencedMember struct {
	NodeID        string
	UserMessageID string
	Role          string
	Sequence      int
}

// AssembleSnapshot builds a Snapshot from store rows as readSnapshot does.
// The caller supplies rows in upstream's order: nodes by created_sequence,id;
// members by message sequence,user_message_id; links by created_at,from,to,
// kind; noise by message sequence. Owners, Mentions and Processed follow the
// member order. Nodes' Owners and Mentions are overwritten.
func AssembleSnapshot(nodes []Node, members []SequencedMember, links []Link, noise []string, entities map[string][]string) Snapshot {
	s := Snapshot{Nodes: nodes, Links: links, Processed: []string{}, Sequence: map[string]int{}, Noise: noise, Entities: entities}
	owners, mentions := map[string][]string{}, map[string][]string{}
	for _, m := range members {
		if m.Role == RoleOwner {
			owners[m.NodeID] = append(owners[m.NodeID], m.UserMessageID)
			s.Processed = append(s.Processed, m.UserMessageID)
			s.Sequence[m.UserMessageID] = m.Sequence
			continue
		}
		mentions[m.NodeID] = append(mentions[m.NodeID], m.UserMessageID)
	}
	for i := range s.Nodes {
		n := &s.Nodes[i]
		n.Owners, n.Mentions = orEmpty(owners[n.ID]), orEmpty(mentions[n.ID])
	}
	s.Nodes, s.Links, s.Noise = orEmpty(s.Nodes), orEmpty(s.Links), orEmpty(s.Noise)
	if s.Entities == nil {
		s.Entities = map[string][]string{}
	}
	return s
}

func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

// Upstream loadExchanges limits.
const (
	messageChars   = 60_000
	maxAnswersRead = 16
)

// Exchange is a loaded exchange: its source as ReadSources returns it, and the
// full text of each readable message by message id, which evidence quotes are
// checked against.
type Exchange struct {
	Source ExchangeSource
	Full   map[string]string
}

// AssembleExchange builds one exchange as loadExchanges does. head is the user
// message with that id (nil when the workspace has none); answers are the
// assistant messages answering it, by sequence.
func AssembleExchange(id string, head *Message, answers []Message) Exchange {
	full := map[string]string{}
	if head == nil {
		return Exchange{ExchangeSource{UserMessageID: id, Messages: []SourceMessage{}}, full}
	}
	allowed := !head.Synthetic && head.RetentionAllowed
	src := ExchangeSource{UserMessageID: id, ConversationID: new(head.ConversationID), Sequence: new(head.Sequence), Allowed: allowed, Messages: []SourceMessage{}}
	if !allowed {
		return Exchange{src, full}
	}
	full[id] = head.Content
	src.Messages = append(src.Messages, SourceMessage{MessageID: id, Role: RoleUser, Sequence: head.Sequence, Text: jsstr.Slice(head.Content, 0, messageChars)})
	// upstream: the first 16 answers are taken before retention filtering.
	for _, a := range answers[:min(len(answers), maxAnswersRead)] {
		if !a.RetentionAllowed {
			continue
		}
		full[a.ID] = a.Content
		src.Messages = append(src.Messages, SourceMessage{MessageID: a.ID, Role: RoleAssistant, Sequence: a.Sequence, Text: jsstr.Slice(a.Content, 0, messageChars)})
	}
	return Exchange{src, full}
}

// BatchExchangeIDs lists the exchanges ApplyOps loads for a request: the
// request's own exchange, then the exchange of each piece of new evidence.
func BatchExchangeIDs(req ApplyRequest) []string {
	ids := []string{req.UserMessageID}
	for _, e := range OpEvidence(req.Ops) {
		ids = append(ids, e.UserMessageID)
	}
	return ids
}

// CheckExpected returns ErrStaleRevision unless every expected node exists in
// current with the expected revision.
func CheckExpected(current Snapshot, expected map[string]int) error {
	for id, revision := range expected {
		if n := ByID(current, id); n == nil || n.Revision != revision {
			return fmt.Errorf("%w: node %s changed since it was read", ErrStaleRevision, id)
		}
	}
	return nil
}

// ApplyBatch runs the pure part of the store's applyOps after the source
// check: every piece of new evidence must quote a retained message of its
// exchange (ErrInvalidEvidence), then the ops are applied to current with the
// quotes checked against the full texts. A *Error from the ops is returned
// wrapped in ErrInvalidOperation; schema failures stay ErrSchema.
func ApplyBatch(current Snapshot, req ApplyRequest, sequence int, exchanges map[string]Exchange) (Applied, error) {
	texts := map[string]string{}
	for _, e := range OpEvidence(req.Ops) {
		ex, ok := exchanges[e.UserMessageID]
		text, found := ex.Full[e.MessageID]
		if !ok || !ex.Source.Allowed || !found {
			return Applied{}, fmt.Errorf("%w: evidence must quote a retained message of its exchange (%s)", ErrInvalidEvidence, e.MessageID)
		}
		texts[e.MessageID] = text
	}
	applied, err := ApplyOps(current, req.Ops, ApplyContext{UserMessageID: req.UserMessageID, Sequence: sequence, Texts: texts})
	if e, ok := errors.AsType[*Error](err); ok {
		// upstream: the message is cut to 200 characters; codes and ids are shorter.
		return Applied{}, fmt.Errorf("%w: %w", ErrInvalidOperation, e)
	}
	return applied, err
}

// BatchResult is the store's answer for an applied batch: the revision of
// every touched node, the touched ids and the number of log entries.
func BatchResult(applied Applied) ApplyResult {
	r := ApplyResult{Revisions: map[string]int{}, Touched: applied.Touched, Logged: len(applied.Log)}
	for _, n := range applied.State.Nodes {
		if slices.Contains(applied.Touched, n.ID) {
			r.Revisions[n.ID] = n.Revision
		}
	}
	return r
}

// ExchangeEntities is the entity list stored for one exchange.
type ExchangeEntities struct {
	UserMessageID string
	Entities      []string
}

// Write is the row change that stores after in place of current (upstream's
// drop step plus persist). A store applies it in field order:
//
//  1. Removed: delete links touching these nodes, their membership rows, then
//     the nodes (foreign keys are deferred).
//  2. Nodes: upsert each node (no embedding change); Moved: update depth and
//     parent only.
//  3. Replace the membership rows of every node in Nodes: delete them all,
//     then insert owners and then mentions node by node.
//  4. DeleteLinks: delete by (from,to,kind).
//  5. PutLinks: delete the row with the same (from,to,kind) and, for a
//     reference link, the reverse reference row; then insert it.
//  6. Noise and Entities rows of newly processed exchanges (insert, ignoring
//     existing noise rows; upserting entities).
type Write struct {
	Removed     []string
	Nodes       []Node
	Moved       []Node
	DeleteLinks []Link
	PutLinks    []Link
	Noise       []string
	Entities    []ExchangeEntities
}

// PlanWrite computes the Write that persists after, the result of a batch or
// a forget on current. touched lists the nodes whose content changed.
func PlanWrite(current, after Snapshot, touched []string) Write {
	var w Write
	kept := make(map[string]bool, len(after.Nodes))
	for _, n := range after.Nodes {
		kept[n.ID] = true
	}
	removed := map[string]bool{}
	for _, n := range current.Nodes {
		if !kept[n.ID] {
			removed[n.ID] = true
			w.Removed = append(w.Removed, n.ID)
		}
	}
	isTouched := make(map[string]bool, len(touched))
	for _, id := range touched {
		isTouched[id] = true
	}
	before := map[string]Node{}
	for _, n := range current.Nodes {
		if !removed[n.ID] {
			before[n.ID] = n
		}
	}
	for _, n := range after.Nodes {
		if isTouched[n.ID] {
			w.Nodes = append(w.Nodes, n)
			continue
		}
		// Depth of untouched descendants is recomputed by the pure ops.
		if b, ok := before[n.ID]; ok && (b.Depth != n.Depth || !sameParent(b.ParentID, n.ParentID)) {
			w.Moved = append(w.Moved, n)
		}
	}
	prior := map[string]string{}
	for _, l := range current.Links {
		if !removed[l.From] && !removed[l.To] {
			prior[LinkKeyOf(l)] = image(l)
		}
	}
	next := map[string]bool{}
	var order []Link
	for _, l := range after.Links {
		k := LinkKeyOf(l)
		if !next[k] {
			order = append(order, l)
		} else {
			// new Map(...) keeps the first position and the last value.
			order[slices.IndexFunc(order, func(x Link) bool { return LinkKeyOf(x) == k })] = l
		}
		next[k] = true
	}
	for _, l := range current.Links {
		if !removed[l.From] && !removed[l.To] && !next[LinkKeyOf(l)] {
			w.DeleteLinks = append(w.DeleteLinks, l)
		}
	}
	for _, l := range order {
		if p, ok := prior[LinkKeyOf(l)]; !ok || p != image(l) {
			w.PutLinks = append(w.PutLinks, l)
		}
	}
	if len(after.Processed) > len(current.Processed) {
		for _, id := range after.Processed {
			if slices.Contains(current.Processed, id) {
				continue
			}
			if slices.Contains(after.Noise, id) {
				w.Noise = append(w.Noise, id)
			}
			if ents, ok := after.Entities[id]; ok {
				w.Entities = append(w.Entities, ExchangeEntities{id, ents})
			}
		}
	}
	return w
}

// ForgetTargets returns the ids among users that the tree refers to: processed
// exchanges, exchanges cited by fact or link evidence, and mentioned ones.
func ForgetTargets(s Snapshot, users []string) []string {
	cited := map[string]bool{}
	for _, n := range s.Nodes {
		for _, f := range n.Summary {
			for _, e := range f.Evidence {
				cited[e.UserMessageID] = true
			}
		}
		for _, id := range n.Mentions {
			cited[id] = true
		}
	}
	for _, l := range s.Links {
		for _, e := range l.Evidence {
			cited[e.UserMessageID] = true
		}
	}
	for _, id := range s.Processed {
		cited[id] = true
	}
	var out []string
	for _, id := range users {
		if cited[id] {
			out = append(out, id)
		}
	}
	return out
}

// NodeVector is one embedding to store for a node: the vector of the text
// whose SHA256Hex is SHA256.
type NodeVector struct {
	NodeID string    `json:"node_id"`
	SHA256 string    `json:"sha256"`
	Vector []float64 `json:"vector"`
}

// StoreVector converts a vector to what pgvector stores for it, after
// checking it like upstream's Vector schema (exactly
// KnowledgeEmbeddingDimensions finite numbers; failures wrap ErrSchema).
// Upstream sends JSON.stringify(vector) and pgvector parses each number with
// strtof, so each element is the float32 nearest to the shortest decimal of
// the float64 (which can differ from float32(x)). Elements outside the float32
// range are rejected, as pgvector rejects them.
func StoreVector(v []float64) ([]float32, error) {
	if len(v) != KnowledgeEmbeddingDimensions {
		return nil, fmt.Errorf("%w: vector has %d dimensions, want %d", ErrSchema, len(v), KnowledgeEmbeddingDimensions)
	}
	out := make([]float32, len(v))
	for i, x := range v {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("%w: vector[%d] is not finite", ErrSchema, i)
		}
		f, err := strconv.ParseFloat(strconv.FormatFloat(x, 'g', -1, 64), 32)
		if err != nil {
			return nil, fmt.Errorf("vector[%d] is out of range for type vector", i)
		}
		out[i] = float32(f)
	}
	return out, nil
}

// CosineDistance is pgvector's <=> on stored vectors: 1 - cos(a, b) with the
// similarity clamped to [-1, 1]. A zero vector gives NaN.
//
// pgvector sums in float32 with a vectorised, reassociated loop; this sums in
// float64, so results agree to about 1e-7, not bit for bit.
func CosineDistance(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += float64(x * y)
		na += float64(x * x)
		nb += float64(y * y)
	}
	sim := dot / math.Sqrt(float64(na*nb))
	if sim > 1 {
		sim = 1
	} else if sim < -1 {
		sim = -1
	}
	return 1 - sim
}

// ISOTime formats t like JavaScript's Date#toISOString (UTC, milliseconds).
func ISOTime(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

// CheckIDs reports, wrapping ErrSchema, the first id that is not a UUID as
// upstream's z.uuid() accepts it. Stores check ids before any query, so a bad
// id fails the same way on SQLite as on Postgres, whose uuid columns would
// reject it.
func CheckIDs(ids ...string) error {
	for _, id := range ids {
		if !uuidPattern.MatchString(id) {
			return fmt.Errorf("%w: %q is not a uuid", ErrSchema, id)
		}
	}
	return nil
}

// JSONColumn is JSON.stringify(v) for a json column. Like Postgres jsonb, it
// rejects strings holding U+0000 or a lone UTF-16 surrogate (JSON.stringify
// writes them as \u0000 and \udXXX escapes, which jsonb refuses), so both
// stores fail the same way.
func JSONColumn(v any) (string, error) {
	b, err := jsstr.Marshal(v)
	if err != nil {
		return "", err
	}
	for i := 0; i+5 < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		esc := string(b[i+1 : i+6])
		if esc == "u0000" || (esc[:2] == "ud" && strings.IndexByte("89abcdef", esc[2]) >= 0) {
			return "", fmt.Errorf("json column: unsupported escape \\%s", esc)
		}
		i++ // skip the escaped character
	}
	return string(b), nil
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

// ForgetImages are the before and after images upstream logs for a forget:
// before holds the removed and touched nodes as they were, after the touched
// nodes as they are now; removed is deduplicated in first-seen order.
func ForgetImages(current Snapshot, f Forgotten, targets []string) (ForgetBefore, ForgetAfter) {
	removed := Unique(f.Removed)
	gone, touched := map[string]bool{}, map[string]bool{}
	for _, id := range removed {
		gone[id] = true
	}
	for _, id := range f.Touched {
		touched[id] = true
	}
	before := ForgetBefore{Forgotten: targets, Nodes: filter(current.Nodes, func(n Node) bool { return gone[n.ID] || touched[n.ID] })}
	after := ForgetAfter{Nodes: filter(f.State.Nodes, func(n Node) bool { return touched[n.ID] }), Removed: removed}
	return before, after
}

// CheckApplyRequest validates a request like the upstream route's
// ApplyRequest.parse, so a bad id or op fails with ErrSchema before the store
// runs any query.
func CheckApplyRequest(workspace string, req ApplyRequest) error {
	if err := CheckIDs(workspace); err != nil {
		return err
	}
	b, err := req.MarshalJSON()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSchema, err)
	}
	_, err = DecodeApplyRequest(b)
	return err
}

// CheckMessage validates a message before a store writes it: every id must be
// a UUID and the role user or assistant (ErrSchema).
func CheckMessage(workspace string, m Message) error {
	ids := append([]string{workspace, m.ID, m.ConversationID}, m.AppliedUserIDs...)
	for _, p := range []*string{m.TaskID, m.ResponseTo} {
		if p != nil {
			ids = append(ids, *p)
		}
	}
	if err := CheckIDs(ids...); err != nil {
		return err
	}
	if m.Role != RoleUser && m.Role != RoleAssistant {
		return fmt.Errorf("%w: role %q", ErrSchema, m.Role)
	}
	return nil
}

// ReadVector is what upstream reads back for a stored float32 vector:
// pgvector prints each element as the shortest decimal that round-trips the
// float32, and JSON.parse reads that as a float64 (0.1 stays 0.1, not
// float64(float32(0.1))).
func ReadVector(v []float32) []float64 {
	out := make([]float64, len(v))
	for i, f := range v {
		x, err := strconv.ParseFloat(strconv.FormatFloat(float64(f), 'g', -1, 32), 64)
		if err != nil {
			x = float64(f) // unreachable: a formatted float32 always parses
		}
		out[i] = x
	}
	return out
}

// InOrder returns the distinct ids that are in set, in the order of ids.
// Stores use it to order rows that upstream reads without ORDER BY.
func InOrder(ids, set []string) []string {
	in := make(map[string]bool, len(set))
	for _, id := range set {
		in[id] = true
	}
	return filter(Unique(ids), func(id string) bool { return in[id] })
}

// CheckScores fails like upstream's denseSearch, whose rows are parsed with
// z.coerce.number().finite(): a zero vector has no cosine, so its NaN score
// is an error rather than a hit.
func CheckScores(hits []SearchHit) error {
	for _, h := range hits {
		if math.IsNaN(h.Score) || math.IsInf(h.Score, 0) {
			return fmt.Errorf("dense search: node %s has a non-finite score (zero vector)", h.ID)
		}
	}
	return nil
}
