package participation

import (
	"crypto/rand"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/ArteomBalanuta/pastor"

	"zenbot/internal/agent/api"
	"zenbot/internal/common"
	"zenbot/internal/model"
)

type Role string

const (
	RoleAdmin     Role = "ADMIN"
	RoleModerator Role = "MODERATOR"
)

type TrustedSnapshot struct {
	Room        string
	Users       []string
	CreatorTrip string
	AdminTrips  []string
	Roles       map[string]Role
}
type InvocationFactory struct{ Snapshot func() TrustedSnapshot }

func NewInvocationFactory(snapshot func() TrustedSnapshot) *InvocationFactory {
	return &InvocationFactory{Snapshot: snapshot}
}
func (f *InvocationFactory) Create(s TrustedSnapshot, message model.ChatMessage, prompt string, mode api.InvocationMode, commandOriginated bool) (pastor.Request, error) {
	caps := []api.Capability{}
	creator := s.CreatorTrip != "" && s.CreatorTrip == message.Trip
	admin := contains(s.AdminTrips, message.Trip) || (s.Roles != nil && s.Roles[message.Trip] == RoleAdmin)
	if creator || (admin && mode != api.AMBIENT && mode != api.MODERATION) {
		caps = append(caps, api.DynamicSQL)
	}
	moderator := s.Roles != nil && s.Roles[message.Trip] == RoleModerator
	if creator || ((admin || moderator) && mode != api.AMBIENT && mode != api.MODERATION) {
		caps = append(caps, api.ModerationCommands)
	}
	if creator && mode == api.DIRECT {
		caps = append(caps, api.PermanentBan, api.AdminCommands)
	}
	whisper := message.Whisper || message.IsWhisper
	users := make([]string, len(s.Users))
	copy(users, s.Users)
	ctx, e := api.NewContextWithCapabilities(s.Room, message.Name, message.Trip, message.Hash, whisper, users, caps)
	if e != nil {
		return pastor.Request{}, e
	}
	id := requestID()
	return api.NewRequest(id, ctx, prompt, mode, message.Text, commandOriginated)
}

// CreateModeration constructs the only autonomous moderation identity: the
// bot/system principal, with the alleged author's canonical target carried
// separately. Public invocation modes continue to use Create unchanged.
func (f *InvocationFactory) CreateModeration(s TrustedSnapshot, botNick string, target string, message model.ChatMessage, prompt string) (pastor.Request, error) {
	if strings.TrimSpace(botNick) == "" {
		return pastor.Request{}, fmt.Errorf("moderation bot nick is required")
	}
	if strings.TrimSpace(target) == "" {
		return pastor.Request{}, fmt.Errorf("moderation target is required")
	}
	users := make([]string, len(s.Users))
	copy(users, s.Users)
	ctx, err := api.NewContextWithModerationTarget(s.Room, botNick, s.CreatorTrip, "", false, users, []api.Capability{api.ModerationCommands}, target)
	if err != nil {
		return pastor.Request{}, err
	}
	return api.NewRequest(requestID(), ctx, prompt, api.MODERATION, message.Text, false)
}
func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
func requestID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return fmt.Sprintf("request-%d", len(strings.TrimSpace(string(b))))
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type Submitter interface{ Submit(pastor.Request) error }
type Decision string

const (
	Pass    Decision = "PASS"
	Claimed Decision = "CLAIMED"
)

type Event struct {
	Message  model.ChatMessage
	Snapshot TrustedSnapshot
	BotNick  string
	Prefix   string
	Prefixes []string
	// AuthorIsBot is listener-resolved active-user metadata, not chat payload data.
	AuthorIsBot         bool
	AmbientEnabled      bool
	AmbientEvery        uint64
	ModerationCandidate bool
	// ModerationTarget is canonical listener-resolved identity. It is never
	// derived from model output or tool arguments.
	ModerationTarget string
}
type Pipeline struct {
	Factory *InvocationFactory
	Quiet   *QuietRegistry
	Parser  MentionParser
	Submit  Submitter
	// Monitor observes eligible/ineligible events for moderation telemetry. It
	// never claims the event and runs before the eligibility filter.
	Monitor func(Event)
	// SemanticModerationReady is composition-owned and remains false until the
	// complete source moderation command allowlist has typed operations.
	SemanticModerationReady bool
	eligibleAmbientMessages atomic.Uint64
}
type Outcome struct {
	Decision  Decision
	Submitted bool
	Mode      api.InvocationMode
	Err       error
}

func (p *Pipeline) Handle(e Event) Outcome {
	return p.handle(e, func() TrustedSnapshot { return e.Snapshot })
}

// HandleDeferred postpones trusted room-state collection until the event has
// passed the pipeline's inexpensive eligibility checks. Monitor callbacks run
// before collection and must rely on the message metadata in Event.
func (p *Pipeline) HandleDeferred(e Event, snapshot func() TrustedSnapshot) Outcome {
	return p.handle(e, snapshot)
}

func (p *Pipeline) handle(e Event, snapshotProvider func() TrustedSnapshot) Outcome {
	if p.Monitor != nil {
		p.Monitor(e)
	}
	text := strings.TrimSpace(e.Message.Text)
	prefixes := e.Prefixes
	if prefixes == nil {
		prefixes = []string{e.Prefix}
	}
	if text == "" || e.Message.Whisper || e.Message.IsWhisper || strings.EqualFold(e.Message.Name, e.BotNick) || e.AuthorIsBot || isConventionalBot(e.Message.Name) || common.MatchCommandPrefix(text, prefixes) != "" {
		return Outcome{Decision: Pass}
	}
	if snapshotProvider != nil {
		e.Snapshot = snapshotProvider()
	}
	ctx, e1 := api.NewContext(e.Snapshot.Room, e.Message.Name, e.Message.Trip, e.Message.Hash, false, e.Snapshot.Users)
	if e1 != nil {
		return Outcome{Decision: Pass, Err: e1}
	}
	if p.Quiet != nil && p.Quiet.IsPoliteQuietRequest(text, e.BotNick) {
		p.Quiet.Silence(ctx)
		return Outcome{Decision: Pass}
	}
	if prompt, ok := p.Parser.Parse(text, e.BotNick); ok {
		return p.submit(e, e.Snapshot, prompt, api.MENTION, true, Claimed)
	}
	if p.SemanticModerationReady && e.ModerationCandidate && strings.TrimSpace(e.ModerationTarget) != "" {
		moderation := p.submit(e, e.Snapshot, text, api.MODERATION, false, Pass)
		if moderation.Err != nil {
			return moderation
		}
	}
	if e.AmbientEnabled && e.AmbientEvery > 0 && (p.Quiet == nil || !p.Quiet.IsQuiet(ctx)) {
		if p.eligibleAmbientMessages.Add(1)%e.AmbientEvery == 0 {
			return p.submit(e, e.Snapshot, text, api.AMBIENT, false, Pass)
		}
	}
	return Outcome{Decision: Pass}
}
func isConventionalBot(name string) bool {
	return regexp.MustCompile(`(?i)^(?:bot(?:[_-]?\d+)?|[\p{L}\p{N}_-]*(?:Bot|[_-]bot)(?:[_-]?\d+)?)$`).MatchString(name)
}
func (p *Pipeline) submit(e Event, s TrustedSnapshot, prompt string, mode api.InvocationMode, origin bool, d Decision) Outcome {
	if p.Submit == nil || p.Factory == nil {
		return Outcome{Decision: d, Mode: mode, Err: fmt.Errorf("agent submission is unsupported")}
	}
	var inv pastor.Request
	var err error
	if mode == api.MODERATION {
		inv, err = p.Factory.CreateModeration(s, e.BotNick, e.ModerationTarget, e.Message, prompt)
	} else {
		inv, err = p.Factory.Create(s, e.Message, prompt, mode, origin)
	}
	if err != nil {
		return Outcome{Decision: d, Mode: mode, Err: err}
	}
	err = p.Submit.Submit(inv)
	return Outcome{Decision: d, Submitted: err == nil, Mode: mode, Err: err}
}
