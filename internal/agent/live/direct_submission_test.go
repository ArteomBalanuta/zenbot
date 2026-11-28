package live

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"

	"zenbot/internal/agent/api"
	"zenbot/internal/agent/participation"
	"zenbot/internal/model"
)

type capturedAgentService struct {
	calls int
	inv   pastor.Request
}

func (s *capturedAgentService) Submit(inv pastor.Request) error {
	s.calls++
	s.inv = inv
	return nil
}
func (s *capturedAgentService) Close() {}

type recordingInvocationFactory struct {
	creates int
}

func (f *recordingInvocationFactory) Create(participation.TrustedSnapshot, model.ChatMessage, string, api.InvocationMode, bool) (pastor.Request, error) {
	f.creates++
	return pastor.Request{}, nil
}

func TestDirectSubmissionAdapterCreatesTrustedDirectInvocation(t *testing.T) {
	users := []string{"alice", "bob"}
	service := &capturedAgentService{}
	adapter := DirectSubmissionAdapter{
		Service: service,
		Factory: participation.NewInvocationFactory(nil),
		Snapshot: func() participation.TrustedSnapshot {
			return participation.TrustedSnapshot{Room: "room", Users: users, CreatorTrip: "creator"}
		},
	}
	message := &model.ChatMessage{Name: "alice", Trip: "creator", Hash: "hash", Whisper: true, Text: "!l question"}
	if err := adapter.Submit(context.Background(), message, "question"); err != nil {
		t.Fatal(err)
	}
	users[0] = "changed"
	if service.calls != 1 {
		t.Fatalf("submissions=%d", service.calls)
	}
	inv := service.inv
	if inv.Mode != api.DIRECT || !inv.Explicit || inv.Prompt != "question" {
		t.Fatalf("invocation=%#v", inv)
	}
	ctx := inv.Context
	if ctx.Scope != "room" || ctx.Actor != "alice" || ctx.Identity != "creator" || ctx.SecondaryIdentity != "hash" || !ctx.Private {
		t.Fatalf("context=%#v", ctx)
	}
	if got := ctx.Participants; len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("users=%v", got)
	}
	if !ctx.HasCapability(api.DynamicSQL) || !ctx.HasCapability(api.ModerationCommands) || !ctx.HasCapability(api.PermanentBan) || !ctx.HasCapability(api.AdminCommands) {
		t.Fatalf("capabilities=%v", ctx.Capabilities)
	}
}

func TestDirectSubmissionAdapterRejectsInvalidInputWithoutSubmit(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name       string
		ctx        context.Context
		message    *model.ChatMessage
		prompt     string
		room       string
		nilService bool
	}{
		{name: "cancelled context", ctx: cancelled, message: &model.ChatMessage{Name: "alice"}, prompt: "question", room: "room"},
		{name: "nil message", ctx: context.Background(), prompt: "question", room: "room"},
		{name: "blank prompt", ctx: context.Background(), message: &model.ChatMessage{Name: "alice"}, prompt: " 	\n ", room: "room"},
		{name: "blank trusted room", ctx: context.Background(), message: &model.ChatMessage{Name: "alice"}, prompt: "question", room: " 	\n "},
		{name: "nil service", ctx: context.Background(), message: &model.ChatMessage{Name: "alice"}, prompt: "question", room: "room", nilService: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory := &recordingInvocationFactory{}
			service := &capturedAgentService{}
			adapter := DirectSubmissionAdapter{
				Service: service,
				Factory: factory,
				Snapshot: func() participation.TrustedSnapshot {
					return participation.TrustedSnapshot{Room: tc.room}
				},
			}
			if tc.nilService {
				adapter.Service = nil
			}

			if err := adapter.Submit(tc.ctx, tc.message, tc.prompt); err == nil {
				t.Fatal("expected invalid input to be rejected")
			}
			if factory.creates != 0 {
				t.Fatalf("factory creations=%d", factory.creates)
			}
			if service.calls != 0 {
				t.Fatalf("service submissions=%d", service.calls)
			}
		})
	}
}

// directDeliveryOrder records the delivery boundary of one direct request.
// As a pastor.MemoryStore it sees the exchange the runtime remembers.
type directDeliveryOrder struct {
	after chan struct{}
	mu    sync.Mutex
	order []string
	runs  int
}

func (r *directDeliveryOrder) Load(context.Context, pastor.Context) ([]pastor.Message, error) {
	return []pastor.Message{}, nil
}

func (r *directDeliveryOrder) AppendTurn(context.Context, pastor.Context, string, string, []pastor.Evidence) error {
	r.record("after-delivery")
	close(r.after)
	return nil
}

func (r *directDeliveryOrder) record(step string) {
	r.mu.Lock()
	r.order = append(r.order, step)
	r.mu.Unlock()
}

func (r *directDeliveryOrder) recorded() ([]string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...), r.runs
}

func TestAcceptedDirectSubmissionRunsUnderRuntimeContextAfterCallerCancellation(t *testing.T) {
	caller, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	started := make(chan context.Context, 1)
	scripted := pastor.ModelFunc(func(ctx context.Context, _ llm.LlmRequest) (llm.LlmResponse, error) {
		select {
		case started <- ctx:
		default:
		}
		<-ctx.Done()
		return llm.LlmResponse{}, ctx.Err()
	})
	rt := scriptedRuntime(t, scriptedAgent(t, scripted, nil, nil), nil, nil)
	service := RuntimeService{Runtime: rt}
	adapter := DirectSubmissionAdapter{Service: service, Factory: participation.NewInvocationFactory(nil), Snapshot: func() participation.TrustedSnapshot {
		return participation.TrustedSnapshot{Room: "room", Users: []string{"alice"}}
	}}
	if err := adapter.Submit(caller, &model.ChatMessage{Name: "alice", Text: "!l question"}, "question"); err != nil {
		rt.Close()
		t.Fatal(err)
	}
	var runtimeCtx context.Context
	select {
	case runtimeCtx = <-started:
	case <-time.After(time.Second):
		rt.Close()
		t.Fatal("accepted direct invocation did not start")
	}
	cancelCaller()
	if err := runtimeCtx.Err(); err != nil {
		rt.Close()
		t.Fatalf("caller cancellation leaked into accepted runtime work: %v", err)
	}
	rt.Close()
	if err := runtimeCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("runtime close did not cancel accepted work: %v", err)
	}
}

func TestDirectSubmissionAdapterDefersPersistenceToRuntimeDelivery(t *testing.T) {
	for _, tc := range []struct {
		name        string
		answer      string
		sinkErr     error
		wantSink    bool
		wantAfter   bool
		wantFailure bool
		wantOrder   []string
	}{
		{name: "visible reply", answer: "answer", wantSink: true, wantAfter: true, wantOrder: []string{"sink", "after-delivery"}},
		{name: "sink failure", answer: "answer", sinkErr: errors.New("sink failure"), wantSink: true, wantOrder: []string{"sink"}},
		// A direct request must be answered, so a declined reply is a failed
		// turn: nothing is delivered and nothing is remembered.
		{name: "no reply", answer: "NO_REPLY", wantFailure: true, wantOrder: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &directDeliveryOrder{after: make(chan struct{})}
			started := make(chan struct{})
			scripted := pastor.ModelFunc(func(context.Context, llm.LlmRequest) (llm.LlmResponse, error) {
				recorder.mu.Lock()
				recorder.runs++
				first := recorder.runs == 1
				recorder.mu.Unlock()
				if first {
					close(started)
				}
				return llm.NewLlmResponse(tc.answer, nil, "stop"), nil
			})
			memory, err := pastor.NewMemoryWithStore(recorder)
			if err != nil {
				t.Fatal(err)
			}
			delivered := make(chan struct{})
			failed := make(chan struct{})
			rt := scriptedRuntime(t, scriptedAgent(t, scripted, nil, memory), func(context.Context, pastor.Request, pastor.Result) error {
				recorder.record("sink")
				close(delivered)
				return tc.sinkErr
			}, func(context.Context, pastor.Request, error) {
				close(failed)
			})
			service := RuntimeService{Runtime: rt}
			adapter := DirectSubmissionAdapter{Service: service, Factory: participation.NewInvocationFactory(nil), Snapshot: func() participation.TrustedSnapshot {
				return participation.TrustedSnapshot{Room: "room", Users: []string{"alice"}}
			}}
			if err := adapter.Submit(context.Background(), &model.ChatMessage{Name: "alice", Text: "!l question"}, "question"); err != nil {
				rt.Close()
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				rt.Close()
				t.Fatal("direct invocation did not reach the runtime")
			}
			// Model entry is not delivery completion. Closing the runtime before
			// the sink runs can cancel the delivery this test intends to verify.
			if tc.wantSink {
				select {
				case <-delivered:
				case <-time.After(time.Second):
					rt.Close()
					t.Fatal("direct reply did not reach the delivery sink")
				}
			}
			if tc.wantAfter {
				select {
				case <-recorder.after:
				case <-time.After(time.Second):
					rt.Close()
					t.Fatal("successful direct delivery did not reach runtime post-delivery")
				}
			}
			if tc.wantFailure {
				select {
				case <-failed:
				case <-time.After(time.Second):
					rt.Close()
					t.Fatal("declined direct reply did not reach the failure sink")
				}
			}
			rt.Close()
			order, runs := recorder.recorded()
			if runs != 1 {
				t.Fatalf("runtime runs=%d, want 1", runs)
			}
			if len(order) != len(tc.wantOrder) {
				t.Fatalf("delivery ordering=%v, want %v", order, tc.wantOrder)
			}
			for i := range order {
				if order[i] != tc.wantOrder[i] {
					t.Fatalf("delivery ordering=%v, want %v", order, tc.wantOrder)
				}
			}
		})
	}
}
