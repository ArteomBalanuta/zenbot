package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"zenbot/internal/agent/assemble"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/live"
	"zenbot/internal/agent/llm"
	"zenbot/internal/agent/llm/openai"
	"zenbot/internal/agent/observability"
	"zenbot/internal/agent/participation"
	"zenbot/internal/agent/prompt"
	"zenbot/internal/agent/runtime"
	"zenbot/internal/agent/tool"
	"zenbot/internal/agent/turn"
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
	repository.AgentMemoryRepository
	repository.AgentToolEvidenceRepository
	repository.AgentMemorySummaryRepository
}

func newAgentMemory(resolved config.ResolvedAgentConfig, db agentRepositories, client llm.LlmClient) (*turn.TurnMemory, error) {
	compactor := &turn.MemoryCompactor{Summarizer: live.ModelConversationSummarizer{Client: client, MaxOutputChars: resolved.MemorySummaryMaxChars}}
	memory, err := turn.NewTurnMemory(live.PersistentMemoryStore{
		Repository:             db,
		ToolEvidenceRepository: db,
		Turns:                  resolved.MemoryTurns,
		TTL:                    resolved.MemoryTTL,
		Compactor:              compactor,
		RawTurnLimit:           resolved.MemoryRawTurns,
	})
	if err != nil {
		return nil, err
	}
	return &memory, nil
}

func outputFinalizer(resolved config.ResolvedAgentConfig) (live.OutputFinalizer, error) {
	return live.NewOutputFinalizer(resolved.NoReplyMarker, resolved.MaxOutputChars)
}

func newAgentToolLoop(resolved config.ResolvedAgentConfig, db repository.AgentUserMessageHistoryRepository, assembler *assemble.Assembler, catalog *prompt.Catalog, client llm.LlmClient, directory tool.RoomUserDirectory, gateway commandgateway.Gateway) (*live.ToolLoop, error) {
	if db == nil || assembler == nil || catalog == nil || client == nil || directory == nil || gateway == nil {
		return nil, fmt.Errorf("agent tool composition is incomplete")
	}
	if err := commandcatalog.ValidateAgentContracts(); err != nil {
		return nil, fmt.Errorf("agent command catalog: %w", err)
	}
	baseTools := []tool.Tool{
		tool.UserMessageHistory{Repository: db, Limit: tool.MaxUserMessageHistory},
		tool.RoomUsers{Directory: directory},
	}
	allowed := []string{"user_message_history", "room_users"}
	tools := baseTools
	for _, definition := range commandcatalog.AgentEntries() {
		commandTool := tool.SaturnCommand{Definition: definition, Gateway: gateway}
		tools = append(tools, commandTool)
		allowed = append(allowed, commandTool.Name())
	}
	if resolved.SQL.Enabled {
		queries, okQueries := db.(repository.AgentNamedQueryRepository)
		schema, okSchema := db.(repository.AgentSchemaRepository)
		sqlRepo, okSQL := db.(repository.AgentSQLRepository)
		if !okQueries || !okSchema || !okSQL {
			return nil, fmt.Errorf("agent SQL repository composition is incomplete")
		}
		tools = append(tools, tool.DatabaseQuery{Repository: queries}, tool.DatabaseSchema{Repository: schema, Enabled: true}, tool.DatabaseSQL{Schema: schema, Repository: sqlRepo, Config: resolved.SQL})
		allowed = append(allowed, "database_query", "database_schema", "database_sql")
	}
	return live.NewRegistryToolLoop(assembler, client, tools, allowed, turn.ExecutionLimits{
		MaxSteps:        resolved.MaxSteps,
		MaxToolCalls:    resolved.MaxTools,
		MaxCallsPerTool: resolved.MaxCallsPerTool,
		MaxToolFailures: resolved.MaxToolFailures,
		ToolTimeout:     time.Duration(resolved.ToolTimeoutMillis) * time.Millisecond,
	})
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

func newAgentFailureSink(resolveEngine func() common.Engine) runtime.FailureSink {
	return runtime.FailureSinkFunc(func(ctx context.Context, inv runtime.Invocation, cause error) {
		if ctx.Err() != nil {
			return
		}
		observability.Error(ctx, "agent.failure_reply.started", cause)
		current := resolveEngine()
		if current == nil {
			observability.Error(ctx, "agent.failure_reply.failed", fmt.Errorf("current master is not constructed"))
			return
		}
		if _, err := current.SendChatMessage(inv.Context().Nick(), live.FailureReply(cause), inv.Context().Whisper()); err != nil {
			observability.Error(ctx, "agent.failure_reply.failed", err)
			return
		}
		observability.Info(ctx, "agent.failure_reply.completed")
	})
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
	conversationContext, err := live.NewRepositoryConversationContextProvider(conversationRepository, resolved.ContextMessageLimit)
	if err != nil {
		return nil, fmt.Errorf("agent conversation context: %w", err)
	}
	conversationContext.BotNames = func() []string {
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
	conversationContext.CommandPrefixes = func() []string { return common.CommandPrefixes(resolveEngine()) }
	client, err := openai.New(openai.Config{Endpoint: resolved.Endpoint, Token: resolved.APIKey, Model: resolved.Model, MaxTokens: resolved.MaxTokens, ThinkingEnabled: resolved.ThinkingEnabled, MaxRetries: resolved.MaxRetries, RetryDelay: time.Duration(resolved.RetryBackoffMillis) * time.Millisecond, Timeout: resolved.Timeout}, nil)
	if err != nil {
		return nil, fmt.Errorf("agent provider: %w", err)
	}
	memory, err := newAgentMemory(resolved, conversationRepository, client)
	if err != nil {
		return nil, fmt.Errorf("agent memory: %w", err)
	}
	catalog, err := prompt.NewCatalog(nil)
	if err != nil {
		return nil, fmt.Errorf("agent prompts: %w", err)
	}
	assembler, err := assemble.New(assemble.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker, MaxPromptChars: resolved.MaxPromptChars, MaxContextTokens: resolved.MaxContextTokens, ContextReserveTokens: resolved.ContextReserveTokens}, catalog)
	if err != nil {
		return nil, fmt.Errorf("agent assembler: %w", err)
	}
	toolLoop, err := newAgentToolLoop(resolved, conversationRepository, assembler, catalog, client, directory, command.NewResolvingAgentCommandGateway(resolveAgentCommandEngine(resolveEngine)))
	if err != nil {
		return nil, fmt.Errorf("agent history tool: %w", err)
	}
	sink := runtime.SinkFunc(func(ctx context.Context, inv runtime.Invocation, result runtime.Result) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := resolveEngine()
		if current == nil {
			return fmt.Errorf("current master is not constructed")
		}
		_, err := current.SendChatMessage(inv.Context().Nick(), "\n"+result.Text(), inv.Context().Whisper())
		return err
	})
	failure := newAgentFailureSink(resolveEngine)
	finalizer, err := outputFinalizer(resolved)
	if err != nil {
		return nil, fmt.Errorf("agent output finalizer: %w", err)
	}
	rt, err := runtime.NewWithFailureSink(runtime.Config{MaxConcurrent: resolved.MaxConcurrentRequests, QueueCapacity: resolved.QueueCapacity, RequestTimeout: time.Duration(resolved.RequestTimeoutMillis) * time.Millisecond}, live.Runner{Assembler: assembler, Client: client, Finalizer: finalizer, ConversationContext: conversationContext, ToolLoop: toolLoop, Memory: memory}, sink, failure)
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

func directAgentInvoker(c *config.Config, engine common.Engine, conversationRepository agentRepositories, directory tool.RoomUserDirectory) (command.DirectAgentInvoker, error) {
	if c == nil {
		return nil, fmt.Errorf("application config is nil")
	}
	resolved, err := c.Agent.Resolve(config.ValueReader{Environment: environmentValues()})
	if err != nil {
		return nil, fmt.Errorf("agent configuration: %w", err)
	}
	if !resolved.Enabled {
		return nil, nil
	}
	if engine == nil {
		return nil, fmt.Errorf("agent command gateway engine is incomplete")
	}
	if directory == nil {
		return nil, fmt.Errorf("agent room directory is incomplete")
	}
	conversationContext, err := live.NewRepositoryConversationContextProvider(conversationRepository, resolved.ContextMessageLimit)
	if err != nil {
		return nil, fmt.Errorf("agent conversation context: %w", err)
	}
	client, err := openai.New(openai.Config{Endpoint: resolved.Endpoint, Token: resolved.APIKey, Model: resolved.Model, MaxTokens: resolved.MaxTokens, ThinkingEnabled: resolved.ThinkingEnabled, MaxRetries: resolved.MaxRetries, RetryDelay: time.Duration(resolved.RetryBackoffMillis) * time.Millisecond, Timeout: resolved.Timeout}, nil)
	if err != nil {
		return nil, fmt.Errorf("agent provider: %w", err)
	}
	memory, err := newAgentMemory(resolved, conversationRepository, client)
	if err != nil {
		return nil, fmt.Errorf("agent memory: %w", err)
	}
	catalog, err := prompt.NewCatalog(nil)
	if err != nil {
		return nil, fmt.Errorf("agent prompts: %w", err)
	}
	assembler, err := assemble.New(assemble.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker, MaxPromptChars: resolved.MaxPromptChars, MaxContextTokens: resolved.MaxContextTokens, ContextReserveTokens: resolved.ContextReserveTokens}, catalog)
	if err != nil {
		return nil, fmt.Errorf("agent assembler: %w", err)
	}
	toolLoop, err := newAgentToolLoop(resolved, conversationRepository, assembler, catalog, client, directory, command.NewAgentCommandGateway(engine))
	if err != nil {
		return nil, fmt.Errorf("agent history tool: %w", err)
	}
	finalizer, err := outputFinalizer(resolved)
	if err != nil {
		return nil, fmt.Errorf("agent output finalizer: %w", err)
	}
	return live.DirectInvoker{Assembler: assembler, Client: client, ConversationContext: conversationContext, ToolLoop: toolLoop, Finalizer: finalizer, Memory: memory}, nil
}
