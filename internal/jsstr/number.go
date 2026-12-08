package jsstr

import (
	"math"
	"math/big"
	"strconv"
	"strings"
)

// ToFixed follows Number.prototype.toFixed, with a precision from 0 to 100.
func ToFixed(x float64, digits int) string {
	if digits < 0 || digits > 100 {
		panic("jsstr.ToFixed: digits out of range")
	}
	switch {
	case math.IsNaN(x):
		return "NaN"
	case math.IsInf(x, 1):
		return "Infinity"
	case math.IsInf(x, -1):
		return "-Infinity"
	case math.Abs(x) >= 1e21:
		return string(appendNumber(nil, x))
	}
	negative := x < 0
	// Round the exact binary64 value after decimal scaling. Floating-point
	// multiplication could introduce a tie where the input is just below one.
	r := new(big.Rat).SetFloat64(math.Abs(x))
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil)
	num := new(big.Int).Mul(r.Num(), scale)
	q, rem := new(big.Int), new(big.Int)
	q.QuoRem(num, r.Denom(), rem)
	if rem.Lsh(rem, 1).Cmp(r.Denom()) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	s := q.String()
	if digits > 0 {
		if len(s) <= digits {
			s = strings.Repeat("0", digits+1-len(s)) + s
		}
		i := len(s) - digits
		s = s[:i] + "." + s[i:]
	}
	if negative {
		s = "-" + s
	}
	return s
}

func appendNumber(dst []byte, x float64) []byte {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return append(dst, "null"...)
	}
	if x == 0 {
		return append(dst, '0')
	}
	abs := math.Abs(x)
	if abs >= 1e-6 && abs < 1e21 {
		return strconv.AppendFloat(dst, x, 'f', -1, 64)
	}
	dst = strconv.AppendFloat(dst, x, 'e', -1, 64)
	n := len(dst)
	if dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
		dst[n-2] = dst[n-1]
		dst = dst[:n-1]
	}
	return dst
}

// FormatNumber is Number.prototype.toString for finite numbers.
func FormatNumber(x float64) string { return string(appendNumber(nil, x)) }
