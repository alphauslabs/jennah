package dsstore

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// spannerJSON rewrites the number tokens of a JSON document that Spanner's JSON
// type would refuse, and returns every other byte unchanged.
//
// Spanner accepts a JSON number only when its text names the same decimal value
// as Spanner's own rendering of the parsed double. That rendering is Grisu2,
// which is round-trip exact but, for roughly one double in several hundred, not
// the shortest form: 7.68499314 renders as 7.6849931399999996. A caller that
// encodes the double correctly (Go, JavaScript, and Python all emit the shortest
// form) is then refused with "cannot round-trip through string representation",
// and because the refusal is deterministic, a retrying caller never gets through.
//
// A token is rewritten to the Grisu2 form only when it is the double's shortest
// form or its 17-significant-digit form, the two renderings correct encoders
// produce. Any other text is left alone, so a number that genuinely loses
// precision as a double (more digits than a double holds, or an integer past
// the uint64 range) is still refused, exactly as Spanner intends. Integers
// within int64 or uint64 are never touched, nor is zero. A document that is not
// valid JSON passes through unchanged and Spanner reports it.
func spannerJSON(raw string) string {
	var out *strings.Builder
	last := 0 // raw[last:i] is not yet copied to out
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			switch c {
			case '\\':
				i++ // the escaped byte never ends the string
			case '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			continue
		}
		if c != '-' && (c < '0' || c > '9') {
			continue
		}
		j := i + 1
		for j < len(raw) && isNumberByte(raw[j]) {
			j++
		}
		if repl, ok := spannerNumber(raw[i:j]); ok {
			if out == nil {
				out = &strings.Builder{}
				out.Grow(len(raw) + 16)
			}
			out.WriteString(raw[last:i])
			out.WriteString(repl)
			last = j
		}
		i = j - 1
	}
	// Checked only once a rewrite is due, so the common document is scanned once.
	if out == nil || !json.Valid([]byte(raw)) {
		return raw
	}
	out.WriteString(raw[last:])
	return out.String()
}

func isNumberByte(c byte) bool {
	return (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-'
}

// spannerNumber returns the replacement for one number token, and false when
// the token is to be left as it is.
func spannerNumber(tok string) (string, bool) {
	if !strings.ContainsAny(tok, ".eE") {
		if _, err := strconv.ParseInt(tok, 10, 64); err == nil {
			return "", false
		}
		if _, err := strconv.ParseUint(tok, 10, 64); err == nil {
			return "", false
		}
	}
	f, err := strconv.ParseFloat(tok, 64)
	if err != nil || f == 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return "", false
	}
	neg := f < 0
	f = math.Abs(f)
	digits, exp := grisu2(f)
	gd, ge := trimDecimal(string(digits), exp)
	td, te, ok := decimalOf(tok)
	if !ok || (td == gd && te == ge) {
		return "", false // already Spanner's form, or not a number this code understands
	}
	sd, se, _ := decimalOf(strconv.FormatFloat(f, 'e', -1, 64))
	ld, le, _ := decimalOf(strconv.FormatFloat(f, 'e', 16, 64))
	if (td != sd || te != se) && (td != ld || te != le) {
		return "", false // not a faithful rendering of the double; Spanner decides
	}
	s := formatDecimal(gd, ge)
	if neg {
		s = "-" + s
	}
	return s, true
}

// decimalOf parses the text of a JSON number into its significant digits and
// exponent, value = digits * 10^exp, with no leading or trailing zeros in
// digits. The sign is ignored.
func decimalOf(tok string) (string, int, bool) {
	tok = strings.TrimPrefix(tok, "-")
	mant, exp := tok, 0
	if k := strings.IndexAny(tok, "eE"); k >= 0 {
		e, err := strconv.Atoi(strings.TrimPrefix(tok[k+1:], "+"))
		if err != nil {
			return "", 0, false
		}
		mant, exp = tok[:k], e
	}
	intPart, frac := mant, ""
	if k := strings.IndexByte(mant, '.'); k >= 0 {
		intPart, frac = mant[:k], mant[k+1:]
	}
	if intPart == "" || strings.Trim(intPart+frac, "0123456789") != "" {
		return "", 0, false
	}
	d, e := trimDecimal(intPart+frac, exp-len(frac))
	return d, e, true
}

// trimDecimal strips leading and trailing zeros from digits, adjusting exp so
// the value digits * 10^exp is unchanged.
func trimDecimal(digits string, exp int) (string, int) {
	digits = strings.TrimLeft(digits, "0")
	n := len(digits)
	digits = strings.TrimRight(digits, "0")
	return digits, exp + n - len(digits)
}

// formatDecimal renders digits * 10^exp as a JSON number: positional notation
// for magnitudes from 1e-6 up to 1e21, as JavaScript does, and scientific
// notation outside that range.
func formatDecimal(digits string, exp int) string {
	point := len(digits) + exp // digits before the decimal point
	switch {
	case point > 21 || point < -5:
		s := digits[:1]
		if len(digits) > 1 {
			s += "." + digits[1:]
		}
		return s + "e" + strconv.Itoa(point-1)
	case exp >= 0:
		return digits + strings.Repeat("0", exp)
	case point > 0:
		return digits[:point] + "." + digits[point:]
	default:
		return "0." + strings.Repeat("0", -point) + digits
	}
}
