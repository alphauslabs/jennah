package cognition

import (
	"encoding/json"
	"strings"
	"testing"
)

// formationSchemas is every response schema a formation sends, by name.
func formationSchemas() map[string]json.RawMessage {
	vocab := Vocabulary{EntityClasses: []EntityClass{{Name: "Person"}, {Name: "Company"}}}
	return map[string]json.RawMessage{
		"extract":            extractSchema,
		"extract+vocabulary": extractSchemaFor(vocab),
		"reconcile":          reconcileSchema,
	}
}

// TestClaudeSchemaTranslatesEveryFormationSchema pins the rule claudeSchema
// exists for: no object reaches Claude with an optional property or without
// additionalProperties false. An optional property is what broke Claude's
// constrained decoding in the spike.
func TestClaudeSchemaTranslatesEveryFormationSchema(t *testing.T) {
	for name, raw := range formationSchemas() {
		out, err := claudeSchema(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var v any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%s: translated schema is not JSON: %v", name, err)
		}
		objects := 0
		walkSchema(v, func(node map[string]any) {
			if node["type"] != "object" {
				return
			}
			objects++
			if node["additionalProperties"] != false {
				t.Errorf("%s: object without additionalProperties false: %v", name, node)
			}
			props, _ := node["properties"].(map[string]any)
			req := map[string]bool{}
			for _, r := range node["required"].([]any) {
				req[r.(string)] = true
			}
			for p := range props {
				if !req[p] {
					t.Errorf("%s: property %q is optional", name, p)
				}
			}
		})
		if objects == 0 {
			t.Errorf("%s: no objects found; the walk is broken", name)
		}
	}
	// The vocabulary variant's selectors are required too, which is safe because
	// index 0 is the rendered "none of these apply" option.
	out, _ := claudeSchema(formationSchemas()["extract+vocabulary"])
	if !strings.Contains(out, `"source_class"`) || !strings.Contains(out, `"target_class"`) {
		t.Errorf("vocabulary selectors missing from %s", out)
	}
}

func walkSchema(v any, visit func(map[string]any)) {
	node, ok := v.(map[string]any)
	if !ok {
		return
	}
	visit(node)
	if items, ok := node["items"]; ok {
		walkSchema(items, visit)
	}
	if props, ok := node["properties"].(map[string]any); ok {
		for _, p := range props {
			walkSchema(p, visit)
		}
	}
}

func TestClaudeSchemaIsDeterministic(t *testing.T) {
	a, _ := claudeSchema(extractSchema)
	for i := 0; i < 20; i++ {
		if b, _ := claudeSchema(extractSchema); b != a {
			t.Fatalf("translation differs between calls:\n%s\n%s", a, b)
		}
	}
}

func TestClaudeSchemaRefusesAnUntranslatedKeyword(t *testing.T) {
	_, err := claudeSchema(json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer","minimum":0}}}`))
	if err == nil || !strings.Contains(err.Error(), `"minimum"`) {
		t.Fatalf("err = %v, want a refusal naming minimum", err)
	}
}

// TestClaudeGoldenOutputParses round-trips the shape a fully-required schema makes
// Claude write (captured from the spike: every optional field filled with its empty
// value) through the formation parser, and checks the empty values mean what an
// omitted field means on Gemini.
func TestClaudeGoldenOutputParses(t *testing.T) {
	const golden = `{"facts":[{"attributes":[],"preserves_structure":false,"source_turns":[],` +
		`"text":"The user is vegetarian."}],"relationships":[{"attributes":[],"source":"User",` +
		`"source_class":0,"target":"Kubota","target_class":0,"text":"The user works at Kubota.","type":"WORKS_AT"}]}`
	var res extractResult
	if err := json.Unmarshal([]byte(golden), &res); err != nil {
		t.Fatalf("golden extraction does not parse: %v", err)
	}
	if len(res.Facts) != 1 || len(res.Relationships) != 1 {
		t.Fatalf("parsed %+v", res)
	}
	f := res.Facts[0]
	if f.Preserves || verifySourceTurns(f.SourceTurns, 2) != nil || attrMap(f.Attributes) != nil {
		t.Errorf("empty fact fields did not read as absent: %+v", f)
	}
	vocab := Vocabulary{EntityClasses: []EntityClass{{Name: "Person"}}}
	if c := vocab.classAt(res.Relationships[0].SourceClass); c != "" {
		t.Errorf("class index 0 resolved to %q, want unclassified", c)
	}

	const goldenReconcile = `{"decisions":[{"candidate":"c0","decision":"new","matches":"","why":"Not held."}]}`
	var rr reconcileResult
	if err := json.Unmarshal([]byte(goldenReconcile), &rr); err != nil || len(rr.Decisions) != 1 {
		t.Fatalf("golden reconcile: %v %+v", err, rr)
	}
}
