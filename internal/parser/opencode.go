package parser

import (
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// reduceOpenCode advances an OpenCode session over one raw region. The client
// materializes the SQLite-backed session (~/.local/share/opencode/opencode.db)
// into JSONL: a type=session header followed by one type=message line per turn,
// each carrying its parts. A message is already one turn (no fold across lines).
// Tool calls live on the same line as their results. Subagent transcripts set
// parent_id on the header (the child names its parent, like Codex); each session
// keeps its own usage ledger.
//
// A message line carries OpenCode's own row as its data. OpenCode 1 names the
// speaker in data.role and keeps all content in parts. OpenCode 2 gives each row
// a type, which the client writes as message_type, and stores more than turns:
// notes it injected, commands the user ran, compactions, and markers.
func (r *reducer) reduceOpenCode(region []byte, base int64) error {
	return eachLine(region, base, func(line []byte, offset int64) error {
		if !gjson.ValidBytes(line) {
			return nil
		}
		e := gjson.ParseBytes(line)
		switch e.Get("type").String() {
		case "session":
			r.reduceOpenCodeSession(e)
		case "message":
			r.reduceOpenCodeMessage(e, offset)
		}
		return nil
	})
}

func (r *reducer) reduceOpenCodeSession(e gjson.Result) {
	if cwd := e.Get("directory").String(); cwd != "" {
		r.d.Cwd = cwd
	}
	if b := e.Get("branch").String(); b != "" {
		r.d.GitBranch = b
	}
	r.observe(parseUnixMilli(e.Get("time_created").Int()))

	title := e.Get("title").String()
	if title != "" && !strings.HasPrefix(title, "New session -") {
		r.d.Identity.CustomTitle = title
	}
	if slug := e.Get("slug").String(); slug != "" {
		r.d.Identity.Slug = slug
	}
	if v := e.Get("model.variant").String(); v != "" {
		r.d.Identity.ReasoningEffort = v
	}
	if parent := e.Get("parent_id").String(); parent != "" {
		r.d.Identity.ParentSourceID = parent
		if agent := e.Get("agent").String(); agent != "" {
			r.d.Identity.SubagentName = agent
		}
	}
}

func (r *reducer) reduceOpenCodeMessage(e gjson.Result, offset int64) {
	data := e.Get("data")
	ts := openCodeMessageTime(data, e)
	r.observe(ts)
	r.closeTurn()

	kind := e.Get("message_type").String()
	if kind == "" {
		kind = data.Get("role").String()
	}
	switch kind {
	case "synthetic", "system", "skill":
		if text := data.Get("text").String(); text != "" {
			r.addContext(text, ts)
		}

	case "shell":
		r.addContext(openCodeShellText(data), ts)

	case "compaction":
		r.reduceOpenCodeCompaction(e, ts, offset)

	case "user":
		r.addUser(openCodeText(e), ts)
		r.reduceOpenCodeEvents(e, ts)

	case "assistant":
		ord := r.nextOrdinal
		r.nextOrdinal++
		model := openCodeModel(data)
		op := MessageOp{Ordinal: ord, Role: RoleAssistant, Model: model, Timestamp: ts}
		var textParts, thinkParts []string
		callIndex := 0
		for _, p := range e.Get("parts").Array() {
			pd := p.Get("data")
			switch pd.Get("type").String() {
			case "text":
				if t := pd.Get("text").String(); t != "" {
					textParts = append(textParts, t)
				}
			case "reasoning":
				text := pd.Get("text").String()
				enc := pd.Get("metadata.xai.reasoningEncryptedContent").String()
				weight := len(text)
				if weight == 0 {
					weight = len(enc)
				}
				if text != "" {
					thinkParts = append(thinkParts, text)
				}
				op.ThinkingBytes += weight
				op.HasThinking = true
			case "tool":
				op.HasToolUse = true
				name := firstString(pd, "tool", "name")
				state := pd.Get("state")
				tc := ToolCall{
					MessageOrdinal: ord, CallIndex: callIndex,
					ToolName: name, Category: toolCategory(name),
					FilePath: toolFilePath(state.Get("input")),
					CallUID:  firstString(pd, "callID", "id"),
				}
				setToolInput(&tc, state.Get("input"), "application/json")
				r.d.ToolCalls = append(r.d.ToolCalls, tc)
				openCodeApplyToolResult(r, tc.CallUID, state)
				if name == "task" || name == "subagent" {
					if child := firstString(pd, "metadata.sessionId", "state.metadata.sessionID"); child != "" {
						r.addEvent(EventSubagentActivity, map[string]any{
							"child_session_id": child,
							"state":            state.Get("status").String(),
							"subagent_type":    firstString(state, "input.subagent_type", "input.agent"),
							"description":      state.Get("input.description").String(),
						}, ts)
					}
				}
				callIndex++
			case "compaction":
				r.addEvent(EventCompaction, map[string]any{
					"auto":          pd.Get("auto").Bool(),
					"tail_start_id": pd.Get("tail_start_id").String(),
				}, ts)
			}
		}
		op.Content = strings.Join(textParts, "\n")
		op.ThinkingText = strings.Join(thinkParts, "\n")
		r.d.Messages = append(r.d.Messages, op)

		r.addOpenCodeFailure(data, ts)
		r.addOpenCodeUsage(e, &ord, model, ts, offset)

	default:
		r.reduceOpenCodeEvents(e, ts)
	}
}

// addOpenCodeFailure records why a request ended early, if it did: the user
// stopped it, or the API failed.
func (r *reducer) addOpenCodeFailure(data gjson.Result, ts time.Time) {
	msg := openCodeAPIError(data)
	if msg == "" {
		return
	}
	switch firstString(data, "error.name", "error.type") {
	case "MessageAbortedError", "aborted":
		r.addEvent(EventTurnAborted, map[string]any{"reason": msg}, ts)
	default:
		r.addEvent(EventAPIError, map[string]any{"message": msg}, ts)
	}
}

// addOpenCodeUsage records the tokens a message's request used. A forked session
// starts with a copy of the messages before the fork, token counts included; the
// session it forked already counts those.
func (r *reducer) addOpenCodeUsage(e gjson.Result, ord *int, model string, ts time.Time, offset int64) {
	if e.Get("copied").Bool() {
		return
	}
	u := e.Get("data.tokens")
	usage := Usage{
		MessageOrdinal: ord, Model: model,
		Input: int(u.Get("input").Int()), Output: int(u.Get("output").Int()),
		CacheWrite: int(u.Get("cache.write").Int()), CacheRead: int(u.Get("cache.read").Int()),
		Reasoning:  int(u.Get("reasoning").Int()),
		OccurredAt: ts, DedupKey: e.Get("id").String(),
	}
	if usage.Input == 0 && usage.Output == 0 && usage.Reasoning == 0 && usage.CacheRead == 0 && usage.CacheWrite == 0 {
		return
	}
	r.addUsage(usage, offset)
}

// reduceOpenCodeCompaction records an OpenCode 2 compaction: the event, the
// summary that replaced the history, and what writing it cost. OpenCode 1 writes
// the summary as an ordinary assistant turn, with a compaction part beside it.
func (r *reducer) reduceOpenCodeCompaction(e gjson.Result, ts time.Time, offset int64) {
	data := e.Get("data")
	if data.Get("status").String() == "completed" {
		r.addEvent(EventCompaction, map[string]any{"auto": data.Get("reason").String() == "auto"}, ts)
	}
	var ord *int
	if summary := data.Get("summary").String(); summary != "" {
		o := r.addContext(summary, ts)
		ord = &o
	}
	r.addOpenCodeFailure(data, ts)
	r.addOpenCodeUsage(e, ord, openCodeModel(data), ts, offset)
}

// openCodeModel reads a message's model: flat fields in OpenCode 1, a model
// object in OpenCode 2.
func openCodeModel(data gjson.Result) string {
	return providerModel(
		firstString(data, "providerID", "model.providerID"),
		firstString(data, "modelID", "model.id"))
}

// openCodeShellText renders a command the user ran from the prompt, which
// OpenCode 2 adds to the conversation for the model to read.
func openCodeShellText(data gjson.Result) string {
	text := "$ " + data.Get("command").String()
	if out := strings.TrimRight(data.Get("output.output").String(), "\n"); out != "" {
		text += "\n" + out
	}
	return text
}

// firstString returns the first of paths that holds a nonempty string.
func firstString(v gjson.Result, paths ...string) string {
	for _, p := range paths {
		if s := v.Get(p).String(); s != "" {
			return s
		}
	}
	return ""
}

// reduceOpenCodeEvents records non-turn parts on a user (or other) message,
// today just a compaction marker.
func (r *reducer) reduceOpenCodeEvents(e gjson.Result, ts time.Time) {
	for _, p := range e.Get("parts").Array() {
		pd := p.Get("data")
		if pd.Get("type").String() == "compaction" {
			r.addEvent(EventCompaction, map[string]any{
				"auto":          pd.Get("auto").Bool(),
				"tail_start_id": pd.Get("tail_start_id").String(),
			}, ts)
		}
	}
}

func openCodeApplyToolResult(r *reducer, callUID string, state gjson.Result) {
	if body := openCodeResultBody(state); body.Exists() {
		r.applyResult(callUID, body, state.Get("status").String() == "error")
	}
}

// openCodeResultPaths are the places under a tool part's state that can hold the
// result, first match wins: OpenCode 1's output, OpenCode 2's content blocks, then
// the failure, an object with a message in OpenCode 2 and a string in OpenCode 1.
var openCodeResultPaths = [][]Step{
	{Key("output")},
	{Key("content")},
	{Key("error"), Key("message")},
	{Key("error")},
}

// openCodeResultBody returns a finished call's result, or a result that does not
// exist while the call is still open or when it left nothing.
func openCodeResultBody(state gjson.Result) gjson.Result {
	switch state.Get("status").String() {
	case "completed", "error":
	default:
		return gjson.Result{}
	}
	for _, path := range openCodeResultPaths {
		keys := make([]string, len(path))
		for i, step := range path {
			keys[i] = string(step.(Key))
		}
		if v := state.Get(strings.Join(keys, ".")); v.Exists() {
			return v
		}
	}
	return gjson.Result{}
}

func openCodeText(e gjson.Result) string {
	var parts []string
	for _, p := range e.Get("parts").Array() {
		pd := p.Get("data")
		if pd.Get("type").String() == "text" {
			if t := pd.Get("text").String(); t != "" {
				parts = append(parts, t)
			}
		}
	}
	if len(parts) == 0 {
		return e.Get("data.text").String() // OpenCode 2 keeps the prompt on the message
	}
	return strings.Join(parts, "\n")
}

func openCodeMessageTime(data, e gjson.Result) time.Time {
	if t := parseUnixMilli(data.Get("time.created").Int()); !t.IsZero() {
		return t
	}
	if t := parseUnixMilli(data.Get("time.completed").Int()); !t.IsZero() {
		return t
	}
	return parseUnixMilli(e.Get("time_created").Int())
}

func openCodeAPIError(data gjson.Result) string {
	err := data.Get("error")
	if !err.Exists() {
		return ""
	}
	if m := err.Get("data.message").String(); m != "" {
		return m
	}
	if m := err.Get("message").String(); m != "" {
		return m
	}
	return firstString(err, "name", "type")
}

func parseUnixMilli(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// opencodeBodyFields lifts OpenCode tool inputs (state.input) and terminal
// results (see openCodeResultPaths). The cases mirror reduceOpenCode's tool branch.
func opencodeBodyFields(e gjson.Result) []bodyField {
	if e.Get("type").String() != "message" {
		return nil
	}
	var fields []bodyField
	for _, p := range e.Get("parts").Array() {
		pd := p.Get("data")
		if pd.Get("type").String() != "tool" {
			continue
		}
		state := pd.Get("state")
		in := state.Get("input")
		if f, ok := rawField(in, in.Raw, "application/json", bodyKindInput); ok {
			fields = append(fields, f)
		}
		if body := openCodeResultBody(state); body.Exists() {
			c, media := bodyContent(body)
			if f, ok := rawField(body, c, media, bodyKindResult); ok {
				fields = append(fields, f)
			}
		}
	}
	return fields
}

// locateOpenCode finds OpenCode tool bodies: each tool part's state.input and,
// when the call is terminal, its result (see openCodeResultPaths). It is the
// streaming twin of opencodeBodyFields.
func locateOpenCode(s *lineSource, emit func(BodyLocation) error) error {
	typ, err := s.topType(Key("type"))
	if err != nil || typ != "message" {
		return err
	}
	return WalkArrayElements(s.ctx, []Step{Key("parts")}, []Step{Key("data")}, s.reader(),
		func(_ int, _ ValueSpan, subs map[Step]ValueSpan) error {
			data, ok := subs[Key("data")]
			if !ok {
				return nil
			}
			return s.locateOpenCodePart(data, emit)
		})
}

func (s *lineSource) locateOpenCodePart(data ValueSpan, emit func(BodyLocation) error) error {
	paths := [][]Step{
		{Key("type")},
		{Key("state"), Key("status")},
		{Key("state"), Key("input")},
	}
	firstResult := len(paths)
	for _, p := range openCodeResultPaths {
		paths = append(paths, append([]Step{Key("state")}, p...))
	}
	r := CanonicalBodyReader(s.ctx, s.f, s.base, data, BodyRaw)
	located, err := LocateValues(s.ctx, paths, readerWindows(r))
	if err != nil {
		return err
	}
	spans := make(map[int]ValueSpan, len(located))
	for _, ls := range located {
		sp := ls.Span
		sp.Start += data.Start
		sp.End += data.Start
		spans[ls.PathIndex] = sp
	}
	typeSpan, ok := spans[0]
	if !ok {
		return nil
	}
	bt, err := s.unquoted(typeSpan)
	if err != nil || bt != "tool" {
		return err
	}
	if in, ok := spans[2]; ok && in.End > in.Start {
		loc := BodyLocation{Span: in, Kind: BodyRaw, Media: "application/json"}
		if loc.FilePath, loc.Detail, err = s.inputProjections(in, BodyRaw, "application/json"); err != nil {
			return err
		}
		if err := emit(loc); err != nil {
			return err
		}
	}
	status := ""
	if st, ok := spans[1]; ok {
		status, err = s.unquoted(st)
		if err != nil {
			return err
		}
	}
	if status != "completed" && status != "error" {
		return nil
	}
	for i := firstResult; i < len(paths); i++ {
		out, ok := spans[i]
		if !ok || out.End <= out.Start {
			continue
		}
		loc, ok, err := s.classifyResult(out)
		if err != nil || !ok {
			return err
		}
		return emit(loc)
	}
	return nil
}
