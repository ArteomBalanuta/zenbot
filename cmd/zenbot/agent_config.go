package main

import (
	"encoding/json"

	"github.com/ArteomBalanuta/pastor"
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
	panic("CONTRACT_STUB: agent-config")
}

// newPersistentAgentMemory builds durable conversation memory over the
// repository, with summaries written by the given model.
func newPersistentAgentMemory(resolved config.ResolvedAgentConfig, repository pastor.MemoryRepository, model pastor.Model) (*pastor.Memory, error) {
	panic("CONTRACT_STUB: agent-config")
}

// newPastorConfig maps the resolved agent configuration and the host parts
// onto the Pastor agent configuration.
func newPastorConfig(resolved config.ResolvedAgentConfig, parts agentParts) pastor.Config {
	panic("CONTRACT_STUB: agent-config")
}

// newAgentRuntimeConfig maps the resolved admission settings onto the Pastor
// runtime configuration.
func newAgentRuntimeConfig(resolved config.ResolvedAgentConfig) pastor.RuntimeConfig {
	panic("CONTRACT_STUB: agent-config")
}

// agentEvidenceSchemas returns the result schemas of the read tools whose
// successful results are kept as durable evidence.
func agentEvidenceSchemas() map[string]json.RawMessage {
	panic("CONTRACT_STUB: agent-config")
}
