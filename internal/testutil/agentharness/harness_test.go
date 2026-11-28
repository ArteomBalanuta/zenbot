package agentharness

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
)

type fakeTool struct {
	name   string
	effect contract.Effect
	result func(callID string) contract.Result
	runs   atomic.Int32
}

func (f *fakeTool) Name() string { return f.name }

func (f *fakeTool) Descriptor(pastor.Context) (contract.Descriptor, error) {
	return contract.DescriptorSpec{
		Name: f.name, Label: f.name, Description: "fake " + f.name, Category: "test",
		Access: contract.AccessUser, Effect: f.effect, Mode: contract.ModelData,
		Parameters:   json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		ResultSchema: json.RawMessage(`{"type":"object","additionalProperties":true}`),
		WhenNotUse:   []string{"never in production"},
	}.Build()
}

func (f *fakeTool) Execute(ctx context.Context, _ pastor.Context, _ json.RawMessage) (contract.Result, error) {
	f.runs.Add(1)
	call, _ := pastor.ToolCallFrom(ctx)
	return f.result(call.CallID), nil
}

func newRead() *fakeTool {
	return &fakeTool{name: "fake_read", effect: contract.ReadOnly, result: func(id string) contract.Result {
		return contract.SuccessResult(id, "fake_read", map[string]any{"value": 7})
	}}
}

func newAction(name string, state contract.EffectState) *fakeTool {
	return &fakeTool{name: name, effect: contract.Action, result: func(id string) contract.Result {
		if state == contract.EffectUnknown {
			return contract.ActionErrorResult(id, name, "ACTION_OUTCOME_UNKNOWN", "unclear", contract.EffectUnknown)
		}
		return contract.ActionSuccessResult(id, name, map[string]any{"ok": true}, 0)
	}}
}

func publicRequest() pastor.Request {
	return pastor.Request{Context: pastor.Context{Scope: "room", Actor: "alice"}, Prompt: "go"}
}

func TestRunDecodesEnvelopesAndRecordsRequests(t *testing.T) {
	out := Run(context.Background(), Script{
		Tools:   []pastor.Tool{newRead(), newAction("fake_action", contract.EffectCommitted)},
		Request: publicRequest(),
		Rounds: [][]Call{
			{{ID: "r1", Tool: "fake_read"}},
			{{Tool: "fake_action", Arguments: json.RawMessage(`{}`)}},
		},
		Answer: "finished",
	})
	if out.Err != nil {
		t.Fatalf("Run error: %v", out.Err)
	}
	if out.Result.Text != "finished" {
		t.Fatalf("answer = %q", out.Result.Text)
	}
	if len(out.Requests) != 3 || len(out.Offered) != 3 {
		t.Fatalf("requests=%d offered=%d, want 3", len(out.Requests), len(out.Offered))
	}
	for _, names := range out.Offered {
		names = domainTools(names)
		sort.Strings(names)
		if !reflect.DeepEqual(names, []string{"fake_action", "fake_read"}) {
			t.Fatalf("offered %v", names)
		}
	}
	if len(out.Observations) != 2 {
		t.Fatalf("observations = %d, want 2", len(out.Observations))
	}
	got, ok := out.Observation("r1")
	if !ok || got.Tool != "fake_read" || got.Status != "success" || len(got.Raw) == 0 {
		t.Fatalf("read observation = %+v ok=%v", got, ok)
	}
	var data struct{ Value int }
	if err := json.Unmarshal(got.Data, &data); err != nil || data.Value != 7 {
		t.Fatalf("data = %s err=%v", got.Data, err)
	}
	act, ok := out.Observation("call-2")
	if !ok || act.Tool != "fake_action" || !act.EffectsCommitted || act.EffectState != contract.EffectCommitted || act.ActionCount != 1 {
		t.Fatalf("action observation = %+v ok=%v", act, ok)
	}
	if _, ok := out.Observation("missing"); ok {
		t.Fatal("unexpected observation for unknown call")
	}
}

func TestUnknownEffectBlocksLaterActionsButNotReads(t *testing.T) {
	read := newRead()
	first := newAction("first_action", contract.EffectUnknown)
	second := newAction("second_action", contract.EffectCommitted)
	out := Run(context.Background(), Script{
		Tools:   []pastor.Tool{read, first, second},
		Request: publicRequest(),
		Rounds: [][]Call{
			{{ID: "a1", Tool: "first_action"}},
			{{ID: "a2", Tool: "second_action"}, {ID: "r1", Tool: "fake_read"}},
		},
	})
	if out.Err != nil {
		t.Fatalf("Run error: %v", out.Err)
	}
	a1, ok := out.Observation("a1")
	if !ok || a1.Code != "ACTION_OUTCOME_UNKNOWN" || a1.EffectState != contract.EffectUnknown || a1.Status != "error" {
		t.Fatalf("a1 = %+v ok=%v", a1, ok)
	}
	if second.runs.Load() != 0 {
		t.Fatalf("later action executed %d times", second.runs.Load())
	}
	if a2, ok := out.Observation("a2"); !ok || a2.Status != "error" {
		t.Fatalf("a2 = %+v ok=%v", a2, ok)
	}
	if r1, ok := out.Observation("r1"); !ok || r1.Status != "success" || read.runs.Load() != 1 {
		t.Fatalf("r1 = %+v ok=%v runs=%d", r1, ok, read.runs.Load())
	}
}

func TestPrivateContextIsOfferedNoTools(t *testing.T) {
	request := publicRequest()
	request.Context.Private = true
	out := Run(context.Background(), Script{Tools: []pastor.Tool{newRead()}, Request: request})
	if out.Err != nil {
		t.Fatalf("Run error: %v", out.Err)
	}
	if len(out.Offered) != 1 || len(out.Offered[0]) != 0 {
		t.Fatalf("offered = %v, want no tools", out.Offered)
	}
}

func TestOfferedFollowsPolicyAllowTool(t *testing.T) {
	policy := pastor.PolicyFuncs{
		SystemPrompt: func(pastor.Request) (string, error) { return "p", nil },
		ToolAllowed:  func(_ pastor.Request, name string) bool { return name == "fake_read" },
	}
	out := Run(context.Background(), Script{
		Tools:   []pastor.Tool{newRead(), newAction("fake_action", contract.EffectCommitted)},
		Policy:  policy,
		Request: publicRequest(),
	})
	if out.Err != nil {
		t.Fatalf("Run error: %v", out.Err)
	}
	if got := domainTools(out.Offered[0]); !reflect.DeepEqual(got, []string{"fake_read"}) {
		t.Fatalf("offered = %v", out.Offered[0])
	}
}

func TestDefaultsForBlankPromptIDsPolicyAndLimits(t *testing.T) {
	request := publicRequest()
	request.Prompt = "  "
	out := Run(context.Background(), Script{
		Tools:   []pastor.Tool{newRead()},
		Request: request,
		Rounds:  [][]Call{{{Tool: "fake_read"}, {Tool: "fake_read"}}},
	})
	if out.Err != nil {
		t.Fatalf("Run error: %v", out.Err)
	}
	for _, id := range []string{"call-1", "call-2"} {
		if _, ok := out.Observation(id); !ok {
			t.Fatalf("missing observation %s", id)
		}
	}
	if out.Result.Text != "done" {
		t.Fatalf("answer = %q, want done", out.Result.Text)
	}
	for _, names := range out.Offered {
		if !reflect.DeepEqual(domainTools(names), []string{"fake_read"}) {
			t.Fatalf("offered = %v, want only the supplied tool", names)
		}
		for _, name := range names {
			switch name {
			case "fake_read", "read_tool_result":
			default:
				t.Fatalf("unexpected tool offered: %s", name)
			}
		}
	}
}

// domainTools drops read_tool_result, the result-retrieval helper Pastor adds
// beside any read tool.
func domainTools(names []string) []string {
	out := []string{}
	for _, name := range names {
		if name != "read_tool_result" {
			out = append(out, name)
		}
	}
	return out
}
