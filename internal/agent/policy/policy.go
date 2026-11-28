// Package policy renders Zenbot's trusted instructions for the Pastor runtime:
// the system prompt, the contextualized newest request and the per-mode tool
// inventory. Prompt templates stay runtime files under resources/agent.
package policy

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ArteomBalanuta/pastor"
	prompts "github.com/ArteomBalanuta/pastor/prompts"

	"zenbot/internal/agent/api"
	"zenbot/internal/agent/participation"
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
	// The working directory is searched first, then the repository root derived
	// from this source file, so tests in any package find the runtime files.
	candidates := []string{filepath.Join("resources", "agent", name)}
	if _, source, _, ok := runtime.Caller(0); ok {
		root := filepath.Clean(filepath.Join(filepath.Dir(source), "..", "..", ".."))
		candidates = append(candidates, filepath.Join(root, "resources", "agent", name))
	}
	for _, candidate := range candidates {
		file, err := os.Open(candidate)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return nil, nil
}

// NewCatalog loads the prompt catalog from resources/agent on disk.
func NewCatalog() (*prompts.Catalog, error) {
	return prompts.NewCatalog(OpenResource)
}

// New returns the policy for one bot. The catalog must not be nil; an empty
// NoReplyMarker selects "NO_REPLY".
func New(config Config, catalog Catalog) (*Policy, error) {
	if catalog == nil {
		return nil, errors.New("prompt catalog must not be nil")
	}
	if loaded, ok := catalog.(*prompts.Catalog); ok && loaded == nil {
		return nil, errors.New("prompt catalog must not be nil")
	}
	if config.NoReplyMarker == "" {
		config.NoReplyMarker = "NO_REPLY"
	}
	return &Policy{config: config, catalog: catalog}, nil
}

// System renders the trusted system prompt for one request.
func (p *Policy) System(request pastor.Request) (string, error) {
	if p == nil || p.catalog == nil {
		return "", errors.New("prompt catalog must not be nil")
	}
	if request.Mode == pastor.Analysis {
		return p.catalog.Text("system/room-vibe.txt")
	}
	caller := request.Context
	metadata, err := p.metadata(request)
	if err != nil {
		return "", err
	}
	databaseResource := "system/database-policy-disabled.txt"
	if caller.HasCapability(api.DynamicSQL) {
		databaseResource = "system/database-policy-enabled.txt"
	}
	database, err := p.catalog.Text(databaseResource)
	if err != nil {
		return "", err
	}
	participationText, err := p.participation(request.Mode)
	if err != nil {
		return "", err
	}
	persona, err := p.catalog.Text("persona/vaelen-system-prompt.txt")
	if err != nil {
		return "", err
	}
	place := "shared room"
	if caller.Private {
		place = "private whisper"
	}
	return p.catalog.Formatted("system/system-policy.txt", place, strings.TrimSpace(database), participationText, strings.TrimSpace(persona), metadata)
}

// Input renders the newest request as the model's final user message.
func (p *Policy) Input(request pastor.Request) (string, error) {
	if p == nil || p.catalog == nil {
		return "", errors.New("prompt catalog must not be nil")
	}
	label := "Public Saturn message"
	if request.Context.Private {
		label = "Private Saturn whisper"
	}
	return p.catalog.Formatted("input/router-contextualized-prompt.txt", label, request.Context.Actor, request.Context.Scope, request.Prompt)
}

// AllowTool reports whether the named tool may be offered for the request.
func (p *Policy) AllowTool(request pastor.Request, name string) bool {
	if request.Context.Private {
		return false
	}
	switch request.Mode {
	case pastor.Analysis:
		return false
	case pastor.Silent:
		return participation.IsSemanticModerationTool(name)
	case pastor.Background:
		return !strings.HasPrefix(name, "saturn_")
	default:
		return true
	}
}
