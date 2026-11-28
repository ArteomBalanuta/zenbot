// Package agentharness drives the Pastor agent with a scripted model, so
// tests run real tools through the production tool loop without a provider.
package agentharness

import (
	"context"
	"encoding/json"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"github.com/ArteomBalanuta/pastor/llm"
)

// Call is one tool call the scripted model issues.
type Call struct {
	ID        string
	Tool      string
	Arguments json.RawMessage
}

// Script describes one turn. The scripted model answers model call N with
// Rounds[N] and, once the rounds are used up, with Answer.
type Script struct {
	Tools []pastor.Tool
	// Policy nil selects a neutral policy that offers every tool pastor allows.
	Policy pastor.Policy
	// Request carries the trusted context, prompt and mode. A blank prompt is
	// replaced by a fixed placeholder and an empty mode means pastor.Direct.
	Request pastor.Request
	Rounds  [][]Call
	// Answer is the final text; "" means "done".
	Answer string
	// Limits zero value selects bounds no script in this repository reaches.
	Limits pastor.Limits
}

// Observation is the result envelope the model received for one call.
type Observation struct {
	CallID           string
	Tool             string
	Status           string
	Code             string
	Message          string
	RelatedCallID    string
	EffectState      contract.EffectState
	EffectsCommitted bool
	DeliveryCount    int
	ActionCount      int
	Data             json.RawMessage
	// Raw is the exact content of the tool message.
	Raw json.RawMessage
}

// Outcome is everything one scripted turn produced.
type Outcome struct {
	Result pastor.Result
	Err    error
	// Requests holds every model request in order.
	Requests []llm.LlmRequest
	// Offered lists the tool names offered on each model request.
	Offered [][]string
	// Observations holds one entry per tool message, in the order the model
	// first received them.
	Observations []Observation
}

// Run executes the script through pastor.New and Agent.Run.
func Run(ctx context.Context, script Script) Outcome {
	panic("CONTRACT_STUB: agent-harness")
}

// Observation returns the envelope the model received for the call ID.
func (o Outcome) Observation(callID string) (Observation, bool) {
	panic("CONTRACT_STUB: agent-harness")
}
