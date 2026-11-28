package tool_test

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/commandgateway"
	agenttool "zenbot/internal/agent/tool"
	commandcatalog "zenbot/internal/command/catalog"
	"zenbot/internal/testutil/agentharness"
)

func saturnAgentTools(gateway commandgateway.Gateway) []pastor.Tool {
	tools := []pastor.Tool{agenttool.UserMessageHistory{}, agenttool.RoomUsers{}, agenttool.RunCommand{Gateway: gateway}}
	for _, entry := range commandcatalog.AgentEntries() {
		tools = append(tools, agenttool.SaturnCommand{Definition: entry, Gateway: gateway})
	}
	return tools
}

func TestSaturnAgentModerationReviewOffersOnlyMuteAndNativeReads(t *testing.T) {
	caller, err := api.NewContextWithModerationTarget(
		"room", "bot", "creator", "", false, []string{"alice"},
		[]api.Capability{api.ModerationCommands, api.PermanentBan, api.AdminCommands}, "alice",
	)
	if err != nil {
		t.Fatal(err)
	}
	outcome := agentharness.Run(context.Background(), agentharness.Script{
		Tools:   saturnAgentTools(&runCommandGatewayStub{}),
		Request: pastor.Request{ID: "review", Context: caller, Mode: pastor.Silent},
	})
	if outcome.Err != nil {
		t.Fatal(outcome.Err)
	}
	if len(outcome.Offered) == 0 {
		t.Fatal("model was never called")
	}
	got := append([]string(nil), outcome.Offered[0]...)
	sort.Strings(got)
	// Pastor adds its own read_tool_result helper whenever a read tool is offered.
	if want := []string{"read_tool_result", "room_users", "saturn_mute", "user_message_history"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("review offered %v, want %v", got, want)
	}
}

func TestSaturnAgentKickWithoutRoomDeliveryIsCommittedSuccess(t *testing.T) {
	moderator, err := api.NewContextWithCapabilities("room", "moderator", "trip", "", false, []string{}, []api.Capability{api.ModerationCommands})
	if err != nil {
		t.Fatal(err)
	}
	gateway := &runCommandGatewayStub{result: commandgateway.Execution{
		Status:           commandgateway.OutcomeSucceeded,
		EffectsCommitted: true,
		Action:           &commandgateway.ActionReceipt{Count: 1},
	}}
	outcome := agentharness.Run(context.Background(), agentharness.Script{
		Tools:   []pastor.Tool{agenttool.SaturnCommand{Definition: agentCommandDefinition(t, "kick"), Gateway: gateway}},
		Request: pastor.Request{ID: "kick", Context: moderator},
		Rounds:  [][]agentharness.Call{{{ID: "kick-call", Tool: "saturn_kick", Arguments: json.RawMessage(`{"nick":"raider"}`)}}},
	})
	if outcome.Err != nil {
		t.Fatal(outcome.Err)
	}
	observation, ok := outcome.Observation("kick-call")
	if !ok {
		t.Fatalf("no observation for kick: %#v", outcome.Observations)
	}
	if observation.Status != "success" || !observation.EffectsCommitted || observation.EffectState != contract.EffectCommitted ||
		observation.ActionCount != 1 || observation.DeliveryCount != 0 {
		t.Fatalf("observation=%#v raw=%s", observation, observation.Raw)
	}
	if gateway.calls != 1 {
		t.Fatalf("gateway calls=%d, want 1", gateway.calls)
	}
}
