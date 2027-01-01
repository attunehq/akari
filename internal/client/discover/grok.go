package discover

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// Grok 1 appends a session's updates to <home>/sessions/<cwd>/<id>/updates.jsonl,
// which akari uploads as is. Grok 2 keeps each session in a SQLite database of its
// own, <home>/agent-host/sessions/<id>/session.sqlite, and writes no updates.jsonl.
// This file turns such a database into the lines Grok 1 would have written, so the
// server reads one Grok format. docs/DESIGN.md describes the database.

const (
	grokStoreName      = "session.sqlite"
	grokTranscriptName = "updates.jsonl"
	// GrokSourceName is the file beside a materialized transcript that says what it
	// was made from (see grokSource).
	GrokSourceName = "source.json"

	// grokFormat is part of every stamp. Raise it when the lines written for an
	// unchanged session would differ, so existing transcripts are rebuilt.
	grokFormat = 1

	// grokSettleWindow is how long a session must be idle before a finished turn is
	// written without the token counts Grok records for it a moment later.
	grokSettleWindow = 60 * time.Second

	// grokAbandonWindow is how long a session must be idle before its open turn is
	// taken as one that was killed. A turn can sit in one long tool call, and ending
	// it too early means sending the session again once it goes on.
	grokAbandonWindow = time.Hour

	grokBlobPrefix = "agentKv:blob:"
)

// grokCacheDir returns the directory that holds the transcripts made from the
// sessions under one root. Tests replace it so they do not touch the user cache.
var grokCacheDir = func(root string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache dir: %w", err)
	}
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(base, "akari", "grok", hex.EncodeToString(sum[:8])), nil
}

// grokSource is the sidecar beside a materialized transcript. Cwd is the session's
// working directory, which the lines do not carry. Stamp identifies the files the
// transcript was made from, so an unchanged session is not read again.
type grokSource struct {
	Cwd   string `json:"cwd"`
	Stamp string `json:"stamp"`
}

// IsGrokStoreFile reports whether a file name is one whose change can change a
// Grok 2 transcript.
func IsGrokStoreFile(name string) bool {
	return name == grokStoreName || name == grokStoreName+"-wal" || name == "usage.json"
}

// grokStore is one Grok 2 session on disk.
type grokStore struct {
	root string // the discovery root it was found under
	dir  string
	id   string
	cwd  string
	// usage is the rows of the session's usage.json.
	usage []grokUsageRow
	// own is this session's spend as its parent's usage.json has it, which is the one
	// place Grok records what a subagent used.
	own []grokUsageRow
	// grok1 is the transcript Grok 1 wrote, when this session began there.
	grok1 string
}

// grokUsageRow is one entry of usage.json's turns. ID is the turn's request id, or
// usage:<session>:...:<unix ms> for a subagent's run.
type grokUsageRow struct {
	id  string
	at  int64
	raw json.RawMessage
}

// addGrokStores materializes the Grok 2 sessions and adds their transcripts to
// files. A session that began in Grok 1 keeps its id, so its transcript takes the
// place of the Grok 1 file it continues. A session that cannot be read does not
// stop the others.
func addGrokStores(files []File, dirs []grokStore, ex Excluder) ([]File, error) {
	grok1 := map[string]string{}
	for _, f := range files {
		if f.Agent == "grok" {
			grok1[filepath.Base(filepath.Dir(f.Path))] = f.Path
		}
	}
	var failed []string
	var firstErr error
	fail := func(s grokStore, err error) {
		failed = append(failed, s.id)
		if firstErr == nil {
			firstErr = err
		}
	}

	var stores []grokStore
	subagents := map[string][]grokUsageRow{}
	for _, s := range dirs {
		if err := s.readSidecars(); err != nil {
			fail(s, err)
			continue
		}
		for _, row := range s.usage {
			if child, ok := row.subagent(); ok {
				subagents[child] = append(subagents[child], row)
			}
		}
		stores = append(stores, s)
	}

	replaced := map[string]bool{}
	for _, s := range stores {
		if ex.Excluded(s.grok1Path()) {
			continue
		}
		s.own = subagents[s.id]
		s.grok1 = grok1[s.id]
		path, err := s.materialize(time.Now())
		if err != nil {
			fail(s, err)
		}
		if path == "" {
			continue
		}
		files = append(files, File{Agent: "grok", Root: filepath.Dir(filepath.Dir(path)), Path: path})
		if s.grok1 != "" {
			replaced[s.grok1] = true
		}
	}
	files = slices.DeleteFunc(files, func(f File) bool { return replaced[f.Path] })
	if firstErr != nil {
		return files, fmt.Errorf("read %d Grok session(s), including %s: %w", len(failed), failed[0], firstErr)
	}
	return files, nil
}

// readSidecars reads the JSON files Grok keeps beside the database.
func (s *grokStore) readSidecars() error {
	meta, err := os.ReadFile(filepath.Join(s.dir, "meta.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.cwd = gjson.GetBytes(meta, "workspacePaths.0").String()
	usage, err := os.ReadFile(filepath.Join(s.dir, "usage.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, t := range gjson.GetBytes(usage, "turns").Array() {
		row := grokUsageRow{id: t.Get("turnId").String(), raw: json.RawMessage(t.Raw)}
		if at, err := time.Parse(time.RFC3339, t.Get("endedAt").String()); err == nil {
			row.at = at.UnixMilli()
		}
		s.usage = append(s.usage, row)
	}
	return nil
}

// subagent returns the session of the subagent whose run the row counts.
func (r grokUsageRow) subagent() (string, bool) {
	rest, ok := strings.CutPrefix(r.id, "usage:")
	if !ok {
		return "", false
	}
	child, _, ok := strings.Cut(rest, ":")
	return child, ok && child != ""
}

// grok1Path is where Grok 1 would have kept this session. Its path named the
// working directory and a Grok 2 path does not, so an exclude written for a
// project is checked against this one too.
func (s grokStore) grok1Path() string {
	home := filepath.Dir(filepath.Dir(filepath.Dir(s.dir)))
	return filepath.Join(home, "sessions", url.PathEscape(s.cwd), s.id, grokTranscriptName)
}

// stamp identifies the current state of everything the transcript is made from,
// and reports how long the session has been idle.
func (s grokStore) stamp(now time.Time) (stamp string, idle grokIdle, err error) {
	h := sha256.New()
	fmt.Fprintln(h, grokFormat, s.cwd)
	var changed time.Time
	for _, path := range []string{
		filepath.Join(s.dir, grokStoreName),
		filepath.Join(s.dir, grokStoreName+"-wal"),
		filepath.Join(s.dir, "usage.json"),
		s.grok1,
	} {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", idle, err
		}
		// Any reader can leave an empty write-ahead log behind; it holds nothing.
		if info.Size() == 0 {
			continue
		}
		fmt.Fprintln(h, filepath.Base(path), info.Size(), info.ModTime().UnixNano())
		if path != s.grok1 && info.ModTime().After(changed) {
			changed = info.ModTime()
		}
	}
	for _, row := range s.own {
		fmt.Fprintln(h, row.id)
	}
	quiet := now.Sub(changed)
	idle = grokIdle{settled: quiet >= grokSettleWindow, abandoned: quiet >= grokAbandonWindow}
	fmt.Fprintln(h, idle)
	return hex.EncodeToString(h.Sum(nil)), idle, nil
}

// grokIdle says which of the two windows a session has been idle for.
type grokIdle struct{ settled, abandoned bool }

// materialize brings the session's transcript up to date and returns its path, or
// an empty path when the session has nothing to upload. If the session cannot be
// read, a transcript from an earlier pass stands.
func (s grokStore) materialize(now time.Time) (string, error) {
	cache, err := grokCacheDir(s.root)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, s.id)
	path := filepath.Join(dir, grokTranscriptName)
	existing := func() string {
		if _, err := os.Stat(path); err != nil {
			return ""
		}
		return path
	}

	stamp, idle, err := s.stamp(now)
	if err != nil {
		return existing(), err
	}
	sidecar := filepath.Join(dir, GrokSourceName)
	if raw, err := os.ReadFile(sidecar); err == nil && gjson.GetBytes(raw, "stamp").String() == stamp {
		return existing(), nil
	}

	conv, err := s.read()
	if err != nil {
		return existing(), err
	}
	// The database may have been read without locks (see openGrokDB). If Grok wrote
	// to it meanwhile, what was read cannot be trusted; the next pass reads it again.
	if again, _, err := s.stamp(now); err != nil || again != stamp {
		return existing(), err
	}
	if len(conv.turns) == 0 && s.grok1 == "" {
		return "", nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := writeFileAtomic(path, func(w io.Writer) error { return s.write(w, conv, idle) }); err != nil {
		return existing(), err
	}
	return path, writeFileAtomic(sidecar, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(grokSource{Cwd: s.cwd, Stamp: stamp})
	})
}

// grokConversation is what akari takes from one session database.
type grokConversation struct {
	// imported reports a session that Grok 2 started from existing history: a fork,
	// or a session that began in Grok 1. created is when it did.
	imported bool
	created  int64
	turns    []grokTurn
}

type grokTurn struct {
	id     string
	model  string
	prompt string
	// synthetic marks a prompt Grok wrote itself, or a command the user ran, which
	// no person typed to the model.
	synthetic bool
	started   int64
	completed int64
	// usage is the turn's own spend as the database has it, for when usage.json has
	// no row for the turn.
	usage json.RawMessage
	steps []grokStep
}

// grokStep is one thing the model did. Exactly one of text, thought, and tool is set.
type grokStep struct {
	at      int64
	text    string
	thought string
	tool    *grokTool
}

type grokTool struct {
	id        string
	name      string
	args      json.RawMessage
	output    json.RawMessage
	failed    bool
	completed int64
	child     *grokChild
}

// grokChild is the subagent a tool call started.
type grokChild struct {
	id         string
	background bool
	failed     bool
	durationMS int64
}

// openGrokDB opens a session database without changing anything in Grok's folder.
// SQLite's read-only mode still creates -wal and -shm files beside a database that
// has none, so a database at rest is opened as immutable, which creates nothing
// but takes no locks. One with a log to read already has both files.
func openGrokDB(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(abs) + "?mode=ro&_pragma=busy_timeout(5000)"
	if info, err := os.Stat(abs + "-wal"); err != nil || info.Size() == 0 {
		dsn += "&immutable=1"
	}
	return sql.Open("sqlite", dsn)
}

func (s grokStore) read() (grokConversation, error) {
	db, err := openGrokDB(filepath.Join(s.dir, grokStoreName))
	if err != nil {
		return grokConversation{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return grokConversation{}, err
	}
	defer tx.Rollback()
	r := grokReader{tx: tx}
	return r.conversation()
}

type grokReader struct {
	tx *sql.Tx
	// calls and results index the model messages that hold each tool call's arguments
	// and output, by tool call id, in the order Grok wrote them.
	calls   map[string][]grokToolMessage
	results map[string][]grokToolMessage
}

type grokToolMessage struct {
	row  int64
	part gjson.Result
	// failed is set on a result whose call did not succeed.
	failed bool
}

func (r *grokReader) conversation() (grokConversation, error) {
	var c grokConversation
	manifest, err := r.item("agentHost:sessionManifest")
	if err != nil || manifest == nil {
		return c, err // no manifest: Grok has not saved anything yet
	}
	if v := gjson.GetBytes(manifest, "manifestVersion").Int(); v != 1 {
		return c, fmt.Errorf("its layout is version %d, which this akari build cannot read", v)
	}
	c.imported = gjson.GetBytes(manifest, "origin").String() != "host-native"
	c.created = gjson.GetBytes(manifest, "createdAtMs").Int()
	root, _, err := r.blob(gjson.GetBytes(manifest, "latestRootBlobIdHex").String())
	if err != nil {
		return c, err
	}
	if err := r.indexTools(); err != nil {
		return c, err
	}
	selected, err := r.item("agentHost:turnModel")
	if err != nil {
		return c, err
	}
	for _, id := range root.all(8) {
		t, err := r.turn(id)
		if err != nil {
			return c, err
		}
		c.turns = append(c.turns, t)
	}
	// A turn names its model once it ends. Until then, it is the selected one.
	if n := len(c.turns); n > 0 && c.turns[n-1].model == "" {
		c.turns[n-1].model = gjson.GetBytes(selected, "modelId").String()
	}
	return c, nil
}

// item reads one of the session's settings, or nil when it is not set.
func (r *grokReader) item(key string) ([]byte, error) {
	var value []byte
	err := r.tx.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return value, err
}

// blob reads a stored message by its content hash, with the row that holds it.
func (r *grokReader) blob(hash string) (protoMessage, int64, error) {
	raw, row, err := r.blobBytes(hash)
	if err != nil {
		return nil, 0, err
	}
	m, err := parseProto(raw)
	if err != nil {
		return nil, 0, fmt.Errorf("record %s: %w", hash, err)
	}
	return m, row, nil
}

func (r *grokReader) blobBytes(hash string) ([]byte, int64, error) {
	var value []byte
	var row int64
	err := r.tx.QueryRow(`SELECT rowid, value FROM cursorDiskKV WHERE key = ?`, grokBlobPrefix+hash).Scan(&row, &value)
	if err != nil {
		return nil, 0, fmt.Errorf("record %s: %w", hash, err)
	}
	return value, row, nil
}

// indexTools reads the model messages that carry tool calls and their results. A
// turn's own records keep those in a shape per tool, and these in one for all. A
// compaction drops messages from the conversation but not from the database.
func (r *grokReader) indexTools() error {
	r.calls, r.results = map[string][]grokToolMessage{}, map[string][]grokToolMessage{}
	rows, err := r.tx.Query(`
		SELECT rowid, value
		  FROM cursorDiskKV
		 WHERE key >= ? AND key < ? AND substr(CAST(value AS BLOB), 1, 1) = CAST('{' AS BLOB)
		 ORDER BY rowid`, grokBlobPrefix, strings.TrimSuffix(grokBlobPrefix, ":")+";")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row int64
		var value []byte
		if err := rows.Scan(&row, &value); err != nil {
			return err
		}
		if !gjson.ValidBytes(value) {
			continue
		}
		msg := gjson.ParseBytes(value)
		outcome := msg.Get("providerOptions.cursor.highLevelToolCallResult")
		failed := outcome.Get("isError").Bool() || outcome.Get("outputDigest.failure").Exists()
		for _, part := range msg.Get("content").Array() {
			id := part.Get("toolCallId").String()
			switch part.Get("type").String() {
			case "tool-call":
				r.calls[id] = append(r.calls[id], grokToolMessage{row: row, part: part})
			case "tool-result":
				r.results[id] = append(r.results[id], grokToolMessage{row: row, part: part, failed: failed})
			}
		}
	}
	return rows.Err()
}

// messageFor picks the message about a tool call that Grok recorded at row. Some
// models reuse call ids from turn to turn; Grok writes the messages just before the
// record, so the nearest earlier one is the match.
func messageFor(all []grokToolMessage, row int64) (grokToolMessage, bool) {
	if len(all) == 0 {
		return grokToolMessage{}, false
	}
	best := all[0]
	for _, m := range all[1:] {
		if m.row < row {
			best = m
		}
	}
	return best, true
}

func (r *grokReader) turn(id []byte) (grokTurn, error) {
	var t grokTurn
	outer, _, err := r.blob(hex.EncodeToString(id))
	if err != nil {
		return t, err
	}
	if shell := outer.bytes(2); shell != nil {
		return r.shellTurn(shell)
	}
	m, err := outer.message(1)
	if err != nil {
		return t, err
	}
	run, err := m.message(17)
	if err != nil {
		return t, err
	}
	record, err := m.message(1000)
	if err != nil {
		return t, err
	}
	t.id = m.string(3)
	t.model = record.string(2)
	t.started, t.completed = run.int(3), run.int(4)
	if spend, err := record.message(3); err != nil {
		return t, err
	} else if spend != nil {
		t.usage = grokTurnUsage(t.model, spend)
	}

	if hash := m.bytes(1); hash != nil {
		user, _, err := r.blob(hex.EncodeToString(hash))
		if err != nil {
			return t, err
		}
		t.prompt = user.string(1)
		if long := user.bytes(18); t.prompt == "" && long != nil {
			raw, _, err := r.blobBytes(hex.EncodeToString(long))
			if err != nil {
				return t, err
			}
			t.prompt = string(raw)
		}
		t.synthetic = user.int(5) != 0
		if t.id == "" {
			t.id = user.string(2)
		}
		if at := user.int(25); at != 0 {
			t.started = at
		}
	}
	for _, hash := range m.all(2) {
		step, err := r.step(hash)
		if err != nil {
			return t, err
		}
		if step != nil {
			t.steps = append(t.steps, *step)
		}
	}
	return t, nil
}

// shellTurn reads a command the user ran in the session without asking the model.
func (r *grokReader) shellTurn(raw []byte) (grokTurn, error) {
	t := grokTurn{synthetic: true}
	m, err := parseProto(raw)
	if err != nil {
		return t, err
	}
	command, _, err := r.blob(hex.EncodeToString(m.bytes(1)))
	if err != nil {
		return t, err
	}
	output, _, err := r.blob(hex.EncodeToString(m.bytes(2)))
	if err != nil {
		return t, err
	}
	t.prompt = strings.TrimRight("$ "+command.string(1)+"\n"+output.string(1)+output.string(2), "\n")
	return t, nil
}

// step reads one record of a turn, or nil for a kind akari has no use for.
func (r *grokReader) step(hash []byte) (*grokStep, error) {
	m, row, err := r.blob(hex.EncodeToString(hash))
	if err != nil {
		return nil, err
	}
	switch {
	case m.bytes(1) != nil:
		text, err := m.message(1)
		return &grokStep{at: text.int(2), text: text.string(1)}, err
	case m.bytes(3) != nil:
		thought, err := m.message(3)
		return &grokStep{at: thought.int(3), thought: thought.string(1)}, err
	case m.bytes(2) != nil:
		call, err := m.message(2)
		if err != nil {
			return nil, err
		}
		tool := &grokTool{id: call.string(57), name: "unknown", completed: call.int(60)}
		if msg, ok := messageFor(r.calls[tool.id], row); ok {
			tool.name = msg.part.Get("toolName").String()
			tool.args = json.RawMessage(msg.part.Get("args").Raw)
		}
		if msg, ok := messageFor(r.results[tool.id], row); ok {
			tool.output = json.RawMessage(msg.part.Get("result").Raw)
			tool.failed = msg.failed
		}
		tool.child, err = grokTaskChild(call)
		return &grokStep{at: call.int(59), tool: tool}, err
	}
	return nil, nil
}

// grokTaskChild returns the subagent a Task call started, or nil for other tools.
func grokTaskChild(call protoMessage) (*grokChild, error) {
	task, err := call.message(19)
	if err != nil {
		return nil, err
	}
	result, err := task.message(2)
	if err != nil {
		return nil, err
	}
	success, err := result.message(1)
	if err != nil {
		return nil, err
	}
	failure, err := result.message(2)
	if err != nil {
		return nil, err
	}
	child := &grokChild{id: success.string(2), background: success.int(3) != 0, durationMS: success.int(4)}
	if failure != nil {
		child = &grokChild{id: failure.string(1000), failed: true}
	}
	if child.id == "" {
		return nil, nil
	}
	return child, nil
}

// grokTurnUsage puts a turn's spend as the database records it into the shape of a
// usage.json row.
func grokTurnUsage(model string, spend protoMessage) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"modelUsage": map[string]any{model: map[string]int64{
		"inputTokens":         spend.int(1),
		"outputTokens":        spend.int(2),
		"cachedReadTokens":    spend.int(3),
		"cacheCreationTokens": spend.int(4),
		"reasoningTokens":     spend.int(5),
	}}})
	return raw
}

// grokLine is one line of updates.jsonl.
type grokLine struct {
	Timestamp int64          `json:"timestamp,omitempty"`
	Method    string         `json:"method"`
	Params    grokLineParams `json:"params"`
}

type grokLineParams struct {
	SessionID string        `json:"sessionId"`
	Update    grokUpdate    `json:"update"`
	Meta      *grokLineMeta `json:"_meta,omitempty"`
}

type grokLineMeta struct {
	AgentTimestampMS int64 `json:"agentTimestampMs"`
}

type grokUpdate struct {
	Kind         string          `json:"sessionUpdate"`
	Content      *grokContent    `json:"content,omitempty"`
	ToolCallID   string          `json:"toolCallId,omitempty"`
	Title        string          `json:"title,omitempty"`
	Status       string          `json:"status,omitempty"`
	RawInput     json.RawMessage `json:"rawInput,omitempty"`
	RawOutput    json.RawMessage `json:"rawOutput,omitempty"`
	ChildID      string          `json:"child_session_id,omitempty"`
	SubagentType string          `json:"subagent_type,omitempty"`
	Description  string          `json:"description,omitempty"`
	DurationMS   int64           `json:"duration_ms,omitempty"`
	PromptID     string          `json:"prompt_id,omitempty"`
	Usage        json.RawMessage `json:"usage,omitempty"`
	Meta         *grokUpdateMeta `json:"_meta,omitempty"`
}

type grokContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type grokUpdateMeta struct {
	ModelID string `json:"modelId,omitempty"`
	// Synthetic is akari's own mark, for a prompt no person typed to the model.
	Synthetic bool `json:"synthetic,omitempty"`
}

// write writes the transcript. Grok only ever adds to a conversation, and write
// stops where a turn is still open, so the transcript only grows too, unless the
// user rewinds the session.
func (s grokStore) write(w io.Writer, c grokConversation, idle grokIdle) error {
	if s.grok1 != "" {
		if err := copyLines(w, s.grok1); err != nil {
			return err
		}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	emit := func(at int64, u grokUpdate) error {
		line := grokLine{Timestamp: at / 1000, Method: "session/update", Params: grokLineParams{SessionID: s.id, Update: u}}
		if at > 0 {
			line.Params.Meta = &grokLineMeta{AgentTimestampMS: at}
		}
		return enc.Encode(line)
	}
	for i, t := range c.turns {
		// A turn from before the session existed came from the one it continues, which
		// already counts its tokens.
		copied := c.imported && t.started < c.created
		if copied && s.grok1 != "" {
			continue
		}
		if t.prompt != "" {
			if err := emit(t.started, grokUpdate{
				Kind:    "user_message_chunk",
				Content: &grokContent{Type: "text", Text: t.prompt},
				Meta:    &grokUpdateMeta{ModelID: t.model, Synthetic: t.synthetic},
			}); err != nil {
				return err
			}
		}
		var finished []grokStepLine
		for _, step := range t.steps {
			if copied && step.tool != nil {
				step.tool.child = nil // it belongs to the session that started it
			}
			for _, l := range step.lines() {
				if err := emit(l.at, l.update); err != nil {
					return err
				}
			}
			if l, ok := step.finished(); ok {
				finished = append(finished, l)
			}
		}
		if t.id == "" {
			continue // a command the user ran, which has no end or spend
		}
		next := int64(0)
		if i+1 < len(c.turns) {
			next = c.turns[i+1].started
		}
		rows := s.spend(t, next)
		if last := i+1 == len(c.turns); last {
			if t.completed == 0 && !idle.abandoned || len(rows) == 0 && !idle.settled {
				return nil
			}
		}
		if len(rows) == 0 {
			rows = []grokUsageRow{{id: t.id, raw: t.usage}}
		}
		if copied {
			rows = []grokUsageRow{{id: t.id}}
		}
		for _, row := range rows {
			at := t.completed
			if at == 0 {
				at = row.at
			}
			if err := emit(at, grokUpdate{Kind: "turn_completed", PromptID: row.id, Usage: row.raw}); err != nil {
				return err
			}
		}
		// The parser takes a subagent that finished before its parent's turn ended as
		// one that turn's usage includes, which was so in Grok 1. Grok 2 never includes
		// one, so its finish goes after the end.
		for _, l := range finished {
			if err := emit(l.at, l.update); err != nil {
				return err
			}
		}
	}
	return nil
}

// spend returns the usage rows that belong to a turn: the row with the turn's id,
// or for a subagent's session, which has no usage.json, the rows its parent has for
// it from the time the turn ran. next is when the following turn started, or 0.
func (s grokStore) spend(t grokTurn, next int64) []grokUsageRow {
	var out []grokUsageRow
	for _, row := range s.usage {
		if row.id == t.id && gjson.GetBytes(row.raw, "modelUsage").Exists() {
			out = append(out, row)
		}
	}
	for _, row := range s.own {
		at, err := strconv.ParseInt(row.id[strings.LastIndexByte(row.id, ':')+1:], 10, 64)
		if err != nil {
			at = row.at
		}
		if at >= t.started && (next == 0 || at < next) {
			out = append(out, row)
		}
	}
	return out
}

type grokStepLine struct {
	at     int64
	update grokUpdate
}

func (s grokStep) lines() []grokStepLine {
	switch {
	case s.thought != "":
		return []grokStepLine{{s.at, grokUpdate{Kind: "agent_thought_chunk", Content: &grokContent{Type: "text", Text: s.thought}}}}
	case s.text != "":
		return []grokStepLine{{s.at, grokUpdate{Kind: "agent_message_chunk", Content: &grokContent{Type: "text", Text: s.text}}}}
	case s.tool == nil:
		return nil
	}
	t := s.tool
	done := cmp.Or(t.completed, s.at)
	out := []grokStepLine{{s.at, grokUpdate{Kind: "tool_call", ToolCallID: t.id, Title: t.name, RawInput: t.args}}}
	if c := t.child; c != nil {
		out = append(out, grokStepLine{s.at, grokUpdate{
			Kind: "subagent_spawned", ChildID: c.id,
			SubagentType: gjson.GetBytes(t.args, "subagent_type").String(),
			Description:  gjson.GetBytes(t.args, "description").String(),
		}})
	}
	return append(out, grokStepLine{done, grokUpdate{
		Kind: "tool_call_update", ToolCallID: t.id, Status: grokStatus(t.failed), RawOutput: t.output,
	}})
}

// finished reports the end of the subagent the step started. A background one goes
// on past the step, and nothing records its end.
func (s grokStep) finished() (grokStepLine, bool) {
	if s.tool == nil || s.tool.child == nil || s.tool.child.background {
		return grokStepLine{}, false
	}
	c := s.tool.child
	return grokStepLine{cmp.Or(s.tool.completed, s.at), grokUpdate{
		Kind: "subagent_finished", ChildID: c.id, Status: grokStatus(c.failed), DurationMS: c.durationMS,
	}}, true
}

func grokStatus(failed bool) string {
	if failed {
		return "failed"
	}
	return "completed"
}

// copyLines copies the complete lines of the file at path.
func copyLines(w io.Writer, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, err = w.Write(raw[:bytes.LastIndexByte(raw, '\n')+1])
	return err
}
