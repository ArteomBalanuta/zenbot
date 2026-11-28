package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func seedLegacySQLite(t *testing.T, path string, invalid bool) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	statements := []string{
		`CREATE TABLE messages(id INTEGER PRIMARY KEY AUTOINCREMENT,trip TEXT,name TEXT NOT NULL,hash TEXT,message TEXT,created_on INTEGER NOT NULL,channel TEXT)`,
		`INSERT INTO messages(id,name,message,created_on) VALUES(7,'legacy','a literal \n',1784648927381)`,
		`CREATE TABLE trips(id INTEGER PRIMARY KEY AUTOINCREMENT,type TEXT NOT NULL CHECK(type IN ('ADMIN','MODERATOR','TRUSTED','USER','REGULAR')),trip TEXT UNIQUE,created_on INTEGER NOT NULL)`,
		`INSERT INTO trips VALUES(3,'USER','trip',1)`,
		`INSERT INTO trips VALUES(100,'USER','deleted',1)`,
		`DELETE FROM trips WHERE id=100`,
		`CREATE TABLE names(id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT UNIQUE,created_on INTEGER NOT NULL)`,
		`INSERT INTO names VALUES(4,'name',1)`,
		`CREATE TABLE trip_names(id INTEGER PRIMARY KEY AUTOINCREMENT,trip_id INTEGER NOT NULL REFERENCES trips(id),name_id INTEGER NOT NULL REFERENCES names(id),UNIQUE(trip_id,name_id))`,
		`INSERT INTO trip_names VALUES(5,3,4)`,
		`CREATE INDEX custom_trip_created ON trips(created_on)`,
		`CREATE TABLE mail(id INTEGER PRIMARY KEY AUTOINCREMENT,owner TEXT NOT NULL,receiver TEXT NOT NULL,message TEXT,status TEXT NOT NULL,created_on INTEGER NOT NULL,is_whisper TEXT)`,
		`INSERT INTO mail VALUES(8,'sender','trip','literal \n','PENDING',1,'true')`,
	}
	if invalid {
		statements = append(statements, `INSERT INTO trip_names VALUES(6,999,4)`)
	}
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBootstrapUpgradesLegacySQLiteInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seedLegacySQLite(t, path, false)
	for i := 0; i < 2; i++ {
		d, err := Open(context.Background(), Config{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		var id, created int64
		var message, visibility string
		if err := d.DB.QueryRow(`SELECT id,message,created_on,visibility FROM messages WHERE name='legacy'`).Scan(&id, &message, &created, &visibility); err != nil {
			t.Fatal(err)
		}
		if id != 7 || created != 1784648927381 || message != `a literal \n` || visibility != "PUBLIC" {
			t.Fatalf("legacy changed: %d %d %q %q", id, created, message, visibility)
		}
		var encoding string
		if err := d.DB.QueryRow(`SELECT text_encoding FROM mail WHERE id=8`).Scan(&encoding); err != nil || encoding != "JSON_STRING" {
			t.Fatalf("encoding %q: %v", encoding, err)
		}
		var count int
		if err := d.DB.QueryRow(`SELECT COUNT(*) FROM trip_names JOIN trips ON trip_names.trip_id=trips.id WHERE trips.trip='trip'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("links count %d: %v", count, err)
		}
		if _, err := d.DB.Exec(`INSERT INTO trips(type,trip,created_on) VALUES('PEST',NULL,1)`); err != nil {
			t.Fatal(err)
		}
		var nextID int64
		if err := d.DB.QueryRow(`SELECT MAX(id) FROM trips`).Scan(&nextID); err != nil || nextID <= 100 {
			t.Fatalf("autoincrement sequence lost: id=%d err=%v", nextID, err)
		}
		if _, err := d.DB.Exec(`INSERT INTO trips(type,trip,created_on) VALUES('INVALID',NULL,1)`); err == nil {
			t.Fatal("invalid role accepted")
		}
		if err := d.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='custom_trip_created'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("custom index count %d: %v", count, err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSchemaUpgradeFailureRollsBackDDLAndData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seedLegacySQLite(t, path, true)
	if d, err := Open(context.Background(), Config{Path: path}); err == nil {
		d.Close()
		t.Fatal("orphan data accepted")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name='visibility'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("DDL not rolled back: %d %v", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM trip_names`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("data not preserved: %d %v", count, err)
	}
	if _, err := db.Exec(`INSERT INTO trips(type,trip,created_on) VALUES('PEST','pest',1)`); err == nil {
		t.Fatal("constraint upgrade was not rolled back")
	}
}

func TestSchemaRejectsFutureVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	d, err := Open(context.Background(), Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.DB.Exec(`INSERT INTO schema_version VALUES(?)`, currentSchemaVersion+1); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = Open(context.Background(), Config{Path: path}); err == nil {
		d.Close()
		t.Fatal("future schema accepted")
	}
}

func TestSchemaUpgradeRejectsExtraTripColumnsWithoutDataLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.db")
	seedLegacySQLite(t, path, false)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE trips ADD COLUMN custom_note TEXT; UPDATE trips SET custom_note='keep this'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if d, err := Open(context.Background(), Config{Path: path}); err == nil {
		d.Close()
		t.Fatal("custom column silently removed")
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var note string
	if err := db.QueryRow(`SELECT custom_note FROM trips WHERE id=3`).Scan(&note); err != nil || note != "keep this" {
		t.Fatalf("custom data=%q: %v", note, err)
	}
}

func TestSchemaSummaryIdentityCannotBeNull(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.DB.Exec(`INSERT INTO agent_memory_summary(identity_key,content,covered_through_id,fingerprint,created_on,expires_on) VALUES(NULL,'summary',1,'f',1,2)`); err == nil {
		t.Fatal("NULL summary identity accepted")
	}
}

func TestSchemaUpgradesLegacySummaryPrimaryKey(t *testing.T) {
	for _, nullIdentity := range []bool{false, true} {
		t.Run(fmt.Sprint(nullIdentity), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "summary.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`CREATE TABLE agent_memory_summary(identity_key TEXT PRIMARY KEY,content TEXT NOT NULL,covered_through_id INTEGER NOT NULL,fingerprint TEXT NOT NULL,created_on INTEGER NOT NULL,expires_on INTEGER NOT NULL); CREATE INDEX custom_summary_created ON agent_memory_summary(created_on); INSERT INTO agent_memory_summary VALUES('key','keep',7,'fingerprint',1,9)`)
			if err != nil {
				t.Fatal(err)
			}
			if nullIdentity {
				if _, err = db.Exec(`INSERT INTO agent_memory_summary VALUES(NULL,'invalid',7,'f',1,9)`); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()
			d, err := Open(context.Background(), Config{Path: path})
			if nullIdentity {
				if err == nil {
					d.Close()
					t.Fatal("null legacy summary accepted")
				}
				db, err = sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				var count int
				if err = db.QueryRow(`SELECT COUNT(*) FROM agent_memory_summary`).Scan(&count); err != nil || count != 2 {
					t.Fatalf("legacy data lost: %d %v", count, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			var content string
			if err = d.DB.QueryRow(`SELECT content FROM agent_memory_summary WHERE identity_key='key'`).Scan(&content); err != nil || content != "keep" {
				t.Fatalf("summary=%q: %v", content, err)
			}
			if _, err = d.DB.Exec(`INSERT INTO agent_memory_summary(identity_key,content,covered_through_id,fingerprint,created_on,expires_on) VALUES(NULL,'bad',7,'f',1,9)`); err == nil {
				t.Fatal("legacy summary accepts null identity")
			}
			// The rebuilt table gains exact coverage afterwards; the kept row is
			// a legacy summary that covers nothing.
			var coverageVersion int
			var coveredIDs string
			if err = d.DB.QueryRow(`SELECT coverage_version,covered_message_ids FROM agent_memory_summary WHERE identity_key='key'`).Scan(&coverageVersion, &coveredIDs); err != nil || coverageVersion != 0 || coveredIDs != "[]" {
				t.Fatalf("coverage=%d %q: %v", coverageVersion, coveredIDs, err)
			}
			var count int
			if err = d.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name='custom_summary_created'`).Scan(&count); err != nil || count != 1 {
				t.Fatalf("index count=%d: %v", count, err)
			}
		})
	}
}

// schemaUpgradeVersion5DDL is the schema a version-5 Zenbot installed, kept
// verbatim as a historical fixture. Its agent_memory_summary table has no
// coverage columns.
const schemaUpgradeVersion5DDL = `CREATE TABLE IF NOT EXISTS banned_users (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  trip TEXT, name TEXT, hash TEXT, reason TEXT, created_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS executed_commands (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  trip TEXT, command_name TEXT, arguments TEXT, status TEXT,
  created_on INTEGER NOT NULL, channel TEXT
);
CREATE TABLE IF NOT EXISTS mail (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  owner TEXT NOT NULL, receiver TEXT NOT NULL, message TEXT, status TEXT NOT NULL,
  created_on INTEGER NOT NULL, is_whisper TEXT,
  text_encoding TEXT NOT NULL DEFAULT 'JSON_STRING'
);
CREATE TABLE IF NOT EXISTS mail_delivery (
  mail_id INTEGER NOT NULL REFERENCES mail(id),
  recipient_trip TEXT NOT NULL,
  attempt_id TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('PENDING', 'ATTEMPTING', 'ACCEPTED', 'UNKNOWN')),
  updated_on INTEGER NOT NULL,
  PRIMARY KEY (mail_id, recipient_trip)
);
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  trip TEXT, name TEXT NOT NULL, hash TEXT, message TEXT,
  created_on INTEGER NOT NULL, channel TEXT,
  visibility TEXT DEFAULT 'PUBLIC' CHECK (visibility IN ('PUBLIC', 'WHISPER'))
);
CREATE TABLE IF NOT EXISTS user_presence_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  trip TEXT, name TEXT, hash TEXT, event_type TEXT,
  created_on INTEGER NOT NULL, channel TEXT
);
CREATE TABLE IF NOT EXISTS notes (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  trip TEXT, note TEXT, created_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS trips (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  type TEXT NOT NULL CONSTRAINT trips_type_check CHECK (type IN ('ADMIN', 'MODERATOR', 'TRUSTED', 'USER', 'REGULAR', 'PEST')),
  trip TEXT UNIQUE, created_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS names (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT UNIQUE, created_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS trip_names (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  trip_id INTEGER NOT NULL, name_id INTEGER NOT NULL,
  FOREIGN KEY (trip_id) REFERENCES trips(id),
  FOREIGN KEY (name_id) REFERENCES names(id),
  UNIQUE (trip_id, name_id)
);
CREATE TABLE IF NOT EXISTS dbz_characters (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT, level INTEGER, created_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS dbz_stats (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  char_id INTEGER NOT NULL, str INTEGER, agi INTEGER, vit INTEGER, ene INTEGER,
  free_stats INTEGER, created_on INTEGER NOT NULL,
  FOREIGN KEY (char_id) REFERENCES dbz_characters(id)
);
CREATE TABLE IF NOT EXISTS agent_memory (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  identity_key TEXT NOT NULL, role TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
  content TEXT NOT NULL, created_on INTEGER NOT NULL, expires_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS agent_tool_memory (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  identity_key TEXT NOT NULL, tool_name TEXT NOT NULL, content TEXT NOT NULL,
  created_on INTEGER NOT NULL, expires_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS agent_memory_summary (
  identity_key TEXT PRIMARY KEY NOT NULL, content TEXT NOT NULL,
  covered_through_id INTEGER NOT NULL, fingerprint TEXT NOT NULL,
  created_on INTEGER NOT NULL, expires_on INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS idx_messages_trip_created_on ON messages (trip, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_messages_name_created_on ON messages (name, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_messages_hash_created_on ON messages (hash, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_messages_channel_created_on ON messages (channel, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_agent_messages_name_room_visibility_created ON messages (name, channel, visibility, created_on DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_agent_messages_name_visibility_created ON messages (name, visibility, created_on DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_agent_messages_room_visibility_created ON messages (channel, visibility, created_on DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_agent_messages_trip_visibility_created ON messages (trip, visibility, created_on DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_agent_messages_visibility ON messages (visibility);
CREATE INDEX IF NOT EXISTS idx_mail_status_receiver ON mail (status, receiver);
CREATE INDEX IF NOT EXISTS idx_notes_trip_created_on ON notes (trip, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_executed_commands_channel_created_on ON executed_commands (channel, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_banned_users_name ON banned_users (name);
CREATE INDEX IF NOT EXISTS idx_banned_users_trip ON banned_users (trip);
CREATE INDEX IF NOT EXISTS idx_banned_users_hash ON banned_users (hash);
CREATE INDEX IF NOT EXISTS idx_presence_identity_created ON user_presence_log (trip, hash, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_agent_memory_identity_created ON agent_memory (identity_key, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_agent_memory_expires ON agent_memory (expires_on);
CREATE INDEX IF NOT EXISTS idx_agent_tool_memory_identity_created ON agent_tool_memory (identity_key, created_on DESC);
CREATE INDEX IF NOT EXISTS idx_agent_memory_summary_expires ON agent_memory_summary (expires_on);
`

// The durable memory a version-5 database holds, in its version-5 columns.
var schemaUpgradeVersion5MemoryQueries = []string{
	`SELECT id,identity_key,role,content,created_on,expires_on FROM agent_memory ORDER BY id`,
	`SELECT id,identity_key,tool_name,content,created_on,expires_on FROM agent_tool_memory ORDER BY id`,
	`SELECT identity_key,content,covered_through_id,fingerprint,created_on,expires_on FROM agent_memory_summary ORDER BY identity_key`,
}

// Everything an open may change: memory rows in every column, the recorded
// versions, the stored DDL and the AUTOINCREMENT high-water marks.
var schemaUpgradeFullStateQueries = []string{
	`SELECT * FROM agent_memory ORDER BY id`,
	`SELECT * FROM agent_tool_memory ORDER BY id`,
	`SELECT * FROM agent_memory_summary ORDER BY identity_key`,
	`SELECT version FROM schema_version ORDER BY rowid`,
	`SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY type,name`,
	`SELECT name,seq FROM sqlite_sequence ORDER BY name`,
}

const schemaUpgradeSummaryColumnsQuery = `SELECT cid,name,type,"notnull",dflt_value,pk FROM pragma_table_info('agent_memory_summary') ORDER BY cid`

// schemaUpgradeSeedVersion5 writes a version-5 database file holding public and
// whisper memory, tool evidence and one summary per identity.
func schemaUpgradeSeedVersion5(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	statements := append(strings.Split(schemaUpgradeVersion5DDL, ";"),
		`INSERT INTO schema_version(version) VALUES(5)`,
		`INSERT INTO agent_memory(id,identity_key,role,content,created_on,expires_on) VALUES
			(11,'4:room|public','user','first question',1000,9000),
			(12,'4:room|public','assistant','first answer',1000,9000),
			(13,'4:room|public','user','second question',2000,9500),
			(14,'4:room|public','assistant','second answer',2000,9500),
			(15,'4:room|whisper|trip:abc','user','private question',3000,9900),
			(16,'4:room|whisper|trip:abc','assistant','private answer',3000,9900)`,
		`INSERT INTO agent_tool_memory(id,identity_key,tool_name,content,created_on,expires_on) VALUES
			(21,'4:room|public','room_users','{"users":["alice"]}',1000,9000),
			(22,'4:room|public','weather','{"city":"Chisinau","celsius":3}',2000,9500)`,
		`INSERT INTO agent_memory_summary(identity_key,content,covered_through_id,fingerprint,created_on,expires_on) VALUES
			('4:room|public','older turns: alice likes tea',12,'fingerprint-public',2500,9500),
			('4:room|whisper|trip:abc','private summary',7,'fingerprint-private',3000,9900)`,
	)
	for _, statement := range statements {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("seed version 5: %v\n%s", err, statement)
		}
	}
}

// schemaUpgradeRows reads a closed database file directly, one typed line per
// row, so a comparison sees values and storage classes.
func schemaUpgradeRows(t *testing.T, path string, queries ...string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var out []string
	for _, query := range queries {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		out = append(out, "-- "+query)
		for rows.Next() {
			values := make([]any, len(columns))
			targets := make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			parts := make([]string, len(columns))
			for i, value := range values {
				parts[i] = fmt.Sprintf("%s=%T(%v)", columns[i], value, value)
			}
			out = append(out, strings.Join(parts, " | "))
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

func schemaUpgradeOpenAndClose(t *testing.T, path string) {
	t.Helper()
	d, err := Open(context.Background(), Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaUpgradesVersion5MemoryToExactCoverage(t *testing.T) {
	if currentSchemaVersion != 6 {
		t.Fatalf("current schema version=%d, want 6", currentSchemaVersion)
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "version5.db")
	schemaUpgradeSeedVersion5(t, path)
	before := schemaUpgradeRows(t, path, schemaUpgradeVersion5MemoryQueries...)
	if len(before) != len(schemaUpgradeVersion5MemoryQueries)+6+2+2 {
		t.Fatalf("version-5 fixture rows:\n%s", strings.Join(before, "\n"))
	}
	if got := schemaUpgradeRows(t, path, schemaUpgradeSummaryColumnsQuery); len(got) != 1+6 {
		t.Fatalf("version-5 summary already has coverage columns:\n%s", strings.Join(got, "\n"))
	}

	d, err := Open(ctx, Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := d.DB.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil || version != 6 {
		t.Fatalf("schema version=%d: %v", version, err)
	}
	// The upgraded rows work through the repository as legacy summaries that
	// hide no raw message.
	for key, want := range map[string]struct {
		content        string
		coveredThrough int64
		expires        int64
		messageIDs     []int64
	}{
		"4:room|public":           {"older turns: alice likes tea", 12, 9500, []int64{11, 12, 13, 14}},
		"4:room|whisper|trip:abc": {"private summary", 7, 9900, []int64{15, 16}},
	} {
		summary, err := d.LoadAgentMemorySummary(ctx, key, 5000)
		if err != nil || summary == nil {
			t.Fatalf("%s summary=%+v: %v", key, summary, err)
		}
		if summary.Content != want.content || summary.CoveredThroughID != want.coveredThrough || summary.ExpiresOnMillis != want.expires || summary.CoverageVersion != 0 || summary.CoveredMessageIDs != nil {
			t.Fatalf("%s summary=%+v", key, summary)
		}
		messages, err := d.LoadAgentMemory(ctx, key, 5000, 10)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, message := range messages {
			ids = append(ids, message.ID)
		}
		if !reflect.DeepEqual(ids, want.messageIDs) {
			t.Fatalf("%s messages=%+v", key, messages)
		}
	}
	evidence, err := d.LoadAgentToolEvidence(ctx, "4:room|public", 5000, 10)
	if err != nil || len(evidence) != 2 || evidence[0].ToolName != "room_users" || evidence[1].ToolName != "weather" {
		t.Fatalf("evidence=%+v: %v", evidence, err)
	}
	// The added column carries its constraint, not only its default.
	if _, err := d.DB.Exec(`UPDATE agent_memory_summary SET coverage_version=2`); err == nil {
		t.Fatal("upgraded summary accepts an unknown coverage version")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	if after := schemaUpgradeRows(t, path, schemaUpgradeVersion5MemoryQueries...); !reflect.DeepEqual(after, before) {
		t.Fatalf("upgrade changed stored memory:\nbefore:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	coverage := schemaUpgradeRows(t, path, `SELECT identity_key,coverage_version,covered_message_ids FROM agent_memory_summary ORDER BY identity_key`)
	wantCoverage := []string{
		"-- SELECT identity_key,coverage_version,covered_message_ids FROM agent_memory_summary ORDER BY identity_key",
		"identity_key=string(4:room|public) | coverage_version=int64(0) | covered_message_ids=string([])",
		"identity_key=string(4:room|whisper|trip:abc) | coverage_version=int64(0) | covered_message_ids=string([])",
	}
	if !reflect.DeepEqual(coverage, wantCoverage) {
		t.Fatalf("upgraded coverage:\n%s", strings.Join(coverage, "\n"))
	}
	versions := schemaUpgradeRows(t, path, `SELECT version FROM schema_version ORDER BY rowid`)
	if !reflect.DeepEqual(versions[1:], []string{"version=int64(5)", "version=int64(6)"}) {
		t.Fatalf("recorded versions:\n%s", strings.Join(versions, "\n"))
	}

	first := schemaUpgradeRows(t, path, schemaUpgradeFullStateQueries...)
	schemaUpgradeOpenAndClose(t, path)
	if second := schemaUpgradeRows(t, path, schemaUpgradeFullStateQueries...); !reflect.DeepEqual(second, first) {
		t.Fatalf("second open changed the database:\nfirst:\n%s\nsecond:\n%s", strings.Join(first, "\n"), strings.Join(second, "\n"))
	}
}

func TestSchemaUpgradedSummaryColumnsMatchNewDatabase(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh.db")
	schemaUpgradeOpenAndClose(t, fresh)
	want := schemaUpgradeRows(t, fresh, schemaUpgradeSummaryColumnsQuery)
	wantAdded := []string{
		"cid=int64(6) | name=string(coverage_version) | type=string(INTEGER) | notnull=int64(1) | dflt_value=string(0) | pk=int64(0)",
		"cid=int64(7) | name=string(covered_message_ids) | type=string(TEXT) | notnull=int64(1) | dflt_value=string('[]') | pk=int64(0)",
	}
	if len(want) != 1+8 || !reflect.DeepEqual(want[7:], wantAdded) {
		t.Fatalf("new database summary columns:\n%s", strings.Join(want, "\n"))
	}

	version5 := filepath.Join(dir, "version5.db")
	schemaUpgradeSeedVersion5(t, version5)
	// A summary table older than the NOT NULL identity is rebuilt first and
	// receives the coverage columns afterwards.
	nullableIdentity := filepath.Join(dir, "nullable-identity.db")
	db, err := sql.Open("sqlite", nullableIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE agent_memory_summary(identity_key TEXT PRIMARY KEY,content TEXT NOT NULL,covered_through_id INTEGER NOT NULL,fingerprint TEXT NOT NULL,created_on INTEGER NOT NULL,expires_on INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{version5, nullableIdentity} {
		// Twice: the second open meets a current table that has the columns.
		schemaUpgradeOpenAndClose(t, path)
		schemaUpgradeOpenAndClose(t, path)
		if got := schemaUpgradeRows(t, path, schemaUpgradeSummaryColumnsQuery); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s summary columns differ from a new database:\nupgraded:\n%s\nnew:\n%s", filepath.Base(path), strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

func TestSchemaRejectsVersion5FileMarkedNewerThanVersion6(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	schemaUpgradeSeedVersion5(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO schema_version(version) VALUES(7)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := schemaUpgradeRows(t, path, schemaUpgradeFullStateQueries...)
	d, err := Open(context.Background(), Config{Path: path})
	if err == nil {
		d.Close()
		t.Fatal("database newer than version 6 accepted")
	}
	if !strings.Contains(err.Error(), "newer than supported 6") {
		t.Fatalf("rejection=%v", err)
	}
	// The rejection happens before any upgrade step: no column was added.
	if after := schemaUpgradeRows(t, path, schemaUpgradeFullStateQueries...); !reflect.DeepEqual(after, before) {
		t.Fatalf("rejected open changed the database:\nbefore:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
}
