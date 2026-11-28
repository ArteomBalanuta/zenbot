package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"github.com/ArteomBalanuta/pastor/llm"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/delivery"
	"zenbot/internal/agent/policy"
	"zenbot/internal/agent/tool"
	"zenbot/internal/command"
	commandcatalog "zenbot/internal/command/catalog"
	"zenbot/internal/common"
	"zenbot/internal/config"
	"zenbot/internal/listener/message"
	"zenbot/internal/model"
	"zenbot/internal/repository"
	"zenbot/internal/repository/sqlite"
	"zenbot/internal/testutil/agentharness"
	"zenbot/internal/testutil/sqlitefixture"
)

const (
	compositionCreatorTrip = "CrEaToR"
	compositionBotNick     = "zenbot"
	compositionNoReply     = "[[COMPOSITION_NO_REPLY]]"
	compositionWait        = 10 * time.Second
)

var compositionRoomUsers = []string{"alice", "bob", "mallory"}

// compositionForeignTools are tool names Zenbot never offers: the runtime's
// planning, task-state, capability-search and delegation tools, the planner
// and completion gate of the former in-repo loop, and the generic command tool.
var compositionForeignTools = []string{
	"update_plan", "list_task_events", "recall_event", "search_capabilities", "delegate", "delegate_action",
	"submit_task_plan", "submit_completion_assessment", "run_command",
}

// compositionIsolateEnvironment hides from the test every process environment
// variable the agent resolver reads. The resolver looks a setting up under its
// TOML key, under that key in upper case and under a SATURN_AGENT_ alias, and
// reads the provider API key from a SATURN_AGENT_ variable. The variables are
// restored when the test ends.
func compositionIsolateEnvironment(t *testing.T) {
	t.Helper()
	keys := map[string]bool{}
	fields := reflect.TypeOf(config.AgentConfig{})
	for i := 0; i < fields.NumField(); i++ {
		if key := fields.Field(i).Tag.Get("toml"); key != "" {
			keys[key], keys[strings.ToUpper(key)] = true, true
		}
	}
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if !keys[name] && !strings.HasPrefix(name, "SATURN_AGENT_") {
			continue
		}
		// Setenv registers the restore; a present but empty value would still
		// replace a configured string, so the variable is then removed.
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// compositionResolved resolves an enabled agent configuration over an empty
// environment.
func compositionResolved(t *testing.T, sqlEnabled bool) config.ResolvedAgentConfig {
	t.Helper()
	cfg := config.AgentConfig{Enabled: true, Endpoint: "http://127.0.0.1:1", Model: "scripted", CreatorTrip: compositionCreatorTrip}
	cfg.SQL.Enabled = sqlEnabled
	resolved, err := cfg.Resolve(config.ValueReader{Environment: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

type compositionOutcome struct {
	execution commandgateway.Execution
	err       error
}

// compositionGateway stands in for the command boundary. It records every
// command that reaches it and answers from outcomes, or else with a committed,
// delivered success.
type compositionGateway struct {
	mu       sync.Mutex
	outcomes map[string]compositionOutcome
	reached  []string
}

func (g *compositionGateway) Execute(_ context.Context, _ api.Context, command, arguments string) (commandgateway.Execution, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reached = append(g.reached, strings.TrimSpace(command+" "+arguments))
	if outcome, ok := g.outcomes[command]; ok {
		return outcome.execution, outcome.err
	}
	return commandgateway.Execution{
		Status: commandgateway.OutcomeSucceeded, EffectsCommitted: true,
		Action: &commandgateway.ActionReceipt{Count: 1}, Delivery: &commandgateway.DeliveryReceipt{Count: 1},
		Messages: []string{command + " delivered"},
	}, nil
}

func (g *compositionGateway) commands() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string{}, g.reached...)
}

type compositionDirectory struct{}

func (compositionDirectory) FindRoomUsers(room string) (tool.RoomUserSnapshot, bool) {
	return tool.RoomUserSnapshot{Room: room, Users: append([]string(nil), compositionRoomUsers...)}, true
}

// compositionTools returns the production inventory over a SQLite fixture.
func compositionTools(t *testing.T, sqlEnabled bool, gateway commandgateway.Gateway) []pastor.Tool {
	t.Helper()
	tools, err := newAgentTools(compositionResolved(t, sqlEnabled), sqlitefixture.Open(t, "composition-tools"), compositionDirectory{}, gateway)
	if err != nil {
		t.Fatal(err)
	}
	return tools
}

// compositionPolicy returns Zenbot's policy over the prompt files on disk.
func compositionPolicy(t *testing.T, noReplyMarker string) *policy.Policy {
	t.Helper()
	catalog, err := policy.NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	agentPolicy, err := policy.New(policy.Config{CreatorTrip: compositionCreatorTrip, NoReplyMarker: noReplyMarker}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return agentPolicy
}

func compositionRequest(t *testing.T, mode pastor.Mode, nick, trip string, whisper bool, target string, capabilities ...string) pastor.Request {
	t.Helper()
	caller, err := api.NewContextWithCapabilities("programming", nick, trip, "hash-"+nick, whisper, compositionRoomUsers, append([]string{}, capabilities...), target)
	if err != nil {
		t.Fatal(err)
	}
	request, err := api.NewRequest("composition-"+string(mode)+"-"+nick, caller, "who is around?", mode, "", false)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// compositionCommandTools names the command tool of every agent catalog entry
// with one of the given access classes.
func compositionCommandTools(access ...commandcatalog.AgentAccess) []string {
	names := []string{}
	for _, definition := range commandcatalog.AgentEntries() {
		for _, class := range access {
			if commandcatalog.Access(definition) == class {
				names = append(names, "saturn_"+definition.Canonical)
			}
		}
	}
	return names
}

// compositionSorted merges the name lists into one sorted list.
func compositionSorted(groups ...[]string) []string {
	out := []string{}
	for _, group := range groups {
		out = append(out, group...)
	}
	sort.Strings(out)
	return out
}

func compositionContains(names []string, name string) bool {
	for _, candidate := range names {
		if candidate == name {
			return true
		}
	}
	return false
}

func compositionExpectNoForeignTool(t *testing.T, offered []string) {
	t.Helper()
	for _, name := range compositionForeignTools {
		if compositionContains(offered, name) {
			t.Fatalf("%s must not be offered: %v", name, offered)
		}
	}
}

func TestCompositionEnvironmentIsolationHidesEveryAgentVariable(t *testing.T) {
	cfg := config.AgentConfig{Enabled: true, Endpoint: "http://127.0.0.1:1", Model: "scripted", CreatorTrip: compositionCreatorTrip}
	want, err := cfg.Resolve(config.ValueReader{Environment: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	// The exported value is not a boolean, not an integer and not the
	// configured text, so the resolution fails or changes wherever the
	// resolver reads one of these names.
	hostile := []string{
		"SATURN_AGENT_ENABLED", "SATURN_AGENT_ENDPOINT", "SATURN_AGENT_MODEL", "SATURN_AGENT_API_KEY_ENV", "SATURN_AGENT_API_KEY",
		"SATURN_AGENT_TIMEOUT_MILLIS", "SATURN_AGENT_TIMEOUT_SECONDS", "SATURN_AGENT_MEMORY_TTL_HOURS",
		"SATURN_AGENT_MAX_COMPLETION_TOKENS", "SATURN_AGENT_MAX_TOOL_CALLS_PER_TURN", "SATURN_AGENT_AMBIENT_ENABLED",
		"SATURN_AGENT_CREATOR_TRIP", "SATURN_AGENT_NO_REPLY_MARKER", "SATURN_AGENT_MODERATION_ENABLED",
		"SATURN_AGENT_MODERATION_JOIN_BURST_WINDOW_SECONDS", "SATURN_AGENT_DYNAMIC_SQL_ENABLED",
	}
	fields := reflect.TypeOf(config.AgentConfig{})
	for i := 0; i < fields.NumField(); i++ {
		if key := fields.Field(i).Tag.Get("toml"); key != "" {
			hostile = append(hostile, key, strings.ToUpper(key))
		}
	}
	for _, name := range hostile {
		t.Setenv(name, "composition-hostile")
	}
	if _, err := cfg.Resolve(config.ValueReader{Environment: environmentValues()}); err == nil {
		t.Fatal("the hostile environment did not reach the resolver; the isolation would be unproven")
	}

	compositionIsolateEnvironment(t)

	for _, name := range hostile {
		if value, set := os.LookupEnv(name); set {
			t.Fatalf("%s is still set to %q", name, value)
		}
	}
	got, err := cfg.Resolve(config.ValueReader{Environment: environmentValues()})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolution over the isolated environment = %+v, want %+v", got, want)
	}
}

func TestCompositionOffersEachCallerExactlyItsAuthorizedTools(t *testing.T) {
	tools := compositionTools(t, true, &compositionGateway{})
	public := compositionCommandTools(commandcatalog.AgentPublic)
	moderation := compositionCommandTools(commandcatalog.AgentModerator)
	creatorOnly := compositionCommandTools(commandcatalog.AgentPermanentBan, commandcatalog.AgentAdmin)
	if len(public) == 0 || len(moderation) == 0 || len(creatorOnly) == 0 || len(public)+len(moderation)+len(creatorOnly) != len(commandcatalog.AgentEntries()) {
		t.Fatalf("access classes do not partition the agent catalog: public=%d moderation=%d creator=%d", len(public), len(moderation), len(creatorOnly))
	}
	// read_tool_result is the runtime's result-retrieval helper beside the
	// reads; database_query is the fixed named-query surface every caller has
	// once SQL is enabled.
	reads := []string{"database_query", "read_tool_result", "room_users", "user_message_history"}
	for _, tc := range []struct {
		name         string
		trip         string
		capabilities []string
		want         []string
		has, lacks   []string
	}{
		{
			name: "user", trip: "UsEr01", want: compositionSorted(reads, public),
			has:   []string{"saturn_say", "saturn_list", "saturn_nicks"},
			lacks: []string{"saturn_kick", "saturn_mute", "saturn_ban", "saturn_prefix", "database_schema", "database_sql"},
		},
		{
			name: "moderator", trip: "ModTrp", capabilities: []string{api.ModerationCommands},
			want:  compositionSorted(reads, public, moderation),
			has:   []string{"saturn_say", "saturn_kick", "saturn_mute", "saturn_shadowban"},
			lacks: []string{"saturn_ban", "saturn_unban", "saturn_unbanall", "saturn_nuke", "saturn_prefix", "saturn_sql", "saturn_restart", "database_schema", "database_sql"},
		},
		{
			name: "creator", trip: compositionCreatorTrip,
			capabilities: []string{api.DynamicSQL, api.ModerationCommands, api.PermanentBan, api.AdminCommands},
			want:         compositionSorted(reads, public, moderation, creatorOnly, []string{"database_schema", "database_sql"}),
			has:          []string{"saturn_kick", "saturn_ban", "saturn_nuke", "saturn_prefix", "saturn_sql", "saturn_restart", "database_sql"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := agentharness.Run(context.Background(), agentharness.Script{
				Tools:   tools,
				Request: compositionRequest(t, pastor.Direct, tc.name, tc.trip, false, "", tc.capabilities...),
			})
			if out.Err != nil {
				t.Fatal(out.Err)
			}
			if len(out.Offered) != 1 {
				t.Fatalf("model requests = %d, want 1", len(out.Offered))
			}
			got := compositionSorted(out.Offered[0])
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("offered = %v\nwant %v", got, tc.want)
			}
			for _, name := range tc.has {
				if !compositionContains(got, name) {
					t.Fatalf("%s is not offered: %v", name, got)
				}
			}
			for _, name := range tc.lacks {
				if compositionContains(got, name) {
					t.Fatalf("%s is offered without its capability: %v", name, got)
				}
			}
			compositionExpectNoForeignTool(t, got)
		})
	}
}

func TestCompositionPolicyOffersToolsByMode(t *testing.T) {
	tools := compositionTools(t, true, &compositionGateway{})
	agentPolicy := compositionPolicy(t, "NO_REPLY")
	everyCapability := []string{api.DynamicSQL, api.ModerationCommands, api.PermanentBan, api.AdminCommands}
	nativeReads := []string{"database_query", "database_schema", "database_sql", "read_tool_result", "room_users", "user_message_history"}
	everyTool := compositionSorted(nativeReads, compositionCommandTools(commandcatalog.AgentPublic, commandcatalog.AgentModerator, commandcatalog.AgentPermanentBan, commandcatalog.AgentAdmin))
	for _, tc := range []struct {
		name    string
		request pastor.Request
		want    []string
	}{
		{name: "direct offers every authorized tool", request: compositionRequest(t, pastor.Direct, "carol", compositionCreatorTrip, false, "", everyCapability...), want: everyTool},
		{
			name:    "mention offers every authorized tool",
			request: compositionRequest(t, pastor.RequiredReply, "dave", "ModTrp", false, "", api.ModerationCommands),
			want: compositionSorted([]string{"database_query", "read_tool_result", "room_users", "user_message_history"},
				compositionCommandTools(commandcatalog.AgentPublic, commandcatalog.AgentModerator)),
		},
		// The creator keeps SQL and moderation capabilities on an ambient turn,
		// so only the policy keeps the command tools away.
		{name: "ambient offers no command tool", request: compositionRequest(t, pastor.Background, "carol", compositionCreatorTrip, false, "", api.DynamicSQL, api.ModerationCommands), want: nativeReads},
		{name: "moderation offers only mute", request: compositionRequest(t, pastor.Silent, compositionBotNick, compositionCreatorTrip, false, "mallory", api.ModerationCommands), want: []string{"saturn_mute"}},
		{name: "whisper offers nothing", request: compositionRequest(t, pastor.Direct, "carol", compositionCreatorTrip, true, "", everyCapability...), want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := agentharness.Run(context.Background(), agentharness.Script{Tools: tools, Policy: agentPolicy, Request: tc.request})
			if out.Err != nil {
				t.Fatal(out.Err)
			}
			if len(out.Offered) != 1 || out.Result.Text != "done" {
				t.Fatalf("model requests = %d answer = %q, want one request answered done", len(out.Offered), out.Result.Text)
			}
			got := compositionSorted(out.Offered[0])
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("offered = %v\nwant %v", got, tc.want)
			}
			compositionExpectNoForeignTool(t, got)
		})
	}

	// A vibe turn reads room history, which the harness does not supply, so
	// this mode runs on the production agent configuration.
	t.Run("vibe offers nothing", func(t *testing.T) {
		var offered [][]string
		recorder := pastor.ModelFunc(func(_ context.Context, request llm.LlmRequest) (llm.LlmResponse, error) {
			names := []string{}
			for _, definition := range request.Tools() {
				names = append(names, llm.ToolDefinitionName(definition))
			}
			offered = append(offered, names)
			return llm.NewLlmResponse("done", nil, "stop"), nil
		})
		history := func(context.Context, pastor.Request) (string, error) { return `{"rows":[]}`, nil }
		agent, err := pastor.New(newPastorConfig(compositionResolved(t, true), agentParts{Model: recorder, Tools: tools, Policy: agentPolicy, Recent: history}))
		if err != nil {
			t.Fatal(err)
		}
		result, err := agent.Run(context.Background(), compositionRequest(t, pastor.Analysis, "carol", compositionCreatorTrip, false, "", everyCapability...))
		if err != nil {
			t.Fatal(err)
		}
		if len(offered) != 1 || len(offered[0]) != 0 || result.Text != "done" {
			t.Fatalf("vibe request offered %v and answered %q, want one request without tools answered done", offered, result.Text)
		}
	})
}

func TestCompositionUnknownCommandOutcomeStopsLaterActionsButNotReads(t *testing.T) {
	run := func(gateway *compositionGateway) agentharness.Outcome {
		t.Helper()
		out := agentharness.Run(context.Background(), agentharness.Script{
			Tools:   compositionTools(t, false, gateway),
			Policy:  compositionPolicy(t, "NO_REPLY"),
			Request: compositionRequest(t, pastor.Direct, "alice", "UsEr01", false, ""),
			Rounds: [][]agentharness.Call{
				{{ID: "say", Tool: "saturn_say", Arguments: json.RawMessage(`{"message":"hello room"}`)}},
				{{ID: "coin", Tool: "saturn_coin"}, {ID: "users", Tool: "room_users"}},
			},
		})
		if out.Err != nil {
			t.Fatal(out.Err)
		}
		return out
	}
	// After a verified first action the later action runs.
	verified := &compositionGateway{}
	run(verified)
	if got := verified.commands(); !reflect.DeepEqual(got, []string{"say hello room", "coin"}) {
		t.Fatalf("commands that reached the gateway after a verified action = %v", got)
	}

	// A failed send is not proof that nothing happened.
	gateway := &compositionGateway{outcomes: map[string]compositionOutcome{"say": {err: errors.New("write: connection reset")}}}
	out := run(gateway)
	say, ok := out.Observation("say")
	if !ok || say.Tool != "saturn_say" || say.Status != "error" || say.Code != "ACTION_OUTCOME_UNKNOWN" || say.EffectState != contract.EffectUnknown {
		t.Fatalf("unknown command outcome observed as %s (found=%v)", say.Raw, ok)
	}
	coin, ok := out.Observation("coin")
	if !ok || coin.Status != "error" || coin.EffectState != contract.EffectNotStarted || coin.EffectsCommitted || coin.ActionCount != 0 || coin.DeliveryCount != 0 {
		t.Fatalf("later action observed as %s (found=%v)", coin.Raw, ok)
	}
	if got := gateway.commands(); !reflect.DeepEqual(got, []string{"say hello room"}) {
		t.Fatalf("commands that reached the gateway = %v, want only the first action", got)
	}
	users, ok := out.Observation("users")
	if !ok || users.Tool != "room_users" || users.Status != "success" {
		t.Fatalf("read after the unknown outcome observed as %s (found=%v)", users.Raw, ok)
	}
	var data struct {
		Room  string   `json:"room"`
		Users []string `json:"users"`
	}
	if err := json.Unmarshal(users.Data, &data); err != nil || data.Room != "programming" || !reflect.DeepEqual(data.Users, compositionRoomUsers) {
		t.Fatalf("room_users data = %s err=%v", users.Data, err)
	}
}

func TestCompositionDeliveredCommandThenNoReplyMarkerOwnsDelivery(t *testing.T) {
	gateway := &compositionGateway{}
	out := agentharness.Run(context.Background(), agentharness.Script{
		Tools:   compositionTools(t, false, gateway),
		Policy:  compositionPolicy(t, "NO_REPLY"),
		Request: compositionRequest(t, pastor.Direct, "alice", "UsEr01", false, ""),
		Rounds:  [][]agentharness.Call{{{ID: "say", Tool: "saturn_say", Arguments: json.RawMessage(`{"message":"hello room"}`)}}},
		Answer:  "NO_REPLY",
	})
	if out.Err != nil {
		t.Fatal(out.Err)
	}
	say, ok := out.Observation("say")
	if !ok || say.Status != "success" || say.EffectState != contract.EffectCommitted || say.DeliveryCount != 1 || say.ActionCount != 1 {
		t.Fatalf("delivered command observed as %s (found=%v)", say.Raw, ok)
	}
	if got := gateway.commands(); !reflect.DeepEqual(got, []string{"say hello room"}) {
		t.Fatalf("commands that reached the gateway = %v", got)
	}
	if !out.Result.DeliveryOwned || out.Result.ShouldReply {
		t.Fatalf("result DeliveryOwned=%v ShouldReply=%v, want the command to own delivery and no further reply", out.Result.DeliveryOwned, out.Result.ShouldReply)
	}
}

type compositionModelMessage struct{ Role, Content string }

// compositionModelRequest is one chat-completion request as the provider
// received it.
type compositionModelRequest struct {
	Path     string
	Model    string
	Messages []compositionModelMessage
	// Tools lists the offered tool names in wire order.
	Tools []string
	// Credentialed reports an Authorization header; its value is not kept.
	Credentialed bool
	Err          error
}

// system returns the content of the leading system message.
func (r compositionModelRequest) system() string {
	if len(r.Messages) == 0 || r.Messages[0].Role != "system" {
		return ""
	}
	return r.Messages[0].Content
}

// text joins the content of every message.
func (r compositionModelRequest) text() string {
	parts := make([]string, 0, len(r.Messages))
	for _, m := range r.Messages {
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, "\n")
}

type compositionReply struct {
	status int
	body   string
}

// compositionAnswer is a completed chat completion whose assistant says text.
func compositionAnswer(text string) compositionReply {
	content, _ := json.Marshal(text)
	return compositionReply{status: http.StatusOK, body: `{"choices":[{"index":0,"message":{"role":"assistant","content":` + string(content) + `},"finish_reason":"stop"}]}`}
}

// compositionProvider is a loopback OpenAI-compatible endpoint. It records
// each request it receives and answers request N with reply N, repeating the
// last reply.
type compositionProvider struct {
	URL      string
	requests chan compositionModelRequest
}

func compositionStartProvider(t *testing.T, replies ...compositionReply) *compositionProvider {
	t.Helper()
	provider := &compositionProvider{requests: make(chan compositionModelRequest, 32)}
	var mu sync.Mutex
	served := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorded := compositionModelRequest{Path: r.URL.Path, Credentialed: r.Header.Get("Authorization") != ""}
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string  `json:"role"`
				Content *string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		raw, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		recorded.Err, recorded.Model = err, body.Model
		for _, m := range body.Messages {
			content := ""
			if m.Content != nil {
				content = *m.Content
			}
			recorded.Messages = append(recorded.Messages, compositionModelMessage{Role: m.Role, Content: content})
		}
		for _, definition := range body.Tools {
			recorded.Tools = append(recorded.Tools, definition.Function.Name)
		}
		mu.Lock()
		reply := replies[min(served, len(replies)-1)]
		served++
		mu.Unlock()
		provider.requests <- recorded
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	}))
	t.Cleanup(server.Close)
	provider.URL = server.URL
	return provider
}

// compositionEngine is the least a master provides to a composed agent: room
// identity, command prefixes, the active users, moderation requests and chat
// delivery.
type compositionEngine struct {
	common.Engine
	// A master can send moderation requests, and the command boundary offers
	// the moderation commands only to such an engine.
	common.ModerationOperations
	room     string
	prefixes []string
	users    map[*model.User]struct{}
	sent     chan liveAgentChatMessage
}

func compositionNewEngine(room string, users ...*model.User) *compositionEngine {
	engine := &compositionEngine{room: room, prefixes: []string{"."}, users: map[*model.User]struct{}{}, sent: make(chan liveAgentChatMessage, 8)}
	for _, user := range users {
		engine.users[user] = struct{}{}
	}
	return engine
}

func (e *compositionEngine) GetName() string                                { return compositionBotNick }
func (e *compositionEngine) GetChannel() string                             { return e.room }
func (e *compositionEngine) GetPrefix() string                              { return e.prefixes[0] }
func (e *compositionEngine) GetPrefixes() []string                          { return append([]string(nil), e.prefixes...) }
func (e *compositionEngine) GetActiveUsers() *map[*model.User]struct{}      { return &e.users }
func (e *compositionEngine) IsUserAuthorized(*model.User, *model.Role) bool { return false }
func (e *compositionEngine) SendChatMessage(author, text string, whisper bool) (string, error) {
	e.sent <- liveAgentChatMessage{author: author, text: text, whisper: whisper}
	return text, nil
}

func compositionAgentConfig(provider *compositionProvider) config.AgentConfig {
	return config.AgentConfig{Enabled: true, Endpoint: provider.URL, Model: "scripted", CreatorTrip: compositionCreatorTrip, NoReplyMarker: compositionNoReply}
}

// compositionLiveAgent composes the production agent and closes it with the
// test. The caller isolates the environment first.
func compositionLiveAgent(t *testing.T, agentConfig config.AgentConfig, engine *compositionEngine, repositories agentRepositories) *liveAgent {
	t.Helper()
	agent, err := newLiveAgent(&config.Config{Agent: agentConfig}, engine, repositories, compositionDirectory{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agent.Close)
	return agent
}

func compositionAwait[T any](t *testing.T, from <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-from:
		return value
	case <-time.After(compositionWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func compositionAwaitRequest(t *testing.T, provider *compositionProvider) compositionModelRequest {
	t.Helper()
	request := compositionAwait(t, provider.requests, "a model request")
	if request.Err != nil {
		t.Fatalf("provider received an unreadable request: %v", request.Err)
	}
	if request.Path != "/v1/chat/completions" || request.Model != "scripted" {
		t.Fatalf("model request path=%q model=%q", request.Path, request.Model)
	}
	if request.Credentialed {
		t.Fatal("a provider credential from the process environment reached the loopback endpoint")
	}
	return request
}

// compositionSubmitDirect submits one direct request the way the l command does.
func compositionSubmitDirect(t *testing.T, agent *liveAgent, message model.ChatMessage, prompt string) {
	t.Helper()
	if err := agent.DirectSubmitter.Submit(context.Background(), &message, prompt); err != nil {
		t.Fatal(err)
	}
}

type compositionMemoryRow struct{ Key, Role, Content string }

func compositionMemory(t *testing.T, database *sqlite.Database) []compositionMemoryRow {
	t.Helper()
	rows, err := database.SQLDB().QueryContext(context.Background(), `SELECT identity_key, role, content FROM agent_memory ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []compositionMemoryRow{}
	for rows.Next() {
		var row compositionMemoryRow
		if err := rows.Scan(&row.Key, &row.Role, &row.Content); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// compositionAwaitMemory waits for the runtime to store count rows; it writes
// the exchange after the reply was delivered.
func compositionAwaitMemory(t *testing.T, database *sqlite.Database, count int) []compositionMemoryRow {
	t.Helper()
	deadline := time.Now().Add(compositionWait)
	for {
		rows := compositionMemory(t, database)
		if len(rows) >= count {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent_memory holds %d rows, want %d: %+v", len(rows), count, rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCompositionLiveAgentAnswersAndRemembersDirectRequests(t *testing.T) {
	compositionIsolateEnvironment(t)
	// "cafe" with an acute accent on the e, then a rocket: five runes, six
	// UTF-16 code units and nine bytes. Only the UTF-16 length yields the
	// persisted key.
	const room = "caf\xc3\xa9\U0001F680"
	const publicKey = "6:" + room + "|public"
	const whisperKey = "6:" + room + "|whisper|trip:UsEr01"
	provider := compositionStartProvider(t, compositionAnswer("public answer"), compositionAnswer("whispered answer"))
	engine := compositionNewEngine(room, &model.User{Name: "alice", Trip: "UsEr01"})
	database := sqlitefixture.Open(t, "composition-live")
	agent := compositionLiveAgent(t, compositionAgentConfig(provider), engine, database)

	compositionSubmitDirect(t, agent, model.ChatMessage{Name: "alice", Trip: "UsEr01", Hash: "hashalice", Text: ".l what is new?"}, "what is new?")
	request := compositionAwaitRequest(t, provider)
	if last := request.Messages[len(request.Messages)-1]; last.Role != "user" || !strings.Contains(last.Content, "what is new?") {
		t.Fatalf("the newest request reached the endpoint as %+v", last)
	}
	if got, want := compositionAwait(t, engine.sent, "the public reply"), (liveAgentChatMessage{author: "alice", text: "\npublic answer"}); got != want {
		t.Fatalf("delivered %#v, want %#v", got, want)
	}
	rows := compositionAwaitMemory(t, database, 2)
	want := []compositionMemoryRow{{publicKey, "user", "what is new?"}, {publicKey, "assistant", "public answer"}}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("agent_memory = %+v\nwant %+v", rows, want)
	}

	compositionSubmitDirect(t, agent, model.ChatMessage{Name: "alice", Trip: "UsEr01", Hash: "hashalice", Text: ".l keep this between us", Whisper: true}, "keep this between us")
	request = compositionAwaitRequest(t, provider)
	if len(request.Tools) != 0 || strings.Contains(request.text(), "public answer") {
		t.Fatalf("whisper request offered %v and carried the public exchange: %q", request.Tools, request.text())
	}
	if got, want := compositionAwait(t, engine.sent, "the whispered reply"), (liveAgentChatMessage{author: "alice", text: "\nwhispered answer", whisper: true}); got != want {
		t.Fatalf("delivered %#v, want %#v", got, want)
	}
	rows = compositionAwaitMemory(t, database, 4)
	want = append(want, compositionMemoryRow{whisperKey, "user", "keep this between us"}, compositionMemoryRow{whisperKey, "assistant", "whispered answer"})
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("agent_memory = %+v\nwant %+v", rows, want)
	}
}

func TestCompositionLiveAgentReportsProviderFailureWithoutDetails(t *testing.T) {
	compositionIsolateEnvironment(t)
	provider := compositionStartProvider(t, compositionReply{status: http.StatusBadRequest, body: `{"error":{"message":"scripted provider rejection"}}`})
	engine := compositionNewEngine("programming", &model.User{Name: "alice", Trip: "UsEr01"})
	database := sqlitefixture.Open(t, "composition-failure")
	agent := compositionLiveAgent(t, compositionAgentConfig(provider), engine, database)

	compositionSubmitDirect(t, agent, model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: ".l hello"}, "hello")
	compositionAwaitRequest(t, provider)
	got := compositionAwait(t, engine.sent, "the failure notice")
	if want := (liveAgentChatMessage{author: "alice", text: delivery.FailureReply(errors.New("provider"))}); got != want {
		t.Fatalf("delivered %#v, want the generic failure notice %#v", got, want)
	}
	if !strings.HasPrefix(got.text, "failed: ") || strings.Contains(got.text, "scripted provider rejection") {
		t.Fatalf("failure notice = %q", got.text)
	}
	if rows := compositionMemory(t, database); len(rows) != 0 {
		t.Fatalf("a failed turn was remembered: %+v", rows)
	}
}

// compositionExpectSystem requires the system message the provider received
// to be Zenbot's rendering for the trusted caller and to contain each anchor.
func compositionExpectSystem(t *testing.T, request compositionModelRequest, mode pastor.Mode, caller pastor.Context, anchors ...string) {
	t.Helper()
	want, err := compositionPolicy(t, compositionNoReply).System(pastor.Request{Mode: mode, Context: caller})
	if err != nil {
		t.Fatal(err)
	}
	got := request.system()
	if got != want {
		t.Fatalf("system prompt sent to the model differs from Zenbot's policy\n got: %q\nwant: %q", got, want)
	}
	for _, anchor := range anchors {
		if !strings.Contains(got, anchor) {
			t.Fatalf("system prompt lacks %q: %q", anchor, got)
		}
	}
}

func TestCompositionLiveAgentSendsZenbotPolicyAndModeToolsToTheModel(t *testing.T) {
	const room = "programming"
	alice := &model.User{Name: "alice", Trip: "UsEr01"}
	mallory := &model.User{Name: "mallory", Trip: "MaLTrp"}

	t.Run("direct", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		provider := compositionStartProvider(t, compositionAnswer("direct answer"))
		agent := compositionLiveAgent(t, compositionAgentConfig(provider), compositionNewEngine(room, alice, mallory), &liveAgentRepositoryStub{})
		compositionSubmitDirect(t, agent, model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: ".l hello"}, "hello")

		request := compositionAwaitRequest(t, provider)
		caller := pastor.Context{Scope: room, Actor: "alice", Identity: "UsEr01", Capabilities: []string{}}
		compositionExpectSystem(t, request, pastor.Direct, caller, `"invocationMode":"DIRECT"`)
		input, err := compositionPolicy(t, compositionNoReply).Input(pastor.Request{Mode: pastor.Direct, Context: caller, Prompt: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if last := request.Messages[len(request.Messages)-1]; last.Role != "user" || last.Content != input {
			t.Fatalf("newest request sent as %+v, want Zenbot's contextualized input %q", last, input)
		}
		for _, name := range []string{"read_tool_result", "room_users", "user_message_history", "saturn_say", "saturn_coin"} {
			if !compositionContains(request.Tools, name) {
				t.Fatalf("direct request does not offer %s: %v", name, request.Tools)
			}
		}
		allowed := compositionSorted([]string{"read_tool_result", "room_users", "user_message_history"}, compositionCommandTools(commandcatalog.AgentPublic))
		for _, name := range request.Tools {
			if !compositionContains(allowed, name) {
				t.Fatalf("direct request offers %s to a caller without capabilities: %v", name, request.Tools)
			}
		}
	})

	t.Run("ambient", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		provider := compositionStartProvider(t, compositionAnswer(compositionNoReply))
		agentConfig := compositionAgentConfig(provider)
		agentConfig.Ambient, agentConfig.AmbientEveryMessages = true, 1
		engine := compositionNewEngine(room, alice, mallory)
		agent := compositionLiveAgent(t, agentConfig, engine, &liveAgentRepositoryStub{})
		claimed, err := agent.Participation.Handle(context.Background(), &message.Context{Engine: engine, Author: alice, Message: &model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: "what a quiet afternoon"}})
		if claimed || err != nil {
			t.Fatalf("ambient participation claimed=%v err=%v, want the message passed on", claimed, err)
		}

		request := compositionAwaitRequest(t, provider)
		compositionExpectSystem(t, request, pastor.Background, pastor.Context{Scope: room, Actor: "alice", Identity: "UsEr01", Capabilities: []string{}}, `"invocationMode":"AMBIENT"`, compositionNoReply)
		if got, want := compositionSorted(request.Tools), []string{"read_tool_result", "room_users", "user_message_history"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("ambient request offers %v, want %v", got, want)
		}
	})

	t.Run("moderation", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		provider := compositionStartProvider(t, compositionAnswer(compositionNoReply))
		agentConfig := compositionAgentConfig(provider)
		agentConfig.ModerationEnabled = true
		engine := compositionNewEngine(room, alice, mallory)
		agent := compositionLiveAgent(t, agentConfig, engine, &liveAgentRepositoryStub{})
		claimed, err := agent.Participation.Handle(context.Background(), &message.Context{Engine: engine, Author: mallory, Message: &model.ChatMessage{Name: "mallory", Trip: "MaLTrp", Text: "i will dox everyone here"}})
		if claimed || err != nil {
			t.Fatalf("moderation review claimed=%v err=%v, want the message passed on", claimed, err)
		}

		request := compositionAwaitRequest(t, provider)
		// The review runs as the bot with the reviewed author as its only target.
		reviewer := pastor.Context{Scope: room, Actor: compositionBotNick, Identity: compositionCreatorTrip, Capabilities: []string{api.ModerationCommands}, RestrictedTarget: "mallory"}
		compositionExpectSystem(t, request, pastor.Silent, reviewer, `"invocationMode":"MODERATION"`, `"moderationTarget":"mallory"`, compositionNoReply)
		if got, want := request.Tools, []string{"saturn_mute"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("moderation request offers %v, want %v", got, want)
		}
	})
}

// compositionHistoryRepository serves fixed recent public room messages.
type compositionHistoryRepository struct {
	liveAgentRepositoryStub
	rows []repository.PublicRoomMessage
}

func (r compositionHistoryRepository) RecentPublicRoomMessages(context.Context, string, int) ([]repository.PublicRoomMessage, error) {
	return append([]repository.PublicRoomMessage(nil), r.rows...), nil
}

func TestCompositionLiveAgentVibeLeavesOutCommandsAndBotMessages(t *testing.T) {
	compositionIsolateEnvironment(t)
	const room = "programming"
	provider := compositionStartProvider(t, compositionAnswer("calm and friendly"))
	// The second prefix and the peer bot are known only through the engine's
	// prefix list and active users.
	engine := compositionNewEngine(room, &model.User{Name: "alice", Trip: "UsEr01"}, &model.User{Name: "relay", IsBot: true})
	engine.prefixes = []string{".", "*"}
	now := time.Now().UnixMilli()
	row := func(name, text string, age int64) repository.PublicRoomMessage {
		return repository.PublicRoomMessage{Name: name, Message: text, Channel: room, CreatedOnMillis: now - age*1000}
	}
	history := compositionHistoryRepository{rows: []repository.PublicRoomMessage{
		row("bob", "first-kept-row", 60),
		row("carol", ".echo dot-prefixed-row", 50),
		row("carol", "*echo star-prefixed-row", 40),
		row(compositionBotNick, "own-bot-row", 30),
		row("relay", "peer-bot-row", 20),
		row("alice", "second-kept-row", 10),
	}}
	agent := compositionLiveAgent(t, compositionAgentConfig(provider), engine, history)

	vibe, ok := agent.DirectSubmitter.(command.VibeSubmitter)
	if !ok {
		t.Fatalf("direct submitter %T cannot submit a vibe request", agent.DirectSubmitter)
	}
	if err := vibe.SubmitVibe(context.Background(), &model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: ".vibe"}); err != nil {
		t.Fatal(err)
	}
	request := compositionAwaitRequest(t, provider)
	seen := request.text()
	for _, kept := range []string{"first-kept-row", "second-kept-row"} {
		if !strings.Contains(seen, kept) {
			t.Fatalf("vibe request lacks the ordinary message %q: %q", kept, seen)
		}
	}
	for _, dropped := range []string{"dot-prefixed-row", "star-prefixed-row", "own-bot-row", "peer-bot-row"} {
		if strings.Contains(seen, dropped) {
			t.Fatalf("vibe request carries %q: %q", dropped, seen)
		}
	}
	compositionExpectSystem(t, request, pastor.Analysis, pastor.Context{Scope: room, Actor: "alice", Identity: "UsEr01", Capabilities: []string{}})
	if len(request.Tools) != 0 {
		t.Fatalf("vibe request offers tools: %v", request.Tools)
	}
	if got, want := compositionAwait(t, engine.sent, "the vibe reply"), (liveAgentChatMessage{author: "alice", text: "\ncalm and friendly"}); got != want {
		t.Fatalf("delivered %#v, want %#v", got, want)
	}
}

func TestCompositionParticipationFollowsResolvedConfig(t *testing.T) {
	const room = "programming"
	alice := &model.User{Name: "alice", Trip: "UsEr01"}
	mallory := &model.User{Name: "mallory", Trip: "MaLTrp"}
	chatter := &message.Context{Author: alice, Message: &model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: "what a quiet afternoon"}}
	abuse := &message.Context{Author: mallory, Message: &model.ChatMessage{Name: "mallory", Trip: "MaLTrp", Text: "i will dox everyone here"}}
	handle := func(t *testing.T, agent *liveAgent, engine *compositionEngine, event *message.Context) {
		t.Helper()
		claimed, err := agent.Participation.Handle(context.Background(), &message.Context{Engine: engine, Author: event.Author, Message: event.Message})
		if claimed || err != nil {
			t.Fatalf("participation claimed=%v err=%v for %q", claimed, err, event.Message.Text)
		}
	}

	t.Run("neither ambient nor moderation by default", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		provider := compositionStartProvider(t, compositionAnswer("direct answer"))
		engine := compositionNewEngine(room, alice, mallory)
		agent := compositionLiveAgent(t, compositionAgentConfig(provider), engine, &liveAgentRepositoryStub{})
		handle(t, agent, engine, chatter)
		handle(t, agent, engine, abuse)
		// The turns of one room run one at a time in submission order, so an
		// ambient or a moderation turn would reach the provider before this
		// direct one.
		compositionSubmitDirect(t, agent, model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: ".l hello"}, "hello")
		if request := compositionAwaitRequest(t, provider); !strings.Contains(request.system(), `"invocationMode":"DIRECT"`) {
			t.Fatalf("an unconfigured participation mode reached the model: %q", request.system())
		}
	})

	t.Run("ambient enabled by the environment", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		t.Setenv("SATURN_AGENT_AMBIENT_ENABLED", "true")
		t.Setenv("SATURN_AGENT_AMBIENT_EVERY_MESSAGES", "1")
		provider := compositionStartProvider(t, compositionAnswer(compositionNoReply))
		engine := compositionNewEngine(room, alice, mallory)
		agent := compositionLiveAgent(t, compositionAgentConfig(provider), engine, &liveAgentRepositoryStub{})
		handle(t, agent, engine, chatter)
		if request := compositionAwaitRequest(t, provider); !strings.Contains(request.system(), `"invocationMode":"AMBIENT"`) {
			t.Fatalf("ambient turn reached the model as %q", request.system())
		}
	})

	t.Run("moderation enabled by the environment", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		t.Setenv("SATURN_AGENT_MODERATION_ENABLED", "true")
		provider := compositionStartProvider(t, compositionAnswer(compositionNoReply))
		engine := compositionNewEngine(room, alice, mallory)
		agent := compositionLiveAgent(t, compositionAgentConfig(provider), engine, &liveAgentRepositoryStub{})
		handle(t, agent, engine, chatter)
		handle(t, agent, engine, abuse)
		if request := compositionAwaitRequest(t, provider); !strings.Contains(request.system(), `"invocationMode":"MODERATION"`) || !strings.Contains(request.system(), `"moderationTarget":"mallory"`) {
			t.Fatalf("moderation review reached the model as %q", request.system())
		}
	})

	t.Run("agent disabled by the environment", func(t *testing.T) {
		compositionIsolateEnvironment(t)
		t.Setenv("SATURN_AGENT_ENABLED", "false")
		agentConfig := config.AgentConfig{Enabled: true, Endpoint: "http://127.0.0.1:1", Model: "scripted", CreatorTrip: compositionCreatorTrip, Ambient: true, ModerationEnabled: true}
		engine := compositionNewEngine(room, alice, mallory)
		agent, err := newLiveAgent(&config.Config{Agent: agentConfig}, engine, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, pass := agent.Participation.(message.PassParticipation); !pass || agent.Service != nil || agent.DirectSubmitter != nil {
			t.Fatalf("disabled composition = %#v", agent)
		}
		handle(t, agent, engine, chatter)
		handle(t, agent, engine, abuse)
		agent.Close()
		agent.Close()
	})
}
