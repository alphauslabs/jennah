package authstore

import (
	"strings"
	"testing"
)

// TestAnthropicFormationColumnsInDDL pins the columns the Claude API provider
// stores, after the tables they alter (Spanner applies the list in order), and
// that none of them is shaped to hold a key: the key lives in Secret Manager, and
// a column wide enough for one is a column someone will one day put one in.
func TestAnthropicFormationColumnsInDDL(t *testing.T) {
	for _, w := range []struct{ table, stmt string }{
		{"FormationModels", "ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS AnthropicSecretVersion STRING(512)"},
		{"FormationModels", "ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS AnthropicKeyHint STRING(8)"},
		{"FormationModels", "ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS InferenceGeo STRING(32)"},
		{"FormationModelChanges", "ALTER TABLE FormationModelChanges ADD COLUMN IF NOT EXISTS AnthropicKeyHint STRING(8)"},
		{"FormationModelChanges", "ALTER TABLE FormationModelChanges ADD COLUMN IF NOT EXISTS InferenceGeo STRING(32)"},
	} {
		idx := indexOfStmt(t, w.stmt)
		if idx < 0 {
			t.Errorf("DDL is missing: %s", w.stmt)
			continue
		}
		create := indexOfContains("CREATE TABLE IF NOT EXISTS " + w.table + " (")
		if create < 0 || idx < create {
			t.Errorf("%q at %d does not follow CREATE TABLE %s at %d", w.stmt, idx, w.table, create)
		}
	}
	for _, stmt := range DDL {
		if !strings.Contains(stmt, "FormationModel") {
			continue
		}
		for _, banned := range []string{"ApiKey ", "ApiKey,", "AnthropicKey ", "AnthropicKey,", "BYTES"} {
			if strings.Contains(stmt, banned) {
				t.Errorf("a formation-model statement has a column shaped to hold a key (%q): %s", banned, stmt)
			}
		}
		if strings.Contains(stmt, "FormationModelChanges") && strings.Contains(stmt, "SealedKey") {
			t.Errorf("FormationModelChanges must never store sealed keys: %s", stmt)
		}
	}
}
