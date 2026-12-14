package cognition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// The steps a formation-model probe can fail at (add-byo-formation-model, design
// D11), as the set path reports them to an administrator.
const (
	// ProbeStepAccess: the platform could not act as the enterprise toward its
	// model (role not assumable, service account refused).
	ProbeStepAccess = "access"
	// ProbeStepModel: the provider was reached and refused, or failed to answer:
	// the model is not enabled or not found, a setting was refused, or it was
	// throttled or timed out.
	ProbeStepModel = "model"
	// ProbeStepAnswer: the model answered, but not with usable structured output.
	ProbeStepAnswer = "answer"
)

// probePrompt is a short conversation with something memorable in it, so the
// probe exercises the same extraction a formation runs and a model that answers
// it has shown it can fill the formation schema.
const probePrompt = "[0] user: (conversation date 2026-01-05) I moved to Lisbon last week, and I work as a pastry chef now.\n" +
	"[1] assistant: Congratulations on the move and the new job.\n"

// ProbeFormationModel makes ONE extraction call against m at ep, through the same
// system prompt, schema and bounds a formation's first call uses, and reports the
// step that failed, or "" when the model answered with usable structured output.
//
// A real call rather than a metadata lookup, because what a formation needs is
// not that the model exists but that THIS identity can call it with THIS schema
// and bound: a model that accepts the call but cannot follow the schema fails
// every formation, and only a generation shows that.
func ProbeFormationModel(ctx context.Context, m Model, ep Endpoint) (string, error) {
	out, err := m.Generate(ctx, ep, GenerateRequest{System: extractSystem, Prompt: probePrompt, Schema: extractSchema})
	switch {
	case err == nil:
	case errors.Is(err, ErrModelAccessDenied):
		return ProbeStepAccess, err
	case errors.Is(err, ErrModelRejected), errors.Is(err, ErrModelUnavailable), errors.Is(err, context.DeadlineExceeded):
		return ProbeStepModel, err
	default:
		// The model answered and its answer was rejected: blocked, cut off at the
		// output bound, or empty.
		return ProbeStepAnswer, err
	}
	var res extractResult
	if err := json.Unmarshal(out.JSON, &res); err != nil {
		return ProbeStepAnswer, fmt.Errorf("cognition: the model's answer is not the formation's structured output: %w", err)
	}
	if res.degenerate() {
		return ProbeStepAnswer, fmt.Errorf("%w on the probe conversation", ErrDegenerateExtraction)
	}
	return "", nil
}
