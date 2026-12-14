package services

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// add-commit-preconditions §7 — THE CURSOR RIDER (D7).
//
// A continuation token is base64(json({"k":[...]})). Decoded with a plain
// json.Unmarshal into []any, every number in a key comes back float64 regardless
// of the column's declared type. GoogleSQL coerces for the row-value comparison,
// so an ordinary walk resumes correctly — but float64 cannot represent every
// int64, so a key above 2^53 resumes at a NEIGHBOURING value and silently skips
// or repeats rows at the tail of an enumeration.
//
// Nothing in the response distinguishes a walk that resumed correctly from one
// that resumed one row off, which is why it survived unnoticed. The fix decodes
// the key against the table's DECLARED primary-key types.
//
// This rides with add-commit-preconditions and is independent of it: no proto
// field, no RowOp, no transaction closure.

// bigKeyTable is keyed by an INT64 large enough that float64 cannot hold it.
func bigKeyTable() *dsstore.Table {
	return &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "events",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"event_id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "event_id", Type: dsstore.TypeInt64},
			{Name: "note", Type: dsstore.TypeString, Nullable: true},
		},
	}
}

// §7.1 is asserted in dataquery_test.go: TestEncodeCursorPreservesCompositeKeyOrder
// used to accept float64 OR int64 on purpose, with an inline note explaining why it
// was left loose. It now requires int64, and the note is gone.

// §7.3 — THE LOSSY CASE, CLOSED. A key above 2^53 round-trips EXACTLY.
//
// float64 has 53 bits of mantissa, so 2^53+1 is not representable: it rounds to
// 2^53. A walk resuming from the rounded value re-serves the row it just served,
// forever or until the rounding lands past a row that is then skipped. Neither is
// visible in the response.
func TestDecodeCursorPreservesLargeInt64Keys(t *testing.T) {
	const big = int64(1)<<53 + 1 // the smallest int64 a float64 cannot represent
	if float64(big) == float64(big-1) != true {
		t.Fatalf("the fixture is not actually lossy in float64; pick a larger key")
	}
	row := map[string]dsstore.ColumnValue{dsstore.KeysetColumn(0): intVal(big)}
	tok, err := encodeCursor(row, rootOrdering(t, bigKeyTable()))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	key, err := decodeCursor(tok, rootOrdering(t, bigKeyTable()))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, ok := key[0].(int64)
	if !ok {
		t.Fatalf("key value is %#v (%T), want int64", key[0], key[0])
	}
	if got != big {
		t.Fatalf("key round-tripped as %d, want %d — the walk would resume at a neighbouring key and skip or repeat rows", got, big)
	}
	// The largest int64 there is, for the same reason.
	row = map[string]dsstore.ColumnValue{dsstore.KeysetColumn(0): intVal(1<<63 - 1)}
	tok, _ = encodeCursor(row, rootOrdering(t, bigKeyTable()))
	key, err = decodeCursor(tok, rootOrdering(t, bigKeyTable()))
	if err != nil {
		t.Fatalf("decode max int64: %v", err)
	}
	if key[0] != int64(1<<63-1) {
		t.Fatalf("max int64 round-tripped as %v, want %d", key[0], int64(1<<63-1))
	}
}

// §7.4 — THE TOKEN FORMAT DID NOT CHANGE. A token minted before this change still
// decodes, because decodeCursor's refusal is deliberately indistinguishable from a
// corrupt token: a caller mid-walk would get `invalid page_token` with no way to
// know why, and an in-flight walk would break on deploy.
//
// The literal below is base64(json) built by hand rather than by encodeCursor, so
// it is the OLD wire bytes and not a re-derivation of whatever the code now emits.
func TestDecodeCursorAcceptsPreChangeTokens(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"k": []any{"o7", 3}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	legacy := base64.RawURLEncoding.EncodeToString(raw)

	key, err := decodeCursor(legacy, rootOrdering(t, lineItemsTable()))
	if err != nil {
		t.Fatalf("a token minted before this change no longer decodes: %v", err)
	}
	if len(key) != 2 || key[0] != "o7" {
		t.Fatalf("legacy token decoded to %v, want [o7 3]", key)
	}
	if key[1] != int64(3) {
		t.Fatalf("legacy token's INT64 key decoded as %#v, want int64(3)", key[1])
	}
	// A token the current code mints keeps the same envelope, field, and base64
	// alphabet, and ADDS the shape binding as its own field beside "k"
	// (fix-keyset-order-agreement D5), which is what keeps it readable by the build
	// before: see TestRollbackDecoderResumesARootKeyToken.
	row := map[string]dsstore.ColumnValue{dsstore.KeysetColumn(0): strVal("o7"), dsstore.KeysetColumn(1): intVal(3)}
	minted, err := encodeCursor(row, rootOrdering(t, lineItemsTable()))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	b, err := base64.RawURLEncoding.DecodeString(minted)
	if err != nil {
		t.Fatalf("minted token is not raw-URL base64: %v", err)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatalf("minted token is not a JSON object: %v", err)
	}
	if string(env["k"]) != `["o7",3]` {
		t.Errorf(`minted "k" = %s, want ["o7",3] exactly as the legacy form carries it`, env["k"])
	}
	if _, ok := env["f"]; !ok || len(env) != 2 {
		t.Errorf("minted token fields = %v, want exactly k and f", keysOfRaw(env))
	}
}

func keysOfRaw(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// §7.6 — THE STRING-KEY PATH IS UNTOUCHED. Every existing fixture, smoke table,
// and documentation example uses one, so this is where a regression would actually
// be felt — the INT64 defect is latent, and this is not.
func TestDecodeCursorLeavesStringKeysAlone(t *testing.T) {
	for _, s := range []string{"o7", "", "with spaces", "unicode: é☃", `quote"and\backslash`, "9007199254740993"} {
		row := map[string]dsstore.ColumnValue{dsstore.KeysetColumn(0): strVal(s)}
		tok, err := encodeCursor(row, rootOrdering(t, ordersTable()))
		if err != nil {
			t.Fatalf("mint %q: %v", s, err)
		}
		key, err := decodeCursor(tok, rootOrdering(t, ordersTable()))
		if err != nil {
			t.Fatalf("decode %q: %v", s, err)
		}
		got, ok := key[0].(string)
		if !ok {
			t.Fatalf("key %q decoded as %#v (%T), want a string", s, key[0], key[0])
		}
		// A numeric-looking STRING key must stay a string: typed from the catalog,
		// not guessed from the JSON.
		if got != s {
			t.Fatalf("key round-tripped as %q, want %q", got, s)
		}
	}
}

// A malformed or mismatched token is refused rather than partially applied. A
// cursor whose arity disagrees with the primary key cannot be typed at all, and
// silently restarting the walk would present a partial enumeration as a complete
// one.
func TestDecodeCursorRefusesUnusableTokens(t *testing.T) {
	mint := func(v any) string {
		raw, _ := json.Marshal(map[string]any{"k": v})
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"not base64", "!!!not-base64!!!"},
		{"not json", base64.RawURLEncoding.EncodeToString([]byte("{{{"))},
		{"no key", mint([]any{})},
		{"too few values for a composite key", mint([]any{"o7"})},
		{"too many values", mint([]any{"o7", 3, "extra"})},
		{"a string where the column is INT64", mint([]any{"o7", "three"})},
		{"a fractional value for an INT64 column", mint([]any{"o7", 3.5})},
		{"a value past int64 range", mint([]any{"o7", json.RawMessage("99999999999999999999")})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if key, err := decodeCursor(tc.tok, rootOrdering(t, lineItemsTable())); err == nil {
				t.Fatalf("an unusable token decoded to %v; it must be refused so the caller is not silently restarted", key)
			}
		})
	}
}

// Every declared primary-key type that can mint a token round-trips as the Go
// value the compiler binds, so the conversion is not INT64-only special-casing.
func TestDecodeCursorRoundTripsEveryKeyType(t *testing.T) {
	when := time.Date(2026, 8, 5, 12, 30, 45, 123456000, time.UTC)
	tbl := &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "mixed",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"s", "i", "f", "b", "ts"},
		Columns: []dsstore.ColumnDecl{
			{Name: "s", Type: dsstore.TypeString},
			{Name: "i", Type: dsstore.TypeInt64},
			{Name: "f", Type: dsstore.TypeFloat64},
			{Name: "b", Type: dsstore.TypeBool},
			{Name: "ts", Type: dsstore.TypeTimestamp},
		},
	}
	row := map[string]dsstore.ColumnValue{
		dsstore.KeysetColumn(0): strVal("k"),
		dsstore.KeysetColumn(1): intVal(1<<53 + 7),
		dsstore.KeysetColumn(2): floatVal(2.5),
		dsstore.KeysetColumn(3): boolVal(true),
		dsstore.KeysetColumn(4): tsVal(when),
	}
	tok, err := encodeCursor(row, rootOrdering(t, tbl))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	key, err := decodeCursor(tok, rootOrdering(t, tbl))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if key[0] != "k" {
		t.Errorf("STRING key = %#v", key[0])
	}
	if key[1] != int64(1<<53+7) {
		t.Errorf("INT64 key = %#v, want %d", key[1], int64(1<<53+7))
	}
	if key[2] != 2.5 {
		t.Errorf("FLOAT64 key = %#v, want 2.5", key[2])
	}
	if key[3] != true {
		t.Errorf("BOOL key = %#v, want true", key[3])
	}
	got, ok := key[4].(time.Time)
	if !ok {
		t.Fatalf("TIMESTAMP key = %#v (%T), want a time.Time", key[4], key[4])
	}
	if !got.Equal(when) {
		t.Errorf("TIMESTAMP key = %v, want %v", got, when)
	}
}

func floatVal(f float64) dsstore.ColumnValue {
	return dsstore.ColumnValue{Type: dsstore.TypeFloat64, Float64: f}
}

func boolVal(b bool) dsstore.ColumnValue {
	return dsstore.ColumnValue{Type: dsstore.TypeBool, Bool: b}
}

func tsVal(v time.Time) dsstore.ColumnValue {
	return dsstore.ColumnValue{Type: dsstore.TypeTimestamp, Timestamp: v}
}
