// Package recent loads the bounded public room messages the Pastor runtime
// shows the model as untrusted recent context.
package recent

import (
	"context"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"zenbot/internal/repository"
)

// Loader reads recent public messages of the request's room. Its Load method
// is a pastor.RecentContext.
type Loader struct {
	Repository   repository.AgentConversationRepository
	MessageLimit int
	// BotNames lists nicknames whose messages a VIBE sample leaves out.
	BotNames func() []string
	// CommandPrefixes returns the active command prefixes; a VIBE sample
	// leaves out messages that start with one.
	CommandPrefixes func() []string
	// Now replaces time.Now for message ages. Nil uses time.Now.
	Now func() time.Time
}

var _ pastor.RecentContext = (*Loader)(nil).Load

// NewLoader requires a repository and a positive message limit.
func NewLoader(repository repository.AgentConversationRepository, messageLimit int) (*Loader, error) {
	panic("CONTRACT_STUB: recent-context")
}

// Load returns the serialized rows for the request, or "" for a private
// context.
func (l *Loader) Load(ctx context.Context, request pastor.Request) (string, error) {
	panic("CONTRACT_STUB: recent-context")
}
