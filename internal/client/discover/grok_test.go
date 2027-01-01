package discover

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jssblck/akari/internal/parser"
	"github.com/tidwall/gjson"
)

var updateGrokFixture = flag.Bool("update", false, "rewrite the Grok 2 transcript the server's golden test parses")

// pb encodes a protobuf message from field number and value pairs. A value is an
// int, a string, or an encoded message or hash.
func pb(pairs ...any) []byte {
	var b []byte
	for i := 0; i < len(pairs); i += 2 {
		number := uint64(pairs[i].(int))
		switch v := pairs[i+1].(type) {
		case int:
			b = binary.AppendUvarint(b, number<<3)
			b = binary.AppendUvarint(b, uint64(v))
		case string:
			b = binary.AppendUvarint(b, number<<3|2)
			b = binary.AppendUvarint(b, uint64(len(v)))
			b = append(b, v...)
		case []byte:
			b = binary.AppendUvarint(b, number<<3|2)
			b = binary.AppendUvarint(b, uint64(len(v)))
			b = append(b, v...)
		default:
			panic(fmt.Sprintf("field %d: %T", number, v))
		}
	}
	return b
}

// grokSession writes one Grok 2 session the way Grok 2.0.31 does: every record
// under its hash, and a root that lists the turns. Each save adds a root.
type grokSession struct {
	t     *testing.T
	dir   string
	id    string
	db    *sql.DB
	turns [][]byte
	usage []map[string]any
	// origin, created, and version are the manifest's.
	origin  string
	created int
	version int
}

const grokT0 = 1798800000000 // the first prompt's time in every test session

func newGrokSession(t *testing.T, home, id string) *grokSession {
	t.Helper()
	dir := filepath.Join(home, "agent-host", "sessions", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := &grokSession{t: t, dir: dir, id: id, db: db, origin: "host-native", created: grokT0 - 1000, version: 1}
	s.exec(`PRAGMA journal_mode = WAL`)
	s.exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`)
	s.exec(`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`)
	s.exec(`INSERT INTO ItemTable VALUES ('agentHost:turnModel', '{"modelId":"grok-4.7"}')`)
	s.file("meta.json", `{"sessionId":"`+id+`","workspacePaths":["/home/grace/code/proj"]}`)
	t.Cleanup(func() { db.Close() })
	return s
}

func (s *grokSession) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		s.t.Fatal(err)
	}
}

func (s *grokSession) file(name, content string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *grokSession) blob(raw []byte) []byte {
	s.t.Helper()
	sum := sha256.Sum256(raw)
	s.exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "agentKv:blob:"+hex.EncodeToString(sum[:]), raw)
	return sum[:]
}

func (s *grokSession) json(v any) {
	s.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	// Grok writes the role first, but nothing may depend on it.
	s.blob(raw)
}

func (s *grokSession) text(at int, text string) []byte {
	return s.blob(pb(1, pb(1, text, 2, at, 3, at+10)))
}

func (s *grokSession) thought(at int, text string) []byte {
	return s.blob(pb(3, pb(1, text, 2, 5, 3, at, 4, at+5)))
}

// tool records a call and its result: the model messages first, then the step.
func (s *grokSession) tool(at int, id, name string, args map[string]any, output string, failed bool, variant ...any) []byte {
	s.json(map[string]any{"role": "assistant", "content": []any{
		map[string]any{"type": "tool-call", "toolCallId": id, "toolName": name, "args": args},
	}})
	s.json(map[string]any{"role": "tool", "id": id, "content": []any{
		map[string]any{"type": "tool-result", "toolCallId": id, "toolName": name, "result": output},
	}, "providerOptions": map[string]any{"cursor": map[string]any{"highLevelToolCallResult": map[string]any{"isError": failed}}}})
	if variant == nil {
		variant = []any{1, pb(1, pb(1, "args"))}
	}
	return s.blob(pb(2, pb(append(variant, 57, id, 59, at, 60, at+100)...)))
}

// task is a tool call that ran a subagent.
func (s *grokSession) task(at int, id, child string, background bool) []byte {
	success := pb(2, child, 4, 90)
	if background {
		success = pb(2, child, 3, 1, 4, 5)
	}
	return s.tool(at, id, "Task", map[string]any{"description": "Map auth", "prompt": "Map it", "subagent_type": "explore"},
		"Agent ID: "+child, false, 19, pb(1, pb(1, "Map auth"), 2, pb(1, success)))
}

// turn sets turn i. An ended turn has a completion time and names its model.
func (s *grokSession) turn(i, at int, prompt string, ended bool, steps ...[]byte) {
	s.t.Helper()
	user := s.blob(pb(1, prompt, 2, fmt.Sprintf("message-%d", i), 25, at))
	s.setTurn(i, pb(1, pb(s.turnFields(i, at, user, ended, steps)...)))
}

func (s *grokSession) turnFields(i, at int, user []byte, ended bool, steps [][]byte) []any {
	fields := []any{1, user, 3, s.turnID(i)}
	for _, step := range steps {
		fields = append(fields, 2, step)
	}
	if !ended {
		return append(fields, 17, pb(1, s.turnID(i), 2, 1, 3, at))
	}
	return append(fields, 17, pb(1, s.turnID(i), 2, 2, 3, at, 4, at+900),
		1000, pb(2, "grok-4.7", 3, pb(1, 1000, 2, 50, 3, 400, 4, 0, 5, 0)))
}

func (s *grokSession) turnID(i int) string { return fmt.Sprintf("%s-turn-%d", s.id, i) }

func (s *grokSession) setTurn(i int, turn []byte) {
	hash := s.blob(turn)
	if i == len(s.turns) {
		s.turns = append(s.turns, nil)
	}
	s.turns[i] = hash
}

// spend adds a usage.json row.
func (s *grokSession) spend(id string, at, input, output int) {
	s.usage = append(s.usage, map[string]any{
		"turnId": id, "endedAt": time.UnixMilli(int64(at)).UTC().Format(time.RFC3339Nano),
		"modelUsage": map[string]any{"grok-4.7": map[string]any{
			"inputTokens": input, "outputTokens": output, "cachedReadTokens": 400, "cacheCreationTokens": 0, "reasoningTokens": 10, "modelCalls": 2,
		}},
	})
}

// save commits the turns under a new root, and backdates the files by idle.
func (s *grokSession) save(idle time.Duration) {
	s.t.Helper()
	var root []any
	for _, hash := range s.turns {
		root = append(root, 8, hash)
	}
	hash := s.blob(pb(root...))
	s.exec(`INSERT INTO ItemTable VALUES ('agentHost:sessionManifest', ?)`, fmt.Sprintf(
		`{"manifestVersion":%d,"sessionId":%q,"latestRootBlobIdHex":%q,"origin":%q,"createdAtMs":%d}`,
		s.version, s.id, hex.EncodeToString(hash), s.origin, s.created))
	if s.usage != nil {
		raw, err := json.MarshalIndent(map[string]any{"turns": s.usage}, "", "  ")
		if err != nil {
			s.t.Fatal(err)
		}
		s.file("usage.json", string(raw))
	}
	s.backdate(idle)
}

func (s *grokSession) backdate(idle time.Duration) {
	s.t.Helper()
	at := time.Now().Add(-idle)
	for _, name := range []string{"session.sqlite", "session.sqlite-wal", "usage.json"} {
		if err := os.Chtimes(filepath.Join(s.dir, name), at, at); err != nil && !os.IsNotExist(err) {
			s.t.Fatal(err)
		}
	}
}

func useGrokCache(t *testing.T) {
	t.Helper()
	cache := t.TempDir()
	prev := grokCacheDir
	grokCacheDir = func(string) (string, error) { return cache, nil }
	t.Cleanup(func() { grokCacheDir = prev })
}

func grokRoots(home string) []Root {
	return []Root{
		{Agent: "grok", Dir: filepath.Join(home, "sessions"), Optional: true},
		{Agent: "grok", Dir: filepath.Join(home, "agent-host", "sessions"), Optional: true},
	}
}

// discoverGrok returns each session's transcript by id.
func discoverGrok(t *testing.T, home string) map[string][]byte {
	t.Helper()
	files, _, err := Discover(grokRoots(home), Excluder{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return readGrok(t, files)
}

func readGrok(t *testing.T, files []File) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, f := range files {
		id := filepath.Base(filepath.Dir(f.Path))
		if _, ok := out[id]; ok {
			t.Errorf("session %s was found twice", id)
		}
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		out[id] = raw
	}
	return out
}

func parseGrok(t *testing.T, raw []byte) parser.Session {
	t.Helper()
	s, err := parser.Parse(parser.AgentGrok, raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// kinds lists a transcript's update kinds in order.
func kinds(raw []byte) []string {
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		out = append(out, gjson.Get(line, "params.update.sessionUpdate").String())
	}
	return out
}

func grokOutput(s parser.Session) int {
	total := 0
	for _, u := range s.UsageEvent {
		total += u.Output
	}
	return total
}

const grokParent, grokChildA, grokChildB = "0000aaaa-parent", "0000aaaa-child-a", "0000aaaa-child-b"

// grokFamily writes a session that runs one subagent and waits for it, and another
// in the background, whose end starts a turn of its own.
func grokFamily(t *testing.T, home string) {
	t.Helper()
	p := newGrokSession(t, home, grokParent)
	p.turn(0, grokT0, "Fix the login bug", true,
		p.thought(grokT0+100, "Read the auth package first."),
		p.text(grokT0+110, "Looking at auth <b>& co</b>."),
		p.tool(grokT0+200, "call-1", "Read", map[string]any{"path": "auth.go"}, "package auth", false),
		p.tool(grokT0+310, "call-2", "Shell", map[string]any{"command": "go test ./..."}, "exit: 1\n", true),
		p.task(grokT0+420, "call-3", grokChildA, false),
		p.task(grokT0+530, "call-4", grokChildB, true),
		p.text(grokT0+700, "Fixed."))
	note := p.blob(pb(1, "<system_notification>A subagent finished.</system_notification>", 2, "message-1", 5, 1, 25, grokT0+5000))
	p.setTurn(1, pb(1, pb(p.turnFields(1, grokT0+5000, note, true, [][]byte{p.text(grokT0+5100, "Noted.")})...)))
	p.spend("usage:"+grokChildA+":20:0:"+fmt.Sprint(grokT0+515), grokT0+515, 1200, 7)
	p.spend(p.turnID(0), grokT0+900, 2400, 100)
	p.spend("usage:"+grokChildB+":20:0:"+fmt.Sprint(grokT0+4900), grokT0+4900, 1300, 9)
	p.spend(p.turnID(1), grokT0+5900, 600, 20)
	p.save(2 * time.Hour)
	for i, id := range []string{grokChildA, grokChildB} {
		c := newGrokSession(t, home, id)
		c.turn(0, grokT0+450+i*100, "Map it", true, c.text(grokT0+480+i*100, "Mapped."))
		c.save(2 * time.Hour)
	}
}

func TestGrokSessionBecomesTranscript(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	grokFamily(t, home)
	got := discoverGrok(t, home)
	if len(got) != 3 {
		t.Fatalf("found %d sessions, want 3", len(got))
	}

	// The server's golden test parses this transcript, so the two halves of the
	// format cannot drift apart.
	fixture := filepath.Join("..", "..", "server", "parse", "testdata", "golden", "grok_v2.jsonl")
	if *updateGrokFixture {
		if err := os.WriteFile(fixture, got[grokParent], 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got[grokParent], want) {
		t.Errorf("transcript differs from %s (run with -update if that is intended):\n%s", fixture, got[grokParent])
	}

	parent := parseGrok(t, got[grokParent])
	if out := grokOutput(parent); out != 120 {
		t.Errorf("parent output = %d, want its own 120", out)
	}
	var roles []string
	for _, m := range parent.Messages {
		roles = append(roles, string(m.Role))
	}
	if !slices.Equal(roles, []string{"user", "assistant", "context", "assistant"}) {
		t.Errorf("roles = %v", roles)
	}
	if !slices.Equal(parent.Identity.ChildSourceIDs, []string{grokChildA, grokChildB}) {
		t.Errorf("children = %v", parent.Identity.ChildSourceIDs)
	}
	// Grok 2 counts no subagent in its parent's turn. The store drops the ledger of a
	// child the parent does not list as unbilled, so both must be listed.
	if lines := string(got[grokParent]); strings.Index(lines, "turn_completed") > strings.Index(lines, "subagent_finished") {
		t.Error("a subagent finishes before its parent's turn ends, so its spend would be dropped")
	}
	for id, want := range map[string]int{grokChildA: 7, grokChildB: 9} {
		if out := grokOutput(parseGrok(t, got[id])); out != want {
			t.Errorf("%s output = %d, want %d", id, out, want)
		}
	}
}

func TestGrokContinuesGrok1Session(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000bbbb")
	old := filepath.Join(home, "sessions", "%2Fhome%2Fgrace%2Fcode%2Fproj", s.id, "updates.jsonl")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	grok1, err := os.ReadFile(filepath.Join("..", "..", "parser", "testdata", "grok.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, grok1, 0o600); err != nil {
		t.Fatal(err)
	}

	// Grok 2 copies the old turns in without times, ids, or token counts.
	s.origin, s.created = "migrated-from-renderer-cas", grokT0-100
	user := s.blob(pb(1, "Fix the login bug", 2, "grok-legacy:0000bbbb:visible-user:0"))
	s.setTurn(0, pb(1, pb(1, user, 2, s.blob(pb(1, pb(1, "Looking at auth."))))))
	s.turn(1, grokT0, "And the logout one", true, s.text(grokT0+10, "Done."))
	s.spend(s.turnID(1), grokT0+900, 500, 30)
	s.save(2 * time.Hour)

	got := discoverGrok(t, home)
	if len(got) != 1 {
		t.Fatalf("found %d sessions, want the one", len(got))
	}
	added, ok := bytes.CutPrefix(got[s.id], grok1)
	if !ok {
		t.Fatal("the transcript does not start with the Grok 1 file akari already uploaded")
	}
	if k := kinds(added); !slices.Equal(k, []string{"user_message_chunk", "agent_message_chunk", "turn_completed"}) {
		t.Errorf("added %v, want only the new turn", k)
	}
}

func TestGrokForkDoesNotRecountItsSource(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000cccc")
	s.origin, s.created = "migrated-from-renderer-cas", grokT0+2000
	s.turn(0, grokT0, "First", true, s.task(grokT0+10, "call-1", "0000cccc-child", false))
	s.turn(1, grokT0+3000, "Another way", true, s.text(grokT0+3010, "Sure."))
	s.spend(s.turnID(0), grokT0+900, 2400, 100)
	s.spend(s.turnID(1), grokT0+3900, 500, 30)
	s.save(2 * time.Hour)

	fork := parseGrok(t, discoverGrok(t, home)[s.id])
	if out := grokOutput(fork); out != 30 {
		t.Errorf("output = %d, want only the new turn's 30", out)
	}
	if len(fork.Messages) != 4 {
		t.Errorf("messages = %d, want the copied turn and the new one", len(fork.Messages))
	}
	if c := fork.Identity.ChildSourceIDs; len(c) != 0 {
		t.Errorf("the fork claims %v, which its source started", c)
	}
}

func TestGrokTranscriptOnlyGrows(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000dddd")
	var prev []byte
	step := func(name string, want ...string) {
		t.Helper()
		got := discoverGrok(t, home)[s.id]
		if !bytes.HasPrefix(got, prev) {
			t.Errorf("%s: the transcript changed what it already held", name)
		}
		if k := kinds(got); !slices.Equal(k, want) {
			t.Errorf("%s: %v, want %v", name, k, want)
		}
		prev = got
	}

	first, second := s.text(grokT0+10, "On it."), s.text(grokT0+20, "Done.")
	s.turn(0, grokT0, "Go", false, first)
	s.save(0)
	step("open turn", "user_message_chunk", "agent_message_chunk")

	s.backdate(10 * time.Minute)
	step("long tool call", "user_message_chunk", "agent_message_chunk")

	s.turn(0, grokT0, "Go", true, first, second)
	s.save(0)
	step("ended, tokens not written yet", "user_message_chunk", "agent_message_chunk", "agent_message_chunk")

	s.spend(s.turnID(0), grokT0+900, 2400, 100)
	s.save(0)
	step("ended", "user_message_chunk", "agent_message_chunk", "agent_message_chunk", "turn_completed")
	if out := grokOutput(parseGrok(t, prev)); out != 100 {
		t.Errorf("output = %d, want 100", out)
	}
}

func TestGrokTurnWithoutUsageRow(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	ended, killed := newGrokSession(t, home, "0000eeee"), newGrokSession(t, home, "0000ffff")
	ended.turn(0, grokT0, "Go", true, ended.text(grokT0+10, "Done."))
	ended.save(2 * time.Minute)
	killed.turn(0, grokT0, "Go", false, killed.text(grokT0+10, "On it."))
	killed.save(2 * time.Hour)

	got := discoverGrok(t, home)
	if out := grokOutput(parseGrok(t, got[ended.id])); out != 50 {
		t.Errorf("output = %d, want the 50 the turn itself records", out)
	}
	if k := kinds(got[killed.id]); k[len(k)-1] != "turn_completed" {
		t.Errorf("a turn killed two hours ago is still open: %v", k)
	}
}

// Some models number their calls from zero in every turn.
func TestGrokReusedToolCallIDs(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000abab")
	for i, file := range []string{"a.go", "b.go"} {
		at := grokT0 + i*1000
		s.turn(i, at, "Read "+file, true, s.tool(at+10, "Read:0", "Read", map[string]any{"path": file}, "package "+file, false))
	}
	s.save(2 * time.Hour)

	var got []string
	for line := range strings.SplitSeq(string(discoverGrok(t, home)[s.id]), "\n") {
		u := gjson.Get(line, "params.update")
		if v := u.Get("rawInput.path").String() + u.Get("rawOutput").String(); v != "" {
			got = append(got, v)
		}
	}
	if want := []string{"a.go", "package a.go", "b.go", "package b.go"}; !slices.Equal(got, want) {
		t.Errorf("bodies = %v, want %v", got, want)
	}
}

func TestGrokUserCommandIsContext(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000acac")
	s.setTurn(0, pb(2, pb(1, s.blob(pb(1, "git status")), 2, s.blob(pb(1, "clean\n", 2, "", 3, 0)))))
	s.turn(1, grokT0, "Commit it", true, s.text(grokT0+10, "Nothing to commit."))
	s.save(2 * time.Hour)

	got := parseGrok(t, discoverGrok(t, home)[s.id])
	if m := got.Messages[0]; m.Role != parser.RoleContext || m.Content != "$ git status\nclean" {
		t.Errorf("first message = %s %q", m.Role, m.Content)
	}
	if got.Messages[1].Role != parser.RoleUser {
		t.Errorf("second message = %s, want the prompt", got.Messages[1].Role)
	}
}

func TestGrokUnreadableSessionDoesNotHideOthers(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	good, next := newGrokSession(t, home, "0000adad"), newGrokSession(t, home, "0000aeae")
	for _, s := range []*grokSession{good, next} {
		s.turn(0, grokT0, "Go", true, s.text(grokT0+10, "Done."))
		s.save(2 * time.Hour)
	}
	before := discoverGrok(t, home)[next.id]

	next.version = 2
	next.save(2 * time.Hour)
	files, _, err := Discover(grokRoots(home), Excluder{})
	if err == nil || !strings.Contains(err.Error(), next.id) || !strings.Contains(err.Error(), "version 2") {
		t.Errorf("err = %v, want one that names the session and its layout", err)
	}
	got := readGrok(t, files)
	if got[good.id] == nil {
		t.Error("the readable session is gone")
	}
	if !bytes.Equal(got[next.id], before) {
		t.Error("the transcript from before the layout changed is gone")
	}
}

// Akari only reads Grok's folder, and reads a session again only once it changed.
func TestGrokFolderIsLeftAlone(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000afaf")
	s.turn(0, grokT0, "Go", true, s.text(grokT0+10, "Done."))
	s.save(2 * time.Hour)
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s.backdate(2 * time.Hour)
	list := func() (out []string) {
		err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			out = append(out, fmt.Sprint(path, info.Size(), info.ModTime()))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := list()
	files, _, err := Discover(grokRoots(home), Excluder{})
	if err != nil {
		t.Fatal(err)
	}
	if after := list(); !slices.Equal(before, after) {
		t.Errorf("Grok's folder changed:\n%v\n%v", before, after)
	}

	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(files[0].Path, old, old); err != nil {
		t.Fatal(err)
	}
	discoverGrok(t, home)
	info, err := os.Stat(files[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(old) {
		t.Error("an unchanged session was written again")
	}
}

// Grok 1's path named the project. An exclude that relied on that still holds.
func TestGrokExcludeByProject(t *testing.T) {
	useGrokCache(t)
	home := t.TempDir()
	s := newGrokSession(t, home, "0000baba")
	s.turn(0, grokT0, "Go", true, s.text(grokT0+10, "Done."))
	s.save(2 * time.Hour)
	for _, glob := range []string{"*grace%2Fcode%2Fproj*", "**/agent-host/**"} {
		files, _, err := Discover(grokRoots(home), NewExcluder([]string{glob}))
		if err != nil || len(files) != 0 {
			t.Errorf("exclude %q: files = %v, err = %v", glob, files, err)
		}
	}
}

func TestParseProtoRejectsBadInput(t *testing.T) {
	for name, raw := range map[string][]byte{
		"truncated tag":     {0x80},
		"truncated varint":  {0x08, 0x80},
		"length past end":   {0x0a, 0x05, 'a'},
		"huge length":       {0x0a, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
		"truncated fixed64": {0x09, 1, 2},
		"group":             {0x0b},
		"field zero":        {0x00, 0x01},
	} {
		if m, err := parseProto(raw); err == nil {
			t.Errorf("%s: parsed as %v", name, m)
		}
	}
}
