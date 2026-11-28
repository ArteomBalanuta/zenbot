// Package policy renders Zenbot's trusted instructions for the Pastor runtime:
// the system prompt, the contextualized newest request and the per-mode tool
// inventory. Prompt templates stay runtime files under resources/agent.
package policy

import (
	"io"

	"github.com/ArteomBalanuta/pastor"
	prompts "github.com/ArteomBalanuta/pastor/prompts"
)

// Config holds the trusted settings the system prompt renders.
type Config struct {
	// CreatorTrip marks the caller whose trip equals it as the bot's creator.
	CreatorTrip string
	// NoReplyMarker is the exact text the model answers with to stay silent.
	NoReplyMarker string
}

// Catalog is the prompt template seam. The catalog returned by NewCatalog
// satisfies it.
type Catalog interface {
	Text(name string) (string, error)
	Formatted(name string, args ...any) (string, error)
}

// Policy is Zenbot's pastor.Policy.
type Policy struct {
	config  Config
	catalog Catalog
}

var _ pastor.Policy = (*Policy)(nil)

// OpenResource opens one prompt resource below resources/agent on disk. It
// returns a nil reader and a nil error when the resource does not exist.
func OpenResource(name string) (io.ReadCloser, error) {
	panic("CONTRACT_STUB: policy")
}

// NewCatalog loads the prompt catalog from resources/agent on disk.
func NewCatalog() (*prompts.Catalog, error) {
	panic("CONTRACT_STUB: policy")
}

// New returns the policy for one bot. The catalog must not be nil; an empty
// NoReplyMarker selects "NO_REPLY".
func New(config Config, catalog Catalog) (*Policy, error) {
	panic("CONTRACT_STUB: policy")
}

// System renders the trusted system prompt for one request.
func (p *Policy) System(request pastor.Request) (string, error) {
	panic("CONTRACT_STUB: policy")
}

// Input renders the newest request as the model's final user message.
func (p *Policy) Input(request pastor.Request) (string, error) {
	panic("CONTRACT_STUB: policy")
}

// AllowTool reports whether the named tool may be offered for the request.
func (p *Policy) AllowTool(request pastor.Request, name string) bool {
	panic("CONTRACT_STUB: policy")
}
