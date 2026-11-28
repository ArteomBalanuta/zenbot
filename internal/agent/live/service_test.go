package live

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"

	"zenbot/internal/agent/api"
	"zenbot/internal/agent/runtime"
)

func TestRuntimeServiceForwardsToOneRuntimeAndClosesIt(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	var mu sync.Mutex
	runs := 0
	runner := runtime.RunnerFunc(func(ctx context.Context, _ runtime.Invocation) (runtime.Result, error) {
		mu.Lock()
		runs++
		mu.Unlock()
		close(started)
		<-ctx.Done()
		close(cancelled)
		return runtime.Result{}, ctx.Err()
	})
	rt, err := runtime.New(runtime.Config{MaxConcurrent: 1, QueueCapacity: 0}, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := RuntimeService{Runtime: rt}
	invocation := runtimeServiceInvocation(t, "accepted")

	if err := service.Submit(invocation); err != nil {
		t.Fatalf("accepted submission: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("accepted invocation did not reach runtime runner")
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
		if !errors.Is(err, runtime.ErrBusy) {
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
	if err := service.Submit(runtimeServiceInvocation(t, "late")); !errors.Is(err, runtime.ErrClosed) {
		t.Fatalf("late submission error=%v, want ErrClosed", err)
	}
}

func TestRuntimeServiceCoalescesAmbientPastFullOrdinaryAdmission(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var executed []string
	rt, err := runtime.New(runtime.Config{MaxConcurrent: 1, QueueCapacity: 0}, runtime.RunnerFunc(func(ctx context.Context, inv runtime.Invocation) (runtime.Result, error) {
		mu.Lock()
		executed = append(executed, inv.RequestID())
		mu.Unlock()
		if inv.RequestID() == "first" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return runtime.Result{}, ctx.Err()
			}
		}
		return runtime.NewResult(inv.RequestID(), "ok", false), nil
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	service := RuntimeService{Runtime: rt}
	ambient := func(id string) pastor.Request {
		t.Helper()
		ctx, err := api.NewContext("room", "alice", "trip", "hash", false, []string{})
		if err != nil {
			t.Fatal(err)
		}
		request, err := api.NewRequest(id, ctx, "ambient", api.AMBIENT, "ambient", false)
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
		t.Fatal("first ambient request did not reach runtime runner")
	}
	if err := service.Submit(runtimeServiceInvocation(t, "direct")); err != nil {
		t.Fatalf("ordinary admission beside running ambient: %v", err)
	}
	if err := service.Submit(runtimeServiceInvocation(t, "full")); !errors.Is(err, runtime.ErrBusy) {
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
	received := make(chan runtime.Invocation, 1)
	rt, err := runtime.New(runtime.Config{MaxConcurrent: 1, QueueCapacity: 0}, runtime.RunnerFunc(func(_ context.Context, inv runtime.Invocation) (runtime.Result, error) {
		received <- inv
		return runtime.NewResult(inv.RequestID(), "", false), nil
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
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
	var inv runtime.Invocation
	select {
	case inv = <-received:
	case <-time.After(time.Second):
		t.Fatal("request did not reach runtime runner")
	}
	if inv.RequestID() != "request-1" || inv.Prompt() != "prompt" || inv.Mode() != runtime.MODERATION || inv.CurrentMessageText() != "current text" || !inv.CommandOriginated() {
		t.Fatalf("invocation = %#v", inv)
	}
	got := inv.Context()
	if got.Room() != "room" || got.Nick() != "bot" || got.Trip() != "trip" || got.Hash() != "hash" || !got.Whisper() || got.ModerationTarget() != "bob" {
		t.Fatalf("context = %#v", got)
	}
	if !reflect.DeepEqual(got.RoomUsers(), []string{"alice", "bob"}) {
		t.Fatalf("room users = %v", got.RoomUsers())
	}
	if !reflect.DeepEqual(got.Capabilities(), []runtime.Capability{runtime.ModerationCommands, runtime.DynamicSQL}) {
		t.Fatalf("capabilities = %v", got.Capabilities())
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
		if err := service.Submit(request); !errors.Is(err, runtime.ErrClosed) {
			t.Fatalf("mode %s without runtime = %v, want ErrClosed", mode, err)
		}
	}
	service.Close()
}

func runtimeServiceInvocation(t *testing.T, requestID string) pastor.Request {
	t.Helper()
	ctx, err := api.NewContextWithCapabilities("room", "alice", "", "", false, []string{}, []api.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	invocation, err := api.NewRequest(requestID, ctx, "question", api.DIRECT, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return invocation
}
