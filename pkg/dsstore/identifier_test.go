package dsstore

import (
	"strings"
	"testing"
)

// The adversarial half of the identifier guarantee. The catalog's promise is that
// only platform-minted identifiers reach query text; these assert that a crafted
// logical name cannot get through validation, and that nothing survives minting
// which could escape an identifier position if it did.

func TestValidateLogicalNameRejectsInjection(t *testing.T) {
	for _, bad := range []string{
		// Statement-breaking and quoting characters — the whole point.
		"orders; DROP TABLE users",
		"orders`",
		`orders"`,
		"orders'",
		"orders--comment",
		"orders/*x*/",
		"orders)",
		"orders(",
		// Qualification, which would let a name reach outside its own object.
		"other.orders",
		"schema.orders",
		// Whitespace and control characters.
		"orders table",
		"orders\ttab",
		"orders\nnewline",
		"orders\x00nul",
		// Charset violations that keep matching cheap and unambiguous.
		"Orders",
		"ORDERS",
		"orders-with-dash",
		"órders",
		"1orders",
		"_orders",
		// Empty and over-long.
		"",
		strings.Repeat("a", MaxLogicalNameLen+1),
		// Reserved and managed namespaces.
		"select",
		"order",
		"table",
		"enterpriseid",
		"datasetid",
		managedColumnPrefix + "truncated",
	} {
		t.Run(strings.ReplaceAll(bad, "\x00", "NUL"), func(t *testing.T) {
			if err := ValidateLogicalName("table", bad); err == nil {
				t.Errorf("ValidateLogicalName accepted %q; it must be refused before anything is minted", bad)
			}
		})
	}
}

func TestValidateLogicalNameAcceptsOrdinaryNames(t *testing.T) {
	// The backend's reserved keywords are accepted on purpose: every column
	// identifier is quoted where it is written into a statement
	// (fix-reserved-column-names), so only the platform's own denylist is refused.
	for _, ok := range []string{"orders", "order_items", "u2", "a", "customer_id", strings.Repeat("a", MaxLogicalNameLen),
		"end", "at", "range", "by", "hash", "window"} {
		if err := ValidateLogicalName("table", ok); err != nil {
			t.Errorf("ValidateLogicalName(%q) = %v, want accepted", ok, err)
		}
	}
}

// A minted name must be deterministic, or an idempotent re-declaration would mint
// a second physical table instead of resolving to the existing one.
func TestMintIsDeterministic(t *testing.T) {
	a := MintTableName("e1", "acme.prod", "orders")
	b := MintTableName("e1", "acme.prod", "orders")
	if a != b {
		t.Fatalf("mint is not deterministic: %q vs %q; a re-declare would create a duplicate table", a, b)
	}
}

// Two datasets packed onto one shared database must not collide on a table name,
// since packing is the placement model.
func TestMintDiscriminatesDatasets(t *testing.T) {
	seen := map[string]string{}
	for _, tc := range []struct{ ent, ds string }{
		{"e1", "acme.prod"},
		{"e1", "acme.staging"},
		{"e2", "acme.prod"},
		{"e2", "acme.staging"},
		// A pair whose concatenation is identical to another's, to prove the
		// separator matters: "e1"+"aacme" vs "e1a"+"acme".
		{"e1", "aacme"},
		{"e1a", "acme"},
	} {
		got := MintTableName(tc.ent, tc.ds, "orders")
		if prev, dup := seen[got]; dup {
			t.Fatalf("collision: (%s,%s) and %s both mint %q", tc.ent, tc.ds, prev, got)
		}
		seen[got] = tc.ent + "/" + tc.ds
	}
}

// Whatever is minted must itself be a safe bare identifier: the compiler splices
// it into query text, so if a minted name could carry a metacharacter the
// validation above would be pointless.
func TestMintedNamesAreSafeIdentifiers(t *testing.T) {
	names := []string{
		MintTableName("e1", "acme.prod", "orders"),
		MintIndexName("e1", "acme.prod", "orders", "by_customer"),
		PhysicalColumnName("customer_id"),
		ManagedTruncatedColumn("embedding"),
		ManagedTokenCountColumn("embedding"),
	}
	for _, n := range names {
		if n == "" {
			t.Errorf("minted an empty identifier")
			continue
		}
		// Note the dataset id "acme.prod" contains a '.', and the minted name must
		// NOT: the discriminator is a hash, so the dot never survives into query
		// text. A qualified identifier would reach outside its own object.
		for i := 0; i < len(n); i++ {
			c := n[i]
			ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_'
			if !ok {
				t.Errorf("minted identifier %q contains %q at %d; only [a-z0-9_] is safe to splice", n, string(c), i)
				break
			}
		}
		if !strings.HasPrefix(n, physicalPrefix) && !strings.HasPrefix(n, managedColumnPrefix) && n != "customer_id" {
			t.Errorf("minted identifier %q carries no platform prefix", n)
		}
	}
}

// The managed namespace is closed to callers: a caller must not be able to
// declare a column that shadows one the platform maintains.
func TestManagedColumnsAreUnreachableByDeclaration(t *testing.T) {
	for _, mc := range []string{ManagedTruncatedColumn("embedding"), ManagedTokenCountColumn("embedding")} {
		if err := ValidateLogicalName("column", mc); err == nil {
			t.Errorf("a caller could declare the managed column %q", mc)
		}
	}
}
