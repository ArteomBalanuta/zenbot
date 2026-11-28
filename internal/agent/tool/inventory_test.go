package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"zenbot/internal/agent/api"
	agenttool "zenbot/internal/agent/tool"
	"zenbot/internal/config"
	"zenbot/internal/testutil/agentharness"
)

type inventoryTool struct {
	name          string
	capability    api.Capability
	descriptorErr error
	primaryIntent string
	internalOnly  bool
	// executed counts Execute calls when non-nil.
	executed *atomic.Int32
}

func (t inventoryTool) Name() string { return t.name }

func (t inventoryTool) Descriptor(pastor.Context) (contract.Descriptor, error) {
	if t.descriptorErr != nil {
		return contract.Descriptor{}, t.descriptorErr
	}
	capabilities := []string(nil)
	if t.capability != "" {
		capabilities = []string{string(t.capability)}
	}
	options := []contract.DescriptorOption(nil)
	if t.primaryIntent != "" {
		options = append(options, contract.WithPrimaryIntent(t.primaryIntent))
	}
	if t.internalOnly {
		options = append(options, contract.WithInternalFallback())
	}
	return contract.NewDescriptor(
		t.name, t.name, "Read test data.", "test", contract.AccessUser,
		contract.ReadOnly, contract.ModelData,
		contract.SchemaObject(nil, nil, false), capabilities, nil, true, time.Second,
		contract.SchemaObject(nil, nil, true), []string{"test"}, nil,
		[]string{"Do not use for writes."}, options...,
	)
}

func (t inventoryTool) Execute(context.Context, pastor.Context, json.RawMessage) (contract.Result, error) {
	if t.executed != nil {
		t.executed.Add(1)
	}
	return contract.SuccessResult("call", t.name, map[string]any{}), nil
}

func inventoryCaller(t *testing.T, capabilities ...api.Capability) pastor.Context {
	t.Helper()
	if capabilities == nil {
		capabilities = []api.Capability{}
	}
	caller, err := api.NewContextWithCapabilities("programming", "jill", "", "hash", false, []string{"jill"}, capabilities)
	if err != nil {
		t.Fatal(err)
	}
	return caller
}

// inventoryOffered returns the first model request's tool inventory. Pastor
// adds its own read_tool_result helper to every request inventory, also when
// no read tool is offered, so the result always contains it.
func inventoryOffered(t *testing.T, tools []pastor.Tool, caller pastor.Context) []string {
	t.Helper()
	outcome := agentharness.Run(context.Background(), agentharness.Script{
		Tools:   tools,
		Request: pastor.Request{ID: "inventory", Context: caller},
	})
	if outcome.Err != nil {
		t.Fatalf("turn failed: %v", outcome.Err)
	}
	if len(outcome.Offered) == 0 {
		t.Fatal("model was never called")
	}
	return outcome.Offered[0]
}

// zenbotOffered drops Pastor's read_tool_result helper, leaving only the
// tools the test composed, in the order the model was offered them.
func zenbotOffered(names []string) []string {
	out := []string{}
	for _, name := range names {
		if name != "read_tool_result" {
			out = append(out, name)
		}
	}
	return out
}

func inventorySet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

func TestInventoryIsDeterministicAndCapabilityFiltered(t *testing.T) {
	tools := []pastor.Tool{
		inventoryTool{name: "zeta"},
		inventoryTool{name: "admin_only", capability: api.AdminCommands},
		inventoryTool{name: "alpha"},
	}
	caller := inventoryCaller(t)
	first := inventoryOffered(t, tools, caller)
	for run := 0; run < 5; run++ {
		if got := inventoryOffered(t, tools, caller); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d offered %v, first run offered %v", run, got, first)
		}
	}
	// Pins the sorted order: removing the inventory sort (the composition
	// order is zeta, admin_only, alpha) offers zeta before alpha and fails.
	if got, want := zenbotOffered(first), []string{"alpha", "zeta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("offered zenbot tools = %v, want %v", got, want)
	}
	offered := inventorySet(first)
	if offered["admin_only"] || !offered["alpha"] || !offered["zeta"] {
		t.Fatalf("public caller offered %v", first)
	}
	if admin := inventoryOffered(t, tools, inventoryCaller(t, api.AdminCommands)); !inventorySet(admin)["admin_only"] {
		t.Fatalf("admin caller offered %v, want admin_only", admin)
	}
}

func TestInventoryDatabaseToolsRequireDynamicSQL(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		tools := []pastor.Tool{
			agenttool.DatabaseSchema{Enabled: enabled},
			agenttool.DatabaseSQL{Config: config.AgentSqlConfig{Enabled: enabled}},
		}
		without := inventorySet(inventoryOffered(t, tools, inventoryCaller(t)))
		if without["database_schema"] || without["database_sql"] {
			t.Fatalf("enabled=%v: database tools offered without DYNAMIC_SQL: %v", enabled, without)
		}
		with := inventorySet(inventoryOffered(t, tools, inventoryCaller(t, api.DynamicSQL)))
		if !with["database_schema"] || !with["database_sql"] {
			t.Fatalf("enabled=%v: DYNAMIC_SQL caller offered %v", enabled, with)
		}
	}
}

// A failing Descriptor is a composition failure: pastor.New returns the
// descriptor error wrapped with %w before any model request is built. The test
// fails if the error is swallowed (agent builds), loses its %w chain, or the
// broken tool reaches a model request.
func TestInventoryDescriptorFailureFailsComposition(t *testing.T) {
	want := errors.New("descriptor sentinel")
	outcome := agentharness.Run(context.Background(), agentharness.Script{
		Tools: []pastor.Tool{
			inventoryTool{name: "healthy"},
			inventoryTool{name: "broken", descriptorErr: want},
		},
		Request: pastor.Request{ID: "descriptor", Context: inventoryCaller(t)},
	})
	if !errors.Is(outcome.Err, want) {
		t.Fatalf("error = %v, want it to wrap %v", outcome.Err, want)
	}
	if len(outcome.Requests) != 0 || len(outcome.Offered) != 0 {
		t.Fatalf("model saw requests=%d offered=%v after composition failed", len(outcome.Requests), outcome.Offered)
	}
}

func TestInventoryDuplicatePrimaryIntentFailsCompositionNamingBothTools(t *testing.T) {
	outcome := agentharness.Run(context.Background(), agentharness.Script{
		Tools: []pastor.Tool{
			inventoryTool{name: "managed_presence", primaryIntent: "room_presence"},
			inventoryTool{name: "remote_presence", primaryIntent: "room_presence"},
		},
		Request: pastor.Request{ID: "intent", Context: inventoryCaller(t)},
	})
	if outcome.Err == nil {
		t.Fatal("duplicate primary intent was exposed to the model")
	}
	for _, name := range []string{"managed_presence", "remote_presence"} {
		if !strings.Contains(outcome.Err.Error(), name) {
			t.Fatalf("error %q does not name %q", outcome.Err, name)
		}
	}
	if len(outcome.Offered) != 0 {
		t.Fatalf("colliding tools reached the model: %v", outcome.Offered)
	}
}

func TestInventoryOmitsInternalFallbackTools(t *testing.T) {
	offered := inventoryOffered(t, []pastor.Tool{
		inventoryTool{name: "authoritative", primaryIntent: "room_presence"},
		inventoryTool{name: "legacy_fallback", primaryIntent: "room_presence", internalOnly: true},
	}, inventoryCaller(t))
	set := inventorySet(offered)
	if !set["authoritative"] || set["legacy_fallback"] {
		t.Fatalf("offered=%v", offered)
	}
}

// A model call to an internal-fallback tool is refused and the tool never
// runs. The test fails if the fallback becomes model-callable: Execute would
// count 1 and the observation would no longer be a not-started error.
func TestInventoryInternalFallbackToolIsNotCallable(t *testing.T) {
	var executed atomic.Int32
	outcome := agentharness.Run(context.Background(), agentharness.Script{
		Tools: []pastor.Tool{
			inventoryTool{name: "authoritative", primaryIntent: "room_presence"},
			inventoryTool{name: "legacy_fallback", primaryIntent: "room_presence", internalOnly: true, executed: &executed},
		},
		Request: pastor.Request{ID: "fallback", Context: inventoryCaller(t)},
		Rounds:  [][]agentharness.Call{{{ID: "fb", Tool: "legacy_fallback"}}},
	})
	if outcome.Err != nil {
		t.Fatalf("turn failed: %v", outcome.Err)
	}
	observation, ok := outcome.Observation("fb")
	if !ok {
		t.Fatalf("no observation for the fallback call: %+v", outcome.Observations)
	}
	if observation.Status != "error" || observation.Code != "TOOL_NOT_ALLOWED" || observation.EffectState != contract.EffectNotStarted {
		t.Fatalf("fallback call observation = %+v", observation)
	}
	if got := executed.Load(); got != 0 {
		t.Fatalf("internal fallback tool executed %d times", got)
	}
}

func TestInventoryPrimaryIntentOwners(t *testing.T) {
	creator := inventoryCaller(t, api.ModerationCommands, api.PermanentBan, api.AdminCommands)
	tools := saturnAgentTools(&runCommandGatewayStub{})
	offered := inventorySet(inventoryOffered(t, tools, creator))
	if !offered["saturn_prefix"] || !offered["saturn_ban"] {
		t.Fatalf("creator inventory is incomplete: %v", offered)
	}
	owners := map[string][]string{}
	for _, candidate := range tools {
		if !offered[candidate.Name()] {
			continue
		}
		descriptor, err := candidate.Descriptor(creator)
		if err != nil {
			t.Fatal(err)
		}
		owners[descriptor.PrimaryIntent()] = append(owners[descriptor.PrimaryIntent()], candidate.Name())
	}
	for intent, want := range map[string]string{
		"current_room_presence":     "room_users",
		"remote_room_presence":      "saturn_list",
		"named_user_public_history": "user_message_history",
		"trip_nicknames":            "saturn_nicks",
	} {
		if got := owners[intent]; len(got) != 1 || got[0] != want {
			t.Fatalf("primary intent %q owners=%v, want [%s]", intent, got, want)
		}
	}
}

func TestInventoryHidesAdminCommandFromPublicCaller(t *testing.T) {
	offered := inventorySet(inventoryOffered(t, saturnAgentTools(&runCommandGatewayStub{}), inventoryCaller(t)))
	if offered["saturn_prefix"] || offered["saturn_ban"] {
		t.Fatalf("admin command offered to public caller: %v", offered)
	}
}
