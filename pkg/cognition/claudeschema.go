package cognition

import (
	"encoding/json"
	"fmt"
	"sort"
)

// claudeSchema translates a formation response schema into the form Claude's
// structured output accepts, a subset of JSON Schema 2020-12. It serves both ways
// the platform reaches Claude, Bedrock's Converse and the Claude API's Messages,
// which share the model family and its constrained decoding.
//
// It does two things to every object, and the second is the load-bearing one:
//
//  1. It sets `additionalProperties: false`, which both APIs require on every object.
//  2. It marks EVERY property `required`, whatever the source schema says.
//
// THE SECOND IS NOT A TIDINESS RULE. Measured on Sonnet 5.5 through Converse
// (measurement-bedrock.md), a schema that leaves properties optional breaks the
// model's constrained decoding: it cannot end a string, and a formation ran to its
// 64,000-token bound in 7 minutes with no usable JSON, while others ended in word
// salad or whitespace padding. With every property required, 21 runs at every
// effort level showed none of it. The Claude API behaves the same
// (measurement-anthropic.md): with properties left optional, a session of 16
// colleagues came back as 1 fact or ran to its bound, and with every property
// required, 19 runs were complete.
//
// Requiring everything costs nothing downstream, because the formation parser
// already reads what the model is then forced to write: empty `attributes`,
// `preserves_structure: false`, empty `source_turns` (dropped by
// verifySourceTurns), and class index 0, which is the rendered "none of these
// apply" option. So a field the Gemini schema leaves optional means the same thing
// on Claude when the model fills it with its empty value.
//
// It REFUSES a keyword it does not know rather than passing it through. A schema
// edit that adds one (a numeric bound, a format) has to be checked against what
// Claude accepts, and an error in TestClaudeSchemaTranslatesEveryFormationSchema
// is where that check is forced, rather than a formation failing on a customer's
// model.
func claudeSchema(raw json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("cognition: formation schema is not JSON: %w", err)
	}
	if err := closeSchema(v, "$"); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("cognition: marshal translated schema: %w", err)
	}
	return string(b), nil
}

// schemaKeywords are the keywords the formation schemas use, all of which Claude
// accepts as they are.
var schemaKeywords = map[string]bool{
	"type": true, "properties": true, "items": true, "required": true, "enum": true, "description": true,
}

func closeSchema(v any, path string) error {
	node, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("cognition: schema node at %s is not an object", path)
	}
	for k := range node {
		if !schemaKeywords[k] {
			return fmt.Errorf("cognition: schema keyword %q at %s is not translated for Claude", k, path)
		}
	}
	if items, ok := node["items"]; ok {
		if err := closeSchema(items, path+"[]"); err != nil {
			return err
		}
	}
	if node["type"] != "object" {
		return nil
	}
	props, _ := node["properties"].(map[string]any)
	required := make([]string, 0, len(props))
	for name, p := range props {
		if err := closeSchema(p, path+"."+name); err != nil {
			return err
		}
		required = append(required, name)
	}
	// Sorted, so one schema always translates to the same bytes: Claude caches a
	// compiled schema by its content, and a map-ordered list would miss that cache.
	sort.Strings(required)
	node["required"] = required
	node["additionalProperties"] = false
	return nil
}
