package parser

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// reduceGrok advances a Grok CLI session over one raw region. The session file is
// the CLI's updates.jsonl: one ACP session update per line, wrapped as
// {"timestamp":<secs>,"method":...,"params":{"sessionId":...,"update":{...}}}.
// User prompts and assistant output arrive as *_chunk updates (the CLI finalizes
// whole blocks, but the reducer still folds a chunk run so a streamed split would
// parse the same); tool calls arrive as a tool_call line whose result is a later
// tool_call_update carrying a status, back-patched by toolCallId; turn_completed
// closes the turn and carries the turn's token usage per model, which includes the
// spend of each subagent that finished before it. A subagent's own transcript never
// names its parent, so the parent's subagent_spawned updates are the one place the
// relationship exists: they land in Identity.ChildSourceIDs, and the store links the
// claimed children and drops their own usage ledger so the spend counts once.
//
// A background subagent can outlive the turn that spawned it. No turn's usage ever
// includes that one, not even the turn its finish wakes, so the turn_end event lists
// it under unbilled_subagents and the store keeps its ledger (measured on Grok
// 1.0.116; the session total in Grok's own usage.json agrees).
//
// Grok 2 writes no updates.jsonl. The client makes one from the session's database
// (see discover/grok.go), with one difference: Grok 2 counts no subagent in its
// parent's turn, so every subagent's finish comes after its parent's turn_completed.
func (r *reducer) reduceGrok(region []byte, base int64) error {
	return eachLine(region, base, func(line []byte, offset int64) error {
		if !gjson.ValidBytes(line) {
			return nil
		}
		e := gjson.ParseBytes(line)
		u := e.Get("params.update")
		if !u.Exists() {
			return nil
		}
		ts := grokTime(e)
		r.observe(ts)

		kind := u.Get("sessionUpdate").String()
		if kind != "user_message_chunk" {
			r.flushGrokUser()
		}
		switch kind {
		case "user_message_chunk":
			// The prompt's model rides the user chunk's meta and is the sticky model
			// for the turn it opens (assistant chunks carry no model of their own).
			if m := u.Get("_meta.modelId").String(); m != "" {
				r.model = m
			}
			if t := u.Get("content.text").String(); t != "" {
				// The client marks a prompt Grok 2 wrote itself, such as the one that wakes a
				// session when a subagent finishes, and a command the user ran.
				if u.Get("_meta.synthetic").Bool() {
					r.flushGrokUser()
					r.addContext(t, ts)
					return nil
				}
				if len(r.grokUser) == 0 {
					r.grokUserTS = ts
				}
				r.grokUser = append(r.grokUser, t)
			}

		case "agent_thought_chunk":
			// Grok logs its reasoning as plaintext summaries, so the text length is
			// the trace weight; the exact reasoning-token count arrives separately on
			// turn_completed and takes precedence downstream.
			r.ensureAssistant(ts)
			t := u.Get("content.text").String()
			r.addOpenReasoning(t, len(t))

		case "agent_message_chunk":
			r.ensureAssistant(ts)
			r.addOpenContent(u.Get("content.text").String())

		case "tool_call":
			ord := r.ensureAssistant(ts)
			r.open.HasToolUse = true
			name := u.Get("_meta.x\\.ai/tool.name").String()
			if name == "" {
				name = u.Get("title").String()
			}
			tc := ToolCall{
				MessageOrdinal: ord, CallIndex: r.openCalls,
				ToolName: name, Category: toolCategory(name),
				FilePath: toolFilePath(u.Get("rawInput")),
				CallUID:  u.Get("toolCallId").String(),
			}
			setToolInput(&tc, u.Get("rawInput"), "application/json")
			r.d.ToolCalls = append(r.d.ToolCalls, tc)
			r.openCalls++

		case "tool_call_update":
			// Progress updates re-describe the call (kind, title, echoed rawInput)
			// and carry no terminal status; only the update that does resolves the
			// call. Its rawOutput is the result body.
			status := u.Get("status").String()
			if status != "completed" && status != "failed" {
				return nil
			}
			r.applyResult(u.Get("toolCallId").String(), u.Get("rawOutput"), status == "failed")

		case "turn_completed":
			r.closeTurn()
			var anchor *int
			if r.nextOrdinal > 0 {
				ord := r.nextOrdinal - 1
				anchor = &ord
			}
			usage := u.Get("usage")
			models := usage.Get("modelUsage").Map()
			keys := make([]string, 0, len(models))
			for k := range models {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			rows := make([]Usage, 0, len(keys))
			for _, k := range keys {
				mu := models[k]
				// The combined input includes the cached reads and writes; split them
				// out so Input is the uncached remainder, as every agent here reports it.
				total := int(mu.Get("inputTokens").Int())
				cached := int(mu.Get("cachedReadTokens").Int())
				written := int(mu.Get("cacheCreationTokens").Int())
				input := total - cached - written
				if input < 0 {
					input = 0
				}
				row := Usage{
					MessageOrdinal: anchor,
					Model:          grokModelID(k),
					Input:          input,
					Output:         int(mu.Get("outputTokens").Int()),
					CacheWrite:     written, CacheRead: cached,
					Reasoning:  int(mu.Get("reasoningTokens").Int()),
					OccurredAt: ts,
					DedupKey:   u.Get("prompt_id").String() + "/" + k,
				}
				if cost, ok := grokReportedCost(mu); ok {
					row.ReportedCostUSD = grokCostPtr(cost)
				}
				rows = append(rows, row)
			}
			// Provider-reported costUsdTicks (1e-10 USD) wins over the rate table
			// when present. Per-model ticks stay on their row; a top-level total
			// fills only the unpriced remainder so the billed sum is not counted
			// twice.
			grokApplyTopLevelCost(usage, rows)
			for _, row := range rows {
				r.addUsage(row, offset)
			}
			end := map[string]any{
				"duration_ms": usage.Get("apiDurationMs").Int(),
				"model_calls": usage.Get("modelCalls").Int(),
				"stop_reason": u.Get("stop_reason").String(),
			}
			if unbilled := r.grokEndTurn(); len(unbilled) > 0 {
				end["unbilled_subagents"] = unbilled
			}
			r.addEvent(EventTurnEnd, end, ts)

		case "subagent_spawned":
			if child := u.Get("child_session_id").String(); child != "" {
				r.claimChild(child)
				if !slices.Contains(r.grokRunning, child) {
					r.grokRunning = append(r.grokRunning, child)
				}
				r.addEvent(EventSubagentActivity, map[string]any{
					"child_session_id": child,
					"state":            "started",
					"subagent_type":    u.Get("subagent_type").String(),
					"description":      u.Get("description").String(),
					"model":            u.Get("model").String(),
				}, ts)
			}

		case "subagent_finished":
			if child := u.Get("child_session_id").String(); child != "" {
				r.grokRunning = slices.DeleteFunc(r.grokRunning, func(id string) bool { return id == child })
				r.addEvent(EventSubagentActivity, map[string]any{
					"child_session_id": child,
					"state":            u.Get("status").String(),
					"duration_ms":      u.Get("duration_ms").Int(),
					"tokens_used":      u.Get("tokens_used").Int(),
				}, ts)
			}
		}
		return nil
	})
}

// grokEndTurn returns the subagents still running as a turn ends, whose spend the
// turn's usage leaves out, and forgets them: no later turn bills them either.
func (r *reducer) grokEndTurn() []string {
	running := r.grokRunning
	r.grokRunning = nil
	return running
}

// flushGrokUser emits the buffered user message chunks as one user turn. Grok
// streams a prompt as one or more user_message_chunk lines with nothing between
// them, so the buffer folds a consecutive run and any other update flushes it;
// closeTurn also flushes so a prompt the model never answered still lands at
// Finish.
func (r *reducer) flushGrokUser() {
	if len(r.grokUser) == 0 {
		return
	}
	content := strings.Join(r.grokUser, "")
	ts := r.grokUserTS
	r.grokUser, r.grokUserTS = nil, time.Time{}
	r.addUser(content, ts)
}

// grokTime picks the line's timestamp: the params meta's millisecond
// agentTimestampMs when present, else the wrapper's whole-second timestamp.
func grokTime(e gjson.Result) time.Time {
	if ms := e.Get("params._meta.agentTimestampMs").Int(); ms > 0 {
		return time.UnixMilli(ms).UTC()
	}
	if s := e.Get("timestamp").Int(); s > 0 {
		return time.Unix(s, 0).UTC()
	}
	return time.Time{}
}

// grokModelID canonicalizes a usage map's model key. The billing engine reports
// the serving deployment ("grok-4.6-build"); the CLI, its docs, and the pricing
// table all use the bare model ID ("grok-4.6"), which is also what the prompt
// meta stamps on messages, so the suffix is stripped to keep one facet value.
func grokModelID(k string) string {
	return strings.TrimSuffix(k, "-build")
}

// grokTicksPerUSD is the Grok CLI's costUsdTicks scale: 10^10 ticks is one USD.
const grokTicksPerUSD = 10_000_000_000.0

// grokReportedCost converts a usage object's costUsdTicks into USD. Missing,
// null, non-numeric, and negative values are invalid and fall through to the
// rate-table estimate. Zero is a real reported $0.
func grokReportedCost(v gjson.Result) (float64, bool) {
	t := v.Get("costUsdTicks")
	if t.Type != gjson.Number || t.Num < 0 {
		return 0, false
	}
	return grokRoundUSD(t.Num / grokTicksPerUSD), true
}

// grokApplyTopLevelCost assigns a top-level costUsdTicks total across model
// rows that have no per-row ticks. Rows that already carry reported cost keep
// it. If their sum exceeds the top-level total, the payload contradicts itself;
// the missing rows stay unreported and retain the rate-table fallback. Otherwise
// the unassigned remainder is split across them by billed-token share. When every
// unpriced row has zero tokens, the remainder splits evenly so the top-level sum
// is still preserved.
func grokApplyTopLevelCost(usage gjson.Result, rows []Usage) {
	top, ok := grokReportedCost(usage)
	if !ok {
		return
	}
	var assigned float64
	unpriced := make([]int, 0, len(rows))
	for i := range rows {
		if rows[i].ReportedCostUSD != nil {
			assigned += *rows[i].ReportedCostUSD
			continue
		}
		unpriced = append(unpriced, i)
	}
	if len(unpriced) == 0 {
		return
	}
	remainder := top - assigned
	if remainder < 0 {
		return
	}
	shareTotal := 0
	for _, i := range unpriced {
		shareTotal += grokTokenShare(rows[i])
	}
	n := len(unpriced)
	var allocated float64
	for j, i := range unpriced {
		var cost float64
		switch {
		case j == n-1:
			cost = remainder - allocated
			if cost < 0 {
				cost = 0
			}
		case shareTotal > 0:
			cost = remainder * float64(grokTokenShare(rows[i])) / float64(shareTotal)
		default:
			cost = remainder / float64(n)
		}
		rows[i].ReportedCostUSD = grokCostPtr(cost)
		allocated += *rows[i].ReportedCostUSD
	}
}

func grokTokenShare(u Usage) int {
	return u.Input + u.Output + u.CacheWrite + u.CacheRead
}

func grokRoundUSD(v float64) float64 {
	return math.Round(v*1e12) / 1e12
}

func grokCostPtr(v float64) *float64 {
	v = grokRoundUSD(v)
	return &v
}
