package fncall

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
)

// valueKind is the JavaScript type of a parsed JSON value.
type valueKind int

const (
	kindNull valueKind = iota
	kindBool
	kindNumber
	kindString
	kindArray
	kindObject
)

// value is a JSON.parse result. Object members are in for-in order:
// array-index keys ascending, then the other keys in first-insertion order; a
// repeated key keeps its first position and its last value.
type value struct {
	kind    valueKind
	b       bool
	num     float64
	str     string // WTF-8, so lone surrogates survive
	items   []value
	members []member
}

type member struct {
	key string
	val value
}

func (v value) field(key string) (value, bool) {
	for _, m := range v.members {
		if m.key == key {
			return m.val, true
		}
	}
	return value{}, false
}

// typeName is zod's parsedType of the value.
func (v value) typeName() string {
	switch v.kind {
	case kindNull:
		return "null"
	case kindBool:
		return "boolean"
	case kindNumber:
		return "number"
	case kindString:
		return "string"
	case kindArray:
		return "array"
	default:
		return "object"
	}
}

// ParseJSON parses text like JSON.parse. Syntax error messages follow
// JavaScriptCore's (Bun) for the cases in the parity corpus; others may differ.
func ParseJSON(text string) (value, error) {
	p := parser{s: text}
	p.space()
	v, err := p.value(0)
	if err != nil {
		return value{}, err
	}
	p.space()
	if p.i < len(p.s) {
		return value{}, syntaxError("Unable to parse JSON string")
	}
	return v, nil
}

type parser struct {
	s string
	i int
}

func syntaxError(msg string) error { return errors.New("JSON Parse error: " + msg) }

func (p *parser) space() {
	for p.i < len(p.s) && strings.IndexByte(" \t\n\r", p.s[p.i]) >= 0 {
		p.i++
	}
}

func (p *parser) unexpected() error {
	if p.i >= len(p.s) {
		return syntaxError("Unexpected EOF")
	}
	c := p.s[p.i]
	if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
		j := p.i
		for j < len(p.s) && (p.s[j] >= 'a' && p.s[j] <= 'z' || p.s[j] >= 'A' && p.s[j] <= 'Z' || p.s[j] >= '0' && p.s[j] <= '9' || p.s[j] == '_') {
			j++
		}
		return syntaxError(fmt.Sprintf("Unexpected identifier %q", p.s[p.i:j]))
	}
	return syntaxError(fmt.Sprintf("Unexpected token '%c'", c))
}

func (p *parser) value(depth int) (value, error) {
	if depth > 10000 {
		return value{}, syntaxError("Exceeded maximum nesting depth")
	}
	if p.i >= len(p.s) {
		return value{}, p.unexpected()
	}
	switch c := p.s[p.i]; {
	case c == '{':
		return p.object(depth)
	case c == '[':
		return p.array(depth)
	case c == '"':
		s, err := p.string()
		return value{kind: kindString, str: s}, err
	case c == '-' || c >= '0' && c <= '9':
		return p.number()
	case strings.HasPrefix(p.s[p.i:], "true"):
		p.i += 4
		return value{kind: kindBool, b: true}, nil
	case strings.HasPrefix(p.s[p.i:], "false"):
		p.i += 5
		return value{kind: kindBool}, nil
	case strings.HasPrefix(p.s[p.i:], "null"):
		p.i += 4
		return value{kind: kindNull}, nil
	}
	return value{}, p.unexpected()
}

func (p *parser) object(depth int) (value, error) {
	p.i++
	v := value{kind: kindObject, members: []member{}}
	p.space()
	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++
		return v, nil
	}
	for {
		p.space()
		if p.i >= len(p.s) {
			return value{}, syntaxError("Expected '}'")
		}
		if p.s[p.i] != '"' {
			return value{}, syntaxError("Property name must be a string literal")
		}
		key, err := p.string()
		if err != nil {
			return value{}, err
		}
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return value{}, syntaxError("Expected ':' before value in object property definition")
		}
		p.i++
		p.space()
		item, err := p.value(depth + 1)
		if err != nil {
			return value{}, err
		}
		if i := slices.IndexFunc(v.members, func(m member) bool { return m.key == key }); i >= 0 {
			v.members[i].val = item
		} else {
			v.members = append(v.members, member{key, item})
		}
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			break
		}
		return value{}, syntaxError("Expected '}'")
	}
	slices.SortStableFunc(v.members, func(a, b member) int { return compareIndexKeys(a.key, b.key) })
	return v, nil
}

// compareIndexKeys orders array-index keys first, ascending; other keys keep
// their order.
func compareIndexKeys(a, b string) int {
	x, aIndex := arrayIndex(a)
	y, bIndex := arrayIndex(b)
	switch {
	case aIndex && (!bIndex || x < y):
		return -1
	case bIndex && (!aIndex || x > y):
		return 1
	}
	return 0
}

func arrayIndex(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	return n, err == nil && n < 1<<32-1 && strconv.FormatUint(n, 10) == s
}

func (p *parser) array(depth int) (value, error) {
	p.i++
	v := value{kind: kindArray, items: []value{}}
	p.space()
	if p.i < len(p.s) && p.s[p.i] == ']' {
		p.i++
		return v, nil
	}
	for {
		p.space()
		item, err := p.value(depth + 1)
		if err != nil {
			return value{}, err
		}
		v.items = append(v.items, item)
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			return v, nil
		}
		return value{}, syntaxError("Expected ']'")
	}
}

func (p *parser) string() (string, error) {
	start := p.i
	p.i++
	for p.i < len(p.s) {
		switch c := p.s[p.i]; {
		case c == '"':
			p.i++
			s, err := jsstr.Unquote([]byte(p.s[start:p.i]))
			if err != nil {
				return "", syntaxError("Invalid string")
			}
			return s, nil
		case c == '\\':
			if p.i+1 >= len(p.s) {
				return "", syntaxError("Unexpected EOF")
			}
			e := p.s[p.i+1]
			if strings.IndexByte(`"\\/bfnrtu`, e) < 0 {
				return "", syntaxError("Invalid escape character " + string(rune(e)))
			}
			if e == 'u' {
				if p.i+6 > len(p.s) || strings.Trim(p.s[p.i+2:p.i+6], "0123456789abcdefABCDEF") != "" {
					return "", syntaxError("\\u must be followed by 4 hex digits")
				}
				p.i += 4
			}
			p.i += 2
		case c < 0x20:
			return "", syntaxError("Unterminated string")
		default:
			p.i++
		}
	}
	return "", syntaxError("Unexpected EOF")
}

func (p *parser) number() (value, error) {
	start := p.i
	if p.s[p.i] == '-' {
		p.i++
	}
	digits := func() int {
		n := 0
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
			n++
		}
		return n
	}
	if p.i < len(p.s) && p.s[p.i] == '0' {
		p.i++
	} else if digits() == 0 {
		return value{}, p.unexpected()
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		if digits() == 0 {
			return value{}, p.unexpected()
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		if digits() == 0 {
			return value{}, p.unexpected()
		}
	}
	// Out-of-range literals round to ±Infinity or 0, as in JavaScript.
	x, err := strconv.ParseFloat(p.s[start:p.i], 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return value{}, syntaxError("Invalid number")
	}
	return value{kind: kindNumber, num: x}, nil
}

// decode stores a validated value in target, a pointer to a struct with json
// tags, mirroring the schema it was validated against.
func (v value) decode(target any) error {
	return v.store(reflect.ValueOf(target).Elem())
}

func (v value) store(dst reflect.Value) error {
	switch dst.Kind() {
	case reflect.Pointer:
		if v.kind == kindNull {
			dst.SetZero()
			return nil
		}
		dst.Set(reflect.New(dst.Type().Elem()))
		return v.store(dst.Elem())
	case reflect.String:
		if v.kind != kindString {
			return fmt.Errorf("want string, got %s", v.typeName())
		}
		dst.SetString(v.str)
	case reflect.Bool:
		if v.kind != kindBool {
			return fmt.Errorf("want boolean, got %s", v.typeName())
		}
		dst.SetBool(v.b)
	case reflect.Int:
		if v.kind != kindNumber {
			return fmt.Errorf("want number, got %s", v.typeName())
		}
		dst.SetInt(int64(v.num))
	case reflect.Float64:
		if v.kind != kindNumber {
			return fmt.Errorf("want number, got %s", v.typeName())
		}
		dst.SetFloat(v.num)
	case reflect.Slice:
		if v.kind != kindArray {
			return fmt.Errorf("want array, got %s", v.typeName())
		}
		out := reflect.MakeSlice(dst.Type(), len(v.items), len(v.items))
		for i, item := range v.items {
			if err := item.store(out.Index(i)); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		dst.Set(out)
	case reflect.Struct:
		if v.kind != kindObject {
			return fmt.Errorf("want object, got %s", v.typeName())
		}
		for i := range dst.NumField() {
			f := dst.Type().Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "" || name == "-" {
				continue
			}
			if item, ok := v.field(name); ok {
				if err := item.store(dst.Field(i)); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
		}
	default:
		return fmt.Errorf("unsupported field type %s", dst.Type())
	}
	return nil
}
