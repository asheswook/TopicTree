package jsstr

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Member is one property of an Object.
type Member struct {
	Key   string
	Value any
}

// Object is a JavaScript object with dynamic keys, kept in insertion order.
// Marshal writes array-index keys first in ascending order and the other keys
// in insertion order, as JSON.stringify does. Use Set to assign a property.
type Object []Member

// Set assigns key like obj[key] = value: an existing key keeps its position.
func (o *Object) Set(key string, value any) {
	for i := range *o {
		if (*o)[i].Key == key {
			(*o)[i].Value = value
			return
		}
	}
	*o = append(*o, Member{key, value})
}

// Get returns the value of key and whether it is present.
func (o Object) Get(key string) (any, bool) {
	for _, m := range o {
		if m.Key == key {
			return m.Value, true
		}
	}
	return nil, false
}

// Marshal encodes the tree's JSON types with JSON.stringify number and string semantics.
// Use structs in property insertion order (with json tags) or Object for ordered objects.
// String-keyed maps have no insertion order, so their non-index keys sort lexically.
// A json.RawMessage is copied as it is. Marshal does not invoke custom marshaler methods.
func Marshal(v any) ([]byte, error) {
	return appendValue(nil, reflect.ValueOf(v), 0)
}

func appendValue(dst []byte, v reflect.Value, depth int) ([]byte, error) {
	if depth > 1000 {
		return nil, fmt.Errorf("jsstr.Marshal: circular or excessively nested value")
	}
	if !v.IsValid() {
		return append(dst, "null"...), nil
	}
	switch v.Type() {
	case reflect.TypeFor[json.RawMessage]():
		if v.IsNil() {
			return append(dst, "null"...), nil
		}
		return append(dst, v.Bytes()...), nil
	case reflect.TypeFor[Object]():
		return appendObject(dst, v.Interface().(Object), depth)
	}
	if v.Type() == reflect.TypeFor[json.Number]() {
		x, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return nil, err
		}
		return appendNumber(dst, x), nil
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		return appendValue(dst, v.Elem(), depth+1)
	case reflect.Bool:
		return strconv.AppendBool(dst, v.Bool()), nil
	case reflect.String:
		return appendString(dst, v.String()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return appendNumber(dst, float64(v.Int())), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return appendNumber(dst, float64(v.Uint())), nil
	case reflect.Float32, reflect.Float64:
		return appendNumber(dst, v.Float()), nil
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i := 0; i < v.Len(); i++ {
			if i != 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = appendValue(dst, v.Index(i), depth+1)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	case reflect.Struct:
		return appendStruct(dst, v, depth)
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			break
		}
		if v.IsNil() {
			return append(dst, "null"...), nil
		}
		keys := v.MapKeys()
		slices.SortStableFunc(keys, func(a, b reflect.Value) int { return compareKeys(a.String(), b.String()) })
		dst = append(dst, '{')
		for i, key := range keys {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = append(appendString(dst, key.String()), ':')
			var err error
			dst, err = appendValue(dst, v.MapIndex(key), depth+1)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, '}'), nil
	}
	return nil, fmt.Errorf("jsstr.Marshal: unsupported type %s", v.Type())
}

func appendStruct(dst []byte, v reflect.Value, depth int) ([]byte, error) {
	type field struct {
		name  string
		value reflect.Value
	}
	fields := make([]field, 0, v.NumField())
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if !f.IsExported() || f.Tag.Get("json") == "-" {
			continue
		}
		value := v.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" {
			name = f.Name
		}
		if opts != "" && omitField(value, opts) {
			continue
		}
		fields = append(fields, field{name, value})
	}
	// JS enumerates array-index keys first, then other strings in insertion order.
	slices.SortStableFunc(fields, func(a, b field) int {
		return compareIndices(a.name, b.name)
	})
	dst = append(dst, '{')
	for i, f := range fields {
		if i != 0 {
			dst = append(dst, ',')
		}
		dst = append(appendString(dst, f.name), ':')
		var err error
		dst, err = appendValue(dst, f.value, depth+1)
		if err != nil {
			return nil, err
		}
	}
	return append(dst, '}'), nil
}

func appendObject(dst []byte, o Object, depth int) ([]byte, error) {
	if o == nil {
		return append(dst, "{}"...), nil
	}
	members := slices.Clone(o)
	slices.SortStableFunc(members, func(a, b Member) int { return compareIndices(a.Key, b.Key) })
	dst = append(dst, '{')
	for i, m := range members {
		if i != 0 {
			dst = append(dst, ',')
		}
		dst = append(appendString(dst, m.Key), ':')
		var err error
		dst, err = appendValue(dst, reflect.ValueOf(m.Value), depth+1)
		if err != nil {
			return nil, err
		}
	}
	return append(dst, '}'), nil
}

func omitField(v reflect.Value, opts string) bool {
	for o := range strings.SplitSeq(opts, ",") {
		if o == "omitempty" && isEmpty(v) || o == "omitzero" && v.IsZero() {
			return true
		}
	}
	return false
}

func isEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Struct:
		return false
	default:
		return v.IsZero()
	}
}

func compareKeys(a, b string) int {
	if c := compareIndices(a, b); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func compareIndices(a, b string) int {
	index := func(s string) (uint64, bool) {
		if len(s) > 1 && s[0] == '0' {
			return 0, false
		}
		n, err := strconv.ParseUint(s, 10, 32)
		return n, err == nil && n < 1<<32-1
	}
	i, aIndex := index(a)
	j, bIndex := index(b)
	switch {
	case aIndex && (!bIndex || i < j):
		return -1
	case bIndex && (!aIndex || i > j):
		return 1
	default:
		return 0
	}
}

func appendString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	for len(s) > 0 {
		r, n := decodePoint(s)
		s = s[n:]
		switch r {
		case '"', '\\':
			dst = append(dst, '\\', byte(r))
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if r < 0x20 || (r >= 0xd800 && r <= 0xdfff) {
				dst = append(dst, '\\', 'u', hex[r>>12], hex[r>>8&15], hex[r>>4&15], hex[r&15])
			} else {
				dst = utf8.AppendRune(dst, r)
			}
		}
	}
	return append(dst, '"')
}
