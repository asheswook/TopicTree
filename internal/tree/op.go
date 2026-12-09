package tree

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
)

// ErrSchema reports input rejected by the upstream zod schemas (Op, Ops,
// ApplyRequest). Upstream throws a ZodError, which is not a TreeError; callers
// that map *Error to a 409 must let this one through unchanged, as upstream does.
var ErrSchema = errors.New("tree: schema validation failed")

func schemaError(err error) error {
	return fmt.Errorf("%w: %v", ErrSchema, err)
}

// DecodeOp validates a single operation's wire shape like Op.parse: unknown
// keys are rejected, zod defaults are applied and every limit and regex is
// enforced. Errors wrap ErrSchema.
func DecodeOp(data []byte) (Op, error) {
	var op Op
	if err := op.UnmarshalJSON(data); err != nil {
		return Op{}, err
	}
	return op, nil
}

// DecodeOps validates a batch like Ops.parse, including the 1..64 item limit.
func DecodeOps(data []byte) ([]Op, error) {
	ops, err := decodeOpBatch(data)
	if err != nil {
		return nil, schemaError(err)
	}
	return ops, nil
}

// DecodeApplyRequest validates an apply request like ApplyRequest.parse.
func DecodeApplyRequest(data []byte) (ApplyRequest, error) {
	var req ApplyRequest
	if err := req.UnmarshalJSON(data); err != nil {
		return ApplyRequest{}, err
	}
	return req, nil
}

// decodeOp is DecodeOp without the ErrSchema wrapping, for nested use.
func decodeOp(data []byte) (Op, error) {
	m, err := readObject(data)
	if err != nil {
		return Op{}, err
	}
	var parsed Op
	parsed.Op, err = scalar[string](m["op"])
	if err != nil {
		return Op{}, fmt.Errorf("op: %w", err)
	}
	fields, err := parsed.schema()
	if err != nil {
		return Op{}, err
	}
	if err := readFields(m, fields); err != nil {
		return Op{}, err
	}
	return parsed, nil
}

// UnmarshalJSON implements DecodeOp.
func (o *Op) UnmarshalJSON(data []byte) error {
	parsed, err := decodeOp(data)
	if err != nil {
		return schemaError(err)
	}
	*o = parsed
	return nil
}

// MarshalJSON writes the variant's fields in upstream schema order, filling
// zod defaults for nil slices and an empty create_parent kind.
func (o Op) MarshalJSON() ([]byte, error) {
	fields, err := o.schema()
	if err != nil {
		return nil, err
	}
	if name := strayField(o, fields); name != "" {
		return nil, fmt.Errorf("unknown property %q for %s", name, o.Op)
	}
	return marshalFields(fields)
}

// strayField returns the wire name of the first non-zero field of o that its
// variant does not have, or "".
func strayField(o Op, fields []schemaField) string {
	v := reflect.ValueOf(o)
	for i := range v.NumField() {
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		if v.Field(i).IsZero() || slices.ContainsFunc(fields, func(f schemaField) bool { return f.name == name }) {
			continue
		}
		return name
	}
	return ""
}

// MarshalJSON writes the part in upstream schema order.
func (p SplitPart) MarshalJSON() ([]byte, error) { return marshalFields(p.schema()) }

// UnmarshalJSON validates the part like SplitPart.parse.
func (p *SplitPart) UnmarshalJSON(data []byte) error {
	parsed, err := decodeSplitPart(data)
	if err != nil {
		return schemaError(err)
	}
	*p = parsed
	return nil
}

func decodeSplitPart(data []byte) (SplitPart, error) {
	var parsed SplitPart
	err := readSchema(data, parsed.schema())
	return parsed, err
}

// UnmarshalJSON validates the request like ApplyRequest.parse.
func (r *ApplyRequest) UnmarshalJSON(data []byte) error {
	var parsed ApplyRequest
	err := readSchema(data, []schemaField{
		field("user_message_id", &parsed.UserMessageID, uuid),
		field("ops", &parsed.Ops, decodeOpBatch),
		field("expected", &parsed.Expected, revisions, map[string]int{}),
	})
	if err != nil {
		return schemaError(err)
	}
	*r = parsed
	return nil
}

// MarshalJSON writes the request in upstream schema order.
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
			field("id", &o.ID, uuid), field("kind", &o.Kind, asString(nodeKind)), field("title", &o.Title, title),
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
			field("node_id", &o.NodeID, uuid), arrayField("parts", &o.Parts, array(2, 3, decodeSplitPart), false),
		}
	case "create_parent":
		kind := field("kind", &o.Kind, asString(nodeKind), string(NodeTopic))
		if o.Kind == "" {
			kind.value = string(NodeTopic)
		}
		fields = []schemaField{
			field("id", &o.ID, uuid), arrayField("member_ids", &o.MemberIDs, array(2, 8, uuid), false), field("title", &o.Title, title),
			kind, arrayField("aliases", &o.Aliases, aliases, true), arrayField("facts", &o.Facts, facts, true),
		}
	case "add_link":
		fields = []schemaField{
			field("from", &o.From, uuid), field("to", &o.To, uuid), field("kind", &o.Kind, asString(enum(LinkBranch, LinkPartOf, LinkReference, LinkGoverns))),
			arrayField("evidence", &o.Evidence, evidence, false), field("confidence", &o.Confidence, confidence),
		}
	case "set_status":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), field("status", &o.Status, enum(NodeActive, NodeArchived))}
	case "set_kind":
		fields = []schemaField{field("node_id", &o.NodeID, uuid), field("kind", &o.Kind, asString(nodeKind))}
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

// schemaText decodes a string, keeping escaped lone surrogates as WTF-8.
func schemaText(data []byte) (string, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return "", fmt.Errorf("unexpected null")
	}
	return jsstr.Unquote(data)
}

func enum[T ~string](values ...T) wireDecoder[T] {
	return func(data []byte) (T, error) {
		v, err := scalar[string](data)
		if err != nil {
			return "", err
		}
		if !slices.Contains(values, T(v)) {
			return "", fmt.Errorf("invalid value %q; expected one of %q", v, values)
		}
		return T(v), nil
	}
}

// asString lets one Op.Kind field hold either a node or a link kind.
func asString[T ~string](decode wireDecoder[T]) wireDecoder[string] {
	return func(data []byte) (string, error) {
		v, err := decode(data)
		return string(v), err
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
	decodeOpBatch = array(1, 64, decodeOp)
)
