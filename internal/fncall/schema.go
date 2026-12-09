package fncall

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
)

// Schema is the subset of a zod v4 schema that tree decisions use. It
// produces the JSON schema z.toJSONSchema produces and validates like
// schema.parse, with zod's issue list as the error text. Objects are always
// strict (unknown keys are rejected).
//
// Build schemas with the constructors and the Min/Max methods, which return
// modified copies, in the same order as the zod chain.
type Schema struct {
	typ     string // "string", "number", "boolean", "enum", "array", "object", "nullable"
	integer bool   // number().int(): safe-integer format check
	minLen  *int
	maxLen  *int
	checks  []bound // number checks in zod's order
	values  []string
	elem    *Schema
	fields  []Field
}

type bound struct {
	min   bool
	value float64
}

// Field is one property of an object schema.
type Field struct {
	Name   string
	Schema *Schema
}

const maxSafeInteger = 1<<53 - 1

// String is z.string().
func String() *Schema { return &Schema{typ: "string"} }

// Number is z.number().
func Number() *Schema { return &Schema{typ: "number"} }

// Int is z.number().int().
func Int() *Schema { return &Schema{typ: "number", integer: true} }

// Boolean is z.boolean().
func Boolean() *Schema { return &Schema{typ: "boolean"} }

// Enum is z.enum(values).
func Enum(values ...string) *Schema { return &Schema{typ: "enum", values: values} }

// Array is z.array(elem).
func Array(elem *Schema) *Schema { return &Schema{typ: "array", elem: elem} }

// Nullable is inner.nullable().
func Nullable(inner *Schema) *Schema { return &Schema{typ: "nullable", elem: inner} }

// Object is z.object(fields).strict().
func Object(fields ...Field) *Schema { return &Schema{typ: "object", fields: fields} }

// Min is .min(n): a minimum length for strings and arrays, a minimum value
// for numbers (.nonnegative() is Min(0)).
func (s *Schema) Min(n float64) *Schema {
	c := *s
	if s.typ == "number" {
		c.checks = append(slices.Clone(s.checks), bound{min: true, value: n})
		return &c
	}
	i := int(n)
	c.minLen = &i
	return &c
}

// Max is .max(n), like Min.
func (s *Schema) Max(n float64) *Schema {
	c := *s
	if s.typ == "number" {
		c.checks = append(slices.Clone(s.checks), bound{value: n})
		return &c
	}
	i := int(n)
	c.maxLen = &i
	return &c
}

// JSONSchema returns JSON.stringify(z.toJSONSchema(schema)).
func (s *Schema) JSONSchema() ([]byte, error) {
	o := jsstr.Object{{Key: "$schema", Value: "https://json-schema.org/draft/2020-12/schema"}}
	o = append(o, s.jsonSchema()...)
	return jsstr.Marshal(o)
}

func (s *Schema) jsonSchema() jsstr.Object {
	var o jsstr.Object
	switch s.typ {
	case "string":
		o.Set("type", "string")
		if s.minLen != nil {
			o.Set("minLength", *s.minLen)
		}
		if s.maxLen != nil {
			o.Set("maxLength", *s.maxLen)
		}
	case "number":
		minimum, maximum := s.bounds()
		if s.integer {
			o.Set("type", "integer")
		} else {
			o.Set("type", "number")
		}
		if minimum != nil {
			o.Set("minimum", *minimum)
		}
		if maximum != nil {
			o.Set("maximum", *maximum)
		}
	case "boolean":
		o.Set("type", "boolean")
	case "enum":
		o.Set("type", "string")
		o.Set("enum", s.values)
	case "array":
		if s.minLen != nil {
			o.Set("minItems", *s.minLen)
		}
		if s.maxLen != nil {
			o.Set("maxItems", *s.maxLen)
		}
		o.Set("type", "array")
		o.Set("items", s.elem.jsonSchema())
	case "nullable":
		o.Set("anyOf", []jsstr.Object{s.elem.jsonSchema(), {{Key: "type", Value: "null"}}})
	case "object":
		props := jsstr.Object{}
		required := []string{}
		for _, f := range s.fields {
			props.Set(f.Name, f.Schema.jsonSchema())
			required = append(required, f.Name)
		}
		o.Set("type", "object")
		o.Set("properties", props)
		if len(required) > 0 {
			o.Set("required", required)
		}
		o.Set("additionalProperties", false)
	}
	return o
}

// bounds is the bag zod's checks leave: the safe-integer range for .int(),
// tightened by each min/max check that is stricter.
func (s *Schema) bounds() (minimum, maximum *float64) {
	if s.integer {
		lo, hi := float64(-maxSafeInteger), float64(maxSafeInteger)
		minimum, maximum = &lo, &hi
	}
	for _, c := range s.checks {
		v := c.value
		if c.min && (minimum == nil || v > *minimum) {
			minimum = &v
		}
		if !c.min && (maximum == nil || v < *maximum) {
			maximum = &v
		}
	}
	return minimum, maximum
}

// issue is one zod issue; object writes it in zod's key order for its code.
type issue struct {
	Code             string
	Expected, Format string
	Received         string // "Infinity" for a non-finite number
	Origin, Note     string
	Values, Keys     []string
	Minimum, Maximum *float64
	Path             []any
	Message          string
	// abort is zod's continue: false; it also skips the length checks of
	// enclosing arrays.
	abort bool
}

// object writes the issue with zod's key order for its code.
func (i issue) object() jsstr.Object {
	var o jsstr.Object
	set := func(k string, v any) { o = append(o, jsstr.Member{Key: k, Value: v}) }
	switch i.Code {
	case "invalid_type":
		set("expected", i.Expected)
		if i.Format != "" {
			set("format", i.Format)
		}
		set("code", i.Code)
		if i.Received != "" {
			set("received", i.Received)
		}
	case "invalid_value":
		set("code", i.Code)
		set("values", i.Values)
	case "unrecognized_keys":
		set("code", i.Code)
		set("keys", i.Keys)
	case "too_big", "too_small":
		limit, name := i.Maximum, "maximum"
		if i.Code == "too_small" {
			limit, name = i.Minimum, "minimum"
		}
		if i.Note != "" {
			set("code", i.Code)
			set(name, *limit)
			set("note", i.Note)
			set("origin", i.Origin)
		} else {
			set("origin", i.Origin)
			set("code", i.Code)
			set(name, *limit)
		}
		set("inclusive", true)
	}
	path := i.Path
	if path == nil {
		path = []any{}
	}
	set("path", path)
	set("message", i.Message)
	return o
}

// SchemaError is a failed validation. Its text is zod's ZodError message:
// JSON.stringify(issues, null, 2).
type SchemaError struct {
	issues []issue
}

func (e *SchemaError) Error() string {
	list := make([]jsstr.Object, len(e.issues))
	for i, is := range e.issues {
		list[i] = is.object()
	}
	compact, err := jsstr.Marshal(list)
	if err != nil {
		return "schema_error"
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return string(compact)
	}
	return out.String()
}

// Validate checks v like schema.parse and returns a *SchemaError listing
// every issue zod would report, in zod's order.
func (s *Schema) Validate(v value) error {
	issues := s.validate(v, true)
	if len(issues) == 0 {
		return nil
	}
	return &SchemaError{issues: issues}
}

// ValidateJSON parses text like JSON.parse and validates the result.
func (s *Schema) ValidateJSON(text string) error {
	v, err := ParseJSON(text)
	if err != nil {
		return err
	}
	return s.Validate(v)
}

func withPath(issues []issue, key any) []issue {
	for i := range issues {
		issues[i].Path = append([]any{key}, issues[i].Path...)
	}
	return issues
}

func typeIssue(expected string, v value, present bool) issue {
	received := v.typeName()
	if !present {
		received = "undefined"
	}
	return issue{Code: "invalid_type", Expected: expected, Message: "Invalid input: expected " + expected + ", received " + received}
}

func number(x float64) string { return jsstr.FormatNumber(x) }

// validate runs the schema on v; present is false for a missing property
// (JavaScript undefined).
func (s *Schema) validate(v value, present bool) []issue {
	switch s.typ {
	case "nullable":
		if present && v.kind == kindNull {
			return nil
		}
		return s.elem.validate(v, present)
	case "string":
		var out []issue
		if !present || v.kind != kindString {
			out = append(out, typeIssue("string", v, present))
		}
		return append(out, s.lengthChecks(v, present)...)
	case "boolean":
		if !present || v.kind != kindBool {
			return []issue{typeIssue("boolean", v, present)}
		}
		return nil
	case "enum":
		if present && v.kind == kindString && slices.Contains(s.values, v.str) {
			return nil
		}
		quoted := make([]string, len(s.values))
		for i, x := range s.values {
			quoted[i] = `"` + x + `"`
		}
		msg := "Invalid option: expected one of " + strings.Join(quoted, "|")
		if len(s.values) == 1 {
			msg = "Invalid input: expected " + quoted[0]
		}
		return []issue{{Code: "invalid_value", Values: s.values, Message: msg}}
	case "number":
		return s.numberChecks(v, present)
	case "array":
		var out []issue
		if !present || v.kind != kindArray {
			out = append(out, typeIssue("array", v, present))
		} else {
			for i, item := range v.items {
				out = append(out, withPath(s.elem.validate(item, true), i)...)
			}
		}
		if slices.ContainsFunc(out, func(i issue) bool { return i.abort }) {
			return out
		}
		return append(out, s.lengthChecks(v, present)...)
	case "object":
		if !present || v.kind != kindObject {
			return []issue{typeIssue("object", v, present)}
		}
		var out []issue
		known := map[string]bool{}
		for _, f := range s.fields {
			known[f.Name] = true
			item, ok := v.field(f.Name)
			out = append(out, withPath(f.Schema.validate(item, ok), f.Name)...)
		}
		var unknown []string
		for _, m := range v.members {
			if m.key != "__proto__" && !known[m.key] {
				unknown = append(unknown, m.key)
			}
		}
		if len(unknown) > 0 {
			quoted := make([]string, len(unknown))
			for i, k := range unknown {
				quoted[i] = `"` + k + `"`
			}
			plural := ""
			if len(unknown) > 1 {
				plural = "s"
			}
			out = append(out, issue{Code: "unrecognized_keys", Keys: unknown, Message: "Unrecognized key" + plural + ": " + strings.Join(quoted, ", ")})
		}
		return out
	}
	return nil
}

// lengthChecks are zod's min/max length checks. Like zod, they run on any
// string or array value even after a type issue.
func (s *Schema) lengthChecks(v value, present bool) []issue {
	if !present || (v.kind != kindString && v.kind != kindArray) {
		return nil
	}
	origin, unit, n := "array", "items", len(v.items)
	if v.kind == kindString {
		origin, unit, n = "string", "characters", jsstr.Len(v.str)
	}
	var out []issue
	if s.minLen != nil && n < *s.minLen {
		m := float64(*s.minLen)
		out = append(out, issue{Code: "too_small", Origin: origin, Minimum: &m, Message: "Too small: expected " + origin + " to have >=" + number(m) + " " + unit})
	}
	if s.maxLen != nil && n > *s.maxLen {
		m := float64(*s.maxLen)
		out = append(out, issue{Code: "too_big", Origin: origin, Maximum: &m, Message: "Too big: expected " + origin + " to have <=" + number(m) + " " + unit})
	}
	return out
}

func (s *Schema) numberChecks(v value, present bool) []issue {
	if !present || v.kind != kindNumber {
		return []issue{typeIssue("number", v, present)}
	}
	if math.IsInf(v.num, 0) {
		// JSON.parse("1e999") is Infinity, which z.number() rejects.
		is := typeIssue("number", v, present)
		is.Received = "Infinity"
		return []issue{is}
	}
	x := v.num
	var out []issue
	if s.integer {
		if x != math.Trunc(x) {
			// continue: false; no further check runs.
			return []issue{{Code: "invalid_type", Expected: "int", Format: "safeint", Message: "Invalid input: expected int, received number", abort: true}}
		}
		if math.Abs(x) > maxSafeInteger {
			note := "Integers must be within the safe integer range."
			if x > 0 {
				m := float64(maxSafeInteger)
				out = append(out, issue{Code: "too_big", Maximum: &m, Note: note, Origin: "int", Message: "Too big: expected int to be <=" + number(m)})
			} else {
				m := float64(-maxSafeInteger)
				out = append(out, issue{Code: "too_small", Minimum: &m, Note: note, Origin: "int", Message: "Too small: expected int to be >=" + number(m)})
			}
		}
	}
	for _, c := range s.checks {
		m := c.value
		if c.min && x < m {
			out = append(out, issue{Code: "too_small", Origin: "number", Minimum: &m, Message: "Too small: expected number to be >=" + number(m)})
		}
		if !c.min && x > m {
			out = append(out, issue{Code: "too_big", Origin: "number", Maximum: &m, Message: "Too big: expected number to be <=" + number(m)})
		}
	}
	return out
}
