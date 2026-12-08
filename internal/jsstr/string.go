// Package jsstr implements the JavaScript string, number and JSON operations
// the port needs for byte-level parity with the TypeScript upstream.
//
// A JavaScript string is a sequence of UTF-16 code units and may contain lone
// surrogates. This package represents such strings as WTF-8: ordinary UTF-8,
// with each lone surrogate encoded as its own 3-byte sequence. Slice produces
// that form, and Marshal, Len, Points and Includes understand it. A surrogate
// pair is always stored as one 4-byte UTF-8 sequence; concatenating a high-half
// Slice with a low-half Slice is not canonical and must be avoided.
package jsstr

import (
	"bytes"
	"encoding/json"
	"iter"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Len is the length in UTF-16 code units, as in String.length.
func Len(s string) int {
	n := 0
	for len(s) > 0 {
		r, size := decodePoint(s)
		s = s[size:]
		n++
		if r > 0xffff {
			n++
		}
	}
	return n
}

// PointCount is the number of elements produced by the JavaScript string iterator.
func PointCount(s string) int {
	n := 0
	for len(s) > 0 {
		_, size := decodePoint(s)
		s = s[size:]
		n++
	}
	return n
}

// Points iterates over the substrings produced by the JavaScript string iterator.
func Points(s string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for rest := s; len(rest) > 0; {
			r, n := decodePoint(rest)
			p := rest[:n]
			if n == 6 {
				p = string(r)
			}
			if !yield(p) {
				return
			}
			rest = rest[n:]
		}
	}
}

// Slice follows String.prototype.slice, including negative indexes and an optional end.
// A surrogate cut in half is stored as WTF-8 so Marshal can emit the exact JS escape.
func Slice(s string, start int, end ...int) string {
	n := Len(s)
	bound := func(i int) int {
		if i < 0 {
			i += n
		}
		return min(max(i, 0), n)
	}
	start = bound(start)
	stop := n
	if len(end) > 0 {
		stop = bound(end[0])
	}
	if stop <= start {
		return ""
	}
	// Find byte offsets at each UTF-16 boundary. A boundary inside an astral
	// point contributes only its second (start) or first (end) surrogate.
	var first, last int
	var prefix, suffix string
	for pos, i := 0, 0; ; {
		if i == start {
			first = pos
		}
		if i == stop {
			last = pos
			break
		}
		r, size := decodePoint(s[pos:])
		if r > 0xffff {
			if i+1 == start {
				_, low := utf16.EncodeRune(r)
				first, prefix = pos+size, surrogateBytes(low)
			}
			if i+1 == stop {
				high, _ := utf16.EncodeRune(r)
				last, suffix = pos, surrogateBytes(high)
				break
			}
			i++
		}
		pos, i = pos+size, i+1
	}
	return prefix + s[first:last] + suffix
}

// IsSpace reports the ECMAScript set matched by \s (not Unicode White_Space).
func IsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00a0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return 0x2000 <= r && r <= 0x200a
}

// SplitSpace implements s.split(/\s+/u), retaining empty boundary elements.
func SplitSpace(s string) []string {
	out := []string{}
	start := 0
	inSpace := false
	for i, r := range s {
		if IsSpace(r) {
			if !inSpace {
				out = append(out, s[start:i])
			}
			inSpace = true
		} else if inSpace {
			start = i
			inSpace = false
		}
	}
	if inSpace {
		start = len(s)
	}
	return append(out, s[start:])
}

// Fields implements s.split(/\s+/u).filter(Boolean).
func Fields(s string) []string {
	return strings.FieldsFunc(s, IsSpace)
}

// TrimSpace follows String.prototype.trim.
func TrimSpace(s string) string {
	return strings.TrimFunc(s, IsSpace)
}

// Remove drops matching code points without converting lone surrogates to U+FFFD.
func Remove(s string, match func(rune) bool) string {
	var b strings.Builder
	for len(s) > 0 {
		r, n := decodePoint(s)
		if !match(r) {
			b.WriteString(s[:n])
		}
		s = s[n:]
	}
	return b.String()
}

// ToUTF8 applies TextEncoder's replacement of lone UTF-16 surrogates.
func ToUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for len(s) > 0 {
		r, n := decodePoint(s)
		b.WriteRune(r)
		s = s[n:]
	}
	return b.String()
}

// CompareUTF16 orders strings by UTF-16 code units, as Array.prototype.sort
// does without a comparator. It differs from strings.Compare only when one
// string has a code point at or above U+E000 where the other has one above
// U+FFFF.
func CompareUTF16(a, b string) int {
	if utf8.ValidString(a) && utf8.ValidString(b) && !hasSupplementary(a) && !hasSupplementary(b) {
		return strings.Compare(a, b)
	}
	x, y := codeUnits(a), codeUnits(b)
	for i := range min(len(x), len(y)) {
		if x[i] != y[i] {
			return sign(int(x[i]) - int(y[i]))
		}
	}
	return sign(len(x) - len(y))
}

func hasSupplementary(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0xf0 {
			return true
		}
	}
	return false
}

func codeUnits(s string) []uint16 {
	var out []uint16
	for len(s) > 0 {
		r, n := decodeUnit(s)
		s = s[n:]
		if r >= 0xd800 && r <= 0xdfff { // AppendRune would replace a lone surrogate.
			out = append(out, uint16(r))
			continue
		}
		out = utf16.AppendRune(out, r)
	}
	return out
}

// Includes searches UTF-16 code units, so a quote can match half a pair.
func Includes(s, sub string) bool {
	if utf8.ValidString(s) && utf8.ValidString(sub) {
		return strings.Contains(s, sub)
	}
	units := func(s string) string {
		var b strings.Builder
		for len(s) > 0 {
			r, n := decodeUnit(s)
			s = s[n:]
			if r > 0xffff {
				hi, lo := utf16.EncodeRune(r)
				b.WriteString(surrogateBytes(hi))
				b.WriteString(surrogateBytes(lo))
			} else if r >= 0xd800 && r <= 0xdfff {
				b.WriteString(surrogateBytes(r))
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	return strings.Contains(units(s), units(sub))
}

func surrogateBytes(r rune) string {
	return string([]byte{0xe0 | byte(r>>12), 0x80 | byte(r>>6)&0x3f, 0x80 | byte(r)&0x3f})
}

func decodeUnit(s string) (rune, int) {
	if len(s) >= 3 && s[0] == 0xed && s[1] >= 0xa0 && s[1] <= 0xbf && s[2]&0xc0 == 0x80 {
		return 0xd000 | rune(s[1]&0x3f)<<6 | rune(s[2]&0x3f), 3
	}
	return utf8.DecodeRuneInString(s)
}

func decodePoint(s string) (rune, int) {
	r, n := decodeUnit(s)
	if r >= 0xd800 && r <= 0xdbff {
		if low, m := decodeUnit(s[n:]); low >= 0xdc00 && low <= 0xdfff {
			return utf16.DecodeRune(r, low), n + m
		}
	}
	return r, n
}

// CompareIDs follows a.localeCompare(b) in Bun's root collation for printable
// ASCII strings, which covers UUIDs and other ids: strings compare first by
// primary weight (case-insensitive; punctuation and symbols before digits
// before letters, see asciiPrimary), then a shorter prefix sorts first, then
// lower case sorts before upper case at the first case difference. Strings
// with other characters fall back to code-unit order, which does not match
// localeCompare.
func CompareIDs(a, b string) int {
	if !printableASCII(a) || !printableASCII(b) {
		return CompareUTF16(a, b)
	}
	for i := range min(len(a), len(b)) {
		if d := primary(a[i]) - primary(b[i]); d != 0 {
			return sign(d)
		}
	}
	if len(a) != len(b) {
		return sign(len(a) - len(b))
	}
	for i := range len(a) {
		x, y := isUpper(a[i]), isUpper(b[i])
		if x != y {
			if x {
				return 1
			}
			return -1
		}
	}
	return 0
}

// asciiPrimary is printable ASCII in root-collation primary order (letters
// appear once, in lower case), as printed by sorting with localeCompare.
const asciiPrimary = " _-,;:!?.'\"()[]{}@*/\\&#%`^+<=>|~$0123456789abcdefghijklmnopqrstuvwxyz"

func printableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func isUpper(c byte) bool { return 'A' <= c && c <= 'Z' }

func primary(c byte) int {
	if isUpper(c) {
		c += 'a' - 'A'
	}
	return strings.IndexByte(asciiPrimary, c)
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// Unquote decodes a JSON string literal like JSON.parse, keeping escaped lone
// surrogates as WTF-8 (encoding/json replaces them with U+FFFD).
func Unquote(data []byte) (string, error) {
	var plain string
	if err := json.Unmarshal(data, &plain); err != nil {
		return "", err
	}
	if !bytes.Contains(data, []byte(`\u`)) {
		return plain, nil
	}
	data = bytes.TrimSpace(data)
	inner := data[1 : len(data)-1]
	var b strings.Builder
	for i := 0; i < len(inner); {
		c := inner[i]
		if c != '\\' {
			b.WriteByte(c)
			i++
			continue
		}
		if inner[i+1] != 'u' {
			// Two-character escape; decode it with encoding/json.
			var s string
			if err := json.Unmarshal([]byte{'"', '\\', inner[i+1], '"'}, &s); err != nil {
				return "", err
			}
			b.WriteString(s)
			i += 2
			continue
		}
		u := hexUnit(inner[i+2 : i+6])
		i += 6
		if u >= 0xd800 && u <= 0xdbff && i+6 <= len(inner) && inner[i] == '\\' && inner[i+1] == 'u' {
			if low := hexUnit(inner[i+2 : i+6]); low >= 0xdc00 && low <= 0xdfff {
				b.WriteRune(utf16.DecodeRune(u, low))
				i += 6
				continue
			}
		}
		if u >= 0xd800 && u <= 0xdfff {
			b.WriteString(surrogateBytes(u))
			continue
		}
		b.WriteRune(u)
	}
	return b.String(), nil
}

// hexUnit parses four hex digits already validated by json.Unmarshal.
func hexUnit(h []byte) rune {
	var r rune
	for _, c := range h {
		r <<= 4
		switch {
		case c <= '9':
			r |= rune(c - '0')
		case c <= 'F':
			r |= rune(c - 'A' + 10)
		default:
			r |= rune(c - 'a' + 10)
		}
	}
	return r
}
