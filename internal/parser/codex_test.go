package parser

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"
)

// TestCodexGuardianUsageNotBilledTwice feeds a Codex 0.175.0 rollout whose turn
// requested a Guardian (auto-review) check. Codex records the reviewer's usage on
// the requesting thread as a raw_response_completed event, but the review also
// saves its own subagent rollout, which is where Akari bills it. The parent must
// keep exactly its own token_count usage, and the reviewer's nested model must not
// replace the session model.
func TestCodexGuardianUsageNotBilledTwice(t *testing.T) {
	region := `{"type":"turn_context","timestamp":"2026-12-09T10:00:00Z","payload":{"model":"gpt-6.2-sol"}}` + "\n" +
		`{"type":"response_item","timestamp":"2026-12-09T10:00:01Z","payload":{"role":"assistant","content":[{"type":"output_text","text":"Ran the tests."}]}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-12-09T10:00:02Z","payload":{"type":"raw_response_completed","response_id":"resp_guardian","guardian":{"parent_turn_id":"turn_1","model":"gpt-6-luna","incomplete_error":false},"token_usage":{"input_tokens":9000,"cached_input_tokens":0,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":9300},"usage_metadata":null}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-12-09T10:00:03Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":5000,"cached_input_tokens":2000,"output_tokens":400,"reasoning_output_tokens":50}}}}` + "\n"

	s, err := Parse(AgentCodex, []byte(region))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(s.UsageEvent) != 1 {
		t.Fatalf("usage events = %d, want 1 (token_count only; the Guardian record is billed in its own rollout)", len(s.UsageEvent))
	}
	u := s.UsageEvent[0]
	if u.Model != "gpt-6.2-sol" {
		t.Errorf("usage model = %q, want the session's gpt-6.2-sol, not the reviewer's", u.Model)
	}
	if u.Input != 3000 || u.CacheRead != 2000 || u.Output != 400 {
		t.Errorf("usage = %+v, want the token_count split", u)
	}
}

// codexItem wraps a completed turn item in the rollout line Codex logs it as.
func codexItem(item string) string {
	return `{"type":"event_msg","timestamp":"2026-12-23T10:00:05Z","payload":{"type":"item_completed","thread_id":"t1","turn_id":"turn_1","item":` + item + `,"completed_at_ms":1}}`
}

const (
	codexTestReasoning = `{"type":"response_item","timestamp":"2026-12-23T10:00:01Z","payload":{"type":"reasoning","summary":[],"encrypted_content":"ENCRYPTED"}}`
	codexTestAnswer    = `{"type":"response_item","timestamp":"2026-12-23T10:00:09Z","payload":{"role":"assistant","content":[{"type":"output_text","text":"Done."}]}}`
)

func parseCodexLines(t *testing.T, lines ...string) Session {
	t.Helper()
	s, err := Parse(AgentCodex, []byte(strings.Join(lines, "\n")+"\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

// TestCodexDeliveredPrompts covers prompts that reach a Codex thread as a tool
// output instead of a user message. They belong in the transcript, but no person
// typed them, so they must never count as user prompts.
func TestCodexDeliveredPrompts(t *testing.T) {
	const legacy = `"namespace":"codex_app","name":"create_thread"`
	cases := []struct {
		name, item string
		want       bool
	}{
		{"marked delegation", `{"type":"FunctionCallOutput","id":"o1","name":"assign","kind":"delegation","output":"Check the build."}`, true},
		{"marked automation", `{"type":"FunctionCallOutput","id":"o1","name":"automation_run","kind":"automation","output":"Check the build."}`, true},
		{"unmarked thread tool", `{"type":"FunctionCallOutput","id":"o1",` + legacy + `,"output":"Check the build."}`, true},
		{"marked tool result", `{"type":"FunctionCallOutput","id":"o1",` + legacy + `,"kind":"toolResult","output":"Check the build."}`, false},
		{"unmarked other tool", `{"type":"FunctionCallOutput","id":"o1","name":"assign","output":"Check the build."}`, false},
		{"blank", `{"type":"FunctionCallOutput","id":"o1","name":"assign","kind":"delegation","output":" "}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := parseCodexLines(t, codexItem(c.item), codexTestAnswer)
			var got []string
			for _, m := range s.Messages {
				if m.Role == RoleUser {
					t.Errorf("delivered prompt counted as a user prompt: %q", m.Content)
				}
				if m.Role == RoleContext {
					got = append(got, m.Content)
				}
			}
			if shown := len(got) == 1 && got[0] == "Check the build."; shown != c.want || len(got) > 1 {
				t.Errorf("context turns = %q, want the prompt shown: %v", got, c.want)
			}
		})
	}
}

// TestCodexDeliveredPromptTurns pins that a delivered prompt starts a new assistant
// turn unless it joined one that was already running.
func TestCodexDeliveredPromptTurns(t *testing.T) {
	for _, c := range []struct {
		steer string
		want  int
	}{{"", 2}, {`,"is_steer":true`, 1}} {
		s := parseCodexLines(t, codexTestReasoning,
			codexItem(`{"type":"FunctionCallOutput","id":"o1","name":"assign","kind":"delegation"`+c.steer+`,"output":"Check the build."}`),
			codexTestAnswer)
		turns := 0
		for _, m := range s.Messages {
			if m.Role == RoleAssistant {
				turns++
			}
		}
		if turns != c.want {
			t.Errorf("steer %q: assistant turns = %d, want %d", c.steer, turns, c.want)
		}
	}
}

// TestCodexCompletedItemsMatchEvents feeds the same activity in both rollout
// formats. The paginated format logs a completed item where the older one logged an
// event, and a session must read the same either way.
func TestCodexCompletedItemsMatchEvents(t *testing.T) {
	event := func(payload string) string {
		return `{"type":"event_msg","timestamp":"2026-12-23T10:00:05Z","payload":` + payload + `}`
	}
	const search = `"query":"go 1.27","action":{"type":"search","query":"go 1.27"},"results":[{"type":"text_result","url":"https://go.dev"}]`
	cases := []struct{ name, event, item string }{
		{"web search",
			event(`{"type":"web_search_end","call_id":"c1",` + search + `}`),
			codexItem(`{"type":"Extension","kind":"web.search","id":"c1",` + search + `}`)},
		{"hosted web search",
			event(`{"type":"web_search_end","call_id":"c1",` + search + `}`),
			codexItem(`{"type":"WebSearch","id":"c1",` + search + `}`)},
		{"subagent activity",
			event(`{"type":"sub_agent_activity","event_id":"e1","agent_thread_id":"t2","agent_path":"/root/reviewer","kind":"started"}`),
			codexItem(`{"type":"SubAgentActivity","id":"e1","agent_thread_id":"t2","agent_path":"/root/reviewer","kind":"started"}`)},
		{"reasoning summary",
			event(`{"type":"agent_reasoning","text":"**Reading the docs**"}`),
			codexItem(`{"type":"Reasoning","id":"rs1","summary_text":["**Reading the docs**"],"raw_content":[]}`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			old := parseCodexLines(t, codexTestReasoning, c.event, codexTestAnswer)
			item := parseCodexLines(t, codexTestReasoning, c.item, codexTestAnswer)
			if !reflect.DeepEqual(old, item) {
				t.Errorf("item = %+v\nwant the event's session %+v", item, old)
			}
			if reflect.DeepEqual(item, parseCodexLines(t, codexTestReasoning, codexTestAnswer)) {
				t.Error("the activity left no trace in the session")
			}
		})
	}
}

// TestCodexCompletedMCPCall covers an MCP call logged as a completed item: it creates
// the call when nothing else logged it, keeps a failure, and adds nothing when the
// model's own function_call already recorded the id.
func TestCodexCompletedMCPCall(t *testing.T) {
	const call = `{"type":"McpToolCall","id":"c1","server":"node_repl","tool":"js","arguments":{"code":"1+1"},`
	ok := codexItem(call + `"status":"completed","result":{"content":[{"type":"text","text":"2"}]}}`)
	failed := codexItem(call + `"status":"failed","error":{"message":"boom"}}`)

	for _, c := range []struct{ line, status, body string }{
		{ok, "ok", `{"content":[{"type":"text","text":"2"}]}`},
		{failed, "error", `{"message":"boom"}`},
	} {
		s := parseCodexLines(t, codexTestReasoning, c.line, codexTestAnswer)
		if len(s.ToolCalls) != 1 {
			t.Fatalf("tool calls = %d, want 1", len(s.ToolCalls))
		}
		tc := s.ToolCalls[0]
		if tc.ToolName != "mcp__node_repl__js" || tc.InputJSON != `{"code":"1+1"}` {
			t.Errorf("call = %q %q", tc.ToolName, tc.InputJSON)
		}
		if tc.ResultStatus != c.status || tc.ResultBody != c.body {
			t.Errorf("result = %q %q, want %q %q", tc.ResultStatus, tc.ResultBody, c.status, c.body)
		}
	}

	s := parseCodexLines(t,
		`{"type":"response_item","timestamp":"2026-12-23T10:00:04Z","payload":{"type":"function_call","name":"js","namespace":"mcp__node_repl","arguments":"{}","call_id":"c1"}}`,
		ok, codexTestAnswer)
	if len(s.ToolCalls) != 1 {
		t.Errorf("tool calls = %d, want the function_call alone", len(s.ToolCalls))
	}
}

// TestCodexSearchWithoutResults pins that the nulls the paginated format writes for
// absent fields are not stored as a result.
func TestCodexSearchWithoutResults(t *testing.T) {
	s := parseCodexLines(t, codexItem(`{"type":"Extension","kind":"web.search","id":"c1","query":"docs","action":null,"results":null}`), codexTestAnswer)
	if len(s.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(s.ToolCalls))
	}
	if tc := s.ToolCalls[0]; tc.InputJSON != `{"query":"docs"}` || tc.ResultStatus != "" {
		t.Errorf("call input = %q, status = %q, want the query alone and no result", tc.InputJSON, tc.ResultStatus)
	}
}

// TestCodexCompletedImages checks that a generated image logged as a completed item is
// lifted out of the transcript by the client and recorded once by the server, both when
// it arrives inline (sent by an older client) and when it arrives lifted.
func TestCodexCompletedImages(t *testing.T) {
	img := fakePNGBase64()
	want, err := base64.StdEncoding.DecodeString(img)
	if err != nil {
		t.Fatal(err)
	}
	for name, item := range map[string]string{
		"image tool": `{"type":"Extension","kind":"image_gen.generation","id":"exec-1","status":"completed","result":"` + img + `","savedPath":"/home/ada/kitten.png"}`,
		"core item":  `{"type":"ImageGeneration","id":"ig_1","status":"completed","result":"` + img + `","saved_path":"/home/ada/kitten.png"}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(strings.Join([]string{codexTestReasoning, codexItem(item), codexTestAnswer}, "\n") + "\n")
			lifted, bodies, err := ExtractBodies(AgentCodex, raw, idEncoder{})
			if err != nil {
				t.Fatal(err)
			}
			if len(bodies) != 1 || bodies[0].Kind != bodyKindAttachment || string(bodies[0].Stored) != string(want) {
				t.Fatalf("lifted bodies = %d, want the one decoded image", len(bodies))
			}
			if strings.Contains(string(lifted), img) {
				t.Error("the lifted transcript still carries the image inline")
			}
			for form, transcript := range map[string][]byte{"inline": raw, "lifted": lifted} {
				s, err := Parse(AgentCodex, transcript)
				if err != nil {
					t.Fatal(err)
				}
				if len(s.Attachments) != 1 {
					t.Fatalf("%s: attachments = %d, want 1", form, len(s.Attachments))
				}
				a := s.Attachments[0]
				if a.Filename != "kitten.png" || a.MediaType != "image/png" || a.Bytes != len(want) || a.MessageOrdinal != 0 {
					t.Errorf("%s: attachment = %q %s, %d bytes on message %d", form, a.Filename, a.MediaType, a.Bytes, a.MessageOrdinal)
				}
			}
		})
	}
}
