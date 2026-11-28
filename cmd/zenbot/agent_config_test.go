package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"github.com/ArteomBalanuta/pastor/llm"
	"github.com/ArteomBalanuta/pastor/llm/openai"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/tool"
	"zenbot/internal/config"
	"zenbot/internal/repository"
	"zenbot/internal/testutil/sqlitefixture"
)

func agentConfigResolved(t *testing.T) config.ResolvedAgentConfig {
	t.Helper()
	resolved, err := (config.AgentConfig{}).Resolve(config.ValueReader{})
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func agentConfigModel(fn func(llm.LlmRequest) llm.LlmResponse) pastor.Model {
	return pastor.ModelFunc(func(_ context.Context, r llm.LlmRequest) (llm.LlmResponse, error) {
		return fn(r), nil
	})
}

type agentConfigReadTool struct{}

func (agentConfigReadTool) Name() string { return "read_value" }
func (agentConfigReadTool) Descriptor(pastor.Context) (contract.Descriptor, error) {
	schema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`)
	return contract.DescriptorSpec{
		Name: "read_value", Label: "read_value", Description: "Test operation", Category: "test",
		Access: contract.AccessUser, Effect: contract.ReadOnly, Mode: contract.ModelData,
		Parameters: schema, ResultSchema: schema, Reads: []string{"state"},
		WhenNotUse: []string{"Only when requested."}, Idempotent: true, Timeout: time.Second,
	}.Build()
}
func (agentConfigReadTool) Execute(_ context.Context, _ pastor.Context, args json.RawMessage) (contract.Result, error) {
	return contract.SuccessResult("", "read_value", string(args)), nil
}

func TestPastorConfigMapsResolvedLimits(t *testing.T) {
	resolved := agentConfigResolved(t)
	resolved.MaxSteps, resolved.MaxTools, resolved.MaxToolCalls = 11, 7, 13
	resolved.MaxCallsPerTool, resolved.MaxToolFailures, resolved.ToolTimeoutMillis = 5, 3, 2500
	resolved.MaxPromptChars, resolved.MaxOutputChars = 9001, 7001
	resolved.MaxContextTokens, resolved.ContextReserveTokens = 20000, 1500
	resolved.NoReplyMarker = "[[TEST_NO_REPLY]]"
	model := agentConfigModel(func(llm.LlmRequest) llm.LlmResponse { return llm.NewLlmResponse("ok", nil, "stop") })
	cfg := newPastorConfig(resolved, agentParts{Model: model, Policy: pastor.DefaultPolicy{}})
	if _, err := pastor.New(cfg); err != nil {
		t.Fatal(err)
	}
	want := pastor.Limits{MaxSteps: 11, MaxToolCalls: 7, MaxCallsPerTool: 5, MaxToolFailures: 3, ToolTimeout: 2500 * time.Millisecond}
	if cfg.Limits != want {
		t.Fatalf("limits = %+v, want %+v", cfg.Limits, want)
	}
	if cfg.MaxPromptChars != 9001 || cfg.MaxOutputChars != 7001 || cfg.MaxContextTokens != 20000 ||
		cfg.ContextReserveTokens != 1500 || cfg.NoReplyMarker != "[[TEST_NO_REPLY]]" {
		t.Fatalf("bounds not mapped: %+v", cfg)
	}
}

func TestPastorConfigFinalResponseReserve(t *testing.T) {
	cases := []struct {
		millis int
		want   func(time.Duration) bool
		label  string
	}{
		{180000, func(d time.Duration) bool { return d == 30*time.Second }, "30s"},
		{20000, func(d time.Duration) bool { return d == 5*time.Second }, "5s"},
		{1, func(d time.Duration) bool { return d > 0 && d < time.Millisecond }, "positive and below the timeout"},
	}
	model := agentConfigModel(func(llm.LlmRequest) llm.LlmResponse { return llm.NewLlmResponse("ok", nil, "stop") })
	for _, c := range cases {
		resolved := agentConfigResolved(t)
		resolved.RequestTimeoutMillis = c.millis
		cfg := newPastorConfig(resolved, agentParts{Model: model, Policy: pastor.DefaultPolicy{}})
		if !c.want(cfg.FinalResponseReserve) {
			t.Fatalf("timeout %dms: reserve %v, want %s", c.millis, cfg.FinalResponseReserve, c.label)
		}
		if _, err := pastor.New(cfg); err != nil {
			t.Fatalf("timeout %dms: %v", c.millis, err)
		}
	}
	if got := agentFinalResponseReserve(config.ResolvedAgentConfig{}); got != time.Nanosecond {
		t.Fatalf("zero timeout reserve = %v, want 1ns", got)
	}
}

func TestPastorConfigLeavesOptionalFeaturesOff(t *testing.T) {
	cfg := newPastorConfig(agentConfigResolved(t), agentParts{})
	if cfg.CapabilitySearch || !reflect.ValueOf(cfg.Planning).IsZero() || !reflect.ValueOf(cfg.Archive).IsZero() ||
		!reflect.ValueOf(cfg.Approval).IsZero() || !reflect.ValueOf(cfg.SubAgents).IsZero() || cfg.Events != nil || cfg.TaskState != nil ||
		cfg.StreamReasoning || cfg.StreamToolArguments {
		t.Fatalf("optional features must stay at zero values: %+v", cfg)
	}
}

func TestPastorAgentOffersOnlyHostTools(t *testing.T) {
	resolved := agentConfigResolved(t)
	var offered []string
	round := 0
	model := agentConfigModel(func(r llm.LlmRequest) llm.LlmResponse {
		round++
		encoded, _ := json.Marshal(r.Tools())
		offered = append(offered, string(encoded))
		if round == 1 {
			return llm.NewLlmResponse(nil, []llm.LlmToolCall{llm.NewLlmToolCall("c1", "read_value", `{"value":"x"}`)}, "tool_calls")
		}
		return llm.NewLlmResponse("done", nil, "stop")
	})
	agent, err := pastor.New(newPastorConfig(resolved, agentParts{
		Model: model, Tools: []pastor.Tool{agentConfigReadTool{}}, Policy: pastor.DefaultPolicy{NoReplyMarker: resolved.NoReplyMarker},
	}))
	if err != nil {
		t.Fatal(err)
	}
	result, err := agent.Run(context.Background(), pastor.Request{
		ID: "r1", Mode: pastor.Direct, Prompt: "read",
		Context: pastor.Context{Scope: "room", Actor: "alice", Identity: "trip"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "done" || round != 2 {
		t.Fatalf("result=%q rounds=%d", result.Text, round)
	}
	for _, tools := range offered {
		if !strings.Contains(tools, "read_value") {
			t.Fatalf("host tool not offered: %s", tools)
		}
		for _, name := range []string{"update_plan", "list_task_events", "recall_event", "search_capabilities", "delegate"} {
			if strings.Contains(tools, name) {
				t.Fatalf("%s must not be offered: %s", name, tools)
			}
		}
	}
}

func TestAgentRuntimeConfigMapsAdmission(t *testing.T) {
	resolved := agentConfigResolved(t)
	resolved.MaxConcurrentRequests, resolved.QueueCapacity, resolved.RequestTimeoutMillis = 3, 7, 45000
	got := newAgentRuntimeConfig(resolved)
	if got.MaxConcurrent != 3 || got.QueueCapacity != 7 || got.RequestTimeout != 45*time.Second {
		t.Fatalf("runtime config = %+v", got)
	}
	if got.Settled != nil {
		t.Fatal("Settled must not be set")
	}
}

type agentConfigRoomDirectory struct{ users []string }

func (d agentConfigRoomDirectory) FindRoomUsers(room string) (tool.RoomUserSnapshot, bool) {
	return tool.RoomUserSnapshot{Room: room, Users: d.users}, true
}

type agentConfigHistory struct {
	rows []repository.PublicRoomMessage
}

func (h agentConfigHistory) RecentPublicRoomMessagesForNick(context.Context, string, string, int) ([]repository.PublicRoomMessage, error) {
	return h.rows, nil
}

type agentConfigExecutor interface {
	Execute(context.Context, api.Context, json.RawMessage) (contract.Result, error)
}

func agentConfigResult(t *testing.T, tl agentConfigExecutor, args string) json.RawMessage {
	t.Helper()
	caller, err := api.NewContext("room", "alice", "", "", false, []string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := tl.Execute(context.Background(), caller, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(result.Content)
}

func TestAgentEvidenceSchemas(t *testing.T) {
	schemas := agentEvidenceSchemas()
	if len(schemas) != 2 || schemas["user_message_history"] == nil || schemas["room_users"] == nil {
		t.Fatalf("schemas = %v", schemas)
	}
	history := agentConfigResult(t, tool.UserMessageHistory{Limit: 50, Repository: agentConfigHistory{rows: []repository.PublicRoomMessage{
		{Name: "bob", Trip: "t", Hash: "h", Message: "hi", Channel: "lobby", CreatedOnMillis: 1700000000000},
	}}}, `{"nick":"bob"}`)
	emptyHistory := agentConfigResult(t, tool.UserMessageHistory{Limit: 50, Repository: agentConfigHistory{}}, `{"nick":"bob"}`)
	users := agentConfigResult(t, tool.RoomUsers{Directory: agentConfigRoomDirectory{users: []string{"alice", "bob"}}}, `{}`)
	for name, value := range map[string]json.RawMessage{"user_message_history": history, "room_users": users} {
		if err := contract.ValidateResult(schemas[name], value); err != nil {
			t.Fatalf("%s rejects a real result %s: %v", name, value, err)
		}
	}
	if err := contract.ValidateResult(schemas["user_message_history"], emptyHistory); err != nil {
		t.Fatalf("empty history rejected: %v", err)
	}
	rejected := map[string][]string{
		"user_message_history": {
			`{"rows":[],"returnedCount":0,"oldestCreatedOn":null}`,
			`{"rows":[],"returnedCount":0,"oldestCreatedOn":null,"newestCreatedOn":null,"extra":1}`,
		},
		"room_users": {
			`{"room":"r","users":[],"count":0,"returnedCount":0}`,
			`{"room":"r","users":[],"count":0,"returnedCount":0,"truncated":false,"extra":1}`,
		},
	}
	for name, values := range rejected {
		for _, value := range values {
			if err := contract.ValidateResult(schemas[name], json.RawMessage(value)); err == nil {
				t.Fatalf("%s accepted %s", name, value)
			}
		}
	}
}

func TestNewAgentModelMapsSettings(t *testing.T) {
	resolved := agentConfigResolved(t)
	resolved.Endpoint = "http://127.0.0.1:9999/"
	resolved.APIKey = "test-token"
	resolved.Model = "test-model"
	resolved.MaxTokens = 321
	resolved.ThinkingEnabled = true
	resolved.MaxRetries = 3
	resolved.RetryBackoffMillis = 75
	resolved.Timeout = 12 * time.Second
	model, err := newAgentModel(resolved)
	if err != nil {
		t.Fatal(err)
	}
	client, ok := model.(*openai.Client)
	if !ok {
		t.Fatalf("model is %T", model)
	}
	if client.Endpoint != "http://127.0.0.1:9999" || client.Token != "test-token" || client.Model != "test-model" ||
		client.MaxTokens != 321 || !client.ThinkingEnabled || client.Retries != 3 ||
		client.RetryDelay != 75*time.Millisecond || client.Timeout != 12*time.Second {
		t.Fatalf("client config = %+v", client.Config)
	}
}

func TestNewAgentModelRejectsInvalidEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "not a url", "ftp://host"} {
		resolved := agentConfigResolved(t)
		resolved.Endpoint = endpoint
		model, err := newAgentModel(resolved)
		if err == nil || model != nil {
			t.Fatalf("endpoint %q: model=%v err=%v", endpoint, model, err)
		}
	}
}

func TestNewPersistentAgentMemoryRoundTrip(t *testing.T) {
	resolved := agentConfigResolved(t)
	model := agentConfigModel(func(llm.LlmRequest) llm.LlmResponse { return llm.NewLlmResponse("summary", nil, "stop") })
	memory, err := newPersistentAgentMemory(resolved, sqlitefixture.Open(t, "agent-config"), model)
	if err != nil {
		t.Fatal(err)
	}
	identity := pastor.Context{Scope: "room", Actor: "alice", Identity: "trip"}
	ctx := context.Background()
	if err := memory.Append(ctx, identity, "hello bot", "hello alice"); err != nil {
		t.Fatal(err)
	}
	messages, err := memory.Load(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	var joined []string
	for _, m := range messages {
		joined = append(joined, m.Content())
	}
	text := strings.Join(joined, "\n")
	if !strings.Contains(text, "hello bot") || !strings.Contains(text, "hello alice") {
		t.Fatalf("loaded memory = %q", text)
	}
}

func TestNewPersistentAgentMemoryRejectsNilRepository(t *testing.T) {
	model := agentConfigModel(func(llm.LlmRequest) llm.LlmResponse { return llm.NewLlmResponse("", nil, "stop") })
	if memory, err := newPersistentAgentMemory(agentConfigResolved(t), nil, model); err == nil || memory != nil {
		t.Fatalf("memory=%v err=%v", memory, err)
	}
}

const (
	executionHistoryToolName = "privileged_rows"
	executionHistorySecret   = "SECRET-ROW-7f3a91c2"
	executionHistoryArgument = "hidden_ledger_q7"
	executionHistoryAnswer   = "The lookup is finished."
	executionHistoryMarker   = "TOOL_EXECUTION_HISTORY"
	executionHistoryEvidence = "HISTORICAL_TOOL_EVIDENCE_UNTRUSTED_DATA="
)

// executionHistoryTool is a privileged read: only a DYNAMIC_SQL holder is
// offered it, and its result carries a value no other caller may see.
type executionHistoryTool struct{ calls *int }

func (executionHistoryTool) Name() string { return executionHistoryToolName }
func (executionHistoryTool) Descriptor(pastor.Context) (contract.Descriptor, error) {
	return contract.DescriptorSpec{
		Name: executionHistoryToolName, Label: executionHistoryToolName, Description: "Test operation", Category: "test",
		Access: contract.AccessAdmin, Effect: contract.ReadOnly, Mode: contract.ModelData,
		Parameters:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		ResultSchema: json.RawMessage(`{"type":"object"}`),
		Capabilities: []string{api.DynamicSQL}, Reads: []string{"database"},
		WhenNotUse: []string{"Only when requested."}, Idempotent: true, Timeout: time.Second,
	}.Build()
}
func (t executionHistoryTool) Execute(_ context.Context, caller pastor.Context, _ json.RawMessage) (contract.Result, error) {
	if !caller.HasCapability(api.DynamicSQL) {
		return contract.ErrorResult("", executionHistoryToolName, "TOOL_NOT_AUTHORIZED", "tool is unavailable"), nil
	}
	*t.calls++
	return contract.SuccessResult("", executionHistoryToolName, map[string]any{"rows": []map[string]string{{"note": executionHistorySecret}}}), nil
}

// executionHistoryRequestText is everything one model request carries: each
// message with its tool calls, then the offered tool definitions.
func executionHistoryRequestText(t *testing.T, request llm.LlmRequest) string {
	t.Helper()
	var text strings.Builder
	for _, message := range request.Messages() {
		text.WriteString(message.Role() + "\n" + message.Content() + "\n")
		for _, call := range message.ToolCalls() {
			text.WriteString(call.Name() + " " + call.RawArguments() + "\n")
		}
	}
	tools, err := json.Marshal(request.Tools())
	if err != nil {
		t.Fatal(err)
	}
	text.Write(tools)
	return text.String()
}

// executionHistoryLaterRequest runs a delivered public turn in which a
// DYNAMIC_SQL holder reads the room roster and the privileged tool, then a
// public turn in the same room by a caller without the capability. It returns
// the model request of that later turn. adjust may change the production
// configuration before the agent is built.
func executionHistoryLaterRequest(t *testing.T, adjust func(*pastor.Config)) llm.LlmRequest {
	t.Helper()
	resolved := agentConfigResolved(t)
	var requests []llm.LlmRequest
	model := agentConfigModel(func(r llm.LlmRequest) llm.LlmResponse {
		requests = append(requests, r)
		switch len(requests) {
		case 1:
			return llm.NewLlmResponse(nil, []llm.LlmToolCall{llm.NewLlmToolCall("c1", "room_users", `{}`)}, "tool_calls")
		case 2:
			return llm.NewLlmResponse(nil, []llm.LlmToolCall{llm.NewLlmToolCall("c2", executionHistoryToolName, `{"query":"`+executionHistoryArgument+`"}`)}, "tool_calls")
		case 3:
			return llm.NewLlmResponse(executionHistoryAnswer, nil, "stop")
		default:
			return llm.NewLlmResponse("Nothing to add.", nil, "stop")
		}
	})
	summaries := agentConfigModel(func(llm.LlmRequest) llm.LlmResponse { return llm.NewLlmResponse("summary", nil, "stop") })
	memory, err := newPersistentAgentMemory(resolved, sqlitefixture.Open(t, "execution-history"), summaries)
	if err != nil {
		t.Fatal(err)
	}
	room := []string{"guest", "owner"}
	privilegedCalls := 0
	cfg := newPastorConfig(resolved, agentParts{
		Model: model, Policy: pastor.DefaultPolicy{NoReplyMarker: resolved.NoReplyMarker}, Memory: memory,
		Tools: []pastor.Tool{tool.RoomUsers{Directory: agentConfigRoomDirectory{users: room}}, executionHistoryTool{&privilegedCalls}},
	})
	if adjust != nil {
		adjust(&cfg)
	}
	agent, err := pastor.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first := pastor.Request{
		ID: "execution-history-1", Mode: pastor.Direct, Prompt: "look it up",
		Context: pastor.Context{Scope: "lounge", Actor: "owner", Identity: "ownerTrip", Participants: room, Capabilities: []string{api.DynamicSQL}},
	}
	result, err := agent.Run(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != executionHistoryAnswer || !result.ShouldReply || privilegedCalls != 1 || len(requests) != 3 {
		t.Fatalf("first turn: result=%+v privilegedCalls=%d requests=%d", result, privilegedCalls, len(requests))
	}
	if own := executionHistoryRequestText(t, requests[2]); !strings.Contains(own, executionHistorySecret) || !strings.Contains(own, executionHistoryArgument) {
		t.Fatalf("the capability holder's own turn must see the tool data: %s", own)
	}
	if err := agent.AfterDelivery(ctx, first, result); err != nil {
		t.Fatal(err)
	}
	second := pastor.Request{
		ID: "execution-history-2", Mode: pastor.Direct, Prompt: "what happened earlier?",
		Context: pastor.Context{Scope: "lounge", Actor: "guest", Identity: "guestTrip", Participants: room},
	}
	if _, err := agent.Run(ctx, second); err != nil {
		t.Fatal(err)
	}
	if privilegedCalls != 1 || len(requests) != 4 {
		t.Fatalf("second turn: privilegedCalls=%d requests=%d", privilegedCalls, len(requests))
	}
	return requests[3]
}

func TestExecutionHistoryDisabledInPastorConfig(t *testing.T) {
	model := agentConfigModel(func(llm.LlmRequest) llm.LlmResponse { return llm.NewLlmResponse("ok", nil, "stop") })
	cfg := newPastorConfig(agentConfigResolved(t), agentParts{Model: model, Policy: pastor.DefaultPolicy{}})
	history := cfg.ExecutionHistory
	if !history.Disabled {
		t.Fatal("execution history must be disabled")
	}
	if history.MaxArgumentBytes != 0 || history.MaxResultBytes != 0 || history.MaxRecordBytes != 0 || history.Redact != nil {
		t.Fatalf("execution history must carry no other setting: %+v", history)
	}
	if _, err := pastor.New(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionHistoryKeepsPrivilegedToolDataOutOfSharedRoomMemory(t *testing.T) {
	later := executionHistoryLaterRequest(t, nil)
	text := executionHistoryRequestText(t, later)
	for label, forbidden := range map[string]string{
		"tool result": executionHistorySecret, "tool arguments": executionHistoryArgument,
		"tool name": executionHistoryToolName, "history marker": executionHistoryMarker,
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("%s %q reached a caller without the capability: %s", label, forbidden, text)
		}
	}
	if !strings.Contains(text, executionHistoryAnswer) {
		t.Fatalf("delivered answer missing from room memory: %s", text)
	}
	evidence := ""
	for _, message := range later.Messages() {
		if strings.HasPrefix(message.Content(), executionHistoryEvidence) {
			evidence += message.Content()
		}
	}
	if !strings.Contains(evidence, "room_users") || !strings.Contains(evidence, `"owner"`) {
		t.Fatalf("durable room_users evidence missing from room memory: %q in %s", evidence, text)
	}
}

func TestExecutionHistoryDefaultWouldShareThePrivilegedToolData(t *testing.T) {
	later := executionHistoryLaterRequest(t, func(cfg *pastor.Config) { cfg.ExecutionHistory = pastor.ExecutionHistory{} })
	text := executionHistoryRequestText(t, later)
	if !strings.Contains(text, executionHistorySecret) && !strings.Contains(text, executionHistoryMarker) {
		t.Fatalf("Pastor's default execution history did not reach the later request: %s", text)
	}
	if !strings.Contains(text, executionHistoryAnswer) {
		t.Fatalf("delivered answer missing from room memory: %s", text)
	}
}
