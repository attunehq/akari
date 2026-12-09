package parser

import "testing"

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
