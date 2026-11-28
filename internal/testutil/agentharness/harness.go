// Package agentharness drives the Pastor agent with a scripted model, so
// tests run real tools through the production tool loop without a provider.
package agentharness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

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
	request := script.Request
	if strings.TrimSpace(request.Prompt) == "" {
		request.Prompt = "run the scripted calls"
	}
	policy := script.Policy
	if policy == nil {
		policy = pastor.PolicyFuncs{SystemPrompt: func(pastor.Request) (string, error) {
			return "scripted agent harness", nil
		}}
	}
	limits := script.Limits
	if limits == (pastor.Limits{}) {
		limits = pastor.Limits{MaxSteps: 20, MaxToolCalls: 20, MaxCallsPerTool: 20, MaxToolFailures: 20, ToolTimeout: 10 * time.Second}
	}
	answer := script.Answer
	if answer == "" {
		answer = "done"
	}

	model := &scriptedModel{rounds: script.Rounds, answer: answer}
	agent, err := pastor.New(pastor.Config{
		Model:                model,
		Tools:                script.Tools,
		Policy:               policy,
		Limits:               limits,
		MaxPromptChars:       8000,
		MaxContextTokens:     64000,
		ContextReserveTokens: 2048,
		MaxOutputChars:       8000,
		NoReplyMarker:        "NO_REPLY",
	})
	if err != nil {
		return Outcome{Err: err}
	}
	result, runErr := agent.Run(ctx, request)
	out := model.outcome()
	out.Result, out.Err = result, runErr
	return out
}

// Observation returns the envelope the model received for the call ID.
func (o Outcome) Observation(callID string) (Observation, bool) {
	for _, observation := range o.Observations {
		if observation.CallID == callID {
			return observation, true
		}
	}
	return Observation{}, false
}

type scriptedModel struct {
	rounds [][]Call
	answer string

	mu       sync.Mutex
	calls    int
	nextID   int
	requests []llm.LlmRequest
	offered  [][]string
	seen     []Observation
	seenKeys map[string]bool
}

func (m *scriptedModel) Complete(_ context.Context, request llm.LlmRequest) (llm.LlmResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, request)
	names := []string{}
	for _, definition := range request.Tools() {
		names = append(names, llm.ToolDefinitionName(definition))
	}
	m.offered = append(m.offered, names)
	m.collect(request)

	n := m.calls
	m.calls++
	if n >= len(m.rounds) {
		return llm.NewLlmResponse(m.answer, nil, "stop"), nil
	}
	calls := make([]llm.LlmToolCall, 0, len(m.rounds[n]))
	for _, call := range m.rounds[n] {
		m.nextID++
		id := call.ID
		if strings.TrimSpace(id) == "" {
			id = fmt.Sprintf("call-%d", m.nextID)
		}
		arguments := string(call.Arguments)
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		calls = append(calls, llm.NewLlmToolCall(id, call.Tool, arguments))
	}
	return llm.NewLlmResponse(nil, calls, "tool_calls"), nil
}

// collect decodes each tool message once, in the order first seen.
func (m *scriptedModel) collect(request llm.LlmRequest) {
	if m.seenKeys == nil {
		m.seenKeys = map[string]bool{}
	}
	for _, message := range request.Messages() {
		if message.Role() != "tool" {
			continue
		}
		id := message.ToolCallID()
		if m.seenKeys[id] {
			continue
		}
		m.seenKeys[id] = true
		m.seen = append(m.seen, decodeObservation(id, message.Content()))
	}
}

func (m *scriptedModel) outcome() Outcome {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Outcome{
		Requests:     append([]llm.LlmRequest(nil), m.requests...),
		Offered:      append([][]string(nil), m.offered...),
		Observations: append([]Observation(nil), m.seen...),
	}
}

func decodeObservation(id, content string) Observation {
	observation := Observation{CallID: id, Raw: json.RawMessage(content)}
	var envelope struct {
		CallID           string               `json:"callId"`
		Tool             string               `json:"tool"`
		Status           string               `json:"status"`
		Code             string               `json:"code"`
		Message          string               `json:"message"`
		RelatedCallID    string               `json:"relatedCallId"`
		EffectsCommitted bool                 `json:"effectsCommitted"`
		EffectState      contract.EffectState `json:"effectState"`
		DeliveryCount    int                  `json:"deliveryCount"`
		ActionCount      int                  `json:"actionCount"`
		Data             json.RawMessage      `json:"data"`
	}
	if json.Unmarshal([]byte(content), &envelope) != nil {
		return observation
	}
	if envelope.CallID != "" {
		observation.CallID = envelope.CallID
	}
	observation.Tool = envelope.Tool
	observation.Status = envelope.Status
	observation.Code = envelope.Code
	observation.Message = envelope.Message
	observation.RelatedCallID = envelope.RelatedCallID
	observation.EffectState = envelope.EffectState
	observation.EffectsCommitted = envelope.EffectsCommitted
	observation.DeliveryCount = envelope.DeliveryCount
	observation.ActionCount = envelope.ActionCount
	observation.Data = envelope.Data
	return observation
}
