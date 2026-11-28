package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/commandgateway"
	"zenbot/internal/agent/delivery"
	"zenbot/internal/agent/live"
	"zenbot/internal/agent/participation"
	"zenbot/internal/agent/tool"
	"zenbot/internal/command"
	commandcatalog "zenbot/internal/command/catalog"
	"zenbot/internal/common"
	"zenbot/internal/config"
	"zenbot/internal/core"
	"zenbot/internal/listener/message"
	"zenbot/internal/model"
	"zenbot/internal/repository"
)

func TestLifecyclePolicyUsesSaturnReconnectAndHealthSettings(t *testing.T) {
	enabled := lifecyclePolicy(&config.Config{AutoReconnect: true, ConnectionHeartbitIntervalMinutes: 5})
	if enabled.HealthInterval != 5*time.Minute || enabled.MaxRetries != 0 {
		t.Fatalf("enabled policy=%+v", enabled)
	}
	disabled := lifecyclePolicy(&config.Config{AutoReconnect: false, ConnectionHeartbitIntervalMinutes: 5})
	if !disabled.DisableHealthChecks || disabled.MaxRetries != 1 {
		t.Fatalf("disabled policy=%+v", disabled)
	}
}

type liveAgentTestEngine struct{ common.Engine }

type trustedSnapshotEngine struct {
	common.Engine
	users    map[*model.User]struct{}
	nilUsers bool
}

func (e trustedSnapshotEngine) GetChannel() string { return "programming" }
func (e trustedSnapshotEngine) GetActiveUsers() *map[*model.User]struct{} {
	if e.nilUsers {
		return nil
	}
	return &e.users
}
func (e trustedSnapshotEngine) IsUserAuthorized(user *model.User, role *model.Role) bool {
	if user == nil || role == nil {
		return false
	}
	return user.Trip == "admin-trip" || user.Trip == "mod-trip" && *role >= model.MODERATOR
}

func TestTrustedAgentSnapshotPropagatesPersistedModeratorAndAdminRoles(t *testing.T) {
	admin := &model.User{Name: "admin", Trip: "admin-trip"}
	moderator := &model.User{Name: "moderator", Trip: "mod-trip"}
	regular := &model.User{Name: "regular", Trip: "regular-trip"}
	engine := trustedSnapshotEngine{users: map[*model.User]struct{}{admin: {}, moderator: {}, regular: {}}}
	snapshot := trustedAgentSnapshot(engine, "creator", []string{"configured-admin"})
	if snapshot.Room != "programming" || len(snapshot.Users) != 3 || snapshot.Roles["admin-trip"] != participation.RoleAdmin || snapshot.Roles["mod-trip"] != participation.RoleModerator {
		t.Fatalf("snapshot=%#v", snapshot)
	}
	if _, ok := snapshot.Roles["regular-trip"]; ok {
		t.Fatal("regular caller received a privileged role")
	}
}

func TestTrustedAgentSnapshotToleratesUnavailableActiveUserSet(t *testing.T) {
	snapshot := trustedAgentSnapshot(trustedSnapshotEngine{nilUsers: true}, "creator", []string{"admin"})
	if snapshot.Room != "programming" || len(snapshot.Users) != 0 || snapshot.CreatorTrip != "creator" {
		t.Fatalf("snapshot=%#v", snapshot)
	}
}

func TestAgentCommandEngineResolverBindsCredentialedSnapshotCapability(t *testing.T) {
	options := newRoomSnapshotEngineOptions(&config.Config{WebsocketUrl: "ws://127.0.0.1:1"}, nil, nil, nil)
	first := &core.EngineImpl{Type: model.MASTER, Channel: "first"}
	first.InstallRoomSnapshotCoordinator(options.SnapshotCoordinator)
	binding := newMasterBinding(first)
	resolve, err := resolveCurrentEngine(binding)
	if err != nil {
		t.Fatal(err)
	}
	commandEngine := resolveAgentCommandEngine(resolve)
	if _, ok := commandEngine().(common.CredentialedRoomSnapshotSubmitter); !ok {
		t.Fatalf("resolved command engine %T lacks credentialed snapshot capability", commandEngine())
	}

	second := &core.EngineImpl{Type: model.MASTER, Channel: "second"}
	second.InstallRoomSnapshotCoordinator(options.SnapshotCoordinator)
	binding.Rebind(second)
	resolved := commandEngine()
	if resolved.GetChannel() != "second" {
		t.Fatalf("resolver retained retired master: %#v", resolved)
	}
	if _, ok := resolved.(common.CredentialedRoomSnapshotSubmitter); !ok {
		t.Fatalf("rebound command engine %T lacks credentialed snapshot capability", resolved)
	}
}

func TestNewLiveAgentSharesRuntimeWithDirectSubmitter(t *testing.T) {
	repository := &liveAgentRepositoryStub{}
	enabled, err := newLiveAgent(&config.Config{Agent: config.AgentConfig{Enabled: true, Endpoint: "http://localhost:1", Model: "test", CreatorTrip: "creator"}}, liveAgentTestEngine{}, repository, roomDirectoryForMainTest{})
	if err != nil {
		t.Fatal(err)
	}
	defer enabled.Close()
	if enabled.Service == nil || enabled.DirectSubmitter == nil {
		t.Fatalf("enabled composition is incomplete: %#v", enabled)
	}
	service, ok := enabled.Service.(live.RuntimeService)
	if !ok || service.Runtime == nil {
		t.Fatalf("service must own the composed runtime: %#v", enabled.Service)
	}
	direct, ok := enabled.DirectSubmitter.(live.DirectSubmissionAdapter)
	if !ok || direct.Service != enabled.Service {
		t.Fatalf("direct submitter must use the composed service: %#v", enabled.DirectSubmitter)
	}
	enabledRegistration := &liveAgentRegistrationEngine{}
	if err := command.RegisterUserUtilitiesWithDirectAgent(enabledRegistration, enabled.DirectSubmitter); err != nil {
		t.Fatal(err)
	}
	if !enabledRegistration.hasAlias("l") {
		t.Fatal("enabled direct submitter did not register l")
	}

	disabled, err := newLiveAgent(&config.Config{}, liveAgentTestEngine{}, nil, roomDirectoryForMainTest{})
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Service != nil || disabled.DirectSubmitter != nil {
		t.Fatalf("disabled composition constructed live components: %#v", disabled)
	}
	if _, ok := disabled.Participation.(message.PassParticipation); !ok {
		t.Fatalf("disabled participation = %T, want pass-through", disabled.Participation)
	}
	disabledRegistration := &liveAgentRegistrationEngine{}
	if err := command.RegisterUserUtilitiesWithDirectAgent(disabledRegistration, disabled.DirectSubmitter); err != nil {
		t.Fatal(err)
	}
	if disabledRegistration.hasAlias("l") {
		t.Fatal("disabled composition registered l")
	}
}

type liveAgentRegistrationEngine struct {
	common.Engine
	commands []common.Command
}

func (e *liveAgentRegistrationEngine) RegisterCommand(command common.Command) error {
	e.commands = append(e.commands, command)
	return nil
}

func (e *liveAgentRegistrationEngine) hasAlias(alias string) bool {
	for _, command := range e.commands {
		for _, candidate := range command.GetAliases() {
			if candidate == alias {
				return true
			}
		}
	}
	return false
}

func TestNewLiveAgentWiresAmbientParticipationFromResolvedConfig(t *testing.T) {
	repository := &liveAgentRepositoryStub{}
	agent, err := newLiveAgent(&config.Config{Agent: config.AgentConfig{Enabled: true, Endpoint: "http://localhost:1", Model: "test", CreatorTrip: "creator", Ambient: true}}, liveAgentTestEngine{}, repository, roomDirectoryForMainTest{})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	participation, ok := agent.Participation.(live.RoomParticipation)
	if !ok {
		t.Fatalf("participation = %T", agent.Participation)
	}
	if !participation.AmbientEnabled || participation.AmbientEvery == 0 || participation.Pipeline == nil || participation.Pipeline.Quiet == nil {
		t.Fatalf("ambient participation was not fully wired: %#v", participation)
	}
	if participation.SemanticCandidate != nil || participation.Pipeline.SemanticModerationReady {
		t.Fatalf("disabled semantic ingress must stay uncomposed: %#v", participation)
	}
	if _, err := newLiveAgent(&config.Config{}, liveAgentTestEngine{}, nil, roomDirectoryForMainTest{}); err != nil {
		t.Fatal(err)
	}
}

func TestNewLiveAgentWiresSemanticModerationOnlyWhenConfigured(t *testing.T) {
	repository := &liveAgentRepositoryStub{}
	agentConfig := config.AgentConfig{
		Enabled: true, Endpoint: "http://localhost:1", Model: "test", CreatorTrip: "creator", ModerationEnabled: true,
		ModerationJoinBurstCount: 1, ModerationJoinWindowSeconds: 1,
		ModerationSameHashCount: 1, ModerationSameHashWindowSeconds: 1,
		ModerationNameClusterCount: 1, ModerationNameClusterWindowSeconds: 1,
		ModerationPostKickWindowSeconds: 1, ModerationActionCooldownSeconds: 1,
		ModerationMessageBurstCount: 1, ModerationMessageBurstWindowSeconds: 1,
		ModerationRepeatedMessageCount: 1, ModerationRepeatedMessageWindowSeconds: 1,
		ModerationSecondBreachWindowSeconds: 1,
	}
	agent, err := newLiveAgent(&config.Config{Agent: agentConfig}, liveAgentTestEngine{}, repository, roomDirectoryForMainTest{})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	room, ok := agent.Participation.(live.RoomParticipation)
	if !ok || room.SemanticCandidate == nil || room.Pipeline == nil || !room.Pipeline.SemanticModerationReady {
		t.Fatalf("semantic moderation composition is incomplete: %#v", agent.Participation)
	}
}

type liveAgentRepositoryStub struct{}

func (liveAgentRepositoryStub) RecentPublicRoomMessages(context.Context, string, int) ([]repository.PublicRoomMessage, error) {
	return nil, nil
}
func (liveAgentRepositoryStub) RecentPublicRoomMessagesForNick(context.Context, string, string, int) ([]repository.PublicRoomMessage, error) {
	return nil, nil
}
func (liveAgentRepositoryStub) LoadAgentMemory(context.Context, string, int64, int) ([]repository.AgentMemoryMessage, error) {
	return []repository.AgentMemoryMessage{}, nil
}
func (liveAgentRepositoryStub) AppendAgentMemory(context.Context, string, string, string, int64, int64) error {
	return nil
}
func (liveAgentRepositoryStub) AppendAgentTurn(context.Context, repository.AgentTurnRecord) error {
	return nil
}
func (liveAgentRepositoryStub) LoadAgentToolEvidence(context.Context, string, int64, int) ([]repository.AgentToolEvidence, error) {
	return []repository.AgentToolEvidence{}, nil
}
func (liveAgentRepositoryStub) AppendAgentToolEvidence(context.Context, string, string, string, int64, int64) error {
	return nil
}
func (liveAgentRepositoryStub) LoadAgentMemorySummary(context.Context, string, int64) (*repository.AgentMemorySummary, error) {
	return nil, nil
}
func (liveAgentRepositoryStub) UpsertAgentMemorySummary(context.Context, repository.AgentMemorySummary) error {
	return nil
}

type mainTestGateway struct{}

func (mainTestGateway) Execute(context.Context, api.Context, string, string) (commandgateway.Execution, error) {
	return commandgateway.Execution{}, nil
}

type roomDirectoryForMainTest struct{}

func (roomDirectoryForMainTest) FindRoomUsers(string) (tool.RoomUserSnapshot, bool) {
	return tool.RoomUserSnapshot{}, false
}

func TestNewAgentToolsReturnsProductionInventoryInOrder(t *testing.T) {
	agentToolNames := func(tools []pastor.Tool) []string {
		names := make([]string, len(tools))
		for i, registered := range tools {
			names[i] = registered.Name()
		}
		return names
	}
	want := []string{"user_message_history", "room_users"}
	for _, definition := range commandcatalog.AgentEntries() {
		want = append(want, "saturn_"+definition.Canonical)
	}
	if len(want) == 2 {
		t.Fatal("agent command catalog is empty")
	}
	resolved := config.ResolvedAgentConfig{}
	tools, err := newAgentTools(resolved, liveAgentRepositoryStub{}, roomDirectoryForMainTest{}, mainTestGateway{})
	if err != nil {
		t.Fatal(err)
	}
	if got := agentToolNames(tools); !reflect.DeepEqual(got, want) {
		t.Fatalf("inventory without SQL = %v, want %v", got, want)
	}

	resolved.SQL.Enabled = true
	tools, err = newAgentTools(resolved, firstRequestRepository{}, roomDirectoryForMainTest{}, mainTestGateway{})
	if err != nil {
		t.Fatal(err)
	}
	wantSQL := append(append([]string(nil), want...), "database_query", "database_schema", "database_sql")
	if got := agentToolNames(tools); !reflect.DeepEqual(got, wantSQL) {
		t.Fatalf("inventory with SQL = %v, want %v", got, wantSQL)
	}
	if _, err := newAgentTools(resolved, liveAgentRepositoryStub{}, roomDirectoryForMainTest{}, mainTestGateway{}); err == nil || err.Error() != "agent SQL repository composition is incomplete" {
		t.Fatalf("SQL inventory over a repository without SQL support: %v", err)
	}
	for name, build := range map[string]func() ([]pastor.Tool, error){
		"repository": func() ([]pastor.Tool, error) {
			return newAgentTools(resolved, nil, roomDirectoryForMainTest{}, mainTestGateway{})
		},
		"directory": func() ([]pastor.Tool, error) {
			return newAgentTools(resolved, firstRequestRepository{}, nil, mainTestGateway{})
		},
		"gateway": func() ([]pastor.Tool, error) {
			return newAgentTools(resolved, firstRequestRepository{}, roomDirectoryForMainTest{}, nil)
		},
	} {
		if tools, err := build(); err == nil || tools != nil || err.Error() != "agent tool composition is incomplete" {
			t.Fatalf("missing %s: tools=%v err=%v", name, tools, err)
		}
	}
}

type liveAgentChatMessage struct {
	author, text string
	whisper      bool
}

// liveAgentChatEngine is the least a master must provide for a composed agent
// to answer one direct request: room identity and chat delivery.
type liveAgentChatEngine struct {
	common.Engine
	sent chan liveAgentChatMessage
}

func (liveAgentChatEngine) GetName() string                           { return "zenbot" }
func (liveAgentChatEngine) GetChannel() string                        { return "programming" }
func (liveAgentChatEngine) GetPrefix() string                         { return "." }
func (liveAgentChatEngine) GetActiveUsers() *map[*model.User]struct{} { return nil }
func (e liveAgentChatEngine) SendChatMessage(author, text string, whisper bool) (string, error) {
	e.sent <- liveAgentChatMessage{author: author, text: text, whisper: whisper}
	return text, nil
}

func TestNewLiveAgentDeliversRepliesAndFailureNoticesThroughTheEngine(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{name: "reply", status: http.StatusOK, body: `{"choices":[{"index":0,"message":{"role":"assistant","content":"scripted answer"},"finish_reason":"stop"}]}`, want: "\nscripted answer"},
		{name: "failure notice", status: http.StatusBadRequest, body: `{"error":{"message":"scripted provider rejection"}}`, want: delivery.FailureReply(errors.New("provider"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer provider.Close()
			// The process environment overrides configured values, so pin the
			// provider settings to the loopback server.
			t.Setenv("enabled", "true")
			t.Setenv("endpoint", provider.URL)
			t.Setenv("model", "scripted")
			engine := liveAgentChatEngine{sent: make(chan liveAgentChatMessage, 4)}
			agent, err := newLiveAgent(&config.Config{Agent: config.AgentConfig{Enabled: true, Endpoint: provider.URL, Model: "scripted", CreatorTrip: "creator"}}, engine, &liveAgentRepositoryStub{}, roomDirectoryForMainTest{})
			if err != nil {
				t.Fatal(err)
			}
			defer agent.Close()
			if err := agent.DirectSubmitter.Submit(context.Background(), &model.ChatMessage{Name: "alice", Trip: "UsEr01", Text: ".l hello"}, "hello"); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-engine.sent:
				if got.author != "alice" || got.text != tc.want || got.whisper {
					t.Fatalf("delivered %#v, want %q to alice in public", got, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("composed runtime delivered nothing through the engine")
			}
			select {
			case extra := <-engine.sent:
				t.Fatalf("unexpected second delivery %#v", extra)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}
