package live

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"

	"zenbot/internal/agent/api"
)

// scriptedAgent builds a Pastor agent without tools around a scripted model.
// A nil policy selects Pastor's default, whose model input is the prompt.
func scriptedAgent(t *testing.T, model pastor.ModelFunc, policy pastor.Policy, memory *pastor.Memory) *pastor.Agent {
	t.Helper()
	agent, err := pastor.New(pastor.Config{
		Model:                model,
		Policy:               policy,
		Memory:               memory,
		Limits:               pastor.Limits{MaxSteps: 2, MaxToolCalls: 1, MaxCallsPerTool: 1, MaxToolFailures: 1, ToolTimeout: time.Second},
		MaxPromptChars:       8000,
		MaxContextTokens:     64000,
		ContextReserveTokens: 2048,
		MaxOutputChars:       8000,
		NoReplyMarker:        "NO_REPLY",
	})
	if err != nil {
		t.Fatal(err)
	}
	return agent
}

// scriptedRuntime builds a runtime with one worker and no queue.
func scriptedRuntime(t *testing.T, agent *pastor.Agent, deliver pastor.Delivery, failure pastor.FailureDelivery) *pastor.Runtime {
	t.Helper()
	rt, err := pastor.NewRuntime(pastor.RuntimeConfig{MaxConcurrent: 1, QueueCapacity: 0}, agent, deliver, failure)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

// scriptedPrompt returns the newest user message, which is the request's
// prompt under Pastor's default policy.
func scriptedPrompt(request llm.LlmRequest) string {
	messages := request.Messages()
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role() == "user" {
			return messages[i].Content()
		}
	}
	return ""
}

func TestRuntimeServiceForwardsToOneRuntimeAndClosesIt(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	var mu sync.Mutex
	runs := 0
	model := pastor.ModelFunc(func(ctx context.Context, _ llm.LlmRequest) (llm.LlmResponse, error) {
		mu.Lock()
		runs++
		first := runs == 1
		mu.Unlock()
		if first {
			close(started)
		}
		<-ctx.Done()
		if first {
			close(cancelled)
		}
		return llm.LlmResponse{}, ctx.Err()
	})
	service := RuntimeService{Runtime: scriptedRuntime(t, scriptedAgent(t, model, nil, nil), nil, nil)}
	invocation := runtimeServiceInvocation(t, "accepted")

	if err := service.Submit(invocation); err != nil {
		t.Fatalf("accepted submission: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("accepted invocation did not reach the runtime's model")
	}
	mu.Lock()
	if runs != 1 {
		t.Fatalf("runtime runs=%d, want 1", runs)
	}
	mu.Unlock()

	full := make(chan error, 1)
	fullInvocation := runtimeServiceInvocation(t, "full")
	go func() { full <- service.Submit(fullInvocation) }()
	select {
	case err := <-full:
		if !errors.Is(err, pastor.ErrBusy) {
			t.Fatalf("full runtime submission error=%v, want ErrBusy", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("full runtime submission did not reject promptly")
	}

	service.Close()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("close did not cancel accepted runtime work")
	}
	if err := service.Submit(runtimeServiceInvocation(t, "late")); !errors.Is(err, pastor.ErrClosed) {
		t.Fatalf("late submission error=%v, want ErrClosed", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if runs != 1 {
		t.Fatalf("runtime runs=%d after close, want 1", runs)
	}
}

func TestRuntimeServiceCoalescesAmbientPastFullOrdinaryAdmission(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var executed []string
	model := pastor.ModelFunc(func(ctx context.Context, request llm.LlmRequest) (llm.LlmResponse, error) {
		id := scriptedPrompt(request)
		mu.Lock()
		executed = append(executed, id)
		mu.Unlock()
		if id == "first" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return llm.LlmResponse{}, ctx.Err()
			}
		}
		return llm.NewLlmResponse("ok", nil, "stop"), nil
	})
	rt := scriptedRuntime(t, scriptedAgent(t, model, nil, nil), nil, nil)
	defer rt.Close()
	service := RuntimeService{Runtime: rt}
	ambient := func(id string) pastor.Request {
		t.Helper()
		ctx, err := api.NewContext("room", "alice", "trip", "hash", false, []string{})
		if err != nil {
			t.Fatal(err)
		}
		request, err := api.NewRequest(id, ctx, id, api.AMBIENT, "ambient", false)
		if err != nil {
			t.Fatal(err)
		}
		return request
	}

	if err := service.Submit(ambient("first")); err != nil {
		t.Fatalf("first ambient: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first ambient request did not reach the runtime's model")
	}
	if err := service.Submit(runtimeServiceInvocation(t, "direct")); err != nil {
		t.Fatalf("ordinary admission beside running ambient: %v", err)
	}
	if err := service.Submit(runtimeServiceInvocation(t, "full")); !errors.Is(err, pastor.ErrBusy) {
		t.Fatalf("ordinary submission while admission is full = %v, want ErrBusy", err)
	}
	for _, id := range []string{"stale", "latest"} {
		if err := service.Submit(ambient(id)); err != nil {
			t.Fatalf("ambient submission %q while ordinary admission is full: %v", id, err)
		}
	}
	close(release)
	want := []string{"first", "direct", "latest"}
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := append([]string(nil), executed...)
		mu.Unlock()
		if len(got) >= len(want) {
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("executed = %v, want %v", got, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("executed = %v, want %v", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRuntimeServiceCarriesRequestIntoRuntimeInvocation(t *testing.T) {
	received := make(chan pastor.Request, 1)
	policy := pastor.PolicyFuncs{SystemPrompt: func(request pastor.Request) (string, error) {
		select {
		case received <- request:
		default:
		}
		return "scripted runtime service", nil
	}}
	model := pastor.ModelFunc(func(context.Context, llm.LlmRequest) (llm.LlmResponse, error) {
		return llm.NewLlmResponse("NO_REPLY", nil, "stop"), nil
	})
	rt := scriptedRuntime(t, scriptedAgent(t, model, policy, nil), nil, nil)
	defer rt.Close()
	users := []string{"alice", "bob"}
	ctx, err := api.NewContextWithModerationTarget("room", "bot", "trip", "hash", true, users, []api.Capability{api.ModerationCommands, api.DynamicSQL}, "bob")
	if err != nil {
		t.Fatal(err)
	}
	request, err := api.NewRequest("request-1", ctx, "prompt", api.MODERATION, "current text", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := (RuntimeService{Runtime: rt}).Submit(request); err != nil {
		t.Fatal(err)
	}
	var seen pastor.Request
	select {
	case seen = <-received:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the runtime's agent")
	}
	if seen.ID != "request-1" || seen.Prompt != "prompt" || seen.Mode != api.MODERATION || seen.CurrentMessage != "current text" || !seen.Explicit {
		t.Fatalf("request = %#v", seen)
	}
	got := seen.Context
	if got.Scope != "room" || got.Actor != "bot" || got.Identity != "trip" || got.SecondaryIdentity != "hash" || !got.Private || got.RestrictedTarget != "bob" {
		t.Fatalf("context = %#v", got)
	}
	if !reflect.DeepEqual(got.Participants, []string{"alice", "bob"}) {
		t.Fatalf("room users = %v", got.Participants)
	}
	if !reflect.DeepEqual(got.Capabilities, []api.Capability{api.ModerationCommands, api.DynamicSQL}) {
		t.Fatalf("capabilities = %v", got.Capabilities)
	}
	if got.MemoryKey() != request.Context.MemoryKey() {
		t.Fatalf("memory key = %q, want %q", got.MemoryKey(), request.Context.MemoryKey())
	}
}

func TestRuntimeServiceWithoutRuntimeIsClosed(t *testing.T) {
	service := RuntimeService{}
	for _, mode := range []api.InvocationMode{api.DIRECT, api.AMBIENT} {
		request := runtimeServiceInvocation(t, "request")
		request.Mode = mode
		if err := service.Submit(request); !errors.Is(err, pastor.ErrClosed) {
			t.Fatalf("mode %s without runtime = %v, want ErrClosed", mode, err)
		}
	}
	service.Close()
}

// runtimeServiceInvocation builds a DIRECT request whose prompt is its ID, so
// a scripted model can tell requests apart.
func runtimeServiceInvocation(t *testing.T, requestID string) pastor.Request {
	t.Helper()
	ctx, err := api.NewContextWithCapabilities("room", "alice", "", "", false, []string{}, []api.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	invocation, err := api.NewRequest(requestID, ctx, requestID, api.DIRECT, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return invocation
}
