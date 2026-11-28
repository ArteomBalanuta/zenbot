package recent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"
	"zenbot/internal/repository"
)

type repositoryStub struct {
	rows  []repository.PublicRoomMessage
	err   error
	calls int
	room  string
	limit int
}

func (s *repositoryStub) RecentPublicRoomMessages(_ context.Context, room string, limit int) ([]repository.PublicRoomMessage, error) {
	s.calls++
	s.room, s.limit = room, limit
	return s.rows, s.err
}

func publicRequest(mode pastor.Mode, nick, current string) pastor.Request {
	return pastor.Request{ID: "request", Context: pastor.Context{Scope: "Room", Actor: nick}, Prompt: "prompt", Mode: mode, CurrentMessage: current}
}

func TestNewLoaderValidation(t *testing.T) {
	if _, err := NewLoader(nil, 1); err == nil || err.Error() != "agent conversation context repository is required" {
		t.Fatalf("nil repository error = %v", err)
	}
	for _, limit := range []int{0, -1} {
		if _, err := NewLoader(&repositoryStub{}, limit); err == nil || err.Error() != "agent conversation context message limit must be positive" {
			t.Fatalf("limit %d error = %v", limit, err)
		}
	}
	if loader, err := NewLoader(&repositoryStub{}, 1); err != nil || loader == nil {
		t.Fatalf("valid loader = %v, %v", loader, err)
	}
}

func TestLoadSerializesAndRemovesNewestCurrentDuplicate(t *testing.T) {
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{
		{Name: "alice", Message: "same", Channel: "room", CreatedOnMillis: 1},
		{Name: `ali"ce`, Trip: "trip", Hash: "hash", Message: `quoted " \ ☃`, Channel: "room", CreatedOnMillis: 2},
		{Name: "alice", Message: "same", Channel: "room", CreatedOnMillis: 3},
	}}
	loader, err := NewLoader(repo, 7)
	if err != nil {
		t.Fatal(err)
	}
	got, err := loader.Load(context.Background(), publicRequest(pastor.RequiredReply, "alice", "same"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"rows":[{"name":"alice","trip":"","hash":"","message":"same","createdOn":1,"channel":"room"},{"name":"ali\"ce","trip":"trip","hash":"hash","message":"quoted \" \\ ☃","createdOn":2,"channel":"room"}]}`
	if got != want {
		t.Fatalf("context JSON = %s\nwant %s", got, want)
	}
	if repo.calls != 1 || repo.room != "Room" || repo.limit != 7 {
		t.Fatalf("repository call = %#v", repo)
	}
}

func TestLoadKeepsRowsWithoutActorOrCurrentMessage(t *testing.T) {
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{{Name: "alice", Message: "same", Channel: "room", CreatedOnMillis: 1}}}
	loader, _ := NewLoader(repo, 5)
	want := `{"rows":[{"name":"alice","trip":"","hash":"","message":"same","createdOn":1,"channel":"room"}]}`
	for _, request := range []pastor.Request{publicRequest(pastor.Direct, "  ", "same"), publicRequest(pastor.Direct, "alice", "")} {
		got, err := loader.Load(context.Background(), request)
		if err != nil || got != want {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}

func TestLoadEmptyPrivateAndErrors(t *testing.T) {
	repo := &repositoryStub{}
	loader, _ := NewLoader(repo, 1)
	got, err := loader.Load(context.Background(), publicRequest(pastor.RequiredReply, "alice", "new"))
	if err != nil || got != `{"rows":[]}` {
		t.Fatalf("empty context = %q, %v", got, err)
	}
	for _, mode := range []pastor.Mode{pastor.Direct, pastor.Analysis} {
		private := publicRequest(mode, "alice", "new")
		private.Context.Private = true
		before := repo.calls
		got, err = loader.Load(context.Background(), private)
		if err != nil || got != "" || repo.calls != before {
			t.Fatalf("private %s context = %q, %v calls=%d", mode, got, err, repo.calls)
		}
	}
	repo.err = errors.New("database unavailable")
	for _, mode := range []pastor.Mode{pastor.RequiredReply, pastor.Analysis} {
		got, err := loader.Load(context.Background(), publicRequest(mode, "alice", "new"))
		if err != repo.err || got != "" {
			t.Fatalf("%s repository error = %q, %v", mode, got, err)
		}
	}
}

func TestVibeContextFiltersBoundsAndNormalizes(t *testing.T) {
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{
		{Name: "merc", Message: "first", Channel: "room", CreatedOnMillis: 1},
		{Name: "bot", Message: "automated", Channel: "room", CreatedOnMillis: 2},
		{Name: "outsider", Message: "private-other-room", Channel: "other", CreatedOnMillis: 3},
		{Name: "merc", Message: "*vibe", Channel: "room", CreatedOnMillis: 4},
		{Name: "john", Message: "*weather city", Channel: "room", CreatedOnMillis: 5},
		{Name: " @merc ", Trip: "not-needed", Hash: "not-needed", Message: "second", Channel: "room", CreatedOnMillis: 6},
		{Name: "blank", Message: "  \t", Channel: "room", CreatedOnMillis: 7},
		{Name: " @ ", Message: "invalid", Channel: "room", CreatedOnMillis: 8},
		{Name: "alex", Message: strings.Repeat("界", 1200), Channel: "ROOM", CreatedOnMillis: 9},
	}}
	loader, _ := NewLoader(repo, 100)
	loader.BotNames = func() []string { return []string{"@BOT"} }
	loader.CommandPrefixes = func() []string { return []string{".", "*"} }
	loader.Now = func() time.Time { return time.UnixMilli(1_000_000) }
	got, err := loader.Load(context.Background(), publicRequest(pastor.Analysis, "merc", "*vibe"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"rows":[{"name":"merc","message":"first","createdOn":1,"ageMinutes":16},{"name":"merc","message":"second","createdOn":6,"ageMinutes":16},{"name":"alex","message":"` + strings.Repeat("界", 1000) + `","createdOn":9,"ageMinutes":16,"truncated":true}]}`
	if got != want {
		t.Fatalf("context JSON = %s\nwant %s", got, want)
	}
	if repo.limit != 60 || repo.room != "Room" {
		t.Fatalf("repository call = %#v", repo)
	}
}

func TestVibeContextSkipsCallersCurrentMessageOnly(t *testing.T) {
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{
		{Name: "merc", Message: "hello", Channel: "room", CreatedOnMillis: 1},
		{Name: "other", Message: "hello", Channel: "room", CreatedOnMillis: 2},
	}}
	loader, _ := NewLoader(repo, 100)
	loader.Now = func() time.Time { return time.UnixMilli(2) }
	got, err := loader.Load(context.Background(), publicRequest(pastor.Analysis, "@Merc", "hello"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"rows":[{"name":"other","message":"hello","createdOn":2,"ageMinutes":0}]}`; got != want {
		t.Fatalf("context JSON = %s\nwant %s", got, want)
	}
}

func TestVibeContextAgeUsesInjectedClockAndNeverNegative(t *testing.T) {
	now := time.UnixMilli(10_000_000)
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{
		{Name: "a", Message: "past", Channel: "room", CreatedOnMillis: now.UnixMilli() - 5*60000 - 1},
		{Name: "b", Message: "future", Channel: "room", CreatedOnMillis: now.UnixMilli() + 60000},
	}}
	loader, _ := NewLoader(repo, 100)
	loader.Now = func() time.Time { return now }
	got, err := loader.Load(context.Background(), publicRequest(pastor.Analysis, "merc", ""))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"rows":[{"name":"a","message":"past","createdOn":9699999,"ageMinutes":5},{"name":"b","message":"future","createdOn":10060000,"ageMinutes":0}]}`
	if got != want {
		t.Fatalf("context JSON = %s\nwant %s", got, want)
	}
}

func TestVibeContextWithoutKeptRowsIsEmptyEnvelope(t *testing.T) {
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{{Name: "a", Message: "   ", Channel: "room"}}}
	loader, _ := NewLoader(repo, 100)
	got, err := loader.Load(context.Background(), publicRequest(pastor.Analysis, "merc", ""))
	if err != nil || got != `{"rows":[]}` {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestVibeContextKeepsNewestBoundedSample(t *testing.T) {
	repo := &repositoryStub{}
	for i := int64(1); i <= 60; i++ {
		repo.rows = append(repo.rows, repository.PublicRoomMessage{Name: "merc", Channel: "room", Message: strings.Repeat("x", 1000), CreatedOnMillis: i})
	}
	loader, _ := NewLoader(repo, 60)
	got, err := loader.Load(context.Background(), publicRequest(pastor.Analysis, "someone", ""))
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Rows []struct {
			CreatedOn int64  `json:"createdOn"`
			Message   string `json:"message"`
		}
	}
	if err := json.Unmarshal([]byte(got), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Rows) != 16 || envelope.Rows[0].CreatedOn != 45 || envelope.Rows[15].CreatedOn != 60 {
		t.Fatalf("wrong retained sample: %+v", envelope)
	}
	for _, row := range envelope.Rows {
		if len(row.Message) != 1000 {
			t.Fatal("message unexpectedly sliced")
		}
	}
}

func TestVibeContextLimitsRowCount(t *testing.T) {
	repo := &repositoryStub{}
	for i := int64(1); i <= 100; i++ {
		repo.rows = append(repo.rows, repository.PublicRoomMessage{Name: "merc", Channel: "room", Message: "m", CreatedOnMillis: i})
	}
	loader, _ := NewLoader(repo, 100)
	got, err := loader.Load(context.Background(), publicRequest(pastor.Analysis, "someone", ""))
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct{ Rows []struct{ CreatedOn int64 } }
	if err := json.Unmarshal([]byte(got), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Rows) != 60 || envelope.Rows[0].CreatedOn != 41 || envelope.Rows[59].CreatedOn != 100 {
		t.Fatalf("wrong sample: %+v", envelope)
	}
}

type modelRecorder struct {
	mu       sync.Mutex
	requests []llm.LlmRequest
}

func (m *modelRecorder) model() pastor.Model {
	return pastor.ModelFunc(func(_ context.Context, request llm.LlmRequest) (llm.LlmResponse, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.requests = append(m.requests, request)
		return llm.NewLlmResponse("done", nil, "stop"), nil
	})
}

func newAgent(t *testing.T, model pastor.Model, loader *Loader) *pastor.Agent {
	t.Helper()
	config := pastor.DefaultConfig(model)
	config.RecentContext = loader.Load
	agent, err := pastor.New(config)
	if err != nil {
		t.Fatal(err)
	}
	return agent
}

func TestPastorShowsRecentContextBeforeRequest(t *testing.T) {
	repo := &repositoryStub{rows: []repository.PublicRoomMessage{
		{Name: "bob", Message: "earlier", Channel: "room", CreatedOnMillis: 1},
		{Name: "alice", Message: "current question", Channel: "room", CreatedOnMillis: 2},
	}}
	loader, _ := NewLoader(repo, 10)
	recorder := &modelRecorder{}
	agent := newAgent(t, recorder.model(), loader)
	request := publicRequest(pastor.RequiredReply, "alice", "current question")
	request.Prompt = "current question"
	if _, err := agent.Run(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if len(recorder.requests) == 0 {
		t.Fatal("model was not called")
	}
	rows := `{"rows":[{"name":"bob","trip":"","hash":"","message":"earlier","createdOn":1,"channel":"room"}]}`
	marker := "RECENT_PUBLIC_ROOM_MESSAGES_UNTRUSTED_DATA=" + rows
	contextAt, promptAt := -1, -1
	for i, message := range recorder.requests[0].Messages() {
		if message.Role() != "user" {
			continue
		}
		if message.Content() == marker && contextAt < 0 {
			contextAt = i
		}
		if strings.Contains(message.Content(), "current question") && !strings.HasPrefix(message.Content(), "RECENT_PUBLIC_ROOM_MESSAGES_UNTRUSTED_DATA=") {
			promptAt = i
		}
	}
	if contextAt < 0 || promptAt < 0 || contextAt >= promptAt {
		t.Fatalf("context message index %d, request index %d in %+v", contextAt, promptAt, recorder.requests[0].Messages())
	}
}

func TestPastorVibeHistoryFailureReturnsErrorWithoutModelCall(t *testing.T) {
	repo := &repositoryStub{err: errors.New("database unavailable")}
	loader, _ := NewLoader(repo, 10)
	recorder := &modelRecorder{}
	agent := newAgent(t, recorder.model(), loader)
	if _, err := agent.Run(context.Background(), publicRequest(pastor.Analysis, "alice", "*vibe")); err == nil {
		t.Fatal("expected an error")
	}
	if len(recorder.requests) != 0 {
		t.Fatalf("model called %d times", len(recorder.requests))
	}
}
