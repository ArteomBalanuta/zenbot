package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"github.com/ArteomBalanuta/pastor/llm"
	"zenbot/internal/common"
)

const failureReplySecret = "result-secret-that-must-not-leak"

type sendRecord struct {
	nick, message string
	private       bool
}

type recordingEngine struct {
	common.Engine
	sent []sendRecord
	err  error
}

func (e *recordingEngine) SendChatMessage(nick, message string, private bool) (string, error) {
	e.sent = append(e.sent, sendRecord{nick, message, private})
	return message, e.err
}

func testRequest(private bool) pastor.Request {
	return pastor.Request{ID: "request", Context: pastor.Context{Scope: "room", Actor: "alice", Private: private}, Prompt: "do it", Mode: pastor.RequiredReply}
}

type resultTool struct{ result contract.Result }

func (t resultTool) Name() string { return "notify" }
func (t resultTool) Descriptor(pastor.Context) (contract.Descriptor, error) {
	return contract.DescriptorSpec{
		Name:         "notify",
		Label:        "notify",
		Description:  "Test operation",
		Category:     "test",
		Access:       contract.AccessUser,
		Effect:       contract.ReadOnly,
		Mode:         contract.ModelData,
		Parameters:   json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`),
		ResultSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`),
		Reads:        []string{"state"},
		WhenNotUse:   []string{"Only when requested."},
		Idempotent:   true,
		Timeout:      time.Second,
	}.Build()
}
func (t resultTool) Execute(context.Context, pastor.Context, json.RawMessage) (contract.Result, error) {
	return t.result, nil
}

// realIncomplete returns an error produced by Agent.Run: one tool call that
// returns result, followed by a failing model call.
func realIncomplete(t *testing.T, result contract.Result) error {
	t.Helper()
	round := 0
	config := pastor.Config{
		Model: pastor.ModelFunc(func(context.Context, llm.LlmRequest) (llm.LlmResponse, error) {
			round++
			if round == 1 {
				return llm.NewLlmResponse(nil, []llm.LlmToolCall{llm.NewLlmToolCall("call-1", "notify", `{"value":"`+failureReplySecret+`"}`)}, "tool_calls"), nil
			}
			return llm.LlmResponse{}, errors.New("provider cause containing " + failureReplySecret)
		}),
		Tools:                []pastor.Tool{resultTool{result}},
		Limits:               pastor.Limits{MaxSteps: 6, MaxToolCalls: 6, MaxCallsPerTool: 6, MaxToolFailures: 3, ToolTimeout: time.Second},
		MaxPromptChars:       8000,
		MaxContextTokens:     32000,
		ContextReserveTokens: 4096,
		MaxOutputChars:       8000,
		NoReplyMarker:        "NO_REPLY",
	}
	agent, err := pastor.New(config)
	if err != nil {
		t.Fatal(err)
	}
	request := testRequest(false)
	request.Context.Capabilities = []string{}
	_, runErr := agent.Run(context.Background(), request)
	var incomplete *pastor.IncompleteTurnError
	if !errors.As(runErr, &incomplete) {
		t.Fatalf("Run error=%v, want *pastor.IncompleteTurnError", runErr)
	}
	return runErr
}

func TestReplySendsToActorWithWhisperFlag(t *testing.T) {
	for _, private := range []bool{false, true} {
		engine := &recordingEngine{}
		err := Reply(func() common.Engine { return engine })(context.Background(), testRequest(private), pastor.Result{Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		want := []sendRecord{{"alice", "\nhello", private}}
		if fmt.Sprint(engine.sent) != fmt.Sprint(want) {
			t.Fatalf("sent=%v, want %v", engine.sent, want)
		}
	}
}

func TestReplyReturnsSendError(t *testing.T) {
	sendErr := errors.New("send failed")
	engine := &recordingEngine{err: sendErr}
	err := Reply(func() common.Engine { return engine })(context.Background(), testRequest(false), pastor.Result{Text: "x"})
	if !errors.Is(err, sendErr) {
		t.Fatalf("err=%v, want %v", err, sendErr)
	}
}

func TestReplyDoesNotSendAfterCancellation(t *testing.T) {
	engine := &recordingEngine{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := Reply(func() common.Engine { return engine })(ctx, testRequest(false), pastor.Result{Text: "x"})
	if !errors.Is(err, context.Canceled) || len(engine.sent) != 0 {
		t.Fatalf("err=%v sent=%v", err, engine.sent)
	}
}

func TestReplyReportsMissingEngine(t *testing.T) {
	const want = "current master is not constructed"
	for name, resolve := range map[string]func() common.Engine{
		"nil resolver": nil,
		"nil engine":   func() common.Engine { return nil },
	} {
		err := Reply(resolve)(context.Background(), testRequest(false), pastor.Result{Text: "x"})
		if err == nil || err.Error() != want {
			t.Fatalf("%s: err=%v, want %q", name, err, want)
		}
	}
}

func TestFailureUsesReceiptOnlyIncompleteReply(t *testing.T) {
	engine := &recordingEngine{}
	result := contract.ActionErrorResult("uncertain-call", "notify", "ACTION_OUTCOME_UNKNOWN", failureReplySecret, contract.EffectUnknown)
	cause := fmt.Errorf("outer cause containing %s: %w", failureReplySecret, realIncomplete(t, result))

	Failure(func() common.Engine { return engine })(context.Background(), testRequest(true), cause)

	if len(engine.sent) != 1 {
		t.Fatalf("sent=%v", engine.sent)
	}
	got := engine.sent[0]
	if got.nick != "alice" || !got.private {
		t.Fatalf("sent to %q private=%t, want alice whisper", got.nick, got.private)
	}
	for _, want := range []string{"answer is incomplete", "call-1", "notify", "status=failed", "effect=unknown"} {
		if !strings.Contains(got.message, want) {
			t.Fatalf("reply=%q does not contain %q", got.message, want)
		}
	}
	if strings.Contains(got.message, failureReplySecret) {
		t.Fatalf("failure delivery leaked payload or cause: %q", got.message)
	}
}

func TestFailureDoesNotDeliverAfterCancellation(t *testing.T) {
	engine := &recordingEngine{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Failure(func() common.Engine { return engine })(ctx, testRequest(false), errors.New("cancelled"))
	if len(engine.sent) != 0 {
		t.Fatalf("canceled failure delivered %v", engine.sent)
	}
}

func TestFailureWithoutEngineDoesNotPanic(t *testing.T) {
	Failure(func() common.Engine { return nil })(context.Background(), testRequest(false), errors.New("plain"))
	Failure(nil)(context.Background(), testRequest(false), errors.New("plain"))
}

func TestFailureSendErrorIsNotRetried(t *testing.T) {
	engine := &recordingEngine{err: errors.New("send failed")}
	Failure(func() common.Engine { return engine })(context.Background(), testRequest(false), errors.New("plain"))
	if len(engine.sent) != 1 || engine.sent[0].message != genericFailureReply {
		t.Fatalf("sent=%v", engine.sent)
	}
}

func TestFailureReplyFallsBackWithoutExecutionEvidence(t *testing.T) {
	const generic = "failed: the agent could not answer that request."
	for _, cause := range []error{
		nil,
		errors.New("plain provider failure containing " + failureReplySecret),
		(*pastor.IncompleteTurnError)(nil),
	} {
		if got := FailureReply(cause); got != generic {
			t.Fatalf("reply=%q, want %q", got, generic)
		}
	}
	if got := FailureReply(&pastor.IncompleteTurnError{}); got != generic {
		t.Fatalf("reply without receipts=%q, want %q", got, generic)
	}
}

func TestFailureReplyRendersReceiptStatesFromWrappedIncompleteTurn(t *testing.T) {
	committed := contract.ActionSuccessResult("call-1", "notify", map[string]any{"value": "delivered " + failureReplySecret}, 2)
	committed.ActionCount = 3
	partial := contract.ActionErrorResult("call-1", "notify", "DELIVERY_FAILED", failureReplySecret, contract.EffectPartial)
	partial.DeliveryCount, partial.ActionCount = 1, 2
	unknown := contract.ActionErrorResult("call-1", "notify", "ACTION_OUTCOME_UNKNOWN", failureReplySecret, contract.EffectUnknown)
	unknown.ActionCount = 1
	rejected := contract.ActionErrorResult("call-1", "notify", "COMMAND_REJECTED", failureReplySecret, contract.EffectNotStarted)
	skipped := contract.ActionErrorResult("call-1", "notify", "ACTION_NOT_EXECUTED", failureReplySecret, contract.EffectNotStarted)
	skipped.RelatedCallID = "other"

	for _, tc := range []struct {
		name       string
		result     contract.Result
		wantStatus string
		wantEffect string
		wantCounts string
	}{
		{"committed", committed, "status=succeeded", "effect=committed", "deliveries=2, actions=3"},
		{"partial", partial, "status=failed", "effect=partial", "deliveries=1, actions=2"},
		{"unknown", unknown, "status=failed", "effect=unknown", "deliveries=0, actions=1"},
		{"rejected", rejected, "status=rejected", "effect=not-started", "deliveries=0, actions=0"},
		{"skipped", skipped, "status=skipped", "effect=not-started", "deliveries=0, actions=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("outer cause containing %s: %w", failureReplySecret, realIncomplete(t, tc.result))
			reply := FailureReply(wrapped)
			for _, want := range []string{"failed:", "answer is incomplete", "call-1", "notify", tc.wantStatus, tc.wantEffect, tc.wantCounts} {
				if !strings.Contains(reply, want) {
					t.Fatalf("reply=%q does not contain %q", reply, want)
				}
			}
			if strings.Contains(reply, failureReplySecret) {
				t.Fatalf("failure reply leaked a result, argument, or cause payload: %q", reply)
			}
			lower := strings.ToLower(reply)
			for _, forbidden := range []string{"replay", "repeat the whole", "task is complete", "request is complete", "time limit", "time-limit", "partial answer", "partial-answer"} {
				if strings.Contains(lower, forbidden) {
					t.Fatalf("failure reply made an unsafe claim: %q", reply)
				}
			}
		})
	}
}

func TestFailureReplyExcludesReceiptArguments(t *testing.T) {
	reply := FailureReply(&pastor.IncompleteTurnError{Receipts: []pastor.Receipt{{
		CallID:    "c",
		Tool:      "t",
		Arguments: json.RawMessage(`{"secret":"` + failureReplySecret + `"}`),
		Status:    "success",
	}}})
	if strings.Contains(reply, failureReplySecret) || strings.Contains(reply, "secret") {
		t.Fatalf("reply rendered call arguments: %q", reply)
	}
}

func TestFailureSendsPublicVisibilityWhenRequestIsPublic(t *testing.T) {
	engine := &recordingEngine{}
	Failure(func() common.Engine { return engine })(context.Background(), testRequest(false), errors.New("plain"))
	if len(engine.sent) != 1 || engine.sent[0].private || engine.sent[0].nick != "alice" {
		t.Fatalf("sent=%v, want one public message to alice", engine.sent)
	}
}

func TestFailureReplySeparatesOutcomeStatusFromEffectState(t *testing.T) {
	for _, tc := range []struct {
		name, code, wantStatus, wantEffect string
		state                              contract.EffectState
	}{
		{"rejected with partial effects", "COMMAND_REJECTED", "status=rejected", "effect=partial", contract.EffectPartial},
		{"rejected with unknown effects", "COMMAND_REJECTED", "status=rejected", "effect=unknown", contract.EffectUnknown},
		{"failed after committed effect", "UNVERIFIED_ROOM_DELIVERY", "status=failed", "effect=committed", contract.EffectCommitted},
	} {
		reply := FailureReply(&pastor.IncompleteTurnError{Receipts: []pastor.Receipt{{CallID: "c", Tool: "t", Status: "error", Code: tc.code, EffectState: tc.state}}})
		for _, want := range []string{tc.wantStatus, tc.wantEffect} {
			if !strings.Contains(reply, want) {
				t.Fatalf("%s: reply=%q does not contain %q", tc.name, reply, want)
			}
		}
	}
}

func TestFailureReplyPreservesMixedReceiptOrder(t *testing.T) {
	reply := FailureReply(&pastor.IncompleteTurnError{Receipts: []pastor.Receipt{
		{CallID: "read-call", Tool: "room_users", Status: "success"},
		{CallID: "rejected-call", Tool: "ban", Status: "error", Code: "COMMAND_REJECTED", EffectState: contract.EffectNotCommitted},
		{CallID: "unknown-call", Tool: "send", Status: "error", Code: "ACTION_OUTCOME_UNKNOWN", EffectState: contract.EffectUnknown},
	}})
	positions := []int{strings.Index(reply, "read-call"), strings.Index(reply, "rejected-call"), strings.Index(reply, "unknown-call")}
	if positions[0] < 0 || positions[0] >= positions[1] || positions[1] >= positions[2] {
		t.Fatalf("mixed receipts were missing or reordered: %q", reply)
	}
	for _, want := range []string{"status=succeeded", "effect=unspecified", "status=rejected", "effect=not-committed", "status=failed", "effect=unknown"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("reply=%q does not contain %q", reply, want)
		}
	}
}

func TestFailureReplyBoundsHostileReceiptIdentitiesAndReportsOmissions(t *testing.T) {
	receipts := []pastor.Receipt{{
		CallID: "hostile\ncall\t" + strings.Repeat("😀", 500),
		Tool:   "tool\rname\x00" + strings.Repeat("界", 500),
		Status: "success",
	}}
	for index := 1; index < 100; index++ {
		receipts = append(receipts, pastor.Receipt{CallID: fmt.Sprintf("call-%03d", index), Tool: "notify", Status: "success", DeliveryCount: 1})
	}

	reply := FailureReply(&pastor.IncompleteTurnError{Receipts: receipts})
	if !utf8.ValidString(reply) || len([]rune(reply)) > 2000 {
		t.Fatalf("reply is invalid or exceeds 2000 runes: valid=%t runes=%d", utf8.ValidString(reply), len([]rune(reply)))
	}
	if strings.ContainsAny(reply, "\n\r\x00") {
		t.Fatalf("hostile receipt identity broke single-line output: %q", reply)
	}
	if !strings.Contains(reply, "omitted receipts:") || !strings.HasSuffix(reply, ".") {
		t.Fatalf("bounded reply did not report omitted receipts: %q", reply)
	}
	if strings.Contains(reply, strings.Repeat("😀", 100)) || strings.Contains(reply, strings.Repeat("界", 100)) {
		t.Fatalf("reply failed to bound receipt identity: %q", reply)
	}
	if !strings.Contains(reply, `"hostile call `) || !strings.Contains(reply, `..."`) {
		t.Fatalf("identity was not cleaned, cut and quoted: %q", reply)
	}
	if got := boundedReceiptIdentity(" \t\n"); got != `"unknown"` {
		t.Fatalf("empty identity=%s", got)
	}
}
