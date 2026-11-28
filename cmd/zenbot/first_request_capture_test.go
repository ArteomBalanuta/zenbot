package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"zenbot/internal/agent/api"
	"zenbot/internal/agent/assemble"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/live"
	"zenbot/internal/agent/llm"
	"zenbot/internal/agent/prompt"
	"zenbot/internal/agent/runtime"
	"zenbot/internal/agent/tool"
	"zenbot/internal/config"
	"zenbot/internal/repository"
)

type firstRequestRepository struct{}

func (firstRequestRepository) RecentPublicRoomMessages(context.Context, string, int) ([]repository.PublicRoomMessage, error) {
	return []repository.PublicRoomMessage{
		{Name: "bob", Trip: "BobTrp", Hash: "hashbob", Message: "morning everyone", Channel: firstRequestRoom, CreatedOnMillis: 1700000000000},
		{Name: "alice", Trip: "UsEr01", Hash: "hashali", Message: "anyone seen the release notes?", Channel: firstRequestRoom, CreatedOnMillis: 1700000060000},
		{Name: "bob", Trip: "BobTrp", Hash: "hashbob", Message: "they are in the wiki", Channel: firstRequestRoom, CreatedOnMillis: 1700000120000},
	}, nil
}
func (firstRequestRepository) RecentPublicRoomMessagesForNick(context.Context, string, string, int) ([]repository.PublicRoomMessage, error) {
	return nil, nil
}
func (firstRequestRepository) ExecuteAgentQuery(context.Context, string, json.RawMessage, string, string) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (firstRequestRepository) DescribeAgentSchema(context.Context) (repository.AgentDatabaseSchema, error) {
	return repository.AgentDatabaseSchema{}, nil
}
func (firstRequestRepository) ExecuteAgentSQL(context.Context, string, int, int, int, int) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

type firstRequestDirectory struct{}

func (firstRequestDirectory) FindRoomUsers(room string) (tool.RoomUserSnapshot, bool) {
	return tool.RoomUserSnapshot{Room: room, Users: append([]string(nil), firstRequestRoomUsers...)}, true
}

type firstRequestGateway struct{}

func (firstRequestGateway) Execute(context.Context, api.Context, string, string) (commandgateway.Execution, error) {
	return commandgateway.Execution{Status: commandgateway.OutcomeSucceeded, Messages: []string{"ok"}}, nil
}

// firstRequestClient records the first request and answers "ok".
type firstRequestClient struct {
	mu    sync.Mutex
	first *firstRequest
}

func (c *firstRequestClient) Complete(_ context.Context, r llm.LlmRequest) (llm.LlmResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.first == nil {
		out := firstRequest{Messages: []firstRequestMessage{}, Tools: []json.RawMessage{}}
		for _, m := range r.Messages() {
			out.Messages = append(out.Messages, firstRequestMessage{Role: m.Role(), Content: m.Content()})
		}
		for _, definition := range r.Tools() {
			encoded, err := json.Marshal(definition)
			if err != nil {
				return llm.LlmResponse{}, err
			}
			out.Tools = append(out.Tools, encoded)
		}
		c.first = &out
	}
	return llm.NewLlmResponse("ok", nil, "stop"), nil
}

// captureFirstRequest runs one turn through the current runtime and returns the
// first request its model client received.
func captureFirstRequest(t *testing.T, c firstRequestCase) firstRequest {
	t.Helper()
	cfg := config.AgentConfig{Enabled: true, Endpoint: "http://127.0.0.1:1", Model: "test", CreatorTrip: firstRequestCreatorTrip, NoReplyMarker: firstRequestNoReply}
	cfg.SQL.Enabled = c.SQLEnabled
	resolved, err := cfg.Resolve(config.ValueReader{Environment: map[string]string{}})
	if err != nil {
		t.Fatalf("case %s: resolve agent config: %v", c.Name, err)
	}
	repo := firstRequestRepository{}
	client := &firstRequestClient{}
	catalog, err := prompt.NewCatalog(nil)
	if err != nil {
		t.Fatalf("case %s: prompts: %v", c.Name, err)
	}
	assembler, err := assemble.New(assemble.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker, MaxPromptChars: resolved.MaxPromptChars, MaxContextTokens: resolved.MaxContextTokens, ContextReserveTokens: resolved.ContextReserveTokens}, catalog)
	if err != nil {
		t.Fatalf("case %s: assembler: %v", c.Name, err)
	}
	loop, err := newAgentToolLoop(resolved, repo, assembler, catalog, client, firstRequestDirectory{}, firstRequestGateway{})
	if err != nil {
		t.Fatalf("case %s: tool loop: %v", c.Name, err)
	}
	conversation, err := live.NewRepositoryConversationContextProvider(repo, resolved.ContextMessageLimit)
	if err != nil {
		t.Fatalf("case %s: conversation context: %v", c.Name, err)
	}
	conversation.BotNames = func() []string { return []string{firstRequestBotNick} }
	conversation.CommandPrefixes = func() []string { return []string{"*"} }
	finalizer, err := outputFinalizer(resolved)
	if err != nil {
		t.Fatalf("case %s: finalizer: %v", c.Name, err)
	}
	capabilities := make([]runtime.Capability, 0, len(c.Capabilities))
	for _, name := range c.Capabilities {
		capabilities = append(capabilities, runtime.Capability(name))
	}
	caller := runtime.NewContextWithCapabilities(firstRequestRoom, c.Nick, c.Trip, "hash"+c.Nick, c.Whisper, firstRequestRoomUsers, capabilities, c.ModerationTarget)
	invocation := runtime.NewInvocation("first-request-"+c.Name, caller, firstRequestPrompt, runtime.Mode(c.Mode), firstRequestCurrent, false)
	runner := live.Runner{Assembler: assembler, Client: client, Finalizer: finalizer, ConversationContext: conversation, ToolLoop: loop}
	if _, err := runner.Run(context.Background(), invocation); err != nil {
		t.Fatalf("case %s: run: %v", c.Name, err)
	}
	if client.first == nil {
		t.Fatalf("case %s: model client received no request", c.Name)
	}
	return *client.first
}
