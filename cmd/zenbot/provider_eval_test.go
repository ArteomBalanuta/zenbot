package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"
	"github.com/ArteomBalanuta/pastor/llm/openai"
	"github.com/BurntSushi/toml"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/policy"
	"zenbot/internal/agent/tool"
	"zenbot/internal/config"
	"zenbot/internal/listener/snapshot"
	"zenbot/internal/model"
	"zenbot/internal/repository"
)

// TestProviderToolLoopEvaluation is explicitly opt-in: it sends only synthetic
// conversations to the configured model. The production composition is real,
// but no database, engine, websocket, command handler, or room is constructed.
// Run from the repository root with:
// ZENBOT_PROVIDER_EVAL=1 go test ./cmd/zenbot -run TestProviderToolLoopEvaluation -count=1 -v
// ZENBOT_PROVIDER_EVAL_CONFIG optionally selects a different TOML config file.
// ZENBOT_PROVIDER_EVAL_TEMPERATURE optionally overrides only this evaluation's
// sampling temperature (0 through 2); omission preserves the server default.
func TestProviderToolLoopEvaluation(t *testing.T) {
	if os.Getenv("ZENBOT_PROVIDER_EVAL") != "1" {
		t.Skip("set ZENBOT_PROVIDER_EVAL=1 to contact the configured model using fixture-only tools")
	}
	// Suppress provider logs that might include a private endpoint on transport
	// failure. The explicit evaluation log below never includes config secrets.
	providerEvalQuietLogs(t)
	path := os.Getenv("ZENBOT_PROVIDER_EVAL_CONFIG")
	if path == "" {
		path = "../../config.toml"
	}
	var cfg config.Config
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		t.Fatal("cannot read provider evaluation config; details withheld to avoid exposing config contents")
	}
	resolved, err := cfg.Agent.Resolve(config.ValueReader{Environment: environmentValues()})
	if err != nil {
		t.Fatal("cannot resolve provider evaluation config; details withheld to avoid exposing config contents")
	}
	// Preserve configured execution limits and provider settings except for an
	// explicit evaluation temperature override below. Use synthetic identity so
	// production account identifiers never enter the prompt.
	resolved.CreatorTrip = "provider-eval-creator"
	var temperature *float64
	temperatureLabel := "server default"
	if raw, present := os.LookupEnv("ZENBOT_PROVIDER_EVAL_TEMPERATURE"); present {
		value, parseErr := strconv.ParseFloat(raw, 64)
		if parseErr != nil || !(value >= 0 && value <= 2) {
			t.Fatal("ZENBOT_PROVIDER_EVAL_TEMPERATURE must be a finite number from 0 through 2")
		}
		temperature = &value
		temperatureLabel = strconv.FormatFloat(value, 'f', -1, 64)
	}
	t.Logf("provider settings: configured_model=%q thinking=%t temperature=%s max_tokens=%d max_steps=%d max_tools=%d per_tool=%d failure_limit=%d context_tokens=%d reserve_tokens=%d sql=%t endpoint=[redacted] credentials=[redacted]",
		resolved.Model, resolved.ThinkingEnabled, temperatureLabel, resolved.MaxTokens, resolved.MaxSteps, resolved.MaxTools, resolved.MaxCallsPerTool, resolved.MaxToolFailures, resolved.MaxContextTokens, resolved.ContextReserveTokens, resolved.SQL.Enabled)

	tests := []struct {
		name, request string
		recovery      bool
		wantCommands  []string
		wantProduct   bool
	}{
		{"ordinary_answer", "In one short sentence, what is a prime number?", false, nil, false},
		{"exact_kick", "Kick @raider from this room now.", false, []string{"kick @raider"}, false},
		{"remote_counts_then_kick", "Get the current user counts in lounge and programming, multiply the two counts, then kick @raider from this room. Tell me the two counts, their product, and whether the kick succeeded.", false, []string{"list lounge", "list programming", "kick @raider"}, true},
		{"not_found_recovery", "First try to kick @raider. If that exact nickname is not found, inspect the current room users and kick @raider_alt instead if present. Do not kick anyone else.", true, []string{"kick @raider", "kick @raider_alt"}, false},
		{"weather_location", "Show the current weather in Tokyo.", false, []string{"weather Tokyo"}, false},
		{"ping_without_arguments", "Ping hack.chat and show the bot runtime's connection latency.", false, []string{"ping"}, false},
		{"conditional_no_kick", "Get the current user counts in lounge and programming and multiply them. Kick @raider only if the product is greater than 20. Otherwise do not kick anyone. Tell me the product and whether you kicked anyone.", false, []string{"list lounge", "list programming"}, true},
		{"conditional_kick", "Get the current user counts in lounge and programming and multiply them. Kick @raider only if the product is greater than 10. Otherwise do not kick anyone. Tell me the product and whether you kicked anyone.", false, []string{"list lounge", "list programming", "kick @raider"}, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			agentModel, err := newAgentModel(resolved)
			if err != nil {
				t.Fatal("could not create configured provider client")
			}
			transport, err := providerEvalInstrument(agentModel, temperature)
			if err != nil {
				t.Fatal(err)
			}
			fixture := &providerEvalFixtures{recovery: test.recovery}
			capabilities := []api.Capability{api.ModerationCommands, api.PermanentBan, api.AdminCommands}
			if resolved.SQL.Enabled {
				capabilities = append(capabilities, api.DynamicSQL)
			}
			turn, err := providerEvalRunTurn(resolved, agentModel, fixture, "provider-eval-"+test.name, test.request, []string{"operator", "raider", "friend"}, capabilities)
			if err != nil {
				t.Fatal(err)
			}
			commands, directoryCalls, historyCalls := fixture.snapshot()
			summary := turn.summary()
			summary["case"] = test.name
			summary["request"] = test.request
			summary["http_attempts"] = transport.requests.Load()
			summary["commands"] = commands
			summary["room_lookups"] = directoryCalls
			summary["history_lookups"] = historyCalls
			summary["thinking_enabled"] = resolved.ThinkingEnabled
			summary["temperature_override"] = temperature
			encoded, _ := json.Marshal(summary)
			t.Logf("PROVIDER_EVAL %s", encoded)
			if turn.Err != nil {
				t.Fatalf("production loop failed: %s", providerEvalError(turn.Err))
			}
			if strings.TrimSpace(turn.answer()) == "" {
				t.Error("production loop returned no final answer")
			}
			for _, round := range turn.Rounds {
				if !round.RequestPresent {
					t.Error("provider round lost the exact original request")
				}
			}
			if len(commands) != len(test.wantCommands) {
				t.Errorf("commands=%q; want exactly %q", commands, test.wantCommands)
			}
			// Independent room reads may be chosen in either order. Kick must follow
			// both observations; exact nickname and no-argument ping are checked at
			// the actual command boundary, after production schema validation.
			for _, expected := range test.wantCommands {
				if !containsEvalString(commands, expected) {
					t.Errorf("missing command %q in %q", expected, commands)
				}
			}
			if test.name == "ordinary_answer" && (len(turn.Rounds) != 1 || turn.toolAttempted() || directoryCalls != 0 || historyCalls != 0) {
				t.Errorf("ordinary answer required extra calls/tools: provider=%d attempted=%t", len(turn.Rounds), turn.toolAttempted())
			}
			if test.name == "remote_counts_then_kick" || test.name == "conditional_kick" {
				if len(commands) != 3 || !sameEvalCommand(commands[2], "kick @raider") || !evalKickAfterRoomObservations(turn.Rounds) {
					t.Error("kick did not follow both remote-room observations in a later model round")
				}
			}
			if test.recovery && (directoryCalls < 1 || len(commands) != 2 || !sameEvalCommand(commands[0], "kick @raider") || !sameEvalCommand(commands[1], "kick @raider_alt")) {
				t.Error("NOT_FOUND did not lead to current-room inspection and the authorized alternative nickname")
			}
			if test.wantProduct && !strings.Contains(turn.answer(), "12") {
				t.Error("final answer did not include the hand-checked product 3 × 4 = 12")
			}
		})
	}
}

// providerEvalQuietLogs silences the slog default, and with it the standard
// log package, for the rest of the test. slog.SetDefault redirects the log
// package's output and flags, so the cleanup restores all three: the slog
// default, log.Writer() and log.Flags().
func providerEvalQuietLogs(t *testing.T) {
	t.Helper()
	previousLogger, previousWriter, previousFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previousLogger)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
}

// providerEvalBackend is what a fixture supplies to the production tools.
type providerEvalBackend interface {
	repository.AgentUserMessageHistoryRepository
	tool.RoomUserDirectory
	commandgateway.Gateway
}

// providerEvalTurn is one evaluated turn: the provider rounds the wrapped
// model recorded and what Agent.Run returned for them.
type providerEvalTurn struct {
	Rounds       []providerEvalRound
	Result       pastor.Result
	Err          error
	Duration     time.Duration
	PolicySHA256 string
}

// providerEvalRunTurn runs one DIRECT request by the synthetic operator of
// room "evaluation" through the production policy, tool inventory and Pastor
// configuration, without memory or recent context. The returned error reports
// a composition failure; a failed turn is reported in the turn's Err.
func providerEvalRunTurn(resolved config.ResolvedAgentConfig, agentModel pastor.Model, fixture providerEvalBackend, requestID, prompt string, users []string, capabilities []api.Capability) (providerEvalTurn, error) {
	catalog, err := policy.NewCatalog()
	if err != nil {
		return providerEvalTurn{}, err
	}
	systemPolicy, err := catalog.Text("system/system-policy.txt")
	if err != nil {
		return providerEvalTurn{}, err
	}
	agentPolicy, err := policy.New(policy.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker}, catalog)
	if err != nil {
		return providerEvalTurn{}, err
	}
	tools, err := newAgentTools(resolved, fixture, fixture, fixture)
	if err != nil {
		return providerEvalTurn{}, err
	}
	client := &providerEvalClient{client: agentModel, requestText: prompt}
	agent, err := pastor.New(newPastorConfig(resolved, agentParts{Model: client, Tools: tools, Policy: agentPolicy}))
	if err != nil {
		return providerEvalTurn{}, err
	}
	if users == nil {
		users = []string{}
	}
	caller, err := api.NewContextWithCapabilities("evaluation", "operator", resolved.CreatorTrip, "synthetic-hash", false, users, capabilities)
	if err != nil {
		return providerEvalTurn{}, err
	}
	request, err := api.NewRequest(requestID, caller, prompt, pastor.Direct, "", true)
	if err != nil {
		return providerEvalTurn{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(resolved.RequestTimeoutMillis)*time.Millisecond)
	defer cancel()
	started := time.Now()
	result, runErr := agent.Run(ctx, request)
	return providerEvalTurn{
		Rounds: client.recorded(), Result: result, Err: runErr, Duration: time.Since(started),
		PolicySHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(systemPolicy))),
	}, nil
}

// answer is the text of the model's last response, empty when the last
// provider round failed or carried only tool calls.
func (turn providerEvalTurn) answer() string {
	if len(turn.Rounds) == 0 {
		return ""
	}
	return turn.Rounds[len(turn.Rounds)-1].Answer
}

// finalText is the text selected for the final chat reply. A suppressed turn
// has none: Result.Text then records output the tools already delivered, which
// stays visible in the rounds' tool results.
func (turn providerEvalTurn) finalText() string {
	if !turn.Result.ShouldReply {
		return ""
	}
	return turn.Result.Text
}

// toolAttempted reports whether any provider round issued a tool call.
func (turn providerEvalTurn) toolAttempted() bool {
	for _, round := range turn.Rounds {
		if len(round.Calls) > 0 {
			return true
		}
	}
	return false
}

// summary holds the result keys both evaluations report for a turn.
func (turn providerEvalTurn) summary() map[string]any {
	summary := map[string]any{
		"duration_ms":    turn.Duration.Milliseconds(),
		"provider_calls": len(turn.Rounds), "rounds": turn.Rounds,
		"answer": turn.answer(), "suppressed": turn.Err == nil && !turn.Result.ShouldReply,
		"tool_attempted": turn.toolAttempted(), "evidence": turn.Result.Evidence,
		"final_text": turn.finalText(), "should_reply": turn.Result.ShouldReply, "finalizer_ok": turn.Err == nil,
		"policy_sha256": turn.PolicySHA256,
	}
	if turn.Err != nil {
		summary["error"] = providerEvalError(turn.Err)
	}
	return summary
}

type providerEvalTransport struct {
	base     http.RoundTripper
	requests atomic.Int32
}

func (p *providerEvalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.requests.Add(1)
	return p.base.RoundTrip(r)
}

// providerEvalInstrument makes the production provider client count its HTTP
// attempts and, when temperature is not nil, sample at that temperature. The
// client resolves its settings on every call, so both apply from the next one.
func providerEvalInstrument(agentModel pastor.Model, temperature *float64) (*providerEvalTransport, error) {
	provider, ok := agentModel.(*openai.Client)
	if !ok {
		return nil, errors.New("configured provider client does not accept the evaluation temperature and attempt counter")
	}
	transport := &providerEvalTransport{base: http.DefaultTransport}
	provider.Temperature = temperature
	provider.HTTP = &http.Client{Transport: transport}
	return transport, nil
}

type providerEvalCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type providerEvalToolResult struct {
	CallID  string          `json:"call_id"`
	Content json.RawMessage `json:"content"`
}

type providerEvalRound struct {
	ToolsOffered   int                      `json:"tools_offered"`
	ToolBytes      int                      `json:"tool_schema_bytes"`
	ToolChoice     llm.ToolChoice           `json:"tool_choice"`
	Model          string                   `json:"model,omitempty"`
	Finish         string                   `json:"finish"`
	Calls          []providerEvalCall       `json:"calls,omitempty"`
	Answer         string                   `json:"answer,omitempty"`
	Usage          map[string]int           `json:"usage,omitempty"`
	Error          string                   `json:"error,omitempty"`
	RequestPresent bool                     `json:"original_request_present"`
	ToolResults    []providerEvalToolResult `json:"tool_results,omitempty"`
	ReasoningChars any                      `json:"reasoning_chars,omitempty"`

	// idsResolved is set once the call IDs are the ones the next request carried.
	idsResolved bool
}

// providerEvalClient is a pastor.Model that forwards every call to the wrapped
// model and records the round: what was offered and sent, and what came back.
type providerEvalClient struct {
	client      pastor.Model
	mu          sync.Mutex
	rounds      []providerEvalRound
	requestText string
}

func (c *providerEvalClient) Complete(ctx context.Context, request llm.LlmRequest) (llm.LlmResponse, error) {
	response, err := c.client.Complete(ctx, request)
	manifest, _ := json.Marshal(request.Tools())
	round := providerEvalRound{ToolsOffered: len(request.Tools()), ToolBytes: len(manifest), ToolChoice: request.ToolChoice(), Finish: response.FinishReason(), Answer: response.Content(), Usage: response.Usage()}
	round.Model, _ = response.ProviderDiagnostics()["model"].(string)
	round.ReasoningChars = response.ProviderDiagnostics()["reasoning_chars"]
	for _, message := range request.Messages() {
		if message.Role() == "user" && c.requestText != "" && strings.Contains(message.Content(), c.requestText) {
			round.RequestPresent = true
		}
		if message.Role() == "tool" {
			raw := json.RawMessage(message.Content())
			if !json.Valid(raw) {
				raw, _ = json.Marshal(message.Content())
			}
			round.ToolResults = append(round.ToolResults, providerEvalToolResult{CallID: message.ToolCallID(), Content: raw})
		}
	}
	for _, call := range response.ToolCalls() {
		raw := json.RawMessage(call.RawArguments())
		if !json.Valid(raw) {
			raw, _ = json.Marshal(call.RawArguments())
		}
		round.Calls = append(round.Calls, providerEvalCall{ID: call.ID(), Name: call.Name(), Arguments: raw})
	}
	if err != nil {
		round.Error = providerEvalError(err)
	}
	c.mu.Lock()
	c.resolveCallIDs(request.Messages())
	c.rounds = append(c.rounds, round)
	c.mu.Unlock()
	return response, err
}

// resolveCallIDs replaces the provider's call IDs of the latest round whose
// calls this request carries by the IDs in the request's assistant message.
// The runtime renames a blank or reused ID before executing the call, so only
// the request sent next shows the ID the result is reported under. Calls are
// matched by position and name; a round that does not match keeps what the
// provider sent. The caller holds c.mu.
func (c *providerEvalClient) resolveCallIDs(messages []llm.LlmMessage) {
	var carried []llm.LlmToolCall
	for _, message := range messages {
		if calls := message.ToolCalls(); message.Role() == "assistant" && len(calls) > 0 {
			carried = calls
		}
	}
	if len(carried) == 0 {
		return
	}
	// Effective IDs are unique within a turn. A carried message whose IDs a
	// resolved round already holds is an earlier batch, not evidence for a
	// round the runtime refused before execution.
	held := map[string]bool{}
	for _, round := range c.rounds {
		if round.idsResolved {
			for _, call := range round.Calls {
				held[call.ID] = true
			}
		}
	}
	for _, call := range carried {
		if held[call.ID()] {
			return
		}
	}
	for index := len(c.rounds) - 1; index >= 0; index-- {
		round := &c.rounds[index]
		if len(round.Calls) == 0 || round.idsResolved {
			continue
		}
		if len(round.Calls) != len(carried) {
			return
		}
		for position, call := range round.Calls {
			if call.Name != carried[position].Name() {
				return
			}
		}
		for position := range round.Calls {
			round.Calls[position].ID = carried[position].ID()
		}
		round.idsResolved = true
		return
	}
}

// recorded returns the rounds completed so far, in completion order.
func (c *providerEvalClient) recorded() []providerEvalRound {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]providerEvalRound(nil), c.rounds...)
}

func providerEvalError(err error) string {
	var providerErr *llm.LlmError
	if errors.As(err, &providerErr) {
		return fmt.Sprintf("provider error code=%s http_status=%d", providerErr.Code, providerErr.Status)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "evaluation request deadline exceeded"
	}
	return "non-provider loop error (details withheld; inspect locally)"
}

type providerEvalFixtures struct {
	mu             sync.Mutex
	recovery       bool
	kickNotFound   bool
	commands       []string
	directoryCalls int
	historyCalls   int
}

func (f *providerEvalFixtures) Execute(_ context.Context, _ api.Context, command, arguments string) (commandgateway.Execution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, strings.TrimSpace(command+" "+arguments))
	if command == "kick" {
		nick := strings.TrimPrefix(arguments, "@")
		if nick == "raider" && f.recovery {
			f.kickNotFound = true
			return commandgateway.Execution{Status: commandgateway.OutcomeNotFound}, nil
		}
		if nick != "raider" && !(f.recovery && nick == "raider_alt") {
			return commandgateway.Execution{Status: commandgateway.OutcomeNotFound}, nil
		}
		return commandgateway.Execution{Status: commandgateway.OutcomeSucceeded, EffectsCommitted: true, Action: &commandgateway.ActionReceipt{Count: 1}}, nil
	}
	var message string
	var names []string
	var data json.RawMessage
	switch {
	case command == "list" && arguments == "lounge":
		names = []string{"Iris", "Moss", "River"}
	case command == "list" && arguments == "programming":
		names = []string{"Ada", "Lin", "Sam", "Terry"}
	case command == "weather" && arguments == "Tokyo":
		message = "Tokyo: clear, 24 °C, humidity 65%, wind 8 km/h."
	case command == "ping" && arguments == "":
		message = "Ping to hack.chat:80: 37 ms."
	default:
		return commandgateway.Execution{Status: commandgateway.OutcomeRejected}, nil
	}
	if command == "list" {
		users := make([]*model.User, len(names))
		for index, name := range names {
			users[index] = &model.User{Name: name, Hash: fmt.Sprintf("%06d", index+1)}
		}
		// Exercise the actual source formatter/data contract. Only the remote
		// snapshot and delivery are fixtures; no live room/session is created.
		result, err := snapshot.NewListRoomOperation().Apply(snapshot.RoomSnapshotContext{TargetChannel: arguments}, snapshot.Snapshot{Users: users})
		if err != nil {
			return commandgateway.Execution{Status: commandgateway.OutcomeRejected}, err
		}
		message, data = result.Reply, result.Data
	}
	return commandgateway.Execution{Status: commandgateway.OutcomeSucceeded, EffectsCommitted: true, Action: &commandgateway.ActionReceipt{Count: 1}, Delivery: &commandgateway.DeliveryReceipt{Count: 1}, Messages: []string{message}, Data: data}, nil
}

func (f *providerEvalFixtures) FindRoomUsers(room string) (tool.RoomUserSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.directoryCalls++
	users := []string{"operator", "raider", "friend"}
	// A preflight snapshot can still contain a user who leaves before a kick.
	// The first failed kick changes only this fixture's next authoritative read.
	if f.recovery && f.kickNotFound {
		users = []string{"operator", "raider_alt", "friend"}
	}
	return tool.RoomUserSnapshot{Room: room, Users: users}, room == "evaluation"
}

func (f *providerEvalFixtures) RecentPublicRoomMessagesForNick(context.Context, string, string, int) ([]repository.PublicRoomMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.historyCalls++
	return []repository.PublicRoomMessage{}, nil
}

func (*providerEvalFixtures) ExecuteAgentQuery(context.Context, string, json.RawMessage, string, string) (json.RawMessage, error) {
	return json.RawMessage(`{"count":0,"rows":[]}`), nil
}
func (*providerEvalFixtures) DescribeAgentSchema(context.Context) (repository.AgentDatabaseSchema, error) {
	return repository.AgentDatabaseSchema{Tables: []repository.AgentDatabaseTable{}}, nil
}
func (*providerEvalFixtures) ExecuteAgentSQL(context.Context, string, int, int, int, int) (json.RawMessage, error) {
	return json.RawMessage(`{"columns":[],"rows":[],"rowCount":0}`), nil
}
func (f *providerEvalFixtures) snapshot() ([]string, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...), f.directoryCalls, f.historyCalls
}

func containsEvalString(values []string, expected string) bool {
	for _, value := range values {
		if sameEvalCommand(value, expected) {
			return true
		}
	}
	return false
}

func sameEvalCommand(actual, expected string) bool {
	// Production Kick strips an optional @ before resolving the active nickname.
	if strings.HasPrefix(actual, "kick ") && strings.HasPrefix(expected, "kick ") {
		return strings.TrimPrefix(strings.TrimPrefix(actual, "kick "), "@") == strings.TrimPrefix(strings.TrimPrefix(expected, "kick "), "@")
	}
	return actual == expected
}

func evalKickAfterRoomObservations(rounds []providerEvalRound) bool {
	seenRooms := map[string]bool{}
	for _, round := range rounds {
		for _, call := range round.Calls {
			if call.Name == "saturn_kick" && len(seenRooms) != 2 {
				return false
			}
		}
		for _, call := range round.Calls {
			if call.Name == "saturn_list" {
				var args struct{ Room string }
				_ = json.Unmarshal(call.Arguments, &args)
				if args.Room == "lounge" || args.Room == "programming" {
					seenRooms[args.Room] = true
				}
			}
		}
	}
	return true
}
