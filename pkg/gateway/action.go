package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// Limits on a tool call that can be held for approval, because what is approved
// is stored and emailed.
const (
	maxActionArgumentBytes = 64 << 10
	maxActionArgumentDepth = 64
	maxActionToolLength    = 128
)

// unbindableError is why a held call cannot be put to an approver: it could be
// read in more than one way, or shown as something it is not. The text is sent to
// the agent, so it never quotes the call.
type unbindableError string

func (e unbindableError) Error() string { return string(e) }

// action is the exact tool call that an approval covers.
type action struct {
	host string
	path string // without the query string
	tool string
	// arguments is the JSON object as received, shown to the approvers.
	arguments json.RawMessage
	// canonical is the one form every encoding of the same arguments has.
	canonical []byte
}

// newAction reads the raw params.name and params.arguments of a tools/call.
// Absent arguments equal an empty object.
func newAction(host, path string, rawTool, rawArguments json.RawMessage) (action, error) {
	var tool string
	if checkUnicode(rawTool) != nil || json.Unmarshal(rawTool, &tool) != nil {
		return action{}, unbindableError("the tool name is not valid text")
	}
	if tool == "" || utf8.RuneCountInString(tool) > maxActionToolLength || strings.ContainsFunc(tool, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return action{}, unbindableError(fmt.Sprintf("the tool name must be 1 to %d printable characters", maxActionToolLength))
	}
	if len(rawArguments) == 0 {
		rawArguments = json.RawMessage("{}")
	}
	canonical, err := canonicalArguments(rawArguments)
	if err != nil {
		return action{}, err
	}
	return action{host: host, path: path, tool: tool, arguments: rawArguments, canonical: canonical}, nil
}

// digest identifies the action, who sends it, and the policy terms it is held
// under. Two calls share an approval only when their digests are equal.
func (a action) digest(policyID string, terms gatewaystore.ApprovalTerms, callerKind, callerID string) string {
	h := sha256.New()
	write := func(fields ...string) {
		for _, f := range fields {
			fmt.Fprintf(h, "%d:%s", len(f), f)
		}
	}
	approvers := slices.Sorted(slices.Values(terms.Approvers))
	write("v1", policyID, strconv.Itoa(len(approvers)))
	write(approvers...)
	write(terms.Quorum, strconv.FormatInt(int64(terms.TTL/time.Second), 10), callerKind, callerID,
		a.host, a.path, a.tool, string(a.canonical))
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalArguments returns the form that raw shares with every other encoding
// of the same JSON object: sorted keys, no whitespace, one spelling for each
// string and number.
func canonicalArguments(raw []byte) ([]byte, error) {
	if len(raw) > maxActionArgumentBytes {
		return nil, unbindableError(fmt.Sprintf("the arguments are over %d KiB", maxActionArgumentBytes>>10))
	}
	if err := checkUnicode(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, unbindableError("the arguments are not a JSON object")
	}
	var out bytes.Buffer
	if err := writeCanonical(&out, dec, tok, 1); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errNotJSON
	}
	return out.Bytes(), nil
}

const errNotJSON = unbindableError("the arguments are not valid JSON")

// writeCanonical writes the value that starts with tok.
func writeCanonical(out *bytes.Buffer, dec *json.Decoder, tok json.Token, depth int) error {
	if depth > maxActionArgumentDepth {
		return unbindableError(fmt.Sprintf("the arguments are nested more than %d levels deep", maxActionArgumentDepth))
	}
	switch v := tok.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case string:
		return writeString(out, v)
	case json.Number:
		n, ok := canonicalNumber(v.String())
		if !ok {
			return unbindableError("the arguments contain a number that cannot be shown exactly; send it as a string")
		}
		out.WriteString(n)
	case json.Delim:
		if v == '[' {
			return writeArray(out, dec, depth)
		}
		return writeObject(out, dec, depth)
	default:
		return errNotJSON
	}
	return nil
}

func writeArray(out *bytes.Buffer, dec *json.Decoder, depth int) error {
	out.WriteByte('[')
	for first := true; dec.More(); first = false {
		if !first {
			out.WriteByte(',')
		}
		if err := writeNext(out, dec, depth); err != nil {
			return err
		}
	}
	return writeClose(out, dec, ']')
}

func writeObject(out *bytes.Buffer, dec *json.Decoder, depth int) error {
	members := map[string][]byte{}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return errNotJSON
		}
		// Parsers disagree on which of two values wins.
		if _, repeated := members[key]; repeated {
			return unbindableError("the arguments repeat a key in the same object")
		}
		var value bytes.Buffer
		if err := writeNext(&value, dec, depth); err != nil {
			return err
		}
		members[key] = value.Bytes()
	}
	keys := make([]string, 0, len(members))
	for key := range members {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		if err := writeString(out, key); err != nil {
			return err
		}
		out.WriteByte(':')
		out.Write(members[key])
	}
	return writeClose(out, dec, '}')
}

func writeNext(out *bytes.Buffer, dec *json.Decoder, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return errNotJSON
	}
	return writeCanonical(out, dec, tok, depthOf(tok, depth))
}

// depthOf counts only objects and arrays as levels.
func depthOf(tok json.Token, depth int) int {
	if _, nested := tok.(json.Delim); nested {
		return depth + 1
	}
	return depth
}

func writeClose(out *bytes.Buffer, dec *json.Decoder, want json.Delim) error {
	if tok, err := dec.Token(); err != nil || tok != want {
		return errNotJSON
	}
	out.WriteByte(byte(want))
	return nil
}

func writeString(out *bytes.Buffer, s string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return errNotJSON
	}
	out.Write(b)
	return nil
}

// canonicalNumber returns a JSON number as its sign, digits, and exponent. ok is
// false when approvers would be shown another value, because the email and the
// console hold numbers as float64.
func canonicalNumber(text string) (string, bool) {
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return "", false // out of range
	}
	mantissa, _, _ := strings.Cut(strings.ToLower(text), "e")
	if strings.Trim(mantissa, "-0.") == "" {
		return "0", true // whatever the exponent
	}
	if f == 0 {
		return "", false // too small
	}
	exact, shown := decimal(text), decimal(strconv.FormatFloat(f, 'e', -1, 64))
	return exact, exact == shown
}

// decimal reduces a nonzero number within float64 range, without expanding its
// exponent.
func decimal(text string) string {
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	mantissa, exponent, _ := strings.Cut(strings.ToLower(text), "e")
	exp, _ := strconv.Atoi(exponent) // in range, as the value and the mantissa's length are
	whole, fraction, _ := strings.Cut(mantissa, ".")
	exp -= len(fraction)
	digits := strings.TrimLeft(whole+fraction, "0")
	trimmed := strings.TrimRight(digits, "0")
	exp += len(digits) - len(trimmed)
	return sign + trimmed + "e" + strconv.Itoa(exp)
}

// checkUnicode refuses text that encoding/json would change: it decodes invalid
// UTF-8 and unpaired surrogate escapes to U+FFFD, so different strings would
// become equal.
func checkUnicode(raw []byte) error {
	const bad = unbindableError("the call contains invalid Unicode")
	if !utf8.Valid(raw) {
		return bad
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		unit, ok := escapedUnit(raw[i:])
		if !ok {
			i++ // a two-character escape
			continue
		}
		i += 5
		switch {
		case unit >= 0xDC00 && unit <= 0xDFFF:
			return bad
		case unit >= 0xD800 && unit <= 0xDBFF:
			low, ok := escapedUnit(raw[i+1:])
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return bad
			}
			i += 6
		}
	}
	return nil
}

// escapedUnit reads a leading \uXXXX.
func escapedUnit(b []byte) (uint64, bool) {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return 0, false
	}
	unit, err := strconv.ParseUint(string(b[2:6]), 16, 16)
	return unit, err == nil
}
