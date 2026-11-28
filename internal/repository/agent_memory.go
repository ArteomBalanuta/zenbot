package repository

import (
	"context"

	pastorrepository "github.com/ArteomBalanuta/pastor/storage/repository"
)

// The durable agent memory records and repositories are the Pastor storage
// contracts. Zenbot's SQLite database implements them directly, so the same
// value serves Pastor's persistent memory and Zenbot's own callers.

// AgentMemoryMessage is one bounded durable conversation message.
type AgentMemoryMessage = pastorrepository.AgentMemoryMessage

// AgentMemoryRepository owns exact-key durable turn storage. AppendAgentMemory
// is a Zenbot extension for seeding one exchange without tool evidence; Pastor
// appends only through AgentTurnRepository.
type AgentMemoryRepository interface {
	pastorrepository.AgentMemoryRepository
	AppendAgentMemory(context.Context, string, string, string, int64, int64) error
}

// AgentToolEvidence is one validated, provenance-tagged durable tool result.
type AgentToolEvidence = pastorrepository.AgentToolEvidence

// AgentToolEvidenceRepository owns exact-key durable successful tool evidence.
type AgentToolEvidenceRepository = pastorrepository.AgentToolEvidenceRepository

// AgentMemorySummary is an untrusted projection over raw durable turns.
// CoverageVersion 1 with CoveredMessageIDs names the exact summarized rows;
// version 0 is a legacy summary that never suppresses raw messages.
type AgentMemorySummary = pastorrepository.AgentMemorySummary

// AgentMemorySummaryRepository loads and atomically replaces one identity's summary.
type AgentMemorySummaryRepository = pastorrepository.AgentMemorySummaryRepository
