package sqlite_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"

	"zenbot/internal/repository/sqlite"
	"zenbot/internal/testutil/sqlitefixture"
)

// The SQLite database is the whole store Pastor's persistent memory needs.
var _ pastor.MemoryRepository = (*sqlite.Database)(nil)

const agentMemoryPastorStartMillis = int64(1_800_000_000_000)

// agentMemoryPastorHarness is Pastor's persistent memory over a fixture
// database, with a clock the test moves and a summary model that answers from a
// script and records the history it was asked to summarize.
type agentMemoryPastorHarness struct {
	db       *sqlite.Database
	memory   *pastor.Memory
	now      time.Time
	requests []string
}

// agentMemoryPastorOpen keeps a window of four exchanges, two of them raw: a
// third unsummarized exchange makes a load compact the oldest one.
func agentMemoryPastorOpen(t *testing.T, stem string) *agentMemoryPastorHarness {
	t.Helper()
	h := &agentMemoryPastorHarness{db: sqlitefixture.Open(t, stem), now: time.UnixMilli(agentMemoryPastorStartMillis)}
	model := pastor.ModelFunc(func(_ context.Context, request llm.LlmRequest) (llm.LlmResponse, error) {
		messages := request.Messages()
		h.requests = append(h.requests, messages[len(messages)-1].Content())
		return llm.NewLlmResponse(fmt.Sprintf("scripted summary %d", len(h.requests)), nil, "stop"), nil
	})
	memory, err := pastor.NewPersistentMemory(pastor.MemoryConfig{
		Repository:      h.db,
		Turns:           4,
		RawTurns:        2,
		SummaryMaxChars: 1000,
		TTL:             time.Hour,
		Model:           model,
		Clock:           func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	h.memory = memory
	return h
}

func (h *agentMemoryPastorHarness) at(minutes int) int64 {
	return agentMemoryPastorStartMillis + int64(minutes)*time.Minute.Milliseconds()
}

// exchange stores "question <name>" and "answer <name>" at the given minute.
func (h *agentMemoryPastorHarness) exchange(t *testing.T, identity pastor.Context, minute int, name string) {
	t.Helper()
	h.now = time.UnixMilli(h.at(minute))
	if err := h.memory.Append(context.Background(), identity, "question "+name, "answer "+name); err != nil {
		t.Fatal(err)
	}
}

// load returns what the model would see at the given minute, as "role: content".
func (h *agentMemoryPastorHarness) load(t *testing.T, identity pastor.Context, minute int) []string {
	t.Helper()
	h.now = time.UnixMilli(h.at(minute))
	messages, err := h.memory.Load(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(messages))
	for index, message := range messages {
		if pastor.IsMemoryRecord(message) != (index == 0 && strings.HasPrefix(message.Content(), "UNTRUSTED_CONVERSATION_SUMMARY")) {
			t.Fatalf("message %d is unexpectedly a memory record or a participant message: %q", index, message.Content())
		}
		out = append(out, message.Role()+": "+message.Content())
	}
	return out
}

// ids returns the stored row IDs of the named exchanges' messages, ascending.
func (h *agentMemoryPastorHarness) ids(t *testing.T, key string, names ...string) []int64 {
	t.Helper()
	var out []int64
	for _, name := range names {
		for _, content := range []string{"question " + name, "answer " + name} {
			var id int64
			if err := h.db.DB.QueryRowContext(context.Background(), `SELECT id FROM agent_memory WHERE identity_key=?1 AND content=?2`, key, content).Scan(&id); err != nil {
				t.Fatalf("%q: %v", content, err)
			}
			out = append(out, id)
		}
	}
	for index := 1; index < len(out); index++ {
		if out[index] <= out[index-1] {
			t.Fatalf("message IDs are not ascending: %v", out)
		}
	}
	return out
}

func agentMemoryPastorRaw(names ...string) []string {
	out := []string{}
	for _, name := range names {
		out = append(out, "user: question "+name, "assistant: answer "+name)
	}
	return out
}

// agentMemoryPastorExpect checks a load: one summary record carrying the given
// text, then exactly the named exchanges as raw messages.
func agentMemoryPastorExpect(t *testing.T, got []string, summary string, names ...string) {
	t.Helper()
	if len(got) == 0 || !strings.HasPrefix(got[0], "user: UNTRUSTED_CONVERSATION_SUMMARY") || !strings.HasSuffix(got[0], "\n"+summary) || !reflect.DeepEqual(got[1:], agentMemoryPastorRaw(names...)) {
		t.Fatalf("loaded memory, want summary %q then exchanges %v:\n%s", summary, names, strings.Join(got, "\n"))
	}
}

func TestPastorPersistentMemoryStoresExactSummaryCoverage(t *testing.T) {
	h := agentMemoryPastorOpen(t, "pastor-memory-coverage")
	ctx := context.Background()
	room := pastor.Context{Scope: "lounge", Actor: "alice", Identity: "trip", SecondaryIdentity: "hash"}
	const key = "6:lounge|public"
	if room.MemoryKey() != key {
		t.Fatalf("memory key=%q", room.MemoryKey())
	}
	h.exchange(t, room, 0, "one")
	h.exchange(t, room, 1, "two")
	h.exchange(t, room, 2, "three")

	// The third exchange exceeds the raw window: the load summarizes the oldest.
	first := h.load(t, room, 3)
	if len(h.requests) != 1 || !strings.Contains(h.requests[0], "question one") || !strings.Contains(h.requests[0], "answer one") || strings.Contains(h.requests[0], "question two") {
		t.Fatalf("summary requests=%q", h.requests)
	}
	agentMemoryPastorExpect(t, first, "scripted summary 1", "two", "three")
	summary, err := h.db.LoadAgentMemorySummary(ctx, key, h.at(3))
	if err != nil || summary == nil {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	covered := h.ids(t, key, "one")
	if summary.Content != "scripted summary 1" || summary.CoverageVersion != 1 || !reflect.DeepEqual(summary.CoveredMessageIDs, covered) || summary.CoveredThroughID != covered[1] {
		t.Fatalf("summary=%+v, want coverage of %v", summary, covered)
	}
	// The summary shares the conversation's lifetime: the newest append's expiry.
	if summary.CreatedOnMillis != h.at(3) || summary.ExpiresOnMillis != h.at(2+60) {
		t.Fatalf("summary created=%d expires=%d", summary.CreatedOnMillis, summary.ExpiresOnMillis)
	}
	var version int
	var stored string
	if err := h.db.DB.QueryRowContext(ctx, `SELECT coverage_version, covered_message_ids FROM agent_memory_summary WHERE identity_key=?1`, key).Scan(&version, &stored); err != nil || version != 1 || stored != fmt.Sprintf("[%d,%d]", covered[0], covered[1]) {
		t.Fatalf("stored coverage=%d %q: %v", version, stored, err)
	}

	// Summarized rows are not loaded a second time, and nothing is rewritten.
	second := h.load(t, room, 4)
	agentMemoryPastorExpect(t, second, "scripted summary 1", "two", "three")
	if len(h.requests) != 1 {
		t.Fatalf("reload summarized again: %q", h.requests)
	}
	for _, message := range second {
		if strings.Contains(message, "question one") || strings.Contains(message, "answer one") {
			t.Fatalf("summarized row loaded again: %q", message)
		}
	}
	unchanged, err := h.db.LoadAgentMemorySummary(ctx, key, h.at(4))
	if err != nil || unchanged == nil || !reflect.DeepEqual(unchanged, summary) {
		t.Fatalf("summary rewritten: %+v err=%v", unchanged, err)
	}

	// A later exchange renews the summary and the unsummarized rows with it.
	// The summarized rows keep their expiry; their content lives in the summary.
	h.exchange(t, room, 10, "four")
	rows, err := h.db.LoadAgentMemory(ctx, key, h.at(10), 4)
	if err != nil || len(rows) != 8 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	for _, row := range rows {
		want := h.at(10 + 60)
		if row.ID == covered[0] || row.ID == covered[1] {
			want = h.at(2 + 60)
		}
		if row.ExpiresOnMillis != want {
			t.Fatalf("%q expires at %d, want %d", row.Content, row.ExpiresOnMillis, want)
		}
	}
	renewed, err := h.db.LoadAgentMemorySummary(ctx, key, h.at(10))
	if err != nil || renewed == nil || renewed.ExpiresOnMillis != h.at(10+60) || !reflect.DeepEqual(renewed.CoveredMessageIDs, covered) {
		t.Fatalf("renewed summary=%+v err=%v", renewed, err)
	}

	// The next compaction folds the earlier summary and exchange two together.
	// Exchange one reaches the model only through that summary.
	third := h.load(t, room, 11)
	if len(h.requests) != 2 || !strings.Contains(h.requests[1], "scripted summary 1") || !strings.Contains(h.requests[1], "question two") || strings.Contains(h.requests[1], "question one") || strings.Contains(h.requests[1], "question three") {
		t.Fatalf("summary requests=%q", h.requests)
	}
	agentMemoryPastorExpect(t, third, "scripted summary 2", "three", "four")
	summary, err = h.db.LoadAgentMemorySummary(ctx, key, h.at(11))
	covered = h.ids(t, key, "one", "two")
	if err != nil || summary == nil || summary.Content != "scripted summary 2" || summary.CoverageVersion != 1 || !reflect.DeepEqual(summary.CoveredMessageIDs, covered) || summary.ExpiresOnMillis != h.at(10+60) {
		t.Fatalf("summary=%+v, want coverage of %v, err=%v", summary, covered, err)
	}
	agentMemoryPastorExpect(t, h.load(t, room, 12), "scripted summary 2", "three", "four")
	if len(h.requests) != 2 {
		t.Fatalf("reload summarized again: %q", h.requests)
	}

	// A whisper has its own key: it sees and stores nothing of the room.
	whisper := room
	whisper.Private = true
	if got := h.load(t, whisper, 12); len(got) != 0 {
		t.Fatalf("whisper loaded room memory:\n%s", strings.Join(got, "\n"))
	}
	h.exchange(t, whisper, 13, "private")
	if got := h.load(t, whisper, 14); !reflect.DeepEqual(got, agentMemoryPastorRaw("private")) {
		t.Fatalf("whisper load:\n%s", strings.Join(got, "\n"))
	}
	agentMemoryPastorExpect(t, h.load(t, room, 14), "scripted summary 2", "three", "four")
	if got := h.ids(t, "6:lounge|whisper|trip:trip", "private"); len(got) != 2 {
		t.Fatalf("whisper rows=%v", got)
	}
}

func TestPastorPersistentMemoryLegacySummaryNeverHidesRawRows(t *testing.T) {
	h := agentMemoryPastorOpen(t, "pastor-memory-legacy")
	ctx := context.Background()
	room := pastor.Context{Scope: "lounge", Actor: "alice"}
	const key = "6:lounge|public"
	h.exchange(t, room, 0, "one")
	h.exchange(t, room, 1, "two")
	// A summary written before exact coverage existed: its watermark lies
	// beyond every stored row, and the new columns hold their defaults.
	if _, err := h.db.DB.ExecContext(ctx, `INSERT INTO agent_memory_summary(identity_key,content,covered_through_id,fingerprint,created_on,expires_on) VALUES(?1,'legacy-only fact',99,'legacy',?2,?3)`, key, h.at(1), h.at(1+60)); err != nil {
		t.Fatal(err)
	}

	got := h.load(t, room, 2)
	agentMemoryPastorExpect(t, got, "legacy-only fact", "one", "two")
	summary, err := h.db.LoadAgentMemorySummary(ctx, key, h.at(2))
	if err != nil || summary == nil || len(h.requests) != 0 || summary.CoverageVersion != 0 || summary.CoveredMessageIDs != nil || summary.Content != "legacy-only fact" || summary.CoveredThroughID != 99 {
		t.Fatalf("legacy summary=%+v summary requests=%d err=%v", summary, len(h.requests), err)
	}

	// Fresh compaction carries the legacy text forward and starts exact
	// coverage with the rows it actually summarized.
	h.exchange(t, room, 3, "three")
	got = h.load(t, room, 4)
	if len(h.requests) != 1 || !strings.Contains(h.requests[0], "legacy-only fact") || !strings.Contains(h.requests[0], "question one") || strings.Contains(h.requests[0], "question two") {
		t.Fatalf("summary requests=%q", h.requests)
	}
	agentMemoryPastorExpect(t, got, "scripted summary 1", "two", "three")
	summary, err = h.db.LoadAgentMemorySummary(ctx, key, h.at(4))
	covered := h.ids(t, key, "one")
	if err != nil || summary == nil || summary.CoverageVersion != 1 || !reflect.DeepEqual(summary.CoveredMessageIDs, covered) || summary.CoveredThroughID != 99 || summary.ExpiresOnMillis != h.at(3+60) {
		t.Fatalf("summary=%+v, want coverage of %v, err=%v", summary, covered, err)
	}
}
