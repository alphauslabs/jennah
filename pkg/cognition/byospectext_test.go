package cognition

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// fix-approvals-cognition-error-text: A FORMATION-MODEL REFUSAL NAMES THE REQUEST
// FIELD.
//
// BYOEndpoint validates the caller's formation model with the same validators the
// region config uses, which named the config keys. An API caller wrote
// thinking_level and max_output_tokens, so that is what its refusal must say; an
// operator reading a config error wrote the config keys, so that refusal keeps them.

func TestBYOSpecTextNamesRequestFields(t *testing.T) {
	base := BYOSpec{Provider: ProviderBedrock, AWSRegion: "us-east-1", Model: "anthropic.claude-test"}
	cases := []struct {
		name string
		spec func(BYOSpec) BYOSpec
		want string
	}{
		{"thinking level", func(s BYOSpec) BYOSpec { s.ThinkingLevel = "enormous"; return s }, "thinking_level"},
		{"negative output bound", func(s BYOSpec) BYOSpec { s.MaxOutputTokens = -1; return s }, "max_output_tokens"},
		{"output bound over the ceiling", func(s BYOSpec) BYOSpec { s.MaxOutputTokens = MaxGenerativeOutputTokens + 1; return s }, "max_output_tokens"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := BYOEndpoint(c.spec(base), time.Minute)
			if !errors.Is(err, ErrInvalidBYOSpec) {
				t.Fatalf("err = %v, want ErrInvalidBYOSpec", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("message %q does not name %s", err, c.want)
			}
			for _, bad := range []string{"generativeThinking", "generativeMaxOutputTokens", "cognition:"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("message %q contains %q", err, bad)
				}
			}
		})
	}
}

// The exported validators serve the region config, whose reader wrote the keys.
func TestBYOSpecTextConfigValidatorsKeepConfigKeys(t *testing.T) {
	if err := ValidateThinkingLevel("enormous"); err == nil || !strings.Contains(err.Error(), "generativeThinking") {
		t.Errorf("ValidateThinkingLevel = %v, want it to name generativeThinking", err)
	}
	if err := ValidateMaxOutputTokens(-1); err == nil || !strings.Contains(err.Error(), "generativeMaxOutputTokens") {
		t.Errorf("ValidateMaxOutputTokens = %v, want it to name generativeMaxOutputTokens", err)
	}
}
