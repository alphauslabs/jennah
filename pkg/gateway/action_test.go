package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

func TestCanonicalArgumentsEqual(t *testing.T) {
	for name, pair := range map[string][2]string{
		"key order and whitespace": {`{"a":1,"b":[true,null]}`, "{ \"b\" : [ true,\n null ] , \"a\" : 1 }"},
		"nested key order":         {`{"x":{"a":1,"b":2}}`, `{"x":{"b":2,"a":1}}`},
		"string escapes":           {`{"a":"é/\n<"}`, `{"\u0061":"\u00E9\/\u000a\u003c"}`},
		"surrogate pair":           {`{"a":"😀"}`, `{"a":"\ud83d\uDE00"}`},
		"integer as decimal":       {`{"a":1}`, `{"a":1.0}`},
		"integer with exponent":    {`{"a":100}`, `{"a":1e2}`},
		"exponent spellings":       {`{"a":1.5E+3}`, `{"a":1500}`},
		"small decimal":            {`{"a":0.001}`, `{"a":1e-3}`},
		"negative zero":            {`{"a":0}`, `{"a":-0.0}`},
		"zero, huge exponent":      {`{"a":0}`, `{"a":0e99999999999999999999}`},
		"large but exact":          {`{"a":9007199254740992}`, `{"a":9007199254740992.0}`},
	} {
		a, errA := canonicalArguments([]byte(pair[0]))
		b, errB := canonicalArguments([]byte(pair[1]))
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			t.Errorf("%s: %s (%v) and %s (%v) differ", name, a, errA, b, errB)
		}
	}
}

func TestCanonicalArgumentsDiffer(t *testing.T) {
	seen := map[string]string{}
	for _, raw := range []string{
		`{}`, `{"a":42}`, `{"a":"42"}`, `{"a":-42}`, `{"a":420}`, `{"a":4.2}`, `{"a":42.5}`, `{"A":42}`, `{"a":"4 2"}`,
		`{"a":null}`, `{"a":""}`, `{"a":false}`, `{"a":0}`, `{"a":[]}`, `{"a":{}}`, `{"a":[1,2]}`, `{"a":[2,1]}`, `{"a":[12]}`,
		`{"a":[[1],2]}`, `{"a":"\\u0034"}`, `{"a":"4"}`, `{"a":"\ufffd"}`, `{"a":1,"b":2}`, `{"a":"1,\"b\":2"}`,
	} {
		c, err := canonicalArguments([]byte(raw))
		if err != nil {
			t.Errorf("%s: %v", raw, err)
		}
		if other, dup := seen[string(c)]; dup {
			t.Errorf("%s and %s have the same form %s", raw, other, c)
		}
		seen[string(c)] = raw
	}
}

func TestCanonicalArgumentsRefused(t *testing.T) {
	nested := func(levels int) string {
		return strings.Repeat(`{"a":`, levels) + "1" + strings.Repeat("}", levels)
	}
	for name, raw := range map[string]string{
		"null":                     `null`,
		"array":                    `[1]`,
		"string":                   `"x"`,
		"repeated key":             `{"a":1,"a":1}`,
		"repeated nested key":      `{"refund":{"amount":42,"amount":42000}}`,
		"repeated key in an array": `{"a":[{"b":1,"b":2}]}`,
		"repeated key, escaped":    `{"a":1,"\u0061":2}`,
		"invalid UTF-8":            "{\"a\":\"\xff\"}",
		"invalid UTF-8 in a key":   "{\"\xff\":1}",
		"lone high surrogate":      `{"a":"\ud83d"}`,
		"lone low surrogate":       `{"a":"\ude00"}`,
		"two high surrogates":      `{"a":"\ud83d\ud83d"}`,
		"surrogate then text":      `{"a":"\ud83dxxxxxx"}`,
		"surrogate in a key":       `{"\ud83d":1}`,
		"integer over 2^53":        `{"a":9007199254740993}`,
		"too many decimals":        `{"a":0.12345678901234567890}`,
		"too large":                `{"a":1e400}`,
		"huge exponent":            `{"a":1e1000000000}`,
		"exponent beyond int":      `{"a":1e99999999999999999999}`,
		"too small":                `{"a":1e-400}`,
		"tiny, exponent past int":  `{"a":1e-99999999999999999999}`,
		"over 64 levels":           nested(65),
		"over 64 KiB":              `{"a":"` + strings.Repeat("x", 64<<10) + `"}`,
		"truncated":                `{"a":1`,
		"trailing content":         `{"a":1} {}`,
	} {
		c, err := canonicalArguments([]byte(raw))
		var unbindable unbindableError
		if !errors.As(err, &unbindable) {
			t.Errorf("%s: canonical %.60s, err %v, want a refusal", name, c, err)
		}
	}
	if _, err := canonicalArguments([]byte(nested(64))); err != nil {
		t.Errorf("64 levels: %v", err)
	}
	if _, err := canonicalArguments([]byte(`{"a":"` + strings.Repeat("x", 64<<10-8) + `"}`)); err != nil {
		t.Errorf("64 KiB: %v", err)
	}
	// An escaped backslash before a u is not a Unicode escape.
	if _, err := canonicalArguments([]byte(`{"a":"\\ud83d"}`)); err != nil {
		t.Errorf("escaped backslash: %v", err)
	}
}

func TestNewActionTool(t *testing.T) {
	for raw, want := range map[string]bool{
		`"refund:create"`: true, `" refund"`: true, `"払い戻し"`: true,
		`"` + strings.Repeat("é", 128) + `"`: true, `"` + strings.Repeat("é", 129) + `"`: false,
		``: false, `""`: false, `7`: false, `"a\nb"`: false, `"a\u0000"`: false, `"a\u202eb"`: false, `"\ud83d"`: false, "\"\xff\"": false,
	} {
		a, err := newAction("h", "/mcp", json.RawMessage(raw), nil)
		if (err == nil) != want {
			t.Errorf("tool %.40q: err = %v, want accepted %v", raw, err, want)
		}
		if err == nil && string(a.canonical) != "{}" {
			t.Errorf("absent arguments read as %s", a.canonical)
		}
	}
}

func TestActionDigest(t *testing.T) {
	type input struct {
		host, path, tool, arguments, policy, kind, caller string
		terms                                             gatewaystore.ApprovalTerms
	}
	base := input{"mcp.acme.example", "/mcp", "refund:create", `{"amount":42}`, "refunds", "key", "k-1",
		gatewaystore.ApprovalTerms{Approvers: []string{"dana@acme.example", "lee@acme.example"}, Quorum: approvals.QuorumAnyOne, TTL: time.Hour}}
	digest := func(in input) string {
		t.Helper()
		tool, _ := json.Marshal(in.tool)
		a, err := newAction(in.host, in.path, tool, json.RawMessage(in.arguments))
		if err != nil {
			t.Fatal(err)
		}
		return a.digest(in.policy, in.terms, in.kind, in.caller)
	}
	want := digest(base)
	if len(want) != 64 {
		t.Fatalf("digest is %d characters, want 64", len(want))
	}

	same := base
	same.arguments = `{ "amount": 4.2e1 }`
	same.terms.Approvers = []string{"lee@acme.example", "dana@acme.example"}
	if digest(same) != want {
		t.Error("an equal call has another digest")
	}
	if same.terms.Approvers[0] != "lee@acme.example" {
		t.Error("digest reordered the policy's approvers")
	}

	seen := map[string]string{want: "base"}
	for name, edit := range map[string]func(*input){
		"host":      func(in *input) { in.host = "other.example" },
		"path":      func(in *input) { in.path = "/mcp/production" },
		"tool":      func(in *input) { in.tool = " refund:create" },
		"arguments": func(in *input) { in.arguments = `{"amount":43}` },
		"policy":    func(in *input) { in.policy = "refunds-2" },
		"kind":      func(in *input) { in.kind = "user" },
		"caller":    func(in *input) { in.caller = "k-2" },
		"approver":  func(in *input) { in.terms.Approvers = []string{"dana@acme.example", "max@acme.example"} },
		"fewer":     func(in *input) { in.terms.Approvers = []string{"dana@acme.example"} },
		"quorum":    func(in *input) { in.terms.Quorum = approvals.QuorumAll },
		"lifetime":  func(in *input) { in.terms.TTL = 2 * time.Hour },
		"boundary":  func(in *input) { in.host, in.path = "mcp.acme.example/", "mcp" },
	} {
		in := base
		edit(&in)
		d := digest(in)
		if other, dup := seen[d]; dup {
			t.Errorf("%s has the digest of %s", name, other)
		}
		seen[d] = name
	}
}

// FuzzCanonicalArguments checks that the canonical form is stable, and that it
// holds the same value as the input.
func FuzzCanonicalArguments(f *testing.F) {
	for _, seed := range []string{`{"a":1.50,"b":[{"c":"\u00e9"}]}`, `{"a":-0.0,"b":1e2}`, `{"a":"\ud83d\ude00"}`, `{"a":{"a":{}}}`, `{"a":1e-320}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		once, err := canonicalArguments(raw)
		if err != nil {
			return
		}
		twice, err := canonicalArguments(once)
		if len(once) <= maxActionArgumentBytes && (err != nil || !bytes.Equal(once, twice)) {
			t.Fatalf("%q became %s and then %s (%v)", raw, once, twice, err)
		}
		var want, got any
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatalf("accepted %q: %v", raw, err)
		}
		if err := json.Unmarshal(once, &got); err != nil {
			t.Fatalf("canonical form of %q is not JSON: %s", raw, once)
		}
		if w, g := strings.ReplaceAll(fmt.Sprint(want), "-0", "0"), strings.ReplaceAll(fmt.Sprint(got), "-0", "0"); w != g {
			t.Fatalf("%q became %s", raw, once)
		}
	})
}
