// Package golden loads the parity goldens written by parity/gen.ts and compares
// Go results with them. It is imported only by tests.
//
// A result is compared as the bytes jsstr.Marshal produces against the bytes
// JSON.stringify produced upstream. Strings (including escaped lone
// surrogates), keys, punctuation and order must match exactly; numbers may
// differ by a relative 1e-12, because Math.exp and Math.log may round
// differently from Go's math package in the last place.
package golden

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/asheswook/topictree/internal/jsstr"
)

// Tolerance is the relative difference allowed between two numbers.
const Tolerance = 1e-12

// Load decodes testdata/name into v, failing the test if it cannot.
func Load(t testing.TB, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read golden (run `bun parity/gen.ts`): %v", err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
}

// Check reports a test error when got, encoded by jsstr.Marshal, differs from
// the upstream JSON want.
func Check(t testing.TB, what string, got any, want json.RawMessage) {
	t.Helper()
	b, err := jsstr.Marshal(got)
	if err != nil {
		t.Fatalf("%s: marshal result: %v", what, err)
	}
	if diff := Diff(b, want); diff != "" {
		t.Errorf("%s mismatch:\n%s", what, diff)
	}
}

// Diff compares two JSON documents token by token and returns "" when they
// match, otherwise a description of the first difference and a structural diff.
func Diff(got, want []byte) string {
	var g, w bytes.Buffer
	if err := json.Compact(&g, got); err != nil {
		return fmt.Sprintf("got is not JSON: %v\n%s", err, got)
	}
	if err := json.Compact(&w, want); err != nil {
		return fmt.Sprintf("want is not JSON: %v\n%s", err, want)
	}
	gt, wt := tokens(g.Bytes()), tokens(w.Bytes())
	for i := range max(len(gt), len(wt)) {
		if i < len(gt) && i < len(wt) && sameToken(gt[i], wt[i]) {
			continue
		}
		return fmt.Sprintf("first difference at token %d: got %s, want %s\n%s", i, at(gt, i), at(wt, i), structural(g.Bytes(), w.Bytes()))
	}
	return ""
}

func at(ts []string, i int) string {
	if i >= len(ts) {
		return "<end>"
	}
	return ts[i]
}

func structural(got, want []byte) string {
	var g, w any
	_ = json.Unmarshal(got, &g)  // Both were validated by json.Compact.
	_ = json.Unmarshal(want, &w) // Lone surrogates decode as U+FFFD here; the token check above is exact.
	return cmp.Diff(w, g, cmpopts.EquateApprox(Tolerance, 0))
}

// tokens splits compact JSON into strings (raw, with escapes), numbers and
// single punctuation or literal tokens.
func tokens(b []byte) []string {
	var out []string
	for i := 0; i < len(b); {
		start := i
		switch c := b[i]; {
		case c == '"':
			for i++; b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}
			i++
		case c == '-' || '0' <= c && c <= '9':
			for i < len(b) && bytes.IndexByte([]byte("+-.0123456789eE"), b[i]) >= 0 {
				i++
			}
		case 'a' <= c && c <= 'z':
			for i < len(b) && 'a' <= b[i] && b[i] <= 'z' {
				i++
			}
		default:
			i++
		}
		out = append(out, string(b[start:i]))
	}
	return out
}

func sameToken(a, b string) bool {
	if a == b {
		return true
	}
	x, err1 := strconv.ParseFloat(a, 64)
	y, err2 := strconv.ParseFloat(b, 64)
	if err1 != nil || err2 != nil || a[0] == '"' || b[0] == '"' {
		return false
	}
	return math.Abs(x-y) <= Tolerance*max(math.Abs(x), math.Abs(y))
}
