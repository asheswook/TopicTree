package tree

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"

	"knowledgetree/internal/jsstr"
)

const (
	KnowledgeEmbeddingDimensions = 1024
	SummaryMaxFacts              = 24
	SearchLimit                  = 48
	CandidateLimit               = 24
	ClefConfidence               = 0.35
	ClefTimeoutMS                = 8000
	AuxTimeoutMS                 = 5000
	QueueLeaseMS                 = 10 * 60 * 1000
	QueueMaxAttempts             = 8
)

// QueueBackoffMS is the wait after an attempt has failed.
func QueueBackoffMS(attempts int) int {
	if attempts >= 6 {
		return 300_000
	}
	return int(math.Ldexp(5_000, attempts))
}

type KnowledgeTreeMode = string

const (
	ModeOff    KnowledgeTreeMode = "off"
	ModeShadow KnowledgeTreeMode = "shadow"
	ModeOn     KnowledgeTreeMode = "on"
)

type Evidence struct {
	UserMessageID string `json:"user_message_id"`
	MessageID     string `json:"message_id"`
	Quote         string `json:"quote"`
}

type Fact struct {
	Text     string     `json:"text"`
	Evidence []Evidence `json:"evidence"`
}

type NodeKind = string
type NodeStatus = string

const (
	NodeTopic NodeKind = "topic"
	NodeRule  NodeKind = "rule"
	NodeEvent NodeKind = "event"

	NodeActive   NodeStatus = "active"
	NodeArchived NodeStatus = "archived"
	NodeMerged   NodeStatus = "merged"
)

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

type Member struct {
	NodeID        string `json:"node_id"`
	UserMessageID string `json:"user_message_id"`
	Role          string `json:"role"`
}

type LinkKind = string

const (
	LinkBranch    LinkKind = "branch"
	LinkPartOf    LinkKind = "part_of"
	LinkReference LinkKind = "reference"
	LinkGoverns   LinkKind = "governs"
)

type Link struct {
	From       string     `json:"from"`
	To         string     `json:"to"`
	Kind       LinkKind   `json:"kind"`
	Evidence   []Evidence `json:"evidence"`
	Confidence float64    `json:"confidence"`
	Revision   int        `json:"revision"`
}

type Snapshot struct {
	Nodes     []Node              `json:"nodes"`
	Links     []Link              `json:"links"`
	Processed []string            `json:"processed"`
	Sequence  map[string]int      `json:"sequence"`
	Noise     []string            `json:"noise"`
	Entities  map[string][]string `json:"entities"`
}

type TreeState = Snapshot

type SplitPart struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Kind    NodeKind `json:"kind"`
	Aliases []string `json:"aliases"`
	Facts   []Fact   `json:"facts"`
	Owners  []string `json:"owners"`
}

// Op holds the fields of all operation variants. A nil Merge summary means it
// was omitted, as distinct from a provided, empty summary.
type Op struct {
	Op            string
	ID            string
	NodeID        string
	UserMessageID string
	From          string
	Into          string
	To            string
	ParentID      *string
	Kind          string
	Title         string
	Aliases       []string
	Entities      []string
	Mentions      []string
	MemberIDs     []string
	Noise         bool
	Remove        []int
	Facts         []Fact
	Summary       []Fact
	Parts         []SplitPart
	Evidence      []Evidence
	Confidence    float64
	Status        string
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

// DecodeOp validates a single operation's wire shape and applies its defaults.
func DecodeOp(data []byte) (Op, error) {
	var op Op
	if err := op.UnmarshalJSON(data); err != nil {
		return Op{}, err
	}
	return op, nil
}

// DecodeOps validates a batch, including the 1..64 item limit.
func DecodeOps(data []byte) ([]Op, error) { return decodeOpBatch(data) }

// DecodeApplyRequest validates the enclosing batch request and its revisions.
func DecodeApplyRequest(data []byte) (ApplyRequest, error) {
	var req ApplyRequest
	if err := req.UnmarshalJSON(data); err != nil {
		return ApplyRequest{}, err
	}
	return req, nil
}

func (o *Op) UnmarshalJSON(data []byte) error {
	m, err := readObject(data)
	if err != nil {
		return err
	}
	var parsed Op
	parsed.Op, err = scalar[string](m["op"])
	if err != nil {
		return fmt.Errorf("op: %w", err)
	}
	fields, err := parsed.schema()
	if err != nil {
		return err
	}
	if err := readFields(m, fields); err != nil {
		return err
	}
	*o = parsed
	return nil
}

func (o Op) MarshalJSON() ([]byte, error) {
	fields, err := o.schema()
	if err != nil {
		return nil, err
	}
	return marshalFields(fields)
}

func (p SplitPart) MarshalJSON() ([]byte, error) { return marshalFields(p.schema()) }

func (p *SplitPart) UnmarshalJSON(data []byte) error {
	var parsed SplitPart
	if err := readSchema(data, parsed.schema()); err != nil {
		return err
	}
	*p = parsed
	return nil
}

func (r *ApplyRequest) UnmarshalJSON(data []byte) error {
	var parsed ApplyRequest
	err := readSchema(data, []schemaField{
		field("user_message_id", &parsed.UserMessageID, uuid),
		field("ops", &parsed.Ops, decodeOpBatch),
		field("expected", &parsed.Expected, revisions, map[string]int{}),
	})
	if err != nil {
		return err
	}
	*r = parsed
	return nil
}

func (r ApplyRequest) MarshalJSON() ([]byte, error) {
	if r.Expected == nil {
		r.Expected = map[string]int{}
	}
	// Marshal the ops explicitly so the enclosing object doesn't re-escape strings.
	return marshalFields([]schemaField{
		{name: "user_message_id", value: r.UserMessageID},
		{name: "ops", value: r.Ops},
		{name: "expected", value: r.Expected},
	})
}

// The schema binds each variant's ordered wire fields once, for both strict
// decoding and marshaling. Marshaling trusts typed callers and fills defaults.
func (o *Op) schema() ([]schemaField, error) {
	var fields []schemaField
	switch o.Op {
	case "create_node":
		fields = []schemaField{
			field("id", &o.ID, uuid), field("kind", &o.Kind, nodeKind), field("title", &o.Title, title),
			arrayField("aliases", &o.Aliases, aliases, true), arrayField("entities", &o.Entities, entities, true),
			field("parent_id", &o.ParentID, nullable(uuid), nil),
		}
	case "attach":
		fields = []schemaField{
			field("node_id", &o.NodeID, uuid), field("user_message_id", &o.UserMessageID, uuid),
			field("noise", &o.Noise, scalar[bool], false), arrayField("mentions", &o.Mentions, array(0, 16, uuid), true),
			arrayField("entities", &o.Entities, entities, true),
		}
	case "patch_summary":
		fields = []schemaField{
			field("node_id", &o.NodeID, uuid), arrayField("remove", &o.Remove, array(0, SummaryMaxFacts, nonnegativeInt), true),
			arrayField("facts", &o.Facts, facts, true), arrayField("aliases", &o.Aliases, aliases, true),
		}
	case "set_summary":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), arrayField("facts", &o.Facts, facts, false)}
	case "merge":
		summary := field("summary", &o.Summary, facts, nil)
		if o.Summary == nil {
			summary.omit = true
		}
		fields = []schemaField{field("from", &o.From, uuid), field("into", &o.Into, uuid), summary}
	case "split":
		fields = []schemaField{
			field("node_id", &o.NodeID, uuid), arrayField("parts", &o.Parts, array(2, 3, scalar[SplitPart]), false),
		}
	case "create_parent":
		kind := field("kind", &o.Kind, nodeKind, NodeTopic)
		if o.Kind == "" {
			kind.value = NodeTopic
		}
		fields = []schemaField{
			field("id", &o.ID, uuid), arrayField("member_ids", &o.MemberIDs, array(2, 8, uuid), false), field("title", &o.Title, title),
			kind, arrayField("aliases", &o.Aliases, aliases, true), arrayField("facts", &o.Facts, facts, true),
		}
	case "add_link":
		fields = []schemaField{
			field("from", &o.From, uuid), field("to", &o.To, uuid), field("kind", &o.Kind, enum(LinkBranch, LinkPartOf, LinkReference, LinkGoverns)),
			arrayField("evidence", &o.Evidence, evidence, false), field("confidence", &o.Confidence, confidence),
		}
	case "set_status":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), field("status", &o.Status, enum(NodeActive, NodeArchived))}
	case "set_kind":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), field("kind", &o.Kind, nodeKind)}
	case "set_parent":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), field("parent_id", &o.ParentID, nullable(uuid))}
	case "set_title":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), field("title", &o.Title, title), arrayField("aliases", &o.Aliases, aliases, true)}
	case "drop_node":
		fields = []schemaField{field("node_id", &o.NodeID, uuid)}
	default:
		return nil, fmt.Errorf("op: unknown operation %q", o.Op)
	}
	return append([]schemaField{field("op", &o.Op, scalar[string])}, fields...), nil
}

func (p *SplitPart) schema() []schemaField {
	return []schemaField{
		field("id", &p.ID, uuid), field("title", &p.Title, title), field("kind", &p.Kind, nodeKind),
		arrayField("aliases", &p.Aliases, aliases, true), arrayField("facts", &p.Facts, facts, true),
		arrayField("owners", &p.Owners, array(1, -1, uuid), false),
	}
}

type wireDecoder[T any] func([]byte) (T, error)

type schemaField struct {
	name  string
	value any
	omit  bool
	load  func([]byte) error
}

// An optional fallback means missing is allowed; null still goes through decode.
func field[T any](name string, target *T, decode wireDecoder[T], fallback ...T) schemaField {
	return schemaField{
		name:  name,
		value: *target,
		load: func(data []byte) error {
			if data == nil {
				if len(fallback) == 0 {
					return fmt.Errorf("required")
				}
				*target = fallback[0]
				return nil
			}
			value, err := decode(data)
			if err == nil {
				*target = value
			}
			return err
		},
	}
}

func arrayField[T any](name string, target *[]T, decode wireDecoder[[]T], defaultEmpty bool) schemaField {
	f := field(name, target, decode)
	if defaultEmpty {
		f = field(name, target, decode, []T{})
	}
	if *target == nil {
		f.value = []T{}
	}
	return f
}

func readObject(data []byte) (map[string]json.RawMessage, error) {
	m, err := scalar[map[string]json.RawMessage](data)
	// Zod skips this property when enumerating both object and record keys.
	delete(m, "__proto__")
	return m, err
}

func readSchema(data []byte, fields []schemaField) error {
	m, err := readObject(data)
	if err != nil {
		return err
	}
	return readFields(m, fields)
}

func readFields(m map[string]json.RawMessage, fields []schemaField) error {
	for _, f := range fields {
		if err := f.load(m[f.name]); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		delete(m, f.name)
	}
	if len(m) > 0 {
		var first string
		haveFirst := false
		for key := range m {
			if !haveFirst || key < first {
				first, haveFirst = key, true
			}
		}
		return fmt.Errorf("unknown property %q", first)
	}
	return nil
}

func marshalFields(fields []schemaField) ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for _, f := range fields {
		if f.omit {
			continue
		}
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		b.WriteString(f.name)
		b.WriteString(`":`)
		value, err := marshalSchemaValue(f.value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.name, err)
		}
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func marshalSchemaValue(v any) ([]byte, error) {
	switch value := v.(type) {
	case []Op:
		if value == nil {
			return []byte("null"), nil
		}
		return marshalSchemaArray(value, Op.MarshalJSON)
	case []SplitPart:
		return marshalSchemaArray(value, SplitPart.MarshalJSON)
	default:
		return jsstr.Marshal(v)
	}
}

func marshalSchemaArray[T any](values []T, marshal func(T) ([]byte, error)) ([]byte, error) {
	b := []byte{'['}
	for i, v := range values {
		if i > 0 {
			b = append(b, ',')
		}
		item, err := marshal(v)
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		b = append(b, item...)
	}
	return append(b, ']'), nil
}

func scalar[T any](data []byte) (T, error) {
	var v T
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return v, fmt.Errorf("unexpected null")
	}
	err := json.Unmarshal(data, &v)
	return v, err
}

func nullable[T any](decode wireDecoder[T]) wireDecoder[*T] {
	return func(data []byte) (*T, error) {
		if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
			return nil, nil
		}
		v, err := decode(data)
		if err != nil {
			return nil, err
		}
		return &v, nil
	}
}

func array[T any](minLen, maxLen int, decode wireDecoder[T]) wireDecoder[[]T] {
	return func(data []byte) ([]T, error) {
		values, err := scalar[[]json.RawMessage](data)
		if err != nil {
			return nil, err
		}
		if len(values) < minLen || maxLen >= 0 && len(values) > maxLen {
			return nil, fmt.Errorf("array has invalid length %d", len(values))
		}
		out := make([]T, len(values))
		for i, v := range values {
			out[i], err = decode(v)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
		}
		return out, nil
	}
}

func textLength(minLen, maxLen int) wireDecoder[string] {
	return func(data []byte) (string, error) {
		v, err := schemaText(data)
		if err != nil {
			return "", err
		}
		n := jsstr.Len(v)
		if n < minLen || n > maxLen {
			return "", fmt.Errorf("string has invalid UTF-16 length %d", n)
		}
		return v, nil
	}
}

// Preserve escaped lone surrogates as WTF-8, matching jsstr.Slice and Marshal.
func schemaText(data []byte) (string, error) {
	v, err := scalar[string](data)
	if err != nil || !bytes.Contains(data, []byte(`\u`)) {
		return v, err
	}
	data = bytes.TrimSpace(data)
	var out []byte
	start := 1
	for i := start; i < len(data)-1; i++ {
		if data[i] != '\\' {
			continue
		}
		if data[i+1] != 'u' {
			i++
			continue
		}
		unit := readHexUnit(data[i+2 : i+6])
		if unit < 0xd800 || unit > 0xdfff {
			i += 5
			continue
		}
		end := i + 6
		if unit < 0xdc00 && end+6 <= len(data)-1 && data[end] == '\\' && data[end+1] == 'u' {
			if low := readHexUnit(data[end+2 : end+6]); low >= 0xdc00 && low <= 0xdfff {
				i += 11
				continue
			}
		}
		out = appendUnquoted(out, data[start:i])
		out = append(out, 0xe0|byte(unit>>12), 0x80|byte(unit>>6)&0x3f, 0x80|byte(unit)&0x3f)
		start = end
		i = end - 1
	}
	if out == nil {
		return v, nil
	}
	return string(appendUnquoted(out, data[start:len(data)-1])), nil
}

func readHexUnit(data []byte) rune {
	n, _ := strconv.ParseUint(string(data), 16, 16) // The JSON string was already validated.
	return rune(n)
}

func appendUnquoted(out, inner []byte) []byte {
	quoted := make([]byte, 0, len(inner)+2)
	quoted = append(append(append(quoted, '"'), inner...), '"')
	var part string
	_ = json.Unmarshal(quoted, &part)
	return append(out, part...)
}

func enum(values ...string) wireDecoder[string] {
	return func(data []byte) (string, error) {
		v, err := scalar[string](data)
		if err != nil {
			return "", err
		}
		if !slices.Contains(values, v) {
			return "", fmt.Errorf("invalid value %q; expected one of %q", v, values)
		}
		return v, nil
	}
}

var uuidPattern = regexp.MustCompile(`^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}|00000000-0000-0000-0000-000000000000|ffffffff-ffff-ffff-ffff-ffffffffffff)$`)

func uuid(data []byte) (string, error) {
	v, err := scalar[string](data)
	if err != nil {
		return "", err
	}
	if !uuidPattern.MatchString(v) {
		return "", fmt.Errorf("invalid UUID %q", v)
	}
	return v, nil
}

func nonnegativeInt(data []byte) (int, error) {
	v, err := scalar[float64](data)
	if err != nil {
		return 0, err
	}
	if v < 0 || v > 1<<53-1 || math.Trunc(v) != v {
		return 0, fmt.Errorf("expected a nonnegative safe integer")
	}
	return int(v), nil
}

func confidence(data []byte) (float64, error) {
	v, err := scalar[float64](data)
	if err != nil {
		return 0, err
	}
	if v < 0 || v > 1 {
		return 0, fmt.Errorf("confidence must be between 0 and 1")
	}
	return v + 0, nil // JSON.stringify renders negative zero as zero.
}

func revisions(data []byte) (map[string]int, error) {
	m, err := readObject(data)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(m))
	for k, v := range m {
		if !uuidPattern.MatchString(k) {
			return nil, fmt.Errorf("invalid UUID key %q", k)
		}
		n, err := nonnegativeInt(v)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", k, err)
		}
		out[k] = n
	}
	return out, nil
}

func decodeEvidence(data []byte) (Evidence, error) {
	var v Evidence
	err := readSchema(data, []schemaField{
		field("user_message_id", &v.UserMessageID, uuid), field("message_id", &v.MessageID, uuid),
		field("quote", &v.Quote, textLength(1, 1000)),
	})
	return v, err
}

func decodeFact(data []byte) (Fact, error) {
	var v Fact
	err := readSchema(data, []schemaField{field("text", &v.Text, textLength(1, 500)), field("evidence", &v.Evidence, evidence)})
	return v, err
}

var (
	nodeKind      = enum(NodeTopic, NodeRule, NodeEvent)
	title         = textLength(1, 300)
	aliases       = array(0, 32, textLength(0, 300))
	entities      = array(0, 40, textLength(0, 200))
	evidence      = array(1, 4, decodeEvidence)
	facts         = array(0, SummaryMaxFacts, decodeFact)
	decodeOpBatch = array(1, 64, DecodeOp)
)
