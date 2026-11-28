package main

import (
	"encoding/json"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"github.com/ArteomBalanuta/pastor/llm/openai"
	"zenbot/internal/config"
)

// agentParts are the host-supplied parts of one Pastor agent.
type agentParts struct {
	Model  pastor.Model
	Tools  []pastor.Tool
	Policy pastor.Policy
	Recent pastor.RecentContext
	Memory *pastor.Memory
}

// newAgentModel builds the OpenAI-compatible provider client.
func newAgentModel(resolved config.ResolvedAgentConfig) (pastor.Model, error) {
	client, err := openai.New(openai.Config{
		Endpoint:        resolved.Endpoint,
		Token:           resolved.APIKey,
		Model:           resolved.Model,
		MaxTokens:       resolved.MaxTokens,
		ThinkingEnabled: resolved.ThinkingEnabled,
		Retries:         resolved.MaxRetries,
		RetryDelay:      time.Duration(resolved.RetryBackoffMillis) * time.Millisecond,
		Timeout:         resolved.Timeout,
	}, nil)
	if err != nil {
		return nil, err
	}
	return client, nil
}

// newPersistentAgentMemory builds durable conversation memory over the
// repository, with summaries written by the given model.
func newPersistentAgentMemory(resolved config.ResolvedAgentConfig, repository pastor.MemoryRepository, model pastor.Model) (*pastor.Memory, error) {
	return pastor.NewPersistentMemory(pastor.MemoryConfig{
		Repository:      repository,
		Turns:           resolved.MemoryTurns,
		RawTurns:        resolved.MemoryRawTurns,
		SummaryMaxChars: resolved.MemorySummaryMaxChars,
		TTL:             resolved.MemoryTTL,
		Model:           model,
	})
}

// newPastorConfig maps the resolved agent configuration and the host parts
// onto the Pastor agent configuration.
//
// Execution history stays off. Memory for a public room is shared by every
// caller in that room, so a record of one caller's tool arguments and result
// previews would reach later turns by callers who lack the capability the
// tool required. Memory keeps the delivered answer, durable evidence for the
// tools in agentEvidenceSchemas and receipt-only interruption records.
func newPastorConfig(resolved config.ResolvedAgentConfig, parts agentParts) pastor.Config {
	return pastor.Config{
		Model:         parts.Model,
		Tools:         parts.Tools,
		Policy:        parts.Policy,
		RecentContext: parts.Recent,
		Memory:        parts.Memory,
		Limits: pastor.Limits{
			MaxSteps:        resolved.MaxSteps,
			MaxToolCalls:    resolved.MaxTools,
			MaxCallsPerTool: resolved.MaxCallsPerTool,
			MaxToolFailures: resolved.MaxToolFailures,
			ToolTimeout:     time.Duration(resolved.ToolTimeoutMillis) * time.Millisecond,
		},
		MaxPromptChars:       resolved.MaxPromptChars,
		MaxContextTokens:     resolved.MaxContextTokens,
		ContextReserveTokens: resolved.ContextReserveTokens,
		MaxOutputChars:       resolved.MaxOutputChars,
		NoReplyMarker:        resolved.NoReplyMarker,
		EvidenceSchemas:      agentEvidenceSchemas(),
		FinalResponseReserve: agentFinalResponseReserve(resolved),
		ExecutionHistory:     pastor.ExecutionHistory{Disabled: true},
	}
}

// agentFinalResponseReserve keeps Pastor's final-response reserve inside the
// request deadline: a quarter of the request timeout, at most 30 seconds.
// Zero would be replaced by Pastor's 30 second default, so the floor is 1ns.
func agentFinalResponseReserve(resolved config.ResolvedAgentConfig) time.Duration {
	reserve := min(30*time.Second, time.Duration(resolved.RequestTimeoutMillis)*time.Millisecond/4)
	if reserve <= 0 {
		return time.Nanosecond
	}
	return reserve
}

// newAgentRuntimeConfig maps the resolved admission settings onto the Pastor
// runtime configuration.
func newAgentRuntimeConfig(resolved config.ResolvedAgentConfig) pastor.RuntimeConfig {
	return pastor.RuntimeConfig{
		MaxConcurrent:  resolved.MaxConcurrentRequests,
		QueueCapacity:  resolved.QueueCapacity,
		RequestTimeout: time.Duration(resolved.RequestTimeoutMillis) * time.Millisecond,
	}
}

// agentEvidenceSchemas returns the result schemas of the read tools whose
// successful results are kept as durable evidence.
func agentEvidenceSchemas() map[string]json.RawMessage {
	nullableInteger := json.RawMessage(`{"oneOf":[{"type":"integer"},{"type":"null"}]}`)
	return map[string]json.RawMessage{
		"user_message_history": contract.SchemaObject(map[string]json.RawMessage{
			"rows":            json.RawMessage(`{"type":"array"}`),
			"returnedCount":   json.RawMessage(`{"type":"integer"}`),
			"oldestCreatedOn": nullableInteger,
			"newestCreatedOn": nullableInteger,
		}, []string{"rows", "returnedCount", "oldestCreatedOn", "newestCreatedOn"}, false),
		"room_users": contract.SchemaObject(map[string]json.RawMessage{
			"room":          json.RawMessage(`{"type":"string"}`),
			"users":         json.RawMessage(`{"type":"array","items":{"type":"string"}}`),
			"count":         json.RawMessage(`{"type":"integer"}`),
			"returnedCount": json.RawMessage(`{"type":"integer"}`),
			"truncated":     json.RawMessage(`{"type":"boolean"}`),
		}, []string{"room", "users", "count", "returnedCount", "truncated"}, false),
	}
}
