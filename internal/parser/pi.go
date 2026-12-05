package parser

import (
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// reducePi advances a pi session over one raw region. The first line is a session
// header carrying cwd; message lines carry a role (user, assistant, toolResult)
// with typed content blocks (text, thinking, toolCall), a model, and token usage
// on assistant turns. Tool results are back-patched to their call by id.
//
// Usage lines record model spend that no assistant message carries, such as pi's
// own cache warming; they count toward the session's tokens and cost, unattached
// to any message. The one exception is kind "subagent": that run keeps its own
// session file, which is ingested as a session in its own right, so counting the
// parent's copy too would bill the spend twice. Compaction and branch-summary
// lines also carry usage, but without the model that produced it (pi lets
// compaction run on its own configured model), so they stay unpriced rather than
// guessed.
func (r *reducer) reducePi(region []byte, base int64) error {
	return eachLine(region, base, func(line []byte, offset int64) error {
		if !gjson.ValidBytes(line) {
			return nil
		}
		e := gjson.ParseBytes(line)
		typ := e.Get("type").String()
		ts := parseTime(e.Get("timestamp").String())
		r.observe(ts)

		switch typ {
		case "session":
			if cwd := e.Get("cwd").String(); cwd != "" {
				r.d.Cwd = cwd
			}

		case "model_change":
			r.addEvent(EventModelChange, map[string]any{
				"provider": e.Get("provider").String(),
				"model":    e.Get("modelId").String(),
			}, ts)

		case "usage":
			if e.Get("kind").String() != "subagent" {
				model := providerModel(e.Get("provider").String(), e.Get("model").String())
				r.addUsage(piUsage(e.Get("usage"), nil, model, ts, e.Get("id").String()), offset)
			}

		case "thinking_level_change":
			r.addEvent(EventThinkingLevelChange, map[string]any{
				"level": e.Get("thinkingLevel").String(),
			}, ts)

		case "message":
			msg := e.Get("message")
			switch msg.Get("role").String() {
			case "user":
				r.addUser(blockText(msg.Get("content")), ts)

			case "assistant":
				ord := r.nextOrdinal
				r.nextOrdinal++
				model := providerModel(msg.Get("provider").String(), msg.Get("model").String())
				op := MessageOp{Ordinal: ord, Role: RoleAssistant, Model: model, Timestamp: ts}
				var textParts, thinkParts []string
				callIndex := 0
				for _, b := range msg.Get("content").Array() {
					switch b.Get("type").String() {
					case "text":
						textParts = append(textParts, b.Get("text").String())
					case "thinking":
						// pi keeps its thinking in the clear, so the plaintext length is the
						// reasoning weight directly (no encrypted payload to fall back to).
						t := b.Get("thinking").String()
						if t != "" {
							thinkParts = append(thinkParts, t)
						}
						op.ThinkingBytes += len(t)
						op.HasThinking = true
					case "toolCall":
						op.HasToolUse = true
						name := b.Get("name").String()
						tc := ToolCall{
							MessageOrdinal: ord, CallIndex: callIndex,
							ToolName: name, Category: toolCategory(name),
							FilePath: toolFilePath(b.Get("arguments")),
							CallUID:  b.Get("id").String(),
						}
						setToolInput(&tc, b.Get("arguments"), "application/json")
						r.d.ToolCalls = append(r.d.ToolCalls, tc)
						callIndex++
					}
				}
				op.Content = strings.Join(textParts, "\n")
				op.ThinkingText = strings.Join(thinkParts, "\n")
				r.d.Messages = append(r.d.Messages, op)

				if u := msg.Get("usage"); u.Exists() {
					o := ord
					r.addUsage(piUsage(u, &o, op.Model, ts, e.Get("id").String()), offset)
				}

			case "toolResult":
				r.applyResult(msg.Get("toolCallId").String(), msg.Get("content"), msg.Get("isError").Bool())
			}
		}
		return nil
	})
}

// piUsage reads one pi usage object ({input, output, cacheRead, cacheWrite}).
// ordinal is the assistant message it belongs to, or nil for spend no message
// carries.
func piUsage(u gjson.Result, ordinal *int, model string, ts time.Time, id string) Usage {
	return Usage{
		MessageOrdinal: ordinal, Model: model,
		Input:      int(u.Get("input").Int()),
		Output:     int(u.Get("output").Int()),
		CacheWrite: int(u.Get("cacheWrite").Int()),
		CacheRead:  int(u.Get("cacheRead").Int()),
		OccurredAt: ts, DedupKey: id,
	}
}
