package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/delivery"
	"zenbot/internal/agent/live"
	"zenbot/internal/agent/participation"
	"zenbot/internal/agent/policy"
	"zenbot/internal/agent/recent"
	"zenbot/internal/agent/tool"
	"zenbot/internal/command"
	commandcatalog "zenbot/internal/command/catalog"
	"zenbot/internal/common"
	"zenbot/internal/config"
	"zenbot/internal/core"
	"zenbot/internal/factory"
	"zenbot/internal/listener/message"
	"zenbot/internal/model"
	"zenbot/internal/repository"
)

type liveAgent struct {
	Service         live.AgentService
	Participation   message.Participation
	DirectSubmitter command.DirectAgentSubmitter
}

type agentRepositories interface {
	repository.AgentConversationRepository
	repository.AgentUserMessageHistoryRepository
	pastor.MemoryRepository
}

// newAgentTools returns the production tool inventory in a fixed order: the
// native reads, one tool per agent command and, with SQL enabled, the
// database tools.
func newAgentTools(resolved config.ResolvedAgentConfig, db repository.AgentUserMessageHistoryRepository, directory tool.RoomUserDirectory, gateway commandgateway.Gateway) ([]pastor.Tool, error) {
	if db == nil || directory == nil || gateway == nil {
		return nil, fmt.Errorf("agent tool composition is incomplete")
	}
	if err := commandcatalog.ValidateAgentContracts(); err != nil {
		return nil, fmt.Errorf("agent command catalog: %w", err)
	}
	tools := []pastor.Tool{
		tool.UserMessageHistory{Repository: db, Limit: tool.MaxUserMessageHistory},
		tool.RoomUsers{Directory: directory},
	}
	for _, definition := range commandcatalog.AgentEntries() {
		tools = append(tools, tool.SaturnCommand{Definition: definition, Gateway: gateway})
	}
	if resolved.SQL.Enabled {
		queries, okQueries := db.(repository.AgentNamedQueryRepository)
		schema, okSchema := db.(repository.AgentSchemaRepository)
		sqlRepo, okSQL := db.(repository.AgentSQLRepository)
		if !okQueries || !okSchema || !okSQL {
			return nil, fmt.Errorf("agent SQL repository composition is incomplete")
		}
		tools = append(tools, tool.DatabaseQuery{Repository: queries}, tool.DatabaseSchema{Repository: schema, Enabled: true}, tool.DatabaseSQL{Schema: schema, Repository: sqlRepo, Config: resolved.SQL})
	}
	return tools, nil
}

func (a *liveAgent) Close() {
	if a != nil && a.Service != nil {
		a.Service.Close()
	}
}

type masterEngineProvider interface{ Current() *core.EngineImpl }

func resolveCurrentEngine(source any) (func() common.Engine, error) {
	switch value := source.(type) {
	case masterEngineProvider:
		return func() common.Engine { return value.Current() }, nil
	case common.Engine:
		return func() common.Engine { return value }, nil
	default:
		return nil, fmt.Errorf("live agent master resolver is incomplete")
	}
}

func resolveAgentCommandEngine(resolve func() common.Engine) func() common.Engine {
	return func() common.Engine {
		if resolve == nil {
			return nil
		}
		engine := resolve()
		if master, ok := engine.(*core.EngineImpl); ok {
			return core.BindCredentialedRoomSnapshotMaster(master)
		}
		return engine
	}
}

func trustedAgentSnapshot(engine common.Engine, creatorTrip string, adminTrips []string) participation.TrustedSnapshot {
	snapshot := participation.TrustedSnapshot{CreatorTrip: creatorTrip, AdminTrips: append([]string(nil), adminTrips...), Roles: map[string]participation.Role{}}
	if engine == nil {
		return snapshot
	}
	snapshot.Room = engine.GetChannel()
	activeUsers := engine.GetActiveUsers()
	if activeUsers == nil {
		return snapshot
	}
	admin, moderator := model.ADMIN, model.MODERATOR
	for user := range *activeUsers {
		if user == nil {
			continue
		}
		snapshot.Users = append(snapshot.Users, user.Name)
		if strings.TrimSpace(user.Trip) == "" {
			continue
		}
		switch {
		case engine.IsUserAuthorized(user, &admin):
			snapshot.Roles[user.Trip] = participation.RoleAdmin
		case engine.IsUserAuthorized(user, &moderator):
			snapshot.Roles[user.Trip] = participation.RoleModerator
		}
	}
	sort.Strings(snapshot.Users)
	return snapshot
}

func newLiveAgent(c *config.Config, engine any, conversationRepository agentRepositories, directory tool.RoomUserDirectory) (*liveAgent, error) {
	resolveEngine, resolveErr := resolveCurrentEngine(engine)
	if c == nil || resolveErr != nil {
		return nil, fmt.Errorf("live agent configuration is incomplete")
	}
	resolved, err := c.Agent.Resolve(config.ValueReader{Environment: environmentValues()})
	if err != nil {
		return nil, fmt.Errorf("agent configuration: %w", err)
	}
	if !resolved.Enabled {
		return &liveAgent{Participation: message.PassParticipation{}}, nil
	}
	if directory == nil {
		return nil, fmt.Errorf("agent room directory is incomplete")
	}
	recentContext, err := recent.NewLoader(conversationRepository, resolved.ContextMessageLimit)
	if err != nil {
		return nil, fmt.Errorf("agent conversation context: %w", err)
	}
	recentContext.BotNames = func() []string {
		engine := resolveEngine()
		names := []string{engine.GetName()}
		if users := engine.GetActiveUsers(); users != nil {
			for user := range *users {
				if user != nil && user.IsBot {
					names = append(names, user.Name)
				}
			}
		}
		return names
	}
	recentContext.CommandPrefixes = func() []string { return common.CommandPrefixes(resolveEngine()) }
	recentContext.Now = time.Now
	agentModel, err := newAgentModel(resolved)
	if err != nil {
		return nil, fmt.Errorf("agent provider: %w", err)
	}
	memory, err := newPersistentAgentMemory(resolved, conversationRepository, agentModel)
	if err != nil {
		return nil, fmt.Errorf("agent memory: %w", err)
	}
	catalog, err := policy.NewCatalog()
	if err != nil {
		return nil, fmt.Errorf("agent prompts: %w", err)
	}
	agentPolicy, err := policy.New(policy.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker}, catalog)
	if err != nil {
		return nil, fmt.Errorf("agent policy: %w", err)
	}
	tools, err := newAgentTools(resolved, conversationRepository, directory, command.NewResolvingAgentCommandGateway(resolveAgentCommandEngine(resolveEngine)))
	if err != nil {
		return nil, fmt.Errorf("agent history tool: %w", err)
	}
	agent, err := pastor.New(newPastorConfig(resolved, agentParts{Model: agentModel, Tools: tools, Policy: agentPolicy, Recent: recentContext.Load, Memory: memory}))
	if err != nil {
		return nil, fmt.Errorf("agent composition: %w", err)
	}
	rt, err := pastor.NewRuntime(newAgentRuntimeConfig(resolved), agent, delivery.Reply(resolveEngine), delivery.Failure(resolveEngine))
	if err != nil {
		return nil, err
	}
	service := live.RuntimeService{Runtime: rt}
	snapshot := func() participation.TrustedSnapshot {
		current := resolveEngine()
		return trustedAgentSnapshot(current, resolved.CreatorTrip, c.AdminTrips)
	}
	semanticModerationReady := resolved.ModerationEnabled && participation.SemanticModerationIngressReady()
	p := live.RoomParticipation{
		Pipeline: &participation.Pipeline{
			Factory:                 participation.NewInvocationFactory(nil),
			Quiet:                   participation.NewQuietRegistry(time.Duration(resolved.QuietMinutes) * time.Minute),
			Parser:                  participation.MentionParser{},
			Submit:                  service,
			SemanticModerationReady: semanticModerationReady,
		},
		Snapshot:       func(_ *message.Context) participation.TrustedSnapshot { return snapshot() },
		AmbientEnabled: resolved.Ambient,
		AmbientEvery:   uint64(resolved.AmbientEveryMessages),
	}
	if semanticModerationReady {
		p.SemanticCandidate = participation.SemanticModerationCandidate
	}
	if authoritative, ok := resolveEngine().(*core.EngineImpl); ok {
		if automation := factory.ComposeMessageAutomation(authoritative, c); automation != nil {
			p.Pipeline.Monitor = func(event participation.Event) { automation.Observe(context.Background(), event) }
		}
	}
	return &liveAgent{
		Service:         service,
		Participation:   p,
		DirectSubmitter: live.DirectSubmissionAdapter{Service: service, Factory: participation.NewInvocationFactory(nil), Snapshot: snapshot},
	}, nil
}
