// Package recent loads the bounded public room messages the Pastor runtime
// shows the model as untrusted recent context.
package recent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"zenbot/internal/common"
	"zenbot/internal/repository"
	"zenbot/internal/util"
)

const (
	vibeMaxRows    = 60
	vibeMaxRunes   = 16000
	vibeMessageCap = 1000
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
	if repository == nil {
		return nil, errors.New("agent conversation context repository is required")
	}
	if messageLimit < 1 {
		return nil, errors.New("agent conversation context message limit must be positive")
	}
	return &Loader{Repository: repository, MessageLimit: messageLimit}, nil
}

type publicRow struct {
	Name      string `json:"name"`
	Trip      string `json:"trip"`
	Hash      string `json:"hash"`
	Message   string `json:"message"`
	CreatedOn int64  `json:"createdOn"`
	Channel   string `json:"channel"`
}

// Load returns the serialized rows for the request, or "" for a private
// context.
func (l *Loader) Load(ctx context.Context, request pastor.Request) (string, error) {
	if request.Context.Private {
		return "", nil
	}
	vibe := request.Mode == pastor.Analysis
	limit := l.MessageLimit
	if vibe {
		limit = min(limit, vibeMaxRows)
	}
	rows, err := l.Repository.RecentPublicRoomMessages(ctx, request.Context.Scope, limit)
	if err != nil {
		return "", err
	}
	if vibe {
		return l.vibeContext(request, rows)
	}
	out := make([]publicRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, publicRow{Name: row.Name, Trip: row.Trip, Hash: row.Hash, Message: row.Message, CreatedOn: row.CreatedOnMillis, Channel: row.Channel})
	}
	if nick, current := request.Context.Actor, request.CurrentMessage; strings.TrimSpace(nick) != "" && current != "" {
		for i := len(out) - 1; i >= 0; i-- {
			if out[i].Name == nick && out[i].Message == current {
				out = append(out[:i], out[i+1:]...)
				break
			}
		}
	}
	encoded, err := json.Marshal(struct {
		Rows []publicRow `json:"rows"`
	}{Rows: out})
	return string(encoded), err
}

// vibeContext projects existing history into the newest bounded sample and
// leaves interpretation and sufficiency to the model.
func (l *Loader) vibeContext(request pastor.Request, rows []repository.PublicRoomMessage) (string, error) {
	type row struct {
		Name       string `json:"name"`
		Message    string `json:"message"`
		CreatedOn  int64  `json:"createdOn"`
		AgeMinutes int64  `json:"ageMinutes"`
		Truncated  bool   `json:"truncated,omitempty"`
	}
	bots := map[string]bool{}
	if l.BotNames != nil {
		for _, bot := range l.BotNames() {
			if key, err := util.CanonicalNick(&bot); err == nil {
				bots[key] = true
			}
		}
	}
	var prefixes []string
	if l.CommandPrefixes != nil {
		prefixes = l.CommandPrefixes()
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	nowMillis := now().UnixMilli()
	room := request.Context.Scope
	caller := request.Context.Actor
	callerKey, _ := util.CanonicalNick(&caller)
	kept := make([]row, 0)
	remaining := vibeMaxRunes
	for i := len(rows) - 1; i >= 0 && len(kept) < vibeMaxRows; i-- {
		r := rows[i]
		name, err := util.NormalizeNickTarget(&r.Name)
		key, _ := util.CanonicalNick(&r.Name)
		if err != nil || !strings.EqualFold(r.Channel, room) || strings.TrimSpace(r.Message) == "" || bots[key] {
			continue
		}
		if (key == callerKey && r.Message == request.CurrentMessage) || common.MatchCommandPrefix(strings.TrimSpace(r.Message), prefixes) != "" {
			continue
		}
		chars := []rune(r.Message)
		truncated := len(chars) > vibeMessageCap
		if truncated {
			chars = chars[:vibeMessageCap]
		}
		if len(chars) > remaining {
			break
		}
		remaining -= len(chars)
		kept = append(kept, row{Name: name, Message: string(chars), CreatedOn: r.CreatedOnMillis, AgeMinutes: max(0, (nowMillis-r.CreatedOnMillis)/60000), Truncated: truncated})
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	encoded, err := json.Marshal(struct {
		Rows []row `json:"rows"`
	}{Rows: kept})
	return string(encoded), err
}
