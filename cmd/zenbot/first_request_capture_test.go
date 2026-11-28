package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/policy"
	"zenbot/internal/agent/recent"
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
			encoded, err = c.withoutNoArgumentsSentence(encoded)
			if err != nil {
				return llm.LlmResponse{}, err
			}
			out.Tools = append(out.Tools, encoded)
		}
		c.first = &out
	}
	return llm.NewLlmResponse("ok", nil, "stop"), nil
}

// withoutNoArgumentsSentence removes, from the description of one encoded
// tool definition, the sentence the runtime appends for a tool that takes no
// arguments. Every other byte of the definition is returned as encoded.
func (*firstRequestClient) withoutNoArgumentsSentence(definition json.RawMessage) (json.RawMessage, error) {
	const sentence = " This tool takes no arguments; use {}."
	var decoded struct {
		Function struct {
			Description string `json:"description"`
		} `json:"function"`
	}
	if err := json.Unmarshal(definition, &decoded); err != nil {
		return nil, err
	}
	description := decoded.Function.Description
	if !strings.Contains(description, sentence) {
		return definition, nil
	}
	before, err := json.Marshal(description)
	if err != nil {
		return nil, err
	}
	after, err := json.Marshal(strings.ReplaceAll(description, sentence, ""))
	if err != nil {
		return nil, err
	}
	const key = `"description":`
	if !bytes.Contains(definition, append([]byte(key), before...)) {
		return nil, errors.New("tool description is not encoded as json.Marshal encodes it")
	}
	return bytes.Replace(definition, append([]byte(key), before...), append([]byte(key), after...), 1), nil
}

// captureFirstRequest runs one turn through the production agent composition
// and returns the first request its model received.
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
	catalog, err := policy.NewCatalog()
	if err != nil {
		t.Fatalf("case %s: prompts: %v", c.Name, err)
	}
	agentPolicy, err := policy.New(policy.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker}, catalog)
	if err != nil {
		t.Fatalf("case %s: policy: %v", c.Name, err)
	}
	conversation, err := recent.NewLoader(repo, resolved.ContextMessageLimit)
	if err != nil {
		t.Fatalf("case %s: conversation context: %v", c.Name, err)
	}
	conversation.BotNames = func() []string { return []string{firstRequestBotNick} }
	conversation.CommandPrefixes = func() []string { return []string{"*"} }
	tools, err := newAgentTools(resolved, repo, firstRequestDirectory{}, firstRequestGateway{})
	if err != nil {
		t.Fatalf("case %s: tools: %v", c.Name, err)
	}
	agent, err := pastor.New(newPastorConfig(resolved, agentParts{Model: pastor.ModelFunc(client.Complete), Tools: tools, Policy: agentPolicy, Recent: conversation.Load}))
	if err != nil {
		t.Fatalf("case %s: agent: %v", c.Name, err)
	}
	capabilities := make([]api.Capability, 0, len(c.Capabilities))
	capabilities = append(capabilities, c.Capabilities...)
	caller, err := api.NewContextWithCapabilities(firstRequestRoom, c.Nick, c.Trip, "hash"+c.Nick, c.Whisper, firstRequestRoomUsers, capabilities, c.ModerationTarget)
	if err != nil {
		t.Fatalf("case %s: caller: %v", c.Name, err)
	}
	request, err := api.NewRequest("first-request-"+c.Name, caller, firstRequestPrompt, pastor.Mode(c.Mode), firstRequestCurrent, false)
	if err != nil {
		t.Fatalf("case %s: request: %v", c.Name, err)
	}
	if _, err := agent.Run(context.Background(), request); err != nil {
		t.Fatalf("case %s: run: %v", c.Name, err)
	}
	if client.first == nil {
		t.Fatalf("case %s: model client received no request", c.Name)
	}
	return *client.first
}
