// Package api maps Zenbot's trusted caller identity onto the agent library's
// context and request types.
package api

import (
	"errors"
	"strings"

	"github.com/ArteomBalanuta/pastor"
)

// InvocationMode is the closed set of invocation modes. The wire values are
// DIRECT, VIBE, MENTION, AMBIENT and MODERATION.
type InvocationMode = pastor.Mode

const (
	DIRECT     = pastor.Direct
	VIBE       = pastor.Analysis
	MENTION    = pastor.RequiredReply
	AMBIENT    = pastor.Background
	MODERATION = pastor.Silent
)

// Capability is an extensible capability name. Membership is exact set membership.
type Capability = string

const (
	DynamicSQL         Capability = "DYNAMIC_SQL"
	ModerationCommands Capability = "MODERATION_COMMANDS"
	PermanentBan       Capability = "PERMANENT_BAN"
	AdminCommands      Capability = "ADMIN_COMMANDS"
)

// Context is the trusted caller. Zenbot's room is Scope, the nick is Actor,
// the trip and hash are Identity and SecondaryIdentity, a whisper is Private,
// the room users are Participants and the moderation target is
// RestrictedTarget. Persisted memory keys depend on this mapping.
type Context = pastor.Context

// NewContext builds a caller without capabilities or a moderation target.
func NewContext(room, nick, trip, hash string, whisper bool, roomUsers []string) (Context, error) {
	return newContext(room, nick, trip, hash, whisper, roomUsers, []Capability{}, "")
}

// NewContextWithCapabilities builds a caller with trusted capabilities and at
// most one moderation target. A blank target means there is none.
func NewContextWithCapabilities(room, nick, trip, hash string, whisper bool, roomUsers []string, capabilities []Capability, moderationTarget ...string) (Context, error) {
	if len(moderationTarget) > 1 {
		return Context{}, errors.New("moderation target accepts at most one value")
	}
	target := ""
	if len(moderationTarget) == 1 && strings.TrimSpace(moderationTarget[0]) != "" {
		target = moderationTarget[0]
	}
	return newContext(room, nick, trip, hash, whisper, roomUsers, capabilities, target)
}

// NewContextWithModerationTarget builds a caller restricted to one moderation
// target, which must not be blank.
func NewContextWithModerationTarget(room, nick, trip, hash string, whisper bool, roomUsers []string, capabilities []Capability, moderationTarget string) (Context, error) {
	if strings.TrimSpace(moderationTarget) == "" {
		return Context{}, errors.New("moderation target must not be blank")
	}
	return newContext(room, nick, trip, hash, whisper, roomUsers, capabilities, moderationTarget)
}

func newContext(room, nick, trip, hash string, whisper bool, roomUsers []string, capabilities []Capability, target string) (Context, error) {
	if roomUsers == nil {
		return Context{}, errors.New("room users must not be nil")
	}
	if capabilities == nil {
		return Context{}, errors.New("capabilities must not be nil")
	}
	users := make([]string, len(roomUsers))
	copy(users, roomUsers)
	caps := make([]Capability, 0, len(capabilities))
	seen := make(map[Capability]struct{}, len(capabilities))
	for _, capability := range capabilities {
		if _, ok := seen[capability]; ok {
			continue
		}
		seen[capability] = struct{}{}
		caps = append(caps, capability)
	}
	return Context{Scope: room, Actor: nick, Identity: trip, SecondaryIdentity: hash, Private: whisper,
		Participants: users, Capabilities: caps, RestrictedTarget: target}, nil
}
