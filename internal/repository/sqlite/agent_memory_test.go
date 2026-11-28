package sqlite_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"zenbot/internal/repository"
	"zenbot/internal/repository/sqlite"
	"zenbot/internal/testutil/sqlitefixture"
)

// agentMemoryState lists every stored memory, evidence and summary row, so a
// test can show that a rejected or failed write left nothing behind.
func agentMemoryState(t *testing.T, db *sqlite.Database) []string {
	t.Helper()
	var out []string
	for _, query := range []string{
		`SELECT 'memory', id, identity_key, role, content, created_on, expires_on, '' FROM agent_memory ORDER BY id`,
		`SELECT 'evidence', id, identity_key, tool_name, content, created_on, expires_on, '' FROM agent_tool_memory ORDER BY id`,
		`SELECT 'summary', covered_through_id, identity_key, fingerprint, content, created_on, expires_on, coverage_version || ':' || covered_message_ids FROM agent_memory_summary ORDER BY identity_key`,
	} {
		rows, err := db.DB.QueryContext(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var table, key, kind, content, coverage string
			var id, created, expires int64
			if err := rows.Scan(&table, &id, &key, &kind, &content, &created, &expires, &coverage); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%s %d %q %q %q %d %d %s", table, id, key, kind, content, created, expires, coverage))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func agentMemoryInt64(t *testing.T, db *sqlite.Database, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := db.DB.QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

// agentMemoryCoverageFixture stores three exchanges under "key" (message IDs
// 1 to 6) and returns a version-1 summary covering a non-contiguous set of
// them: exact coverage is a set of rows, not a watermark.
func agentMemoryCoverageFixture(t *testing.T, stem string) (*sqlite.Database, repository.AgentMemorySummary) {
	t.Helper()
	db := sqlitefixture.Open(t, stem)
	ctx := context.Background()
	for i := int64(1); i <= 3; i++ {
		if err := db.AppendAgentMemory(ctx, "key", fmt.Sprintf("question %d", i), fmt.Sprintf("answer %d", i), i, 1000); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.LoadAgentMemory(ctx, "key", 5, 3)
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows=%+v: %v", rows, err)
	}
	return db, repository.AgentMemorySummary{
		IdentityKey:       "key",
		Content:           "summary of exchanges one and three",
		CoveredThroughID:  rows[5].ID,
		CoverageVersion:   1,
		CoveredMessageIDs: []int64{rows[0].ID, rows[1].ID, rows[4].ID, rows[5].ID},
		Fingerprint:       "fingerprint",
		CreatedOnMillis:   5,
		ExpiresOnMillis:   1000,
	}
}

func TestAgentMemoryRepositoryRealSQLiteIsolatesBoundsOrdersAndExpires(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-memory")
	ctx := context.Background()
	if err := db.AppendAgentMemory(ctx, "room|public", "old user", "old assistant", 10, 100); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendAgentMemory(ctx, "room|public", "new user", "new assistant", 20, 100); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendAgentMemory(ctx, "room|whisper|trip:x", "secret user", "secret assistant", 30, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(ctx, `INSERT INTO agent_memory(identity_key, role, content, created_on, expires_on) VALUES (?1,?2,?3,?4,?5)`, "room|public", "user", "expired", 40, 50); err != nil {
		t.Fatal(err)
	}

	got, err := db.LoadAgentMemory(ctx, "room|public", 50, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Role != "user" || got[0].Content != "new user" || got[1].Role != "assistant" || got[1].Content != "new assistant" {
		t.Fatalf("bounded chronological memory = %#v", got)
	}
	empty, err := db.LoadAgentMemory(ctx, "room|public", 100, 6)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("expiry result = %#v, %v", empty, err)
	}
}

func TestAppendAgentTurnRollsBackConversationWhenEvidenceInsertFails(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-turn-rollback")
	ctx := context.Background()
	if _, err := db.DB.ExecContext(ctx, `CREATE TRIGGER reject_forced_evidence BEFORE INSERT ON agent_tool_memory WHEN NEW.content='"force-failure"' BEGIN SELECT RAISE(ABORT, 'reject evidence'); END`); err != nil {
		t.Fatal(err)
	}
	record := repository.AgentTurnRecord{
		IdentityKey:     "room|public",
		User:            "question",
		Assistant:       "answer",
		Evidence:        []repository.AgentTurnEvidence{{ToolName: "room_users", Content: `"force-failure"`}},
		CreatedOnMillis: 10,
		ExpiresOnMillis: 20,
	}
	if err := db.AppendAgentTurn(ctx, record); err == nil {
		t.Fatal("forced evidence failure committed")
	}
	var memoryCount, evidenceCount int
	if err := db.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_memory WHERE identity_key = ?1`, record.IdentityKey).Scan(&memoryCount); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_tool_memory WHERE identity_key = ?1`, record.IdentityKey).Scan(&evidenceCount); err != nil {
		t.Fatal(err)
	}
	if memoryCount != 0 || evidenceCount != 0 {
		t.Fatalf("partial turn persisted: memory=%d evidence=%d", memoryCount, evidenceCount)
	}
}

func TestAgentMemoryRepositoryRejectsInvalidAndCancelledRequests(t *testing.T) {
	var nilDB *sqlite.Database
	if _, err := nilDB.LoadAgentMemory(context.Background(), "key", 0, 1); err == nil {
		t.Fatal("nil db accepted")
	}
	db := sqlitefixture.Open(t, "agent-memory-invalid")
	for _, key := range []string{"", " "} {
		if _, err := db.LoadAgentMemory(context.Background(), key, 0, 1); err == nil {
			t.Fatal("blank key accepted")
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := db.AppendAgentMemory(cancelled, "key", "user", "assistant", 1, 2); err == nil {
		t.Fatal("cancelled append accepted")
	}
}

func TestAgentMemorySummaryRepositoryRoundTripsLatestUnexpiredSummary(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-memory-summary")
	ctx := context.Background()
	want := repository.AgentMemorySummary{
		IdentityKey:      "room|public",
		Content:          "durable summary",
		CoveredThroughID: 42,
		Fingerprint:      "fingerprint",
		CreatedOnMillis:  100,
		ExpiresOnMillis:  200,
	}
	if err := db.UpsertAgentMemorySummary(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadAgentMemorySummary(ctx, want.IdentityKey, 150)
	if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("summary=%#v err=%v", got, err)
	}
	expired, err := db.LoadAgentMemorySummary(ctx, want.IdentityKey, 200)
	if err != nil || expired != nil {
		t.Fatalf("expired summary=%#v err=%v", expired, err)
	}
}

func TestAgentMemoryLoadReportsEachRowExpiry(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-memory-expiry")
	ctx := context.Background()
	if err := db.AppendAgentMemory(ctx, "room|public", "old user", "old assistant", 10, 100); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendAgentTurn(ctx, repository.AgentTurnRecord{IdentityKey: "room|public", User: "new user", Assistant: "new assistant", CreatedOnMillis: 20, ExpiresOnMillis: 250}); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadAgentMemory(ctx, "room|public", 50, 5)
	if err != nil {
		t.Fatal(err)
	}
	var expiries []int64
	for _, message := range got {
		expiries = append(expiries, message.ExpiresOnMillis)
	}
	if !reflect.DeepEqual(expiries, []int64{100, 100, 250, 250}) {
		t.Fatalf("expiries=%v rows=%+v", expiries, got)
	}
}

func TestAgentMemorySummaryRoundTripsExactCoverage(t *testing.T) {
	db, want := agentMemoryCoverageFixture(t, "agent-memory-coverage")
	ctx := context.Background()
	if !reflect.DeepEqual(want.CoveredMessageIDs, []int64{1, 2, 5, 6}) {
		t.Fatalf("fixture coverage=%v", want.CoveredMessageIDs)
	}
	input := want
	input.CoveredMessageIDs = append([]int64(nil), want.CoveredMessageIDs...)
	if err := db.UpsertAgentMemorySummary(ctx, input); err != nil {
		t.Fatal(err)
	}
	// The repository keeps its own copy of the caller's slice.
	input.CoveredMessageIDs[0] = 99
	got, err := db.LoadAgentMemorySummary(ctx, "key", 20)
	if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("summary=%+v want=%+v err=%v", got, want, err)
	}
	if got.CoverageVersion != 1 || got.ValidateCoverage() != nil {
		t.Fatalf("coverage=%d %v", got.CoverageVersion, got.CoveredMessageIDs)
	}
	var version int
	var stored string
	if err := db.DB.QueryRowContext(ctx, `SELECT coverage_version, covered_message_ids FROM agent_memory_summary WHERE identity_key='key'`).Scan(&version, &stored); err != nil || version != 1 || stored != "[1,2,5,6]" {
		t.Fatalf("stored coverage=%d %q: %v", version, stored, err)
	}

	// A later summary replaces content and coverage together.
	next := want
	next.Content = "summary of every exchange"
	next.Fingerprint = "next fingerprint"
	next.CoveredMessageIDs = []int64{1, 2, 3, 4, 5, 6}
	next.CreatedOnMillis = 6
	if err := db.UpsertAgentMemorySummary(ctx, next); err != nil {
		t.Fatal(err)
	}
	got, err = db.LoadAgentMemorySummary(ctx, "key", 20)
	if err != nil || got == nil || !reflect.DeepEqual(*got, next) {
		t.Fatalf("replaced summary=%+v want=%+v err=%v", got, next, err)
	}
	if count := agentMemoryInt64(t, db, `SELECT COUNT(*) FROM agent_memory_summary`); count != 1 {
		t.Fatalf("summary rows=%d", count)
	}
}

func TestAgentMemorySummaryRejectsInvalidCoverageAndKeepsStoredSummary(t *testing.T) {
	db, stored := agentMemoryCoverageFixture(t, "agent-memory-coverage-invalid")
	ctx := context.Background()
	if err := db.UpsertAgentMemorySummary(ctx, stored); err != nil {
		t.Fatal(err)
	}
	before := agentMemoryState(t, db)
	for name, change := range map[string]func(*repository.AgentMemorySummary){
		"unknown version":            func(s *repository.AgentMemorySummary) { s.CoverageVersion = 2 },
		"negative version":           func(s *repository.AgentMemorySummary) { s.CoverageVersion = -1 },
		"legacy version claims rows": func(s *repository.AgentMemorySummary) { s.CoverageVersion = 0 },
		"descending IDs":             func(s *repository.AgentMemorySummary) { s.CoveredMessageIDs = []int64{2, 1} },
		"repeated ID":                func(s *repository.AgentMemorySummary) { s.CoveredMessageIDs = []int64{1, 1, 2} },
		"zero ID":                    func(s *repository.AgentMemorySummary) { s.CoveredMessageIDs = []int64{0, 1} },
		"negative ID":                func(s *repository.AgentMemorySummary) { s.CoveredMessageIDs = []int64{-3, 1} },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := stored
			invalid.Content = "must not be stored"
			invalid.CoveredMessageIDs = append([]int64(nil), stored.CoveredMessageIDs...)
			change(&invalid)
			if invalid.ValidateCoverage() == nil {
				t.Fatal("case does not fail ValidateCoverage")
			}
			if err := db.UpsertAgentMemorySummary(ctx, invalid); err == nil {
				t.Fatal("invalid coverage accepted")
			}
			if after := agentMemoryState(t, db); !reflect.DeepEqual(after, before) {
				t.Fatalf("rejected upsert changed stored memory:\n%s", strings.Join(after, "\n"))
			}
			got, err := db.LoadAgentMemorySummary(ctx, "key", 20)
			if err != nil || got == nil || !reflect.DeepEqual(*got, stored) {
				t.Fatalf("summary=%+v err=%v", got, err)
			}
		})
	}
}

func TestAgentMemorySummaryRejectsMalformedStoredCoverage(t *testing.T) {
	db, stored := agentMemoryCoverageFixture(t, "agent-memory-coverage-malformed")
	ctx := context.Background()
	if err := db.UpsertAgentMemorySummary(ctx, stored); err != nil {
		t.Fatal(err)
	}
	for _, assignment := range []string{
		`covered_message_ids='not json'`,
		`covered_message_ids=''`,
		`covered_message_ids='[1,2'`,
		`covered_message_ids='null'`,
		`covered_message_ids='{"ids":[1,2]}'`,
		`covered_message_ids='7'`,
		`covered_message_ids='["1","2"]'`,
		`covered_message_ids='[1.5]'`,
		`covered_message_ids='[1,null]'`,
		`covered_message_ids='[2,1]'`,
		`covered_message_ids='[1,1]'`,
		`covered_message_ids='[0]'`,
		`coverage_version=0, covered_message_ids='[1,2]'`,
	} {
		t.Run(assignment, func(t *testing.T) {
			if _, err := db.DB.ExecContext(ctx, `UPDATE agent_memory_summary SET coverage_version=1, covered_message_ids='[1,2]'`); err != nil {
				t.Fatal(err)
			}
			if got, err := db.LoadAgentMemorySummary(ctx, "key", 20); err != nil || got == nil {
				t.Fatalf("valid stored summary=%+v err=%v", got, err)
			}
			if _, err := db.DB.ExecContext(ctx, `UPDATE agent_memory_summary SET `+assignment); err != nil {
				t.Fatal(err)
			}
			got, err := db.LoadAgentMemorySummary(ctx, "key", 20)
			if err == nil || got != nil || !strings.Contains(err.Error(), "invalid stored summary") {
				t.Fatalf("summary=%+v err=%v", got, err)
			}
		})
	}
}

// Coverage follows physical retention: IDs of rows that still exist under the
// identity are kept, expired ones included, and IDs of deleted rows are dropped.
func TestAgentMemorySummaryCoverageDropsOnlyDeletedRows(t *testing.T) {
	db, want := agentMemoryCoverageFixture(t, "agent-memory-coverage-retention")
	ctx := context.Background()
	if _, err := db.DB.ExecContext(ctx, `UPDATE agent_memory SET expires_on=10 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAgentMemorySummary(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadAgentMemorySummary(ctx, "key", 20)
	if err != nil || got == nil || !reflect.DeepEqual(got.CoveredMessageIDs, []int64{1, 2, 5, 6}) {
		t.Fatalf("expired row lost coverage: %+v %v", got, err)
	}
	if _, err := db.DB.ExecContext(ctx, `DELETE FROM agent_memory WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAgentMemorySummary(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err = db.LoadAgentMemorySummary(ctx, "key", 20)
	if err != nil || got == nil || !reflect.DeepEqual(got.CoveredMessageIDs, []int64{2, 5, 6}) {
		t.Fatalf("deleted row kept coverage: %+v %v", got, err)
	}
	if _, err := db.DB.ExecContext(ctx, `UPDATE agent_memory SET identity_key='other'`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAgentMemorySummary(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err = db.LoadAgentMemorySummary(ctx, "key", 20)
	if err != nil || got == nil || got.CoveredMessageIDs != nil || got.CoverageVersion != 1 || got.CoveredThroughID != want.CoveredThroughID {
		t.Fatalf("another identity's rows kept coverage: %+v %v", got, err)
	}
}

func TestAgentMemorySummaryUpsertNeverShortensExpiry(t *testing.T) {
	db, summary := agentMemoryCoverageFixture(t, "agent-memory-summary-expiry")
	ctx := context.Background()
	if err := db.UpsertAgentMemorySummary(ctx, summary); err != nil {
		t.Fatal(err)
	}
	summary.Content = "newer summary"
	summary.CreatedOnMillis = 6
	summary.ExpiresOnMillis = 500
	if err := db.UpsertAgentMemorySummary(ctx, summary); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadAgentMemorySummary(ctx, "key", 20)
	if err != nil || got == nil || got.Content != "newer summary" || got.ExpiresOnMillis != 1000 {
		t.Fatalf("summary=%+v err=%v", got, err)
	}
	summary.ExpiresOnMillis = 2000
	if err := db.UpsertAgentMemorySummary(ctx, summary); err != nil {
		t.Fatal(err)
	}
	if got, err = db.LoadAgentMemorySummary(ctx, "key", 20); err != nil || got == nil || got.ExpiresOnMillis != 2000 {
		t.Fatalf("summary=%+v err=%v", got, err)
	}
}

// An append renews the identity's summary and its unsummarized messages inside
// the window. Summarized messages, messages outside the window, other
// identities and expiries that are already later are left alone.
func TestAppendAgentTurnRenewsConversationLifetime(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-turn-renewal")
	ctx := context.Background()
	const hour = int64(time.Hour / time.Millisecond)
	const t0 = int64(1_800_000_000_000)
	appendTurn := func(key string, at, ttl int64, renew int) {
		t.Helper()
		if err := db.AppendAgentTurn(ctx, repository.AgentTurnRecord{IdentityKey: key, User: "u", Assistant: "a", Evidence: []repository.AgentTurnEvidence{{ToolName: "room_users", Content: `{"users":[]}`}}, CreatedOnMillis: at, ExpiresOnMillis: at + ttl, RenewRows: renew}); err != nil {
			t.Fatal(err)
		}
	}
	expiries := func(want ...int64) {
		t.Helper()
		rows, err := db.DB.QueryContext(ctx, `SELECT expires_on FROM agent_memory WHERE identity_key='key' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []int64
		for rows.Next() {
			var expires int64
			if err := rows.Scan(&expires); err != nil {
				t.Fatal(err)
			}
			got = append(got, (expires-t0)/hour)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("message expiries in hours after t0 = %v, want %v", got, want)
		}
	}
	summaryExpiry := func(want int64) {
		t.Helper()
		if got := agentMemoryInt64(t, db, `SELECT expires_on FROM agent_memory_summary WHERE identity_key='key'`); got != t0+want*hour {
			t.Fatalf("summary expiry=%d hours after t0, want %d", (got-t0)/hour, want)
		}
	}

	// Exchanges 1 to 3 hold message IDs 1 to 6. The summary covers exchange 1.
	for i := 0; i < 3; i++ {
		appendTurn("key", t0, 10*hour, 0)
	}
	if got := agentMemoryInt64(t, db, `SELECT MAX(id) FROM agent_memory WHERE identity_key='key'`); got != 6 {
		t.Fatalf("newest message id=%d", got)
	}
	if err := db.UpsertAgentMemorySummary(ctx, repository.AgentMemorySummary{IdentityKey: "key", Content: "summary of exchange 1", CoveredThroughID: 2, CoverageVersion: 1, CoveredMessageIDs: []int64{1, 2}, Fingerprint: "fp", CreatedOnMillis: t0, ExpiresOnMillis: t0 + 10*hour}); err != nil {
		t.Fatal(err)
	}
	appendTurn("other", t0, 10*hour, 0)
	if err := db.UpsertAgentMemorySummary(ctx, repository.AgentMemorySummary{IdentityKey: "other", Content: "other summary", CoveredThroughID: 1, Fingerprint: "fp", CreatedOnMillis: t0, ExpiresOnMillis: t0 + 10*hour}); err != nil {
		t.Fatal(err)
	}
	// Message 6 already outlives every later append.
	if _, err := db.DB.ExecContext(ctx, `UPDATE agent_memory SET expires_on=?1 WHERE id=6`, t0+30*hour); err != nil {
		t.Fatal(err)
	}
	expiries(10, 10, 10, 10, 10, 30)

	// A window of 8 rows holds every exchange. Exchange 1 is covered, so it
	// keeps its expiry although it is inside the window.
	appendTurn("key", t0+6*hour, 10*hour, 8)
	expiries(10, 10, 16, 16, 16, 30, 16, 16)
	summaryExpiry(16)

	// A window of 4 rows holds the new exchange and the previous one only.
	appendTurn("key", t0+7*hour, 20*hour, 4)
	expiries(10, 10, 16, 16, 16, 30, 27, 27, 27, 27)
	summaryExpiry(27)

	// Nothing shrinks to a shorter lifetime.
	appendTurn("key", t0+8*hour, 1*hour, 20)
	expiries(10, 10, 16, 16, 16, 30, 27, 27, 27, 27, 9, 9)
	summaryExpiry(27)

	// Zero renews nothing, however much later the new exchange expires.
	appendTurn("key", t0+8*hour, 40*hour, 0)
	expiries(10, 10, 16, 16, 16, 30, 27, 27, 27, 27, 9, 9, 48, 48)
	summaryExpiry(27)

	if got := agentMemoryInt64(t, db, `SELECT MAX(expires_on) FROM agent_memory WHERE identity_key='other'`); got != t0+10*hour {
		t.Fatalf("another identity's messages renewed: %d", got)
	}
	if got := agentMemoryInt64(t, db, `SELECT expires_on FROM agent_memory_summary WHERE identity_key='other'`); got != t0+10*hour {
		t.Fatalf("another identity's summary renewed: %d", got)
	}
	// Evidence is stored with its own exchange and is never renewed.
	if got := agentMemoryInt64(t, db, `SELECT COUNT(*) FROM agent_tool_memory WHERE identity_key='key' AND expires_on=?1`, t0+10*hour); got != 3 {
		t.Fatalf("evidence expiries changed: %d rows keep the first expiry", got)
	}
}

// The window is the newest messages by creation time, not by row ID.
func TestAppendAgentTurnRenewalWindowFollowsChronology(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-turn-renewal-order")
	ctx := context.Background()
	for _, record := range []repository.AgentTurnRecord{
		{IdentityKey: "key", User: "newer user", Assistant: "newer assistant", CreatedOnMillis: 200, ExpiresOnMillis: 1000},
		{IdentityKey: "key", User: "older user", Assistant: "older assistant", CreatedOnMillis: 100, ExpiresOnMillis: 1000},
		{IdentityKey: "key", User: "latest user", Assistant: "latest assistant", CreatedOnMillis: 300, ExpiresOnMillis: 2000, RenewRows: 4},
	} {
		if err := db.AppendAgentTurn(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.LoadAgentMemory(ctx, "key", 300, 10)
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows=%+v: %v", rows, err)
	}
	for _, row := range rows {
		want := int64(2000)
		if strings.HasPrefix(row.Content, "older") {
			want = 1000
		}
		if row.ExpiresOnMillis != want {
			t.Fatalf("%q expires at %d, want %d", row.Content, row.ExpiresOnMillis, want)
		}
	}
}

// Renewal cannot tell which rows a corrupt summary covers. The append fails as
// a whole instead of guessing, exactly as a load of that summary fails.
func TestAppendAgentTurnRollsBackWhenRenewalMeetsMalformedCoverage(t *testing.T) {
	db, summary := agentMemoryCoverageFixture(t, "agent-turn-renewal-malformed")
	ctx := context.Background()
	if err := db.UpsertAgentMemorySummary(ctx, summary); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(ctx, `UPDATE agent_memory_summary SET covered_message_ids='[1,2'`); err != nil {
		t.Fatal(err)
	}
	before := agentMemoryState(t, db)
	record := repository.AgentTurnRecord{IdentityKey: "key", User: "question", Assistant: "answer", CreatedOnMillis: 20, ExpiresOnMillis: 5000, RenewRows: 10}
	if err := db.AppendAgentTurn(ctx, record); err == nil || !strings.Contains(err.Error(), "append agent turn memory renewal") {
		t.Fatalf("append over malformed coverage: %v", err)
	}
	if after := agentMemoryState(t, db); !reflect.DeepEqual(after, before) {
		t.Fatalf("failed append left partial state:\nbefore:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	// Without renewal the summary is not consulted and the exchange is stored.
	record.RenewRows = 0
	if err := db.AppendAgentTurn(ctx, record); err != nil {
		t.Fatal(err)
	}
	if count := agentMemoryInt64(t, db, `SELECT COUNT(*) FROM agent_memory WHERE identity_key='key'`); count != 8 {
		t.Fatalf("messages=%d", count)
	}
}

func TestAppendAgentTurnRollsBackRenewalWhenEvidenceInsertFails(t *testing.T) {
	db := sqlitefixture.Open(t, "agent-turn-renewal-rollback")
	ctx := context.Background()
	if err := db.AppendAgentTurn(ctx, repository.AgentTurnRecord{IdentityKey: "room|public", User: "earlier question", Assistant: "earlier answer", Evidence: []repository.AgentTurnEvidence{{ToolName: "room_users", Content: `{"users":[]}`}}, CreatedOnMillis: 10, ExpiresOnMillis: 100}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAgentMemorySummary(ctx, repository.AgentMemorySummary{IdentityKey: "room|public", Content: "summary", CoveredThroughID: 1, Fingerprint: "fp", CreatedOnMillis: 10, ExpiresOnMillis: 100}); err != nil {
		t.Fatal(err)
	}
	// Rows the failing append would have cleaned up as expired.
	if err := db.AppendAgentTurn(ctx, repository.AgentTurnRecord{IdentityKey: "other|public", User: "expired question", Assistant: "expired answer", Evidence: []repository.AgentTurnEvidence{{ToolName: "room_users", Content: `{"users":[]}`}}, CreatedOnMillis: 1, ExpiresOnMillis: 15}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(ctx, `CREATE TRIGGER reject_forced_evidence BEFORE INSERT ON agent_tool_memory WHEN NEW.content='"force-failure"' BEGIN SELECT RAISE(ABORT, 'reject evidence'); END`); err != nil {
		t.Fatal(err)
	}
	before := agentMemoryState(t, db)
	if len(before) != 4+2+1 {
		t.Fatalf("fixture state:\n%s", strings.Join(before, "\n"))
	}
	err := db.AppendAgentTurn(ctx, repository.AgentTurnRecord{
		IdentityKey:     "room|public",
		User:            "question",
		Assistant:       "answer",
		Evidence:        []repository.AgentTurnEvidence{{ToolName: "room_users", Content: `{"users":["alice"]}`}, {ToolName: "room_users", Content: `"force-failure"`}},
		CreatedOnMillis: 20,
		ExpiresOnMillis: 500,
		RenewRows:       10,
	})
	if err == nil {
		t.Fatal("forced evidence failure committed")
	}
	if after := agentMemoryState(t, db); !reflect.DeepEqual(after, before) {
		t.Fatalf("failed append left partial state:\nbefore:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
}
