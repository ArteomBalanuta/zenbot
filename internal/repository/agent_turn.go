package repository

import pastorrepository "github.com/ArteomBalanuta/pastor/storage/repository"

// AgentTurnEvidence is one durable tool result stored with its exchange.
type AgentTurnEvidence = pastorrepository.AgentTurnEvidence

// AgentTurnRecord is the atomic durable unit for one completed request.
// RenewRows applies the sliding conversation lifetime in the same transaction:
// the identity's summary and its unsummarized messages among the newest
// RenewRows messages are extended to ExpiresOnMillis. Zero renews nothing.
type AgentTurnRecord = pastorrepository.AgentTurnRecord

// AgentTurnRepository appends one exchange and its evidence atomically.
type AgentTurnRepository = pastorrepository.AgentTurnRepository
