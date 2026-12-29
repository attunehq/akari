package discover

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/tidwall/gjson"
	_ "modernc.org/sqlite"
)

const openCodeDBName = "opencode.db"

// openCodeSettleWindow is how long an OpenCode session must be idle before an
// in-progress assistant turn is materialized. OpenCode updates the last
// assistant message in place while the model streams, so emitting that turn
// before it completes would rewrite a JSONL line the ingest prefix-hash already
// covered. The window matches the client's Codex trailing-turn settle.
const openCodeSettleWindow = 60 * time.Second

// openCodeCacheDir returns the directory that holds materialized OpenCode JSONL
// files for one data root. Tests replace it so they do not touch the user cache.
var openCodeCacheDir = func(dataDir string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache dir: %w", err)
	}
	sum := sha256.Sum256([]byte(dataDir))
	return filepath.Join(base, "akari", "opencode", hex.EncodeToString(sum[:8])), nil
}

func openCodeDBPath(root Root, walkDir string) string {
	name := root.SessionDB
	if name == "" {
		name = openCodeDBName
	}
	return filepath.Join(walkDir, name)
}

// discoverOpenCode lists sessions in the OpenCode SQLite database at walkDir and
// materializes each into a JSONL file the rest of the client treats like any
// other session transcript.
func discoverOpenCode(root Root, walkDir string, ex Excluder) (files []File, err error) {
	dbPath := openCodeDBPath(root, walkDir)
	if ex.Excluded(dbPath) {
		return nil, nil
	}
	info, err := os.Lstat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			if root.Optional {
				return nil, nil
			}
			return nil, fmt.Errorf("open opencode database %s: %w", dbPath, err)
		}
		return nil, fmt.Errorf("inspect opencode database %s: %w", dbPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("inspect opencode database %s: symlinks are not allowed", dbPath)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("inspect opencode database %s: not a regular file", dbPath)
	}

	cacheDir, err := openCodeCacheDir(walkDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, fmt.Errorf("create opencode cache %s: %w", cacheDir, err)
	}

	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// Read the schema and session list from one short snapshot.
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("read opencode database %s: %w", dbPath, err)
	}
	defer tx.Rollback()

	schema, err := probeOpenCodeSchema(tx)
	if err != nil {
		return nil, fmt.Errorf("opencode database %s: %w", dbPath, err)
	}
	sessions, err := listOpenCodeSessions(tx, schema)
	if err != nil {
		return nil, fmt.Errorf("list opencode sessions in %s: %w", dbPath, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("read opencode database %s: %w", dbPath, err)
	}
	out := make([]File, 0, len(sessions))
	skipped := 0
	firstSkipped := ""
	for _, sess := range sessions {
		path := filepath.Join(cacheDir, sess.ID+".jsonl")
		if ex.Excluded(path) {
			continue
		}
		supported, err := materializeOpenCodeSession(db, schema, sess, path)
		if err != nil {
			return out, fmt.Errorf("materialize opencode session %s: %w", sess.ID, err)
		}
		if !supported {
			skipped++
			if firstSkipped == "" {
				firstSkipped = sess.ID
			}
			continue
		}
		out = append(out, File{Agent: "opencode", Root: walkDir, Path: path})
	}
	if skipped > 0 {
		return out, fmt.Errorf(
			"skip %d OpenCode session(s), including %s: session_message has turns or content missing from the legacy tables, so this akari build cannot read them without truncation; export them with `opencode export <session-id>`",
			skipped, firstSkipped)
	}
	return out, nil
}

// openCodeSchema says which of OpenCode's two storage layouts a database holds.
// OpenCode 1 keeps session, message, and part. OpenCode 2 keeps session_v2,
// session_message, and session_part. Upgrading copies the OpenCode 1 sessions
// into the new tables and leaves the old ones behind, unused, so an upgraded
// database holds both.
type openCodeSchema struct {
	v1 bool
	v2 bool
	// v1Branch reports workspace.branch, which OpenCode 2 drops when it upgrades.
	v1Branch bool
	// v2Parts reports session_part. Before it existed, OpenCode 2 kept an assistant
	// turn's content inside the message row.
	v2Parts bool
}

var openCodeV1Columns = map[string][]string{
	"session": {"id", "parent_id", "workspace_id", "directory", "title", "slug", "agent", "model", "time_created", "time_updated"},
	"message": {"id", "session_id", "time_created", "data"},
	"part":    {"id", "message_id", "session_id", "time_created", "data"},
}

var openCodeV2Columns = map[string][]string{
	"session_v2":      {"id", "parent_id", "fork_session_id", "directory", "title", "slug", "agent", "model", "time_created", "time_updated"},
	"session_message": {"id", "session_id", "type", "seq", "time_created", "time_updated", "data"},
}

var openCodeV2PartColumns = []string{"message_id", "session_id", "ordinal", "time_created", "time_updated", "data"}

type openCodeQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func probeOpenCodeSchema(db openCodeQuerier) (openCodeSchema, error) {
	var schema openCodeSchema
	v2Session, err := openCodeTableColumns(db, "session_v2")
	if err != nil {
		return schema, fmt.Errorf("inspect table %q: %w", "session_v2", err)
	}
	if schema.v2 = len(v2Session) > 0; schema.v2 {
		for _, table := range []string{"session_v2", "session_message"} {
			if err := requireOpenCodeColumns(db, table, openCodeV2Columns[table]); err != nil {
				return schema, err
			}
		}
		parts, err := openCodeTableColumns(db, "session_part")
		if err != nil {
			return schema, fmt.Errorf("inspect table %q: %w", "session_part", err)
		}
		if schema.v2Parts = len(parts) > 0; schema.v2Parts {
			if err := requireOpenCodeColumns(db, "session_part", openCodeV2PartColumns); err != nil {
				return schema, err
			}
		}
		v1Session, err := openCodeTableColumns(db, "session")
		if err != nil {
			return schema, fmt.Errorf("inspect table %q: %w", "session", err)
		}
		if len(v1Session) == 0 {
			return schema, nil
		}
	}

	hasSessionMessage, err := probeOpenCodeSessionMessage(db)
	if err != nil {
		return schema, err
	}
	for _, table := range []string{"session", "message", "part"} {
		err := requireOpenCodeColumns(db, table, openCodeV1Columns[table])
		if errors.Is(err, errOpenCodeTableMissing) && hasSessionMessage {
			return schema, fmt.Errorf("table %q is missing, so this akari build cannot read the OpenCode database without truncation; export sessions with `opencode export <session-id>`", table)
		}
		if err != nil {
			return schema, err
		}
	}
	schema.v1 = true
	workspace, err := openCodeTableColumns(db, "workspace")
	if err != nil {
		return schema, fmt.Errorf("inspect table %q: %w", "workspace", err)
	}
	schema.v1Branch = workspace["id"] && workspace["branch"]
	return schema, nil
}

var errOpenCodeTableMissing = errors.New("not a schema akari can read")

func requireOpenCodeColumns(db openCodeQuerier, table string, want []string) error {
	cols, err := openCodeTableColumns(db, table)
	if err != nil {
		return fmt.Errorf("inspect table %q: %w", table, err)
	}
	if len(cols) == 0 {
		return fmt.Errorf("table %q is missing: %w", table, errOpenCodeTableMissing)
	}
	for _, col := range want {
		if !cols[col] {
			return fmt.Errorf("table %q has no column %q, so the schema has changed", table, col)
		}
	}
	return nil
}

func probeOpenCodeSessionMessage(db openCodeQuerier) (bool, error) {
	sessionMessageCols, err := openCodeTableColumns(db, "session_message")
	if err != nil {
		return false, fmt.Errorf("inspect table %q: %w", "session_message", err)
	}
	for _, want := range []string{"id", "session_id", "type", "data"} {
		if len(sessionMessageCols) > 0 && !sessionMessageCols[want] {
			return false, fmt.Errorf("table %q has no column %q, so the schema has changed", "session_message", want)
		}
	}
	return len(sessionMessageCols) > 0, nil
}

func openCodeTableColumns(db openCodeQuerier, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func openCodeSessionSupported(db openCodeQuerier, sessionID string) (bool, error) {
	hasSessionMessage, err := probeOpenCodeSessionMessage(db)
	if err != nil {
		return false, err
	}
	if !hasSessionMessage {
		return true, nil
	}

	// Projection-only events such as model switches have no legacy message.
	// User and assistant projections must retain both the turn and its content.
	rows, err := db.Query(`
		SELECT sm.type,
		       sm.data,
		       EXISTS (SELECT 1 FROM message m WHERE m.id = sm.id AND m.session_id = sm.session_id),
		       (SELECT count(*) FROM part p WHERE p.message_id = sm.id AND p.session_id = sm.session_id AND json_extract(p.data, '$.type') = 'text'),
		       (SELECT count(*) FROM part p WHERE p.message_id = sm.id AND p.session_id = sm.session_id AND json_extract(p.data, '$.type') = 'file'),
		       (SELECT count(*) FROM part p WHERE p.message_id = sm.id AND p.session_id = sm.session_id AND json_extract(p.data, '$.type') = 'agent'),
		       (SELECT count(*) FROM part p WHERE p.message_id = sm.id AND p.session_id = sm.session_id AND json_extract(p.data, '$.type') = 'reasoning'),
		       (SELECT count(*) FROM part p WHERE p.message_id = sm.id AND p.session_id = sm.session_id AND json_extract(p.data, '$.type') = 'tool'),
		       (SELECT count(*) FROM part p
		         WHERE p.message_id = sm.id
		           AND p.session_id = sm.session_id
		           AND json_extract(p.data, '$.type') = 'text'
		           AND json_extract(p.data, '$.synthetic') = 1
		           AND (json_extract(p.data, '$.text') LIKE 'Reading MCP resource:%'
		             OR json_extract(p.data, '$.text') LIKE 'Read tool failed to read %'))
		  FROM session_message sm
		 WHERE sm.session_id = ?
		   AND sm.type IN ('user', 'assistant')
		 ORDER BY sm.id`, sessionID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var projectedType string
		var data []byte
		var hasMessage bool
		var got openCodePartCounts
		if err := rows.Scan(&projectedType, &data, &hasMessage, &got.text, &got.file, &got.agent, &got.reasoning, &got.tool, &got.fileAsText); err != nil {
			return false, err
		}
		want, known := projectedOpenCodePartCounts(projectedType, data)
		if !hasMessage || !known || want.exceeds(got) {
			return false, nil
		}
	}
	return true, rows.Err()
}

type openCodePartCounts struct {
	text       int
	file       int
	agent      int
	reasoning  int
	tool       int
	fileAsText int
}

func projectedOpenCodePartCounts(projectedType string, data []byte) (openCodePartCounts, bool) {
	var counts openCodePartCounts
	switch projectedType {
	case "user":
		if gjson.GetBytes(data, "text").String() != "" {
			counts.text = 1
		}
		counts.file = len(gjson.GetBytes(data, "files").Array())
		counts.agent = len(gjson.GetBytes(data, "agents").Array())
	case "assistant":
		for _, content := range gjson.GetBytes(data, "content").Array() {
			switch content.Get("type").String() {
			case "text":
				counts.text++
			case "reasoning":
				counts.reasoning++
			case "tool":
				counts.tool++
			default:
				return openCodePartCounts{}, false
			}
		}
	default:
		return openCodePartCounts{}, false
	}
	return counts, true
}

func (c openCodePartCounts) exceeds(other openCodePartCounts) bool {
	missingFiles := max(c.file-other.file, 0)
	return missingFiles > other.fileAsText ||
		c.text+missingFiles > other.text ||
		c.agent > other.agent ||
		c.reasoning > other.reasoning ||
		c.tool > other.tool
}

func openOpenCodeDB(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve opencode database %s: %w", path, err)
	}
	dsn := "file:" + filepath.ToSlash(abs) + "?mode=ro&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open opencode database %s: %w", path, err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open opencode database %s: %w", path, err)
	}
	return db, nil
}

type openCodeSession struct {
	ID          string
	ParentID    string
	Directory   string
	Title       string
	Slug        string
	Branch      string
	Agent       string
	Model       []byte
	TimeCreated int64
	TimeUpdated int64
	// V1 and V2 say which layouts hold this session's messages. A session that
	// OpenCode 2 copied during an upgrade is in both.
	V1 bool
	V2 bool
	// Fork reports a session OpenCode 2 started from a copy of another's history.
	Fork bool
}

// openCodeV2NewMessage keeps the session_message rows OpenCode 2 wrote itself and
// drops its copies of OpenCode 1 messages, which akari reads from the originals:
// the copy leaves some out, such as the request that wrote a compaction summary
// and what it cost. A copy, and any note OpenCode 2 adds beside it, keeps the
// original's time_created.
const openCodeV2NewMessage = `NOT EXISTS (
	SELECT 1 FROM message m WHERE m.session_id = sm.session_id AND m.time_created = sm.time_created)`

func (s openCodeSchema) newMessage() string {
	if !s.v1 {
		return "1"
	}
	return openCodeV2NewMessage
}

// listOpenCodeSessions merges both layouts' sessions, oldest first. OpenCode 2's
// row wins where both have the session, since only that one still changes.
func listOpenCodeSessions(db openCodeQuerier, schema openCodeSchema) ([]openCodeSession, error) {
	var out []openCodeSession
	index := map[string]int{}
	if schema.v1 {
		v1, err := listOpenCodeV1Sessions(db, schema)
		if err != nil {
			return nil, err
		}
		for _, s := range v1 {
			index[s.ID] = len(out)
			out = append(out, s)
		}
	}
	if schema.v2 {
		v2, err := listOpenCodeV2Sessions(db, schema)
		if err != nil {
			return nil, err
		}
		for _, s := range v2 {
			i, ok := index[s.ID]
			if !ok {
				out = append(out, s)
				continue
			}
			s.V1, s.Branch = true, out[i].Branch
			s.TimeUpdated = max(s.TimeUpdated, out[i].TimeUpdated)
			out[i] = s
		}
	}
	slices.SortStableFunc(out, func(a, b openCodeSession) int {
		return cmp.Or(cmp.Compare(a.TimeCreated, b.TimeCreated), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// listOpenCodeV2Sessions reports each session's latest change anywhere in its
// rows as TimeUpdated, because session_v2.time_updated stands still while tools,
// commands, and compactions finish.
func listOpenCodeV2Sessions(db openCodeQuerier, schema openCodeSchema) ([]openCodeSession, error) {
	parts := "0"
	if schema.v2Parts {
		parts = `coalesce((SELECT max(p.time_updated) FROM session_part p WHERE p.session_id = s.id), 0)`
	}
	rows, err := db.Query(`
		SELECT s.id,
		       coalesce(s.parent_id, ''),
		       coalesce(s.directory, ''),
		       coalesce(s.title, ''),
		       coalesce(s.slug, ''),
		       '',
		       coalesce(s.agent, ''),
		       s.model,
		       s.time_created,
		       max(s.time_updated,
		           coalesce((SELECT max(sm.time_updated) FROM session_message sm WHERE sm.session_id = s.id AND ` + schema.newMessage() + `), 0),
		           ` + parts + `),
		       coalesce(s.fork_session_id, '') <> ''
		  FROM session_v2 s`)
	if err != nil {
		return nil, err
	}
	return scanOpenCodeSessions(rows, func(s *openCodeSession) { s.V2 = true })
}

func listOpenCodeV1Sessions(db openCodeQuerier, schema openCodeSchema) ([]openCodeSession, error) {
	branch, join := "''", ""
	if schema.v1Branch {
		branch, join = "coalesce(w.branch, '')", "LEFT JOIN workspace w ON w.id = s.workspace_id"
	}
	rows, err := db.Query(`
		SELECT s.id,
		       coalesce(s.parent_id, ''),
		       coalesce(s.directory, ''),
		       coalesce(s.title, ''),
		       coalesce(s.slug, ''),
		       ` + branch + `,
		       coalesce(s.agent, ''),
		       s.model,
		       s.time_created,
		       s.time_updated,
		       0
		  FROM session s ` + join)
	if err != nil {
		return nil, err
	}
	return scanOpenCodeSessions(rows, func(s *openCodeSession) { s.V1 = true })
}

func scanOpenCodeSessions(rows *sql.Rows, mark func(*openCodeSession)) ([]openCodeSession, error) {
	defer rows.Close()
	var out []openCodeSession
	for rows.Next() {
		var s openCodeSession
		var model sql.NullString
		if err := rows.Scan(&s.ID, &s.ParentID, &s.Directory, &s.Title, &s.Slug, &s.Branch, &s.Agent, &model, &s.TimeCreated, &s.TimeUpdated, &s.Fork); err != nil {
			return nil, err
		}
		if model.Valid && model.String != "" && model.String != "null" {
			s.Model = []byte(model.String)
		}
		if s.ID == "" {
			continue
		}
		mark(&s)
		out = append(out, s)
	}
	return out, rows.Err()
}

type openCodeMessage struct {
	ID          string
	TimeCreated int64
	Data        []byte
}

type openCodePart struct {
	ID          string
	MessageID   string
	TimeCreated int64
	Data        []byte
}

func materializeOpenCodeSession(db *sql.DB, schema openCodeSchema, sess openCodeSession, path string) (bool, error) {
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if !sess.V2 {
		supported, err := openCodeSessionSupported(tx, sess.ID)
		if err != nil || !supported {
			return supported, err
		}
	}
	if !openCodeMaterializeStale(path, sess.TimeUpdated) {
		return true, tx.Commit()
	}
	settled := openCodeSettled(sess.TimeUpdated, time.Now())
	var lines []openCodeMessageLine
	if sess.V1 {
		v1, err := readOpenCodeV1Lines(tx, sess.ID, settled || sess.V2)
		if err != nil {
			return false, err
		}
		lines = append(lines, v1...)
	}
	if sess.V2 {
		v2, err := readOpenCodeV2Lines(tx, schema, sess, settled)
		if err != nil {
			return false, err
		}
		lines = append(lines, v2...)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(tmp)
		}
	}()
	if err := writeOpenCodeJSONL(f, sess, lines); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, err
	}
	ok = true
	return true, nil
}

// openCodeSettled reports whether a session last changed at updated has been idle
// long enough at now that a turn still open in it is not going to finish.
func openCodeSettled(updated int64, now time.Time) bool {
	return now.Sub(time.UnixMilli(updated)) >= openCodeSettleWindow
}

// openCodeMaterializeStale reports whether the file at path no longer matches the
// session: the session changed since, or it has settled since, which releases a
// turn the file left out while it was open.
func openCodeMaterializeStale(path string, updated int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return true
	}
	if openCodeSettled(updated, time.Now()) && !openCodeSettled(updated, info.ModTime()) {
		return true
	}
	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if n == 0 || (err != nil && err != io.EOF) {
		return true
	}
	line := buf[:n]
	for i, b := range line {
		if b == '\n' {
			line = line[:i]
			break
		}
	}
	got := gjson.GetBytes(line, "time_updated").Int()
	return got != updated
}

func listOpenCodeMessages(db openCodeQuerier, sessionID string) ([]openCodeMessage, error) {
	rows, err := db.Query(`
		SELECT id, time_created, data
		  FROM message
		 WHERE session_id = ?
		 ORDER BY time_created, id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openCodeMessage
	for rows.Next() {
		var m openCodeMessage
		if err := rows.Scan(&m.ID, &m.TimeCreated, &m.Data); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func listOpenCodeParts(db openCodeQuerier, sessionID string) ([]openCodePart, error) {
	rows, err := db.Query(`
		SELECT id, message_id, time_created, data
		  FROM part
		 WHERE session_id = ?
		 ORDER BY time_created, id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openCodePart
	for rows.Next() {
		var p openCodePart
		if err := rows.Scan(&p.ID, &p.MessageID, &p.TimeCreated, &p.Data); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// openCodeV2Message is one session_message row, plus its session_part rows.
type openCodeV2Message struct {
	ID          string
	Type        string
	TimeCreated int64
	Data        []byte
}

func listOpenCodeV2Messages(db openCodeQuerier, schema openCodeSchema, sessionID string) ([]openCodeV2Message, error) {
	rows, err := db.Query(`
		SELECT sm.id, sm.type, sm.time_created, sm.data
		  FROM session_message sm
		 WHERE sm.session_id = ? AND `+schema.newMessage()+`
		 ORDER BY sm.seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openCodeV2Message
	for rows.Next() {
		var m openCodeV2Message
		if err := rows.Scan(&m.ID, &m.Type, &m.TimeCreated, &m.Data); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func listOpenCodeV2Parts(db openCodeQuerier, sessionID string) (map[string][]openCodePartLine, error) {
	rows, err := db.Query(`
		SELECT message_id, time_created, data
		  FROM session_part
		 WHERE session_id = ?
		 ORDER BY message_id, ordinal`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]openCodePartLine{}
	for rows.Next() {
		var messageID string
		var p openCodePartLine
		var data []byte
		if err := rows.Scan(&messageID, &p.TimeCreated, &data); err != nil {
			return nil, err
		}
		p.Data = data
		out[messageID] = append(out[messageID], p)
	}
	return out, rows.Err()
}

// readOpenCodeV1Lines reads a session's messages from the OpenCode 1 tables.
// Every message is ready once the session is settled.
func readOpenCodeV1Lines(db openCodeQuerier, sessionID string, settled bool) ([]openCodeMessageLine, error) {
	msgs, err := listOpenCodeMessages(db, sessionID)
	if err != nil {
		return nil, err
	}
	parts, err := listOpenCodeParts(db, sessionID)
	if err != nil {
		return nil, err
	}
	byMsg := make(map[string][]openCodePartLine, len(msgs))
	for _, p := range parts {
		byMsg[p.MessageID] = append(byMsg[p.MessageID], openCodePartLine{ID: p.ID, TimeCreated: p.TimeCreated, Data: p.Data})
	}
	var lines []openCodeMessageLine
	for _, m := range msgs {
		if !settled && !openCodeMessageReady(m.Data) {
			continue
		}
		lines = append(lines, openCodeMessageLine{
			Type: "message", ID: m.ID, TimeCreated: m.TimeCreated, Data: m.Data, Parts: byMsg[m.ID],
		})
	}
	return lines, nil
}

// readOpenCodeV2Lines reads the messages OpenCode 2 wrote to a session. It stops
// at the first one still open, so the file only ever grows past what it holds.
func readOpenCodeV2Lines(db openCodeQuerier, schema openCodeSchema, sess openCodeSession, settled bool) ([]openCodeMessageLine, error) {
	msgs, err := listOpenCodeV2Messages(db, schema, sess.ID)
	if err != nil {
		return nil, err
	}
	parts := map[string][]openCodePartLine{}
	if schema.v2Parts {
		if parts, err = listOpenCodeV2Parts(db, sess.ID); err != nil {
			return nil, err
		}
	}
	var lines []openCodeMessageLine
	for _, m := range msgs {
		if !settled && !openCodeV2MessageReady(m) {
			break
		}
		data, inline, err := splitOpenCodeV2Content(m)
		if err != nil {
			return nil, fmt.Errorf("read session_message %s: %w", m.ID, err)
		}
		lines = append(lines, openCodeMessageLine{
			Type:        "message",
			ID:          m.ID,
			MessageType: m.Type,
			Copied:      sess.Fork && m.TimeCreated < sess.TimeCreated,
			TimeCreated: m.TimeCreated,
			Data:        data,
			Parts:       append(parts[m.ID], inline...),
		})
	}
	return lines, nil
}

// splitOpenCodeV2Content moves the content an older OpenCode 2 kept inside an
// assistant row out into parts, so a transcript line has one shape. OpenCode
// reads such content after the row's own parts.
func splitOpenCodeV2Content(m openCodeV2Message) (json.RawMessage, []openCodePartLine, error) {
	if m.Type != "assistant" {
		return m.Data, nil, nil
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(m.Data, &data); err != nil {
		return nil, nil, err
	}
	var content []json.RawMessage
	if raw, ok := data["content"]; ok {
		if err := json.Unmarshal(raw, &content); err != nil {
			return nil, nil, err
		}
	}
	if len(content) == 0 {
		return m.Data, nil, nil
	}
	delete(data, "content")
	rest, err := json.Marshal(data)
	if err != nil {
		return nil, nil, err
	}
	parts := make([]openCodePartLine, len(content))
	for i, c := range content {
		parts[i] = openCodePartLine{TimeCreated: m.TimeCreated, Data: c}
	}
	return rest, parts, nil
}

type openCodeSessionLine struct {
	Type        string          `json:"type"`
	ID          string          `json:"id"`
	Directory   string          `json:"directory"`
	ParentID    string          `json:"parent_id,omitempty"`
	Title       string          `json:"title,omitempty"`
	Slug        string          `json:"slug,omitempty"`
	Branch      string          `json:"branch,omitempty"`
	Agent       string          `json:"agent,omitempty"`
	Model       json.RawMessage `json:"model,omitempty"`
	TimeCreated int64           `json:"time_created"`
	TimeUpdated int64           `json:"time_updated"`
}

type openCodeMessageLine struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	// MessageType is OpenCode 2's message type. OpenCode 1 keeps a role in Data
	// instead, so a line without this field came from OpenCode 1.
	MessageType string `json:"message_type,omitempty"`
	// Copied marks a message a forked session copied from the one it forked, whose
	// tokens that session already counts.
	Copied      bool               `json:"copied,omitempty"`
	TimeCreated int64              `json:"time_created"`
	Data        json.RawMessage    `json:"data"`
	Parts       []openCodePartLine `json:"parts"`
}

type openCodePartLine struct {
	ID          string          `json:"id,omitempty"`
	TimeCreated int64           `json:"time_created"`
	Data        json.RawMessage `json:"data"`
}

func writeOpenCodeJSONL(w io.Writer, sess openCodeSession, lines []openCodeMessageLine) error {
	enc := json.NewEncoder(w)
	header := openCodeSessionLine{
		Type:        "session",
		ID:          sess.ID,
		Directory:   sess.Directory,
		ParentID:    sess.ParentID,
		Title:       sess.Title,
		Slug:        sess.Slug,
		Branch:      sess.Branch,
		Agent:       sess.Agent,
		Model:       json.RawMessage(sess.Model),
		TimeCreated: sess.TimeCreated,
		TimeUpdated: sess.TimeUpdated,
	}
	if err := enc.Encode(header); err != nil {
		return err
	}
	for _, line := range lines {
		if line.Parts == nil {
			line.Parts = []openCodePartLine{}
		}
		if err := enc.Encode(line); err != nil {
			return err
		}
	}
	return nil
}

func openCodeMessageReady(data []byte) bool {
	return gjson.GetBytes(data, "role").String() != "assistant" ||
		gjson.GetBytes(data, "time.completed").Int() > 0 ||
		gjson.GetBytes(data, "error").Exists()
}

// openCodeV2MessageReady reports whether OpenCode 2 is done writing a message. It
// updates a turn, a command the user ran, and a compaction in place as they run.
func openCodeV2MessageReady(m openCodeV2Message) bool {
	switch m.Type {
	case "assistant":
		return gjson.GetBytes(m.Data, "time.completed").Int() > 0 || gjson.GetBytes(m.Data, "error").Exists()
	case "shell", "compaction":
		return gjson.GetBytes(m.Data, "status").String() != "running"
	}
	return true
}
