package policy

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ArteomBalanuta/pastor"

	"zenbot/internal/agent/api"
)

// metadata encodes the trusted runtime metadata. Identity keys (trip, hash)
// and the room roster are deliberately absent. Keys are sorted by json.Marshal.
func (p *Policy) metadata(request pastor.Request) (string, error) {
	caller := request.Context
	// A caller without capabilities has always rendered as JSON null, and
	// Pastor hands policies an empty non-nil list.
	var capabilities []string
	if len(caller.Capabilities) > 0 {
		capabilities = caller.Capabilities
	}
	fields := map[string]any{
		"invocationMode": string(request.Mode),
		"requestKind":    "TALK",
		"room":           caller.Scope,
		"whisper":        caller.Private,
		"caller": map[string]any{
			"nick":              caller.Actor,
			"isCreator":         p.config.CreatorTrip != "" && p.config.CreatorTrip == caller.Identity,
			"capabilities":      capabilities,
			"canModerate":       caller.HasCapability(api.ModerationCommands),
			"canPermanentlyBan": caller.HasCapability(api.PermanentBan),
			"canAdminister":     caller.HasCapability(api.AdminCommands),
		},
		"noReplyMarker": p.config.NoReplyMarker,
	}
	if caller.RestrictedTarget != "" {
		fields["moderationTarget"] = caller.RestrictedTarget
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// participation selects the per-mode participation section.
func (p *Policy) participation(mode pastor.Mode) (string, error) {
	switch mode {
	case pastor.Direct:
		return p.trimmed("system/participation-direct.txt")
	case pastor.RequiredReply:
		return p.trimmed("system/participation-mention.txt")
	case pastor.Background:
		return p.catalog.Formatted("system/participation-ambient.txt", p.config.NoReplyMarker, p.config.NoReplyMarker)
	case pastor.Silent:
		return p.catalog.Formatted("system/participation-moderation.txt", p.config.NoReplyMarker, p.config.NoReplyMarker)
	default:
		return "", fmt.Errorf("invalid invocation mode: %s", mode)
	}
}

func (p *Policy) trimmed(name string) (string, error) {
	text, err := p.catalog.Text(name)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}
