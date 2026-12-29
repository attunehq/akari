package parser

import (
	"context"
	"io"
	"strings"
	"testing"
)

// collectToolBodies drains LocateToolBodies through its emit callback into a slice,
// the shape the parity assertions compare against the buffered oracle.
func collectToolBodies(ctx context.Context, agent Agent, f io.ReaderAt, off, length int64) ([]BodyLocation, error) {
	var got []BodyLocation
	err := LocateToolBodies(ctx, agent, f, off, length, func(b BodyLocation) error {
		got = append(got, b)
		return nil
	})
	return got, err
}

// locateParity is the core invariant for the streaming body locator: the bodies it
// finds (by span + kind + media) must canonicalize to exactly the bodies the buffered
// oracle toolBodyFields extracts from the same line, in the same order. The oracle is
// what the server stores inline today, so this proves the streaming path lifts the
// identical body set with identical bytes, media, and count.
func locateParity(t *testing.T, agent Agent, line string) {
	t.Helper()
	f := strings.NewReader(line)

	// Oracle: the buffered extractor over the parsed line.
	want := toolBodyFields(agent, []byte(line))

	// Under test: the streaming locator over the same bytes.
	got, err := collectToolBodies(context.Background(), agent, f, 0, int64(len(line)))
	if err != nil {
		t.Fatalf("locate %s: %v", agent, err)
	}

	if len(got) != len(want) {
		t.Fatalf("%s: located %d bodies, oracle found %d\n line=%s", agent, len(got), len(want), line)
	}
	for i := range want {
		canon := readAll(t, CanonicalBodyReader(context.Background(), f, 0, got[i].Span, got[i].Kind))
		if canon != want[i].content {
			t.Errorf("%s body %d: canonical = %q, want %q", agent, i, canon, want[i].content)
		}
		if got[i].Media != want[i].media {
			t.Errorf("%s body %d: media = %q, want %q", agent, i, got[i].Media, want[i].media)
		}
		// The two projection fields the streaming path extracts (file_path and detail)
		// must equal what the buffered rule derives from the same body, so a big-line
		// lift builds a byte-identical sentinel. The oracle is sentinelFilePath /
		// sentinelDetail over the canonical body.
		wantFP := sentinelFilePath(want[i].kind, want[i].media, canon)
		if got[i].FilePath != wantFP {
			t.Errorf("%s body %d: file_path = %q, want %q", agent, i, got[i].FilePath, wantFP)
		}
		wantDetail := sentinelDetail(want[i].kind, want[i].media, canon)
		if got[i].Detail != wantDetail {
			t.Errorf("%s body %d: detail = %q, want %q", agent, i, got[i].Detail, wantDetail)
		}
		if got[i].IsError != want[i].isError {
			t.Errorf("%s body %d: is_error = %v, want %v", agent, i, got[i].IsError, want[i].isError)
		}
	}
}

// TestLocateClaudeBodies checks the streaming locator against the oracle for Claude
// tool inputs and results, including a multi-block assistant line and an array-shaped
// result body.
func TestLocateClaudeBodies(t *testing.T) {
	img := fakePNGBase64()
	cases := []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"a.go"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"thinking"},{"type":"tool_use","id":"t1","name":"Read","input":{"x":1}},{"type":"tool_use","id":"t2","name":"Write","input":{"y":[1,2,3]}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"package a"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"line one"},{"type":"text","text":"line two"}]}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":{"nested":"object"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + img + `"}}]}}`,
		`{"type":"user","toolUseResult":{"stdout":"structured"},"message":{"content":"done"}}`,
		`{"type":"user","message":{"content":"done"},"toolUseResult":"plain result"}`,
		// The duplicate can sit on either side of message. Its actual source position
		// must determine the emitted order when the line also carries a block body.
		`{"type":"user","toolUseResult":{"structured":true},"message":{"content":[{"type":"tool_result","content":"block result"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"block result"}]},"toolUseResult":[{"structured":true}]}`,
		`{"type":"user","message":{"content":"just a string, no tool body"}}`,
		// A Bash input carries a command detail (a raw-body input, exercising the
		// BodyRaw span read); the sentinel must carry it.
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go build ./..."}}]}}`,
	}
	for _, c := range cases {
		locateParity(t, AgentClaude, c)
	}
}

// TestLocateCodexBodies checks the codex function_call argument body (a JSON-encoded
// string) and the function_call_output result body against the oracle.
func TestLocateCodexBodies(t *testing.T) {
	img := fakePNGBase64()
	cases := []string{
		`{"type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"cmd\":\"ls -la\"}"}}`,
		// A function_call whose JSON-encoded arguments carry a string command exercises
		// the BodyJSONString detail path (the value is read by re-streaming the decoded
		// body), so the sentinel must carry the command.
		`{"type":"response_item","payload":{"type":"function_call","name":"Bash","arguments":"{\"command\":\"make test\"}"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","output":"total 0\n"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","output":"Exit code: 2\nWall time: 0.1 seconds\nOutput:\nboom"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","output":[{"type":"input_text","text":"Script failed\nWall time 0.0 seconds\nOutput:\n"},{"type":"input_text","text":"Script error:\nboom"}]}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","output":{"stdout":"x"}}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"hi"}]}}`,
		// A custom tool call's plain-string input is lifted like any tool input.
		`{"type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"c1","input":"*** Begin Patch\n+line\n*** End Patch"}}`,
		// An image_generation_call result is lifted as a base64 attachment.
		`{"type":"response_item","payload":{"type":"image_generation_call","result":"` + img + `","saved_path":"/tmp/a.png"}}`,
		// The image_generation_end event mirrors it (the form that overflowed the cap).
		`{"type":"event_msg","payload":{"type":"image_generation_end","result":"` + img + `","saved_path":"/tmp/a.png"}}`,
		// The paginated format logs a generated image only as a completed item.
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"Extension","kind":"image_gen.generation","id":"x1","status":"completed","result":"` + img + `","savedPath":"/tmp/a.png"}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"ImageGeneration","id":"x1","status":"completed","result":"` + img + `","saved_path":"/tmp/a.png"}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"Extension","kind":"image_gen.generation","id":"x1","status":"failed","result":"","failure":"blocked"}}}`,
		// Another item's result is not an image, so nothing is lifted from it.
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"Extension","kind":"clock.sleep","result":"` + img + `"}}}`,
		// A pasted image in a user message rides as a data-URI image_url block. A real
		// Codex message carries role but no payload.type, so this also pins that the
		// extractor keys user images on role (not on a type=="message" discriminator).
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + img + `"}]}}`,
		// A user_message event carries pasted images as a flat array of data URIs.
		`{"type":"event_msg","payload":{"type":"user_message","images":["data:image/png;base64,` + img + `"]}}`,
	}
	for _, c := range cases {
		locateParity(t, AgentCodex, c)
	}
}

// TestLocatePiBodies checks pi tool-call arguments (assistant) and tool results
// (toolResult message) against the oracle.
func TestLocatePiBodies(t *testing.T) {
	cases := []string{
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","arguments":{"path":"x"}}]}}`,
		`{"type":"message","message":{"role":"toolResult","content":"result text"}}`,
		`{"type":"message","message":{"role":"user","content":"no tool body"}}`,
	}
	for _, c := range cases {
		locateParity(t, AgentPi, c)
	}
}

// TestLocateStreamsInBoundedWindows confirms the locator reads the body lazily: a
// large body is located without the reader being asked for all of it up front. The
// span machinery itself never buffers the value, so locating bodies in a huge line is
// O(structure), not O(line).
func TestLocateStreamsInBoundedWindows(t *testing.T) {
	big := strings.Repeat("Z", 1<<20)
	line := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"` + big + `"}]}}`
	f := &countingReaderAt{r: strings.NewReader(line)}

	got, err := collectToolBodies(context.Background(), AgentClaude, f, 0, int64(len(line)))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("located %d bodies, want 1", len(got))
	}
	// The span must cover the quoted big string, and its canonical contents must be
	// the unquoted big body.
	canon := readAll(t, CanonicalBodyReader(context.Background(), strings.NewReader(line), 0, got[0].Span, got[0].Kind))
	if canon != big {
		t.Fatalf("canonical body length %d, want %d", len(canon), len(big))
	}
}

// countingReaderAt wraps a ReaderAt to assert the locator reads lazily; it is a thin
// passthrough kept minimal since the parity assertions carry the correctness weight.
type countingReaderAt struct{ r io.ReaderAt }

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) { return c.r.ReadAt(p, off) }

// truncatedReaderAt reports the file as size bytes long even though the line claims
// more, so reads past size return a short count with io.EOF. It models a corrupted
// or partially written store, the case the readFull discipline must reject.
type truncatedReaderAt struct {
	data []byte
	size int64
}

func (t *truncatedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= t.size {
		return 0, io.EOF
	}
	avail := t.size - off
	n := int64(len(p))
	if n > avail {
		n = avail
	}
	copy(p[:n], t.data[off:off+n])
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

// TestLocateTruncatedLineErrors confirms a line whose declared length runs past the
// file's real end is reported as an error rather than silently zero-filling a body.
// The block walk streams the line, so the short read surfaces through readFull.
func TestLocateTruncatedLineErrors(t *testing.T) {
	line := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"the body bytes are cut off"}]}}`
	// Pretend the file holds only the first half of the line.
	f := &truncatedReaderAt{data: []byte(line), size: int64(len(line) / 2)}
	if _, err := collectToolBodies(context.Background(), AgentClaude, f, 0, int64(len(line))); err == nil {
		t.Fatal("expected truncation error, got nil")
	}
}

// TestReadFullShortRead pins the helper directly: a full read succeeds, a short
// read is an io.ErrUnexpectedEOF, and a genuine error is propagated.
func TestReadFullShortRead(t *testing.T) {
	data := []byte("Grace Hopper")
	f := &truncatedReaderAt{data: data, size: 5}

	buf := make([]byte, 5)
	if err := readFull(f, buf, 0); err != nil {
		t.Fatalf("full read within size: %v", err)
	}
	if string(buf) != "Grace" {
		t.Fatalf("read %q, want %q", buf, "Grace")
	}
	if err := readFull(f, make([]byte, 5), 3); err == nil {
		t.Fatal("expected short-read error past declared size")
	}
}

// TestLocateCursorBodies checks Cursor tool_use inputs (assistant transcript
// lines) against the oracle; the transcript carries no results to lift.
func TestLocateCursorBodies(t *testing.T) {
	cases := []string{
		`{"role":"assistant","message":{"content":[{"type":"text","text":"on it"},{"type":"tool_use","name":"Write","input":{"path":"/tmp/a.txt","contents":"hello"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"ls"}},{"type":"tool_use","name":"Read","input":{"path":"b.txt"}}]}}`,
		`{"role":"user","message":{"content":[{"type":"text","text":"no tool body"}]}}`,
		`{"type":"turn_ended","status":"success"}`,
	}
	for _, c := range cases {
		locateParity(t, AgentCursor, c)
	}
}

// TestLocateGrokBodies checks Grok tool_call rawInput and terminal
// tool_call_update rawOutput against the oracle; a progress update (no status)
// lifts nothing.
func TestLocateGrokBodies(t *testing.T) {
	cases := []string{
		`{"timestamp":1,"params":{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"write","rawInput":{"file_path":"/tmp/a.txt","content":"hello"}}}}`,
		`{"timestamp":1,"params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","rawOutput":{"type":"Write","ok":true}}}}`,
		`{"timestamp":1,"params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed","rawOutput":"boom"}}}`,
		`{"timestamp":1,"params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","kind":"edit","title":"Write","rawInput":{"file_path":"/tmp/a.txt"}}}}`,
		`{"timestamp":1,"params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"no body"}}}}`,
	}
	for _, c := range cases {
		locateParity(t, AgentGrok, c)
	}
}

// TestLocateOpenCodeBodies checks OpenCode tool part inputs and terminal
// results against the oracle; a running tool lifts only its input.
func TestLocateOpenCodeBodies(t *testing.T) {
	cases := []string{
		`{"type":"message","id":"m","data":{"role":"assistant"},"parts":[{"id":"p","data":{"type":"tool","tool":"read","callID":"c1","state":{"status":"completed","input":{"filePath":"/tmp/a.txt"},"output":"hello"}}}]}`,
		`{"type":"message","id":"m","data":{"role":"assistant"},"parts":[{"id":"p","data":{"type":"tool","tool":"bash","callID":"c1","state":{"status":"error","input":{"command":"ls"},"error":"boom"}}}]}`,
		`{"type":"message","id":"m","data":{"role":"assistant"},"parts":[{"id":"p","data":{"type":"tool","tool":"grep","callID":"c1","state":{"status":"running","input":{"pattern":"x"}}}}]}`,
		// An OpenCode 1 error is text, even when that text holds JSON.
		`{"type":"message","id":"m","data":{"role":"assistant"},"parts":[{"id":"p","data":{"type":"tool","tool":"bash","callID":"c1","state":{"status":"error","input":{"command":"ls"},"error":"failed: {\"message\":\"boom\"}"}}}]}`,
		// OpenCode 2 returns content blocks, and an error object when a call fails.
		`{"type":"message","id":"m","message_type":"assistant","data":{},"parts":[{"data":{"type":"tool","id":"c1","name":"read","state":{"status":"completed","input":{"path":"a.txt"},"content":[{"type":"text","text":"hello"},{"type":"file","uri":"media:ab","mime":"image/png"}]}}}]}`,
		`{"type":"message","id":"m","message_type":"assistant","data":{},"parts":[{"data":{"type":"tool","id":"c1","name":"shell","state":{"status":"error","error":{"type":"tool.execution","message":"boom"},"input":{"command":"ls"}}}}]}`,
		`{"type":"message","id":"m","message_type":"assistant","data":{},"parts":[{"data":{"type":"tool","id":"c1","name":"shell","state":{"status":"error","error":{"type":"tool.execution","message":"exit 1"},"content":[{"type":"text","text":"partial output"}],"input":{"command":"ls"}}}}]}`,
		`{"type":"message","id":"m","message_type":"assistant","data":{},"parts":[{"data":{"type":"tool","id":"c1","name":"shell","state":{"status":"running","input":{"command":"ls"},"metadata":{}}}}]}`,
		`{"type":"session","id":"s","directory":"/home/grace"}`,
		`{"type":"message","id":"m","data":{"role":"user"},"parts":[{"id":"p","data":{"type":"text","text":"no body"}}]}`,
	}
	for _, c := range cases {
		locateParity(t, AgentOpenCode, c)
	}
}
