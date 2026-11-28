package command

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/tool"
	commandcatalog "zenbot/internal/command/catalog"
	"zenbot/internal/common"
	"zenbot/internal/model"
	"zenbot/internal/repository"
	"zenbot/internal/service"
	"zenbot/internal/testutil/agentharness"
	"zenbot/internal/testutil/sqlitefixture"
)

type receiptRoomDirectory struct{}

func (receiptRoomDirectory) FindRoomUsers(room string) (tool.RoomUserSnapshot, bool) {
	return tool.RoomUserSnapshot{Room: room, Users: []string{"caller"}}, true
}

// receiptScript runs one scripted turn for the caller, one call per round.
func receiptScript(caller api.Context, tools []pastor.Tool, calls ...agentharness.Call) agentharness.Outcome {
	rounds := make([][]agentharness.Call, len(calls))
	for i, call := range calls {
		rounds[i] = []agentharness.Call{call}
	}
	return agentharness.Run(context.Background(), agentharness.Script{
		Tools:   tools,
		Request: pastor.Request{ID: "receipt", Context: caller, Mode: pastor.Direct},
		Rounds:  rounds,
	})
}

func receiptObservation(t *testing.T, out agentharness.Outcome, id string) agentharness.Observation {
	t.Helper()
	got, ok := out.Observation(id)
	if !ok {
		t.Fatalf("no observation for %q: err=%v observations=%+v", id, out.Err, out.Observations)
	}
	return got
}

func TestMutationReceiptToolExecutorPreservesUnknownAndBlocksReplay(t *testing.T) {
	db := sqlitefixture.Open(t, "mutation-receipt-tool")
	e := &gatewayEngine{commandEngineStub: commandEngineStub{bundle: &service.Bundle{Notes: &service.NoteService{DB: db.DB}}}, sendErr: errors.New("private transport credential")}
	definition, _ := commandcatalog.AgentEntry("note")
	save := tool.SaturnCommand{Definition: definition, Gateway: NewAgentCommandGateway(e)}
	read := tool.RoomUsers{Directory: receiptRoomDirectory{}}
	caller, _ := api.NewContext("room", "caller", "Trip", "", false, []string{})
	args := json.RawMessage(`{"text":"private note body"}`)
	out := receiptScript(caller, []pastor.Tool{save, read},
		agentharness.Call{ID: "first", Tool: save.Name(), Arguments: args},
		agentharness.Call{ID: "repeat", Tool: save.Name(), Arguments: args},
		agentharness.Call{ID: "different", Tool: save.Name(), Arguments: json.RawMessage(`{"text":"a different note"}`)},
		agentharness.Call{ID: "read", Tool: read.Name(), Arguments: json.RawMessage(`{}`)},
	)
	got := receiptObservation(t, out, "first")
	if got.Status == "success" || got.Code != "ACTION_OUTCOME_UNKNOWN" || got.EffectState != contract.EffectUnknown || !got.EffectsCommitted || got.ActionCount != 1 || got.DeliveryCount != 0 {
		t.Fatalf("lost committed receipt: %+v", got)
	}
	if strings.Contains(string(got.Raw), "private") || strings.Contains(string(got.Raw), "credential") {
		t.Fatalf("private error exposed: %+v", got)
	}
	for _, id := range []string{"repeat", "different"} {
		blocked := receiptObservation(t, out, id)
		if blocked.Status == "success" || blocked.Code != "TOOL_NOT_ALLOWED" || blocked.EffectState != contract.EffectNotStarted {
			t.Fatalf("action %s not blocked: %+v", id, blocked)
		}
	}
	observed := receiptObservation(t, out, "read")
	if observed.Status != "success" || !strings.Contains(string(observed.Raw), "caller") {
		t.Fatalf("read blocked: %+v", observed)
	}
	var rows int
	if err := db.DB.QueryRow("SELECT COUNT(*) FROM notes").Scan(&rows); err != nil || rows != 1 || e.sends != 1 {
		t.Fatalf("rows=%d sends=%d err=%v", rows, e.sends, err)
	}
}

func TestMutationReceiptShadowRemovalOnlyCountsChangedRows(t *testing.T) {
	db := sqlitefixture.Open(t, "mutation-receipt-shadow-rows")
	s := &service.ShadowBanService{Repo: db}
	ctx, receipt := common.WithMutationRecorder(context.Background())
	if changed, err := s.Remove(ctx, "absent"); err != nil || changed != 0 || receipt.Count() != 0 {
		t.Fatalf("empty targeted delete: changed=%d err=%v count=%d", changed, err, receipt.Count())
	}
	if changed, err := s.RemoveAll(ctx); err != nil || changed != 0 || receipt.Count() != 0 {
		t.Fatalf("empty bulk delete: changed=%d err=%v count=%d", changed, err, receipt.Count())
	}
	if err := s.Persist(ctx, repository.ShadowBanRecord{Name: "One"}); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.Remove(ctx, "One"); err != nil || changed != 1 || receipt.Count() != 2 {
		t.Fatalf("targeted delete: changed=%d err=%v count=%d", changed, err, receipt.Count())
	}
	if err := s.Persist(ctx, repository.ShadowBanRecord{Name: "Two"}); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.RemoveAll(ctx); err != nil || changed != 1 || receipt.Count() != 4 {
		t.Fatalf("bulk delete: changed=%d err=%v count=%d", changed, err, receipt.Count())
	}
}

func TestMutationReceiptToolExecutorDoesNotReplaySuccessfulCommit(t *testing.T) {
	db := sqlitefixture.Open(t, "mutation-receipt-success-tool")
	e := &gatewayEngine{commandEngineStub: commandEngineStub{bundle: &service.Bundle{Notes: &service.NoteService{DB: db.DB}}}}
	definition, _ := commandcatalog.AgentEntry("note")
	save := tool.SaturnCommand{Definition: definition, Gateway: NewAgentCommandGateway(e)}
	caller, _ := api.NewContext("room", "caller", "Trip", "", false, []string{})
	args := json.RawMessage(`{"text":"private note body"}`)
	out := receiptScript(caller, []pastor.Tool{save},
		agentharness.Call{ID: "first", Tool: save.Name(), Arguments: args},
		agentharness.Call{ID: "repeat", Tool: save.Name(), Arguments: args},
	)
	got := receiptObservation(t, out, "first")
	if got.Status != "success" || !got.EffectsCommitted || got.ActionCount != 2 || got.DeliveryCount != 1 {
		t.Fatalf("source plus transport counts changed: %+v", got)
	}
	repeat := receiptObservation(t, out, "repeat")
	if repeat.Status == "success" || repeat.Code != "DUPLICATE_TOOL_CALL" || repeat.EffectState != contract.EffectNotStarted {
		t.Fatalf("repeat permitted: %+v", repeat)
	}
	var rows int
	if err := db.DB.QueryRow("SELECT COUNT(*) FROM notes").Scan(&rows); err != nil || rows != 1 || e.sends != 1 {
		t.Fatalf("rows=%d sends=%d err=%v", rows, e.sends, err)
	}
}

func TestMutationReceiptToolExecutorPreservesKnownPartialSource(t *testing.T) {
	db := sqlitefixture.Open(t, "mutation-receipt-partial-tool")
	e := &mutationExitEngine{gatewayEngine: &gatewayEngine{commandEngineStub: commandEngineStub{bundle: &service.Bundle{ShadowBans: &service.ShadowBanService{Repo: db}}, users: map[string]*model.User{"Present": {Name: "Present", Trip: "ExactTrip"}}}}, kickErr: repository.ErrNotFound}
	definition, _ := commandcatalog.AgentEntry("shadowban")
	action := tool.SaturnCommand{Definition: definition, Gateway: NewAgentCommandGateway(e)}
	caller, _ := api.NewContextWithCapabilities("room", "caller", "Trip", "", false, []string{}, []api.Capability{api.ModerationCommands})
	args := json.RawMessage(`{"mode":"exact","target":"Present"}`)
	out := receiptScript(caller, []pastor.Tool{action},
		agentharness.Call{ID: "first", Tool: action.Name(), Arguments: args},
		agentharness.Call{ID: "repeat", Tool: action.Name(), Arguments: args},
	)
	got := receiptObservation(t, out, "first")
	if got.Status == "success" || got.Code != "NOT_FOUND" || got.EffectState != contract.EffectPartial || !got.EffectsCommitted || got.ActionCount != 1 || got.DeliveryCount != 0 {
		t.Fatalf("partial receipt lost: %+v", got)
	}
	repeat := receiptObservation(t, out, "repeat")
	if repeat.Status == "success" || repeat.Code != "DUPLICATE_TOOL_CALL" || repeat.EffectState != contract.EffectNotStarted {
		t.Fatalf("partial commit replayed: %+v", repeat)
	}
	var rows int
	if err := db.DB.QueryRow("SELECT COUNT(*) FROM banned_users WHERE name='Present'").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
}

func TestMutationReceiptToolExecutorUnknownCommitNeverBecomesRetryable(t *testing.T) {
	db := sqlitefixture.Open(t, "mutation-receipt-unknown-commit-tool")
	e := &gatewayEngine{commandEngineStub: commandEngineStub{bundle: &service.Bundle{Users: &service.UserService{Identity: receiptIdentity{IdentityRepository: db, sourceErr: repository.ErrCommitOutcomeUnknown}}}}, sendErr: errors.New("ack failed")}
	definition, _ := commandcatalog.AgentEntry("register")
	action := tool.SaturnCommand{Definition: definition, Gateway: NewAgentCommandGateway(e)}
	caller, _ := api.NewContextWithCapabilities("room", "caller", "Trip", "", false, []string{}, []api.Capability{api.AdminCommands, api.ModerationCommands})
	args := json.RawMessage(`{"nick":"Name","trip":"ExactTrip"}`)
	out := receiptScript(caller, []pastor.Tool{action},
		agentharness.Call{ID: "first", Tool: action.Name(), Arguments: args},
		agentharness.Call{ID: "repeat", Tool: action.Name(), Arguments: args},
	)
	got := receiptObservation(t, out, "first")
	if got.Code != "ACTION_OUTCOME_UNKNOWN" || got.EffectState != contract.EffectUnknown || got.EffectsCommitted || got.ActionCount != 0 {
		t.Fatalf("unknown commit manufactured receipt or retry: %+v", got)
	}
	repeat := receiptObservation(t, out, "repeat")
	if repeat.Status == "success" || repeat.Code != "TOOL_NOT_ALLOWED" || repeat.EffectState != contract.EffectNotStarted || e.sends != 1 {
		t.Fatalf("unknown commit replayed: %+v sends=%d", repeat, e.sends)
	}
}
