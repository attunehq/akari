package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// openCodeV2DDL is the part of OpenCode 2.7.0's schema that akari reads.
const openCodeV2DDL = `
	CREATE TABLE session_v2 (
		id TEXT PRIMARY KEY, project_id TEXT NOT NULL, workspace_id TEXT, parent_id TEXT,
		fork_session_id TEXT, slug TEXT NOT NULL, directory TEXT NOT NULL, title TEXT,
		agent TEXT, model TEXT, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL
	);
	CREATE TABLE session_message (
		id TEXT PRIMARY KEY, session_id TEXT NOT NULL, type TEXT NOT NULL, seq INTEGER NOT NULL,
		time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL
	);
	CREATE TABLE session_part (
		message_id TEXT NOT NULL, session_id TEXT NOT NULL, ordinal INTEGER NOT NULL, type TEXT NOT NULL,
		call_id TEXT, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL,
		PRIMARY KEY (message_id, ordinal)
	);`

func useOpenCodeCache(t *testing.T) string {
	t.Helper()
	cache := t.TempDir()
	prev := openCodeCacheDir
	openCodeCacheDir = func(string) (string, error) { return cache, nil }
	t.Cleanup(func() { openCodeCacheDir = prev })
	return cache
}

// discoverOpenCodeLines discovers dir's sessions and returns each transcript's
// lines, header first, by session id.
func discoverOpenCodeLines(t *testing.T, dir string) map[string][]gjson.Result {
	t.Helper()
	files, _, err := Discover([]Root{{Agent: "opencode", Dir: dir}}, Excluder{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	out := map[string][]gjson.Result{}
	for _, f := range files {
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		var lines []gjson.Result
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			lines = append(lines, gjson.Parse(line))
		}
		out[lines[0].Get("id").String()] = lines
	}
	return out
}

func openCodeLineIDs(lines []gjson.Result) []string {
	var ids []string
	for _, l := range lines[1:] {
		ids = append(ids, l.Get("id").String())
	}
	return ids
}

func TestDiscoverOpenCodeV2(t *testing.T) {
	useOpenCodeCache(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "opencode.db")
	now := time.Now().UnixMilli()
	execOpenCodeFixture(t, db, openCodeV2DDL+fmt.Sprintf(`
		INSERT INTO session_v2 (id, project_id, slug, directory, title, time_created, time_updated)
		VALUES ('ses_1', 'p', 'proud-squid', '/home/grace/app', 'Fix login', %[1]d, %[1]d);
		INSERT INTO session_v2 (id, project_id, parent_id, agent, slug, directory, time_created, time_updated)
		VALUES ('ses_child', 'p', 'ses_1', 'explore', 'kind-planet', '/home/grace/app', %[1]d+5, %[1]d+5);
		INSERT INTO session_message VALUES
			('msg_z', 'ses_1', 'user', 1, %[1]d, %[1]d, '{"text":"Fix login"}'),
			('msg_y', 'ses_1', 'assistant', 2, %[1]d+1, %[1]d+1, '{"content":[],"time":{"created":1,"completed":2}}'),
			('msg_x', 'ses_1', 'assistant', 3, %[1]d+2, %[1]d+2, '{"content":[],"time":{"created":3}}'),
			('msg_w', 'ses_1', 'user', 4, %[1]d+3, %[1]d+3, '{"text":"also this"}');
		INSERT INTO session_part VALUES
			('msg_y', 'ses_1', 1, 'text', NULL, %[1]d+1, %[1]d+1, '{"type":"text","text":"second"}'),
			('msg_y', 'ses_1', 0, 'reasoning', NULL, %[1]d+1, %[1]d+1, '{"type":"reasoning","text":"first"}'),
			('msg_x', 'ses_1', 0, 'tool', 'c1', %[1]d+2, %[1]d+2, '{"type":"tool","id":"c1","name":"shell","state":{"status":"running"}}')`, now))

	got := discoverOpenCodeLines(t, dir)
	lines := got["ses_1"]
	// The open turn holds back everything after it, so the file only grows.
	if ids := openCodeLineIDs(lines); !slices.Equal(ids, []string{"msg_z", "msg_y"}) {
		t.Fatalf("messages = %v, want the ones before the open turn, in seq order", ids)
	}
	if h := lines[0]; h.Get("directory").String() != "/home/grace/app" || h.Get("title").String() != "Fix login" {
		t.Errorf("header = %s", h.Raw)
	}
	if l := lines[2]; l.Get("message_type").String() != "assistant" || l.Get("parts.0.data.text").String() != "first" || l.Get("parts.1.data.text").String() != "second" {
		t.Errorf("turn = %s, want its type and its parts in order", l.Raw)
	}
	if h := got["ses_child"][0]; h.Get("parent_id").String() != "ses_1" || h.Get("agent").String() != "explore" {
		t.Errorf("child header = %s", h.Raw)
	}

	// OpenCode finishes the turn without touching session_v2.time_updated.
	execOpenCodeFixture(t, db, fmt.Sprintf(`
		UPDATE session_message SET data = '{"content":[],"time":{"created":3,"completed":4}}', time_updated = %[1]d+9 WHERE id = 'msg_x'`, now))
	if ids := openCodeLineIDs(discoverOpenCodeLines(t, dir)["ses_1"]); !slices.Equal(ids, []string{"msg_z", "msg_y", "msg_x", "msg_w"}) {
		t.Fatalf("messages = %v, want the finished turn and what followed", ids)
	}
}

// An upgrade to OpenCode 2 copies the old sessions into new tables, drops
// workspace.branch, and leaves the old tables behind.
func TestDiscoverOpenCodeUpgradedDatabase(t *testing.T) {
	useOpenCodeCache(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "opencode.db")
	writeOpenCodeFixtureDB(t, db, false)
	execOpenCodeFixture(t, db, openCodeV2DDL+`
		DROP TABLE workspace;
		CREATE TABLE workspace (id TEXT PRIMARY KEY, provider TEXT NOT NULL);
		INSERT INTO session (id, project_id, slug, directory, title, version, time_created, time_updated)
		VALUES ('ses_waiting', 'p1', 'calm-otter', '/home/grace/app', 'Not copied yet', '1.19.6', 2, 2);
		INSERT INTO session_v2 (id, project_id, slug, directory, title, time_created, time_updated)
		SELECT id, project_id, slug, directory, title, time_created, time_updated FROM session WHERE id = 'ses_1';
		INSERT INTO session_message
		SELECT id, session_id, json_extract(data, '$.role'), row_number() OVER (ORDER BY time_created), time_created, time_updated, '{"content":[{"type":"text","text":"copy"}]}' FROM message;
		INSERT INTO session_message
		SELECT 'msg_notice', session_id, 'system', 3, time_created, time_updated, '{"text":"The available tools have changed."}' FROM message WHERE id = 'msg_a'`)

	got := discoverOpenCodeLines(t, dir)
	if _, ok := got["ses_waiting"]; !ok || len(got) != 2 {
		t.Fatalf("sessions = %d, want the copied one and the one not copied yet", len(got))
	}
	lines := got["ses_1"]
	if ids := openCodeLineIDs(lines); !slices.Equal(ids, []string{"msg_u", "msg_a"}) {
		t.Fatalf("messages = %v, want each original once", ids)
	}
	if l := lines[2]; l.Get("message_type").Exists() || l.Get("parts.0.data.text").String() != "ok" {
		t.Errorf("turn = %s, want the OpenCode 1 original", l.Raw)
	}

	// Continuing the session writes only to the new tables.
	next := time.Now().UnixMilli() + 1000
	execOpenCodeFixture(t, db, fmt.Sprintf(`
		INSERT INTO session_message VALUES ('msg_new', 'ses_1', 'user', 4, %[1]d, %[1]d, '{"text":"And in OpenCode 2"}')`, next))
	lines = discoverOpenCodeLines(t, dir)["ses_1"]
	if ids := openCodeLineIDs(lines); !slices.Equal(ids, []string{"msg_u", "msg_a", "msg_new"}) {
		t.Fatalf("messages = %v, want the originals, then the new one", ids)
	}
	if l := lines[3]; l.Get("message_type").String() != "user" {
		t.Errorf("new message = %s", l.Raw)
	}
}

func TestDiscoverOpenCodeV2MarksForkCopies(t *testing.T) {
	useOpenCodeCache(t)
	dir := t.TempDir()
	execOpenCodeFixture(t, filepath.Join(dir, "opencode.db"), openCodeV2DDL+`
		INSERT INTO session_v2 (id, project_id, fork_session_id, slug, directory, time_created, time_updated)
		VALUES ('ses_fork', 'p', 'ses_1', 'crisp-moon', '/home/grace/app', 100, 100);
		INSERT INTO session_message VALUES
			('msg_a_1', 'ses_fork', 'assistant', 1, 50, 50, '{"content":[],"time":{"completed":51}}'),
			('msg_b', 'ses_fork', 'user', 2, 100, 100, '{"text":"go on"}')`)

	lines := discoverOpenCodeLines(t, dir)["ses_fork"]
	if len(lines) != 3 || !lines[1].Get("copied").Bool() || lines[2].Get("copied").Bool() {
		t.Fatalf("lines = %v, want only the message from before the fork marked copied", lines)
	}
}

// Before session_part existed, OpenCode 2 kept a turn's content in its row.
func TestDiscoverOpenCodeV2InlineContent(t *testing.T) {
	for _, partTable := range []bool{false, true} {
		t.Run(fmt.Sprintf("session_part=%v", partTable), func(t *testing.T) {
			useOpenCodeCache(t)
			dir := t.TempDir()
			db := filepath.Join(dir, "opencode.db")
			execOpenCodeFixture(t, db, openCodeV2DDL+`
				INSERT INTO session_v2 (id, project_id, slug, directory, time_created, time_updated)
				VALUES ('ses_1', 'p', 'proud-squid', '/home/grace/app', 1, 1);
				INSERT INTO session_message VALUES ('msg_a', 'ses_1', 'assistant', 1, 1, 1,
					'{"content":[{"type":"text","text":"inline"}],"tokens":{"input":7},"time":{"completed":2}}')`)
			if !partTable {
				execOpenCodeFixture(t, db, `DROP TABLE session_part`)
			}
			line := discoverOpenCodeLines(t, dir)["ses_1"][1]
			if line.Get("parts.#").Int() != 1 || line.Get("parts.0.data.text").String() != "inline" {
				t.Errorf("parts = %s", line.Get("parts").Raw)
			}
			if line.Get("data.content").Exists() || line.Get("data.tokens.input").Int() != 7 {
				t.Errorf("data = %s, want everything but the content", line.Get("data").Raw)
			}
		})
	}
}

func TestDiscoverOpenCodeV2RefusesChangedColumns(t *testing.T) {
	useOpenCodeCache(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "opencode.db")
	execOpenCodeFixture(t, db, openCodeV2DDL+`ALTER TABLE session_message DROP COLUMN seq`)
	_, _, err := Discover([]Root{{Agent: "opencode", Dir: dir}}, Excluder{})
	if err == nil || !strings.Contains(err.Error(), `"session_message" has no column "seq"`) {
		t.Fatalf("error = %v, want it to name the missing column", err)
	}
}

// A turn cut off for good never changes again, so only the passing of time can
// release it from a transcript written while it was open.
func TestDiscoverOpenCodeReleasesAbandonedTurn(t *testing.T) {
	for _, layout := range []string{"OpenCode 1", "OpenCode 2"} {
		t.Run(layout, func(t *testing.T) {
			cache := useOpenCodeCache(t)
			dir := t.TempDir()
			db := filepath.Join(dir, "opencode.db")
			now := time.Now().UnixMilli()
			if layout == "OpenCode 1" {
				writeOpenCodeFixtureDB(t, db, true)
			} else {
				execOpenCodeFixture(t, db, openCodeV2DDL+fmt.Sprintf(`
					INSERT INTO session_v2 (id, project_id, slug, directory, time_created, time_updated)
					VALUES ('ses_1', 'p', 'proud-squid', '/home/grace/app', %[1]d, %[1]d);
					INSERT INTO session_message VALUES
						('msg_u', 'ses_1', 'user', 1, %[1]d, %[1]d, '{"text":"Fix login"}'),
						('msg_a', 'ses_1', 'assistant', 2, %[1]d, %[1]d, '{"content":[],"time":{"created":1}}')`, now))
			}
			lines := discoverOpenCodeLines(t, dir)["ses_1"]
			if ids := openCodeLineIDs(lines); !slices.Equal(ids, []string{"msg_u"}) {
				t.Fatalf("messages = %v, want the open turn withheld", ids)
			}

			// Move the session and the transcript of it into the past together.
			past := int64(10 * time.Minute / time.Millisecond)
			updated := lines[0].Get("time_updated").Int() - past
			path := filepath.Join(cache, "ses_1.jsonl")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw = []byte(strings.Replace(string(raw), fmt.Sprintf(`"time_updated":%d`, updated+past), fmt.Sprintf(`"time_updated":%d`, updated), 1))
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, time.Time{}, time.UnixMilli(updated)); err != nil {
				t.Fatal(err)
			}
			tables := []string{"session", "message", "part"}
			if layout == "OpenCode 2" {
				tables = []string{"session_v2", "session_message", "session_part"}
			}
			for _, table := range tables {
				execOpenCodeFixture(t, db, fmt.Sprintf(`UPDATE %s SET time_updated = time_updated - %d`, table, past))
			}

			if ids := openCodeLineIDs(discoverOpenCodeLines(t, dir)["ses_1"]); !slices.Equal(ids, []string{"msg_u", "msg_a"}) {
				t.Fatalf("messages = %v, want the abandoned turn released", ids)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			discoverOpenCodeLines(t, dir)
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !before.ModTime().Equal(after.ModTime()) {
				t.Fatal("a settled transcript was written again")
			}
		})
	}
}
