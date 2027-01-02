package parse

// Epoch is the single version constant for everything derived from a session's
// raw bytes. Each session_raw row stores the epoch its last successful rebuild
// ran at; a session is due for a rebuild whenever that stamp differs from this
// constant (or its bytes moved past the last rebuilt length), so a deploy with
// a bumped Epoch makes the whole corpus due and the parse worker rebuilds it in
// the background. Bump it in the same commit as any change to what a rebuild
// produces: parser or reducer output, a rebuild-derived column, the signal set
// or scoring, prompt classification, or the pricing table (the projection
// carries cost, so a reprice is an output change too). Nothing else needs
// versioning, because nothing derived can stay behind for longer than one
// rebuild.
//
// Why a constant and not a migration: parser behavior lives in the binary, not
// the schema. Parser changes often ship with no database migration at all (PR
// #18, "Lift Codex image payloads to the CAS", was one), so a
// migration-versioned trigger would miss them. The epoch travels with the
// binary, so the signal fires exactly when the code that produces the
// projection changes, migration or not.
//
// The golden-fixtures test (epoch_test.go) is the guardrail that makes the
// Epoch bump impossible to forget: it snapshots the projection for
// representative fixtures and fails, by name, when that output drifts. A bump
// whose change lives outside the reducer (a store-side derived column, a
// scoring change, a reprice) leaves the fixtures unmoved; the bump is
// intentional and stands on its own.
//
// Entries below Epoch 13 predate the rebuild pipeline and describe the old
// incremental machinery (a parse.Version resume marker, a separate reparse
// service, per-table version stamps); they are kept as the history of what each
// epoch's data change was.
//
// Epoch 1 -> 2: introduce session_signals, the per-session derived behavioral signals
// (an outcome classification, a quality score and grade, tool-health counts,
// prompt-hygiene counts, and context-health figures). They are materialized by the settle
// pass as sessions settle and rebuilt on reparse; this one-time Epoch bump backfills the
// table across the existing (already-settled) corpus on first deploy and stamps every row
// at the running quality.Version. session_signals is a new derived table rather than a
// change to the parser's output, so this bump leaves the projection delta byte-for-byte
// identical and the golden fixtures do not move; it stands on its own.
//
// Epoch 2 -> 3: materialize per-message prompt-hygiene facts on the messages row
// (prompt_short, prompt_no_code, prompt_bare_greeting, prompt_digest; see migration
// 0022_prompt_hygiene_facts and the message insert in store/projection.go). They are derived at
// insert so the settle pass aggregates fixed-size columns instead of reading prompt bodies back.
// Migration 0022 adds the columns but, unlike a generated column, cannot backfill them; this bump
// reparses the corpus so every existing message re-inserts through the classifier and the columns
// fill in one pass. The facts are store-side derived columns, not parser output, so the reducer's
// projection delta is byte-for-byte identical and the golden fixtures do not move; the bump is the
// backfill signal and stands on its own.
//
// Epoch 3 -> 4: add a per-tool-call detail (a shell command, a search pattern, a fetched URL, or an
// agent's description) so the UI can show what a call did when it has no file_path. The reparse
// re-derives it from the raw transcript wherever the input body is inline, so an inline-bodied session
// backfills its details in one pass. A session whose inputs were CAS-stripped before this change carries
// no detail on its sentinels, so it keeps an empty detail (the UI degrades for that); re-uploading is the
// only way to fill it. This is a parser output change (the projection delta now carries the field), so it
// pairs with the parse.Version bump and the golden fixtures move.
//
// Epoch 4 -> 5: materialize tool_calls.file_rel_path, the session-relative form of a tool call's
// file_path (see migration 0030_tool_call_rel_path and the tool-call insert in store/projection.go).
// It exists so file churn can aggregate one repo file across the git worktrees it was edited from:
// file_path is absolute and fragments the same file into per-worktree rows, while the relative path
// paired with the project is worktree-invariant. Like the prompt-hygiene facts, migration 0030 adds
// the column but cannot backfill it; this bump reparses the corpus so every existing tool call
// re-inserts through sessionRelPath and the column fills in one pass. The column is a store-side
// derived value, not parser output (the reducer's delta is unchanged), so the projection delta is
// byte-for-byte identical and the golden fixtures do not move; the bump is the backfill signal and
// stands on its own.
//
// Epoch 5 -> 6: materialize messages.duplicate_prompt, the per-user-turn verdict that this prompt
// repeats an earlier eligible prompt's digest (see migration 0031_message_duplicate_prompt and the
// message insert in store/projection.go). It exists so the web transcript reads a stored boolean
// instead of folding a whole-session window on every SSE-driven body refresh. Because the verdict
// depends on the ordered prefix of earlier messages, it can only be filled as messages re-insert in
// order; migration 0031 adds the column but cannot backfill it, so this bump reparses the corpus and
// every existing user turn re-derives its flag in one ordered pass. The flag is a store-side derived
// column, not parser output (the reducer's delta is unchanged), so the projection delta is
// byte-for-byte identical and the golden fixtures do not move; the bump is the backfill signal and
// stands on its own.
//
// Epoch 6 -> 7: materialize the message_turn_usage rollup, one row per (session, message_ordinal)
// holding that turn's summed token classes and cost (see migration 0032_message_turn_usage and the
// usage insert loop in store/projection.go). It exists so the web transcript joins one indexed row
// per message instead of re-grouping the session's whole usage_events table on every SSE-driven body
// refresh. The rollup is accumulated as each surviving usage row inserts; migration 0032 creates the
// table but cannot backfill it, so this bump reparses the corpus and every existing session's usage
// re-folds into its per-turn rows in one pass. The rollup is a store-side fold OF usage_events, not
// parser output (the reducer's delta is unchanged), so the projection delta is byte-for-byte identical
// and the golden fixtures do not move; the bump is the backfill signal and stands on its own.
//
// Epoch 7 -> 8: reclassify a Codex session's injected framing (the AGENTS.md project
// instructions and the environment_context block prepended before the first prompt, and
// re-injected after a compaction) from the user role to the "context" role (see
// internal/parser/codex.go isCodexContext and parser.RoleContext). Before this change the
// framing was the session's first user message, so it became the session title everywhere,
// inflated user_message_count, and was judged as the opening human prompt by prompt hygiene.
// Re-roling it drops it from every role='user' reader for free (the title lateral, the count,
// the hygiene aggregate) and moves it into the transcript's own Context section. This is a
// parser output change (a message row's role differs), so it pairs with the parse.Version bump
// and the golden fixtures move. The reparse also re-derives session_signals at the running
// quality.Version, so the shifted prompt-hygiene grades (the opener is now the real prompt) roll
// out in the same pass.
//
// Epoch 8 -> 9: add the model_fallbacks projection row and the sessions.model_fallback_count rollup
// (see migration 0034_model_fallbacks and the fallback upsert in store/projection.go). A model fallback
// is a Claude Fable turn the safety classifier declined and re-served on a lower model, detected only
// from the transcript's explicit markers (a "fallback" content block, a usage.iterations
// "fallback_message" entry, or a "model_refusal_fallback" system entry), never from a bare model-string
// change. Like Epoch 8 this is a genuine parser output change: the reducer emits a new op type, so the
// projection delta carries new rows and the golden fixtures move. It pairs with the parse.Version bump,
// and the reparse it forces detects fallbacks across the already-ingested corpus in one pass, folding
// model_fallback_count from the surviving inserts on each session.
//
// Epoch 9 -> 10: price claude-sonnet-5 (Sonnet 5 at the standard $3/$15 Sonnet rate; see
// internal/pricing). Sonnet 5 usage was unknown to the pricing table before, so its usage_events rows
// carry a NULL per-row cost and its sessions read cost_incomplete. This bump reparses the corpus so
// every Sonnet 5 usage row re-prices through pricing.Cost in one pass, and pairs with the
// pricing.Version 1 -> 2 bump that re-prices the per-session cache-savings rollup. It is a pricing
// change, not a reducer-shape change, and no golden fixture uses Sonnet 5, so the projection delta for
// the fixtures is byte-for-byte identical and the golden snapshots do not move; the bump is the reprice
// signal and stands on its own.
//
// Epoch 10 -> 11: give claude-sonnet-5 its two-window introductory rate ($2/$10 per MTok through
// 2026-08-31, $3/$15 after; see internal/pricing). pricing.Cost now selects the date-effective window
// at each usage row's OccurredAt, so a Sonnet 5 row logged inside the intro window prices cheaper than
// the flat $3/$15 the previous epoch stored. This bump reparses the corpus so every Sonnet 5 usage row
// re-prices from the window in effect when it occurred, and pairs with the pricing.Version 2 -> 3 bump
// that re-prices the per-session cache-savings rollup at the windowed rates. Like Epoch 10 it is a
// pricing change, not a reducer-shape change, and no golden fixture uses Sonnet 5, so the projection
// delta for the fixtures is byte-for-byte identical and the golden snapshots do not move; the bump is
// the reprice signal and stands on its own.
//
// Epoch 11 -> 12: record the reasoning-trace weight per assistant turn (messages.thinking_bytes; see
// parser.Message.ThinkingBytes and migration 0041). This is the data source for the observed-thinking
// signal: how much a session's model actually deliberated, ranked per model at read time. It is measured
// from the reasoning the agents already log, but current Claude Code and Codex ship that reasoning
// encrypted (Claude a "signature", Codex an "encrypted_content" blob) and drop the plaintext, so the
// weight is the plaintext length where it survives and the encrypted payload length where it does not
// (which tracks the hidden reasoning volume at r=0.97 for Claude, r=0.997 for Codex). The reducer now
// emits ThinkingBytes on every assistant turn and sets HasThinking on the presence of a reasoning block
// rather than on non-empty text, so a redacted turn reads as thinking where before it read as none. That
// flips has_thinking true on the bulk of the real corpus and adds a message field, a genuine parser
// output change, so it moves the golden fixtures. Because thinking_bytes is a plain column the parser
// fills (not a generated one), the reparse this forces is what populates it across the already-ingested
// corpus; the reparse also re-derives session_signals at the running quality.Version, so the new
// observed-thinking scalars materialize in the same pass.
//
// Epoch 12 -> 13: the rebuild pipeline. Parsing becomes rebuild-on-dirty (see docs/DESIGN.md
// "Server-side parsing pipeline"): a background worker refolds a session's whole projection from
// byte zero whenever its bytes or this epoch move, and the incremental machinery goes away
// (parse.Version, serialized reducer state, the reparse service, and the quality.Version /
// quality.PromptFactsVersion / pricing.Version stamps all collapse into this one constant). Two
// output changes ride the same bump. First, the Claude reducer now folds the content-block lines
// that share one API message.id into a single assistant turn, so a messages row is one semantic
// turn for every agent, has_tool_use and thinking land on the turn that produced them, and the
// per-turn usage rollup keys one row per API response; this fixes the observed-thinking turn
// denominator (issue #98) and moves the golden fixtures. Second, usage dedup, tool-result
// patching, fallback merging, prompt facts, and the rollups are now computed by the rebuild's
// in-memory fold over complete information rather than by ON CONFLICT arithmetic; the fold is
// value-identical for well-formed transcripts, and migration 0042 makes every session read as due
// (parser_epoch DEFAULT 0), so the first boot rebuilds the corpus into the new shape.
//
// Epoch 13 -> 14: make tool-result-only user lines transparent to the Claude turn
// fold. A response with parallel tool calls logs each call's result between its own
// tool_use lines, and Epoch 13's fold treated any user line as ending the response,
// so the second and later calls of such a response landed as bare assistant rows
// with no usage attached. The fold now closes a turn only on a real user message or
// a different message.id, so every tool_use of one response folds into its one row.
// A parser output change: the golden fixtures move (the fixture carries the
// interleaved shape), and the rebuild re-folds the corpus.
//
// Epoch 14 -> 15: the insights rollup tables (migration 0048; see
// internal/server/store/rollups.go). rebuildTx now derives five per-session rollups
// (session_usage_daily, session_tool_rollup, session_file_churn, session_turns,
// session_activity_hourly) from the projection rows it writes, inside the same
// transaction, and the insights reads move onto them. The reducer's output is unchanged
// and the migration backfills the corpus from the existing projection, so nothing visible
// depends on the reparse this bump forces; the bump exists for the rolling-deploy race. An
// epoch-14 binary running beside this one rebuilds sessions without writing rollup rows,
// and nothing would ever mark such a session due again: with the bump, whatever the old
// binary rebuilt stays due (it stamps epoch 14) until a new binary re-derives it, so the
// rollups converge on every session regardless of deploy interleaving. Also the rule going
// forward: changing a rollup derivation is a rebuild-derived-output change and takes a
// bump, exactly like a reducer or scoring change.
//
// Epoch 15 -> 16: price the GPT-5.6 family (gpt-5.6-sol, gpt-5.6-terra,
// gpt-5.6-luna, and the gpt-5.6 alias that routes to sol; see internal/pricing).
// GPT-5.6 usage was unknown to the pricing table before, so its usage_events rows
// carry a NULL per-row cost and its sessions read cost_incomplete. This bump
// rebuilds the corpus so every GPT-5.6 usage row re-prices through pricing.Cost in
// one pass. It is a pricing change, not a reducer-shape change, and no golden
// fixture uses a GPT-5.6 model, so the projection delta for the fixtures is
// byte-for-byte identical and the golden snapshots do not move; the bump is the
// reprice signal and stands on its own.
//
// Epoch 16 -> 17: decode unpaired JSON UTF-16 surrogates in client-streamed
// tool bodies as U+FFFD, matching gjson's canonical string projection. The
// prior decoder emitted invalid WTF-8 for a lone surrogate and dropped a
// trailing high surrogate entirely. This is a parser output correction and
// therefore carries the required epoch marker, but a server rebuild cannot
// recover body bytes already replaced by the old CAS sentinel. An upgraded
// client's next sync detects the transformed-prefix mismatch, resets, and
// reuploads the corrected transcript; a session never synced again retains its
// old body. The golden fixtures contain no unpaired surrogates and stay fixed.
//
// Epoch 17 -> 18: classify the first of two consecutive opening Codex user
// turns as context. Codex now sometimes prepends blocks such as
// <recommended_plugins> before AGENTS.md, so the earlier marker-prefix test
// misses injected framing and stores it as a human prompt. The structural rule
// restores the Context section, title, user-message count, and prompt-hygiene
// inputs without coupling Akari to each new injected block. Marker matching now
// recognizes recommended_plugins and requires two distinct known markers
// anywhere in the turn, which also handles reordered framing without accepting
// a prompt that quotes one marker. Rebuilding the corpus updates affected
// message roles and their derived session data.
//
// Epoch 18 -> 19: represent unknown model prices as zero throughout the
// projection and remove pricing-completeness state. Analytics now identifies
// unknown models solely by zero cost and folds them into Other. Rebuilding the
// corpus replaces historical NULL usage costs and refreshes every derived cost
// rollup under the same best-effort estimate rule.
// Epoch 19 -> 20: capture the transcript data the reducers previously dropped.
// One bump carries the set because every piece is parser output and the rebuild
// fills them all in one pass:
//   - System prompts and injected instructions become message rows. Codex's
//     session_meta base_instructions is a RoleSystem turn, its turn_context
//     developer instructions and world_state AGENTS.md are RoleContext turns
//     (deduped on change), and Claude's isMeta user lines, instruction-bearing
//     attachment entries, and post-compaction summaries are RoleContext turns.
//     Reclassifying Claude's isMeta lines also stops skill bodies from counting
//     as user prompts (title, user_message_count, prompt hygiene), the same
//     correction Epoch 8 made for Codex framing.
//   - Codex reasoning summaries stream as agent_reasoning events while current
//     builds encrypt the reasoning items; the reducer now keeps the event text
//     when the items carried no plaintext, so ThinkingText survives again.
//   - Codex token_count's cache_write_input_tokens joins the usage split (input
//     = total - cached - written), paired with nonzero GPT-5.6 CacheWrite rates
//     in the pricing table (issue #126); zero on the whole observed corpus, so
//     no historical cost moves.
//   - Claude pasted images (user image blocks) become attachments; the client
//     lifts them to the CAS like Codex images.
//   - The structured toolUseResult is lifted to the CAS and referenced from the
//     tool call (struct_sha256) beside the flattened text result.
//   - Tool calls carry Claude's attribution (agent, skill, plugin); sessions
//     carry transcript-declared identity (custom title, slug, permission mode,
//     reasoning effort, subagent name, PR link) and Codex's parent_thread_id,
//     which the rebuild writes to parent_source_id so Codex subagent sessions
//     finally link to their parents (migration 0053 generalizes linking onto
//     that column).
//   - A new session_events projection table records compactions (with Claude's
//     token figures), turn telemetry, aborts, API errors, stop-hook summaries,
//     subagent lifecycle events, and pi model/thinking-level changes.
//
// Parser output changes throughout, so the golden fixtures move and the rebuild
// re-derives the corpus, including signals, at the running scoring. Bodies the
// old client transform never lifted (Claude images, toolUseResult) fill only as
// sessions re-sync, exactly like Epoch 17's surrogate fix.
// Epoch 20 -> 21: price claude-opus-5 (Opus 5 at the current $5/$25 Opus rate;
// see internal/pricing). Opus 5 usage was unknown to the pricing table before, so
// its usage_events rows carry a zero per-row cost and its sessions read as
// unpriced. This bump rebuilds the corpus so every Opus 5 usage row re-prices
// through pricing.Cost in one pass. It is a pricing change, not a reducer-shape
// change, and no golden fixture uses Opus 5, so the projection delta for the
// fixtures is byte-for-byte identical and the golden snapshots do not move; the
// bump is the reprice signal and stands on its own.
//
// Epoch 21 -> 22: add the Cursor CLI and Grok CLI session formats, and widen the
// file-path projection every agent shares. Two changes to existing data ride the
// bump:
//   - The pricing table gains grok-4.6 and grok-4.5 (rates derived from the Grok
//     CLI's own per-turn cost telemetry; see internal/pricing), so any usage rows
//     already carrying those models re-price from zero.
//   - Tool inputs now project a top-level "path" key as the call's FilePath when
//     "file_path" is absent (Cursor's spelling; filePathKeys in the parser), in
//     the reducers and both sentinel writers together, so lifted and inline lines
//     keep agreeing. Sessions whose tool inputs use "path" gain a FilePath on
//     rebuild.
//   - Grok subagent transcripts ingest as linked child sessions. The parent's
//     subagent_spawned updates land as subagent_activity events and as
//     Identity.ChildSourceIDs (sessions.subagent_source_ids), which link the
//     child (its own transcript never names its parent) and suppress the
//     child's usage ledger in the rebuild: the parent's turn_completed usage
//     already aggregates the child's spend, so the child's rows would count the
//     tokens twice (see store.RebuildSession).
//
// New-agent parsing itself touches no existing projection; the claude and codex
// goldens are byte-for-byte identical, and the new cursor and grok fixtures join
// the snapshot set.
//
// Epoch 22 -> 23: add the OpenCode session format. The client materializes
// OpenCode's SQLite store (~/.local/share/opencode/opencode.db) into JSONL; the
// reducer reads that transcript. Tool inputs now also project a top-level
// "filePath" key (OpenCode's spelling) when "file_path" and "path" are absent.
// New-agent parsing itself touches no existing projection; the claude, codex,
// cursor, and grok goldens stay byte-for-byte identical, and the new opencode
// fixture joins the snapshot set. OpenCode's per-turn reasoning-token count is
// used directly (like Codex and Grok); the 4.0 plaintext bytes-per-token factor
// is only a fallback.
//
// Epoch 23 -> 24: derive Codex tool-result error status from the exec output
// banner instead of hardcoding ok. Nonzero exit markers and command timeouts
// now land as errors. Bannerless results keep status ok.
//
// Epoch 24 -> 25: preserve Codex error status through the client CAS transform
// and recognize code-mode failures. Buffered and streaming transforms use the
// same banner rule. Existing sentinels remain ok until a current client syncs
// the source transcript again.
//
// Epoch 25 -> 26: preserve the provider in pi and OpenCode model identities and
// price current shared coding models by their exact provider route. Existing pi
// and OpenCode projections rebuild from ambiguous model slugs such as
// "grok-4.6" to qualified identities such as "opencode/grok-4.6". The pricing
// table adds provider-specific GPT 5.6 routes, GPT-5.3 Codex Spark, GLM 5.2,
// GLM 5.3, GLM 5.3 Flash, DeepSeek V4, Kimi K3, MiniMax M2.7, Gemini 3.7 Flash,
// and Qwen3.8 routes. pi cache reads and writes now reach pricing. OpenCode's
// separately reported reasoning tokens now price at each route's reasoning rate.
//
// Epoch 26 -> 27: apply OpenAI's July 30 GPT-5.6 Luna and Terra price reductions
// and its August 21 Sol price reduction. Date-effective windows preserve launch
// pricing for earlier usage. Rebuilding the corpus re-prices usage events and
// refreshes every derived cost rollup.
//
// Epoch 27 -> 28: prefer Grok provider-reported costUsdTicks over the rate-table
// estimate when a turn_completed usage payload carries a non-negative tick count
// (issue #225). The compiled grok-4.6/4.5 rates remain the fallback for turns
// that omit ticks. Per-model ticks win when present; a top-level total allocates
// any unassigned remainder across unreported model rows by token share. If
// explicit rows already exceed that total, missing rows retain the rate-table
// fallback.
//
// Persist cost source separately from the numeric amount so provider-reported
// free usage remains distinct from an unknown price. Persist the exact catalog
// decision that controls whether each model identifier may appear on public user
// and project overviews. This adds fields to every usage golden; the Grok golden
// also moves because fixture ticks were already in the raw JSON and previously
// discarded.
// Epoch 28 -> 29: fold provider-reported usage into the rebuild. A vendor account
// API can report the model, tokens, and cost a transcript never recorded, and the
// rebuild is now the writer that moves those rows into the session's ledger
// (store.RebuildSession reads provider_usage_events beside the raw bytes; migration
// 0060). Cursor is the only such vendor: its transcript carries no model, no token
// counts, and no cost, so every Cursor session previously priced at zero and
// reported no model anywhere.
//
// The rows land with a NULL message ordinal, because a Cursor billing event covers
// a whole agent run rather than one model response and there is no turn to attribute
// it to. Folding them here rather than writing usage_events directly is what keeps
// every session-keyed invariant intact: sessions.total_*, message_turn_usage, and
// session_usage_daily are all summed from the one row set the rebuild writes, so
// they equal the ledger by construction for these sessions exactly as they do for
// parsed ones.
//
// Context health reads only transcript-derived usage, selected by the negative
// sentinel offset provider rows carry. A run-total billing row is not the size of
// any context window that ever existed, so folding one in would report a peak of
// tens of millions of tokens and invent resets between whole runs, on bands that
// sit on an absolute token scale. That changes stored signal output, which is the
// other half of this bump.
//
// This is a rebuild-output change, so it takes the bump, but the golden fixtures
// carry no provider usage and do not move; the bump makes the corpus re-fold so
// already-collected events reach sessions ingested before this change and so
// already-graded sessions re-grade without a provider row skewing their context.
//
// Epoch 29 -> 30: price claude-fable-5-1 and claude-mythos-5-1 (both at Fable 5's
// $10/$50 with a $12.50 cache write, but a $0.25 cache read: the 5.1 pair is the
// only Anthropic model priced at 0.025x input on cache hits rather than 0.1x; see
// internal/pricing). Both were unknown to the pricing table before, so their usage
// events carry a zero cost and read as unpriced, and their identifiers folded into
// Other on public overviews. This bump rebuilds the corpus so every 5.1 usage row
// re-prices through pricing.Cost and its per-session cache-savings rollup re-folds
// at the lower read rate in one pass. It is a pricing change, not a reducer-shape
// change, and no golden fixture uses a 5.1 model, so the projection delta for the
// fixtures is byte-for-byte identical and the golden snapshots do not move; the
// bump is the reprice signal and stands on its own.
//
// Epoch 30 -> 31: drop claude-sonnet-5's second rate window. The $2/$10 rate was
// announced as introductory through 2026-08-31, and Epoch 11 encoded the scheduled
// 2026-09-01 revert to $3/$15 as a dated window; Anthropic has since cancelled that
// increase and made $2/$10 the standard price, so the window would have overpriced
// every Sonnet 5 token from 2026-09-01 by 50%. The model is now a single flat
// window and Epoch 11's second window is gone, which also re-prices the Sonnet 5
// usage this epoch's own deploy window may already have stored at the sticker rate.
// A pricing change, not a reducer-shape change, and no golden fixture uses Sonnet 5,
// so the fixtures do not move; the bump is the reprice signal and stands on its own.
//
// Epoch 31 -> 32: price GPT-6 Astra and allow its released identifier on public
// overviews. Rebuild existing sessions to replace unknown costs and recompute
// cache savings. Existing golden fixtures do not use Astra, so they are unchanged.
//
// Epoch 32 -> 33: price Claude Opus 5.5, GPT-6 Sol and Luna, and Grok 4.7 at
// their published standard rates and allow their released identifiers on public
// overviews. Rebuild existing sessions to replace unknown costs and recompute
// cache savings. Existing golden fixtures use none of these models and are unchanged.
//
// Epoch 33 -> 34: price Claude Sonnet 5.5 and GPT-6.1 Sol at their published
// standard rates and allow their released identifiers on public overviews.
// Rebuild existing sessions to replace unknown costs and recompute cache savings.
// Existing golden fixtures use neither model and are unchanged.
//
// Epoch 34 -> 35: price Claude Fable 5.2, Mythos 5.2, and Haiku 5.5, and GPT-6.1
// Terra, GPT-6.2 Astra, and GPT-6.2 Sol at their published standard rates, and
// allow their released identifiers on public overviews. Correct Claude Sonnet
// 5.5's cache read from $0.20 to the published $0.10. Rebuild existing sessions
// to replace unknown costs, reprice Sonnet 5.5 cache reads, and recompute cache
// savings. Existing golden fixtures use none of these models and are unchanged.
//
// Epoch 35 -> 36: a Codex interrupt marker is context, not a human prompt. On an
// interrupt Codex records a user-role message beginning "<turn_aborted>" (its
// default multi-agent mode; the multi-agent v2 mode writes it as a developer
// message, which the reducer already drops). The reducer took it for a prompt, so
// each interrupt added a user turn and a repeat of the same text to the user count
// and prompt hygiene, and an interrupt before the first response tripped the
// opening-pair rule, demoting the real first prompt to context and taking the
// session title. The marker now lands as a context turn ahead of that rule. The
// codex golden fixture gains the marker beside its turn_aborted event, so its
// snapshot moves. Rebuild existing Codex sessions to restore their prompts,
// titles, and prompt-hygiene signals.
//
// Epoch 36 -> 37: price the GPT-5.1 and GPT-5.2 generations (gpt-5.1,
// gpt-5.1-codex, gpt-5.1-codex-max, gpt-5.1-codex-mini, gpt-5.2, gpt-5.2-codex,
// gpt-5.2-pro) and Grok Build 0.1 at their published standard rates, and allow
// those released identifiers on public overviews. Codex sessions on these models
// were priced at zero. Rebuild existing sessions to replace unknown costs and
// recompute cache savings. Existing golden fixtures use none of these models and
// are unchanged.
//
// Epoch 37 -> 38: price long-context requests at their published tier (issue
// #215). A tier prices the whole request once its prompt (uncached input plus cache
// reads plus cache writes) passes a per-model cutoff: GPT-5.6 Sol, the gpt-5.6
// alias, Terra, and Luna over 272,000 tokens in their post-reprice windows, and
// Claude Haiku 5.5 over 100,000. Each usage event now records the tier it paid
// (usage_events.long_context, migration 0061), and session_usage_daily groups by
// it, so the cache-savings trend stays on the daily rollup and prices each tier at
// its own rate. Rebuild existing sessions to reprice long requests, stamp every
// event's tier, and re-derive the daily rollup and cache savings. The golden
// fixtures carry no long request, so only the new LongContext field (false on
// every usage row) moves their snapshots.
//
// Epoch 38 -> 39: price Z.AI's GLM-5.3-FlashX (zai/glm-5.3-flashx and
// openrouter/z-ai/glm-5.3-flashx) at its published $0.37/$1.25 rate with $0.075
// cached input, and allow the released identifier on public overviews. OpenCode
// and pi sessions on it were priced at zero. Rebuild existing sessions to replace
// unknown costs and recompute cache savings. Existing golden fixtures use neither
// model and are unchanged.
//
// Epoch 39 -> 40: price OpenAI's published long-context tier for GPT-6, 6.1, and
// 6.2 (Astra, Sol, Terra, Luna), GPT-5.5, GPT-5.4, and their -pro tiers, bare and
// openai/-qualified. A prompt over 272,000 tokens prices the whole request at 2x
// input and cache rates and 1.5x output, from each model's launch. Long requests
// on these models were priced at the short rate. Rebuild existing sessions to
// reprice them and stamp their tier. Golden fixtures carry no long request on
// these models and are unchanged.
//
// Epoch 40 -> 41: price OpenAI's own API route (openai/<model>, as OpenCode and pi
// record it) for every OpenAI model, not only GPT-5.6 and GPT-6. openai/ now falls
// back to the unqualified list price, so openai/gpt-5.5, openai/gpt-5.4, and the
// older GPT-5 models stop pricing at zero. Rebuild existing sessions to replace
// unknown costs and recompute cache savings. Golden fixtures use none of these
// routes and are unchanged.
//
// Epoch 41 -> 42: price xAI's Grok 4.3 and Grok 4.20 models and Z.AI's GLM-5.1,
// GLM-5, and paid GLM-4.x text models at their published rates. Sessions on them
// were priced at zero. Rebuild existing sessions to replace unknown costs and
// recompute cache savings. Golden fixtures use none of these models and are
// unchanged.
//
// Epoch 42 -> 43: price OpenAI's gpt-5-pro, GPT-4.1, GPT-4.1 mini, GPT-4o, GPT-4o
// mini, o3, and o3-pro at their published rates, bare, dated, and
// openai/-qualified. Sessions on them were priced at zero. Rebuild existing
// sessions to replace unknown costs and recompute cache savings. Golden fixtures
// use none of these models and are unchanged.
//
// Epoch 43 -> 44: GPT-5.6 Sol's promotional price ended. From December 1, 2026,
// gpt-5.6-sol, the gpt-5.6 alias, and their openai/ routes price at the $5/$30
// launch rate again, with the 272K long-context tier. Rebuild existing sessions
// so usage since the boundary stops pricing at the promotional rate. Golden
// fixtures predate the boundary and are unchanged.
//
// Epoch 44 -> 45: price OpenAI's security-research models (gpt-6-cyber,
// gpt-5.6-cyber, gpt-5.5-cyber-preview) and Z.AI's GLM-5.4 at their published
// rates. Sessions on them were priced at zero. Rebuild existing sessions to
// replace unknown costs and recompute cache savings. Golden fixtures use none of
// these models and are unchanged.
//
// Epoch 45 -> 46: price Anthropic's 1-hour cache writes at their published 2x
// input rate instead of the 5-minute write's 1.25x. Claude Code requests the
// 1-hour cache and records the split per request (usage.cache_creation), so the
// Claude reducer now carries the 1-hour share of each event's writes
// (usage_events.cache_write_1h_tokens, migration 0062), session_usage_daily sums
// it, and cost and cache savings price that share at the 1-hour rate. Rebuild
// existing sessions to reprice 1-hour writes and re-derive the daily rollup and
// cache savings. The golden fixtures record no 1-hour split, so only the new
// CacheWrite1h field (zero on every usage row) moves their snapshots.
//
// Epoch 46 -> 47: bring the OpenCode Zen (opencode/) rows up to Zen's published
// price list. Price Zen's full token-billed lineup (Claude, GPT-5 through 6.2,
// Gemini, Kimi, Qwen, GLM-5.3, MiniMax, Grok, Muse), which priced at zero; move
// GPT-5.6 Sol and Terra to Zen's current rates from 2026-12-02; add Zen's
// long-context tiers and the Gemini Flash promotion windows; and correct
// DeepSeek V4 Pro's output rate ($3.48, a transposed $3.84). Rebuild existing
// sessions to reprice them. The golden OpenCode fixture's Grok 4.6 turns sit
// below the new 200K tier and are unchanged.
//
// Epoch 47 -> 48: price OpenCode Zen's Kimi K2.5 and K2.6 (opencode/kimi-k2.5,
// opencode/kimi-k2.6), which Zen still sells and which priced at zero. Rebuild
// existing sessions to reprice them. No golden fixture uses either model.
//
// Epoch 48 -> 49: price Anthropic's fast mode. Claude Code records each
// request's speed (usage.speed, "fast" or "standard"); the Claude reducer now
// carries it (usage_events.fast_mode, migration 0063), session_usage_daily groups
// by it, and cost and cache savings price a fast request at its model's fast
// rate (Fable 5.2, Mythos 5.2, Opus 5.5, Opus 5) for the whole request, cache
// columns included. Rebuild existing sessions to reprice fast requests and
// re-derive the daily rollup and cache savings. The golden fixtures record no
// fast request, so only the new FastMode field (false on every usage row) moves
// their snapshots.
//
// Epoch 49 -> 50: count pi's "usage" lines, the spend no assistant message
// carries (pi's own cache warming, or an extension's), as usage rows unattached
// to any message; kind "subagent" stays out because its child session is ingested
// on its own. Rebuild existing pi sessions to add that spend. No golden fixture
// is a pi session.
//
// Epoch 50 -> 51: correct OpenRouter's GPT-5.6 and MiniMax M2.7 estimates.
// openrouter/openai/gpt-5.6-sol priced at the half-price flex endpoint ($2/$10)
// and now follows OpenAI's list-price windows like Terra and Luna, which gain
// their pre-reprice launch windows; openrouter/minimax/minimax-m2.7 moves to
// Groq's $0.60/$1.80 from 2026-12-05. Rebuild existing sessions to reprice them.
// No golden fixture uses an OpenRouter model.
//
// Epoch 51 -> 52: price GLM-5.3-FlashX-Legal (zai/ and openrouter/z-ai/) at
// FlashX's rate, add OpenRouter's qwen3.8-max-0902 snapshot name, and correct
// openrouter/google/gemini-3.7-flash from the flex endpoints' half price to the
// standard $0.75/$3.75. Rebuild existing sessions to reprice them. No golden
// fixture uses these models.
//
// Epoch 52 -> 53: price OpenCode Zen's new DeepSeek V4.1 Flash Ultra Fast
// (opencode/deepseek-v4.1-flash-ultra-fast) at $1.20/$4.80 with $0.024 cached
// input. Rebuild existing sessions so any already reported get a cost. No golden
// fixture uses this model.
//
// Epoch 53 -> 54: price OpenCode Zen's Amazon Ergo 1.0 (opencode/amazon-ergo-1.0)
// at $1.10/$3.30 with $0.033 cached input and $1.375 cache writes. Rebuild
// existing sessions so any already reported get a cost. No golden fixture uses
// this model.
//
// Epoch 54 -> 55: price OpenCode Zen's Qwen3.8 Omni Flash
// (opencode/qwen3.8-omni-flash) at $0.113/$0.382 with $0.014 cached input and
// $0.113 cache writes. Rebuild existing sessions so any already reported get a
// cost. No golden fixture uses this model.
//
// Epoch 55 -> 56: price Google's own Gemini routes at Google's Gemini API list
// prices: google/ (Gemini API key, OpenCode and pi) for Gemini 4 Argon, Carbon,
// Neon, Hydrogen and Gemini 3.5 Flash-Lite, and the Google AI plan sign-ins
// google-ai-plan/ (OpenCode) and google-ai-ultra/ (pi) for the four models they
// serve. Rebuild existing sessions so any already reported get a cost. No golden
// fixture uses these models.
//
// Epoch 56 -> 57: price OpenRouter rows at the model maker's own endpoint there.
// openrouter/z-ai/glm-5.2 moves to Z.AI's $1.40/$4.40 with $0.26 cached input,
// openrouter/qwen/qwen3.8-flash to Alibaba's default $0.113/$0.382 with $0.014
// cached input and $0.177 cache writes, and the GPT-5.6 Sol/Terra/Luna and
// Grok 4.6 rows gain the long-context tiers OpenAI and xAI charge there. Rebuild
// so past sessions on these routes are re-costed. No golden fixture uses them.
//
// Epoch 57 -> 58: give Google's own Gemini routes their dated windows. Gemini 4
// Carbon (google/, google-ai-plan/, google-ai-ultra/) was $2/$10 with $0.10
// cached input through 2026-11-30 and $4/$20 after; google/gemini-3.6-flash,
// -3.7-flash and -3.8-flash are $0.75/$3.75 through 2026 and $1.50/$7.50 from
// 2027-01-01. Price google/gemini-3.1-pro-preview (and -customtools, with a tier
// over 200K prompt tokens), gemini-3-flash-preview, gemini-3.1-flash-lite and
// gemini-2.5-flash-lite. openrouter/x-ai/grok-4.6's long-context tier now starts
// at exactly 200K prompt tokens rather than one past it. Rebuild so past sessions
// on these routes are re-costed. No golden fixture uses them.
//
// Epoch 58 -> 59: price OpenCode Go's paid chat catalog from
// https://opencode.ai/inference/go/v1/models: claude-haiku-5-5,
// deepseek-v4.1-flash, gemini-4-argon, glm-5.4, gpt-5.6-luna, gpt-6-luna,
// grok-4.7 (tier over 200K), hy4, hy4-flash, kimi-k3.1-pro, longcat-2.5,
// mimo-v2.6-flash, mimo-v2.6-pro, minimax-m3 (tier over 512K),
// minimax-m3.1-flash, minimax-m4, muse-spark-1.2/1.3-contributor, qwen3.7-plus
// (tier over 256K), qwen4-max and step-5, all under opencode-go/; and give
// opencode-go/kimi-k3 its $3 cache-write rate. Rebuild so past Go sessions are
// re-costed. No golden fixture uses these models.
//
// Epoch 59 -> 60: price GPT-6.3 Astra (released 2026-12-11) at GPT-6.2 Astra's
// rates, long-context tier included, on the bare (Codex), openai/, opencode/,
// and openrouter/openai/ routes. Price the rest of the GPT-6 family on
// openrouter/openai/ (gpt-6-astra, -sol, -luna, 6.1-sol, 6.1-terra, 6.2-astra,
// 6.2-sol) at OpenAI's list price, and price openrouter/z-ai/glm-5.4 and
// openrouter/minimax/minimax-m4 at their makers' own endpoints. Rebuild so
// past sessions on these routes, which showed $0, are costed. No golden
// fixture uses these models.
//
// Epoch 60 -> 61: Google charges Gemini 4 cache writes at 1.25x input from
// 2027-01-12. google/, google-ai-plan/, and google-ai-ultra/ gemini-4-carbon,
// -neon, -hydrogen, and google/gemini-4-argon gain a cache-write rate from that
// day ($5, $3.75, $1.875, and $5). Earlier sessions keep free writes, so no
// past cost changes; the bump keeps the rebuild contract. No golden fixture
// uses these models.
//
// Epoch 61 -> 62: give opencode-go/claude-haiku-5-5 (over 100K), -gpt-5.6-luna,
// and -gpt-6-luna (over 272K) the long-context tiers OpenCode Go's catalog lists,
// so past Go sessions with large prompts are re-costed at the higher rate. Price
// openrouter/qwen/qwen3.8-flash at Alibaba's raised default-endpoint rate from
// 2026-12-13; earlier sessions keep the old rate. No golden fixture uses these
// models.
//
// Epoch 62 -> 63: price the direct deepseek/ rows from DeepSeek's own page:
// deepseek-v4-pro at $0.66/$1.98 (cached $0.022) from 2026-08-17, the first
// full day of its peak/off-peak pricing; deepseek-v4-flash at the V4.1 Flash
// rate ($0.15/$0.60, cached $0.003) from 2026-09-10; and add deepseek/
// deepseek-flash and openrouter/deepseek/deepseek-v4.1-flash-1214 at that rate.
// openrouter/qwen/qwen3.8-flash returns to $0.15/$0.47 from 2026-12-14. Past
// DeepSeek sessions after those dates are re-costed. No golden fixture uses
// these models.
//
// Epoch 63 -> 64: price OpenCode Zen's temporary opencode/deepseek-v4.1-flash-fast
// at $0.60/$2.40 (cached $0.012). No golden fixture uses this model.
// Epoch 64 -> 65: give moonshotai/kimi-k3 Moonshot's $3 cache-write rate, so
// past direct-Moonshot sessions with cache writes are re-costed. Price the
// direct moonshotai/ K3.1 Pro, K3.1 Pro Highspeed, K2.6, K2.7 Code, and K2.7
// Code Highspeed rows; the direct minimax/ M4, M4 Highspeed, M3.1 Flash, and
// M3 rows; and OpenCode Go's deepseek-v4.1-flash-fast and muse-ember-1.1. No
// golden fixture uses these models.
//
// Epoch 65 -> 66: price minimax/deepseek-flash, MiniMax's resale of DeepSeek
// V4.1 Flash 1214, at DeepSeek's off-peak $0.15/$0.60 (cached $0.003). No
// golden fixture uses this model.
//
// Epoch 66 -> 67: give claude-opus-4-6 and -4-7 their former $30/$150 fast-mode
// rate and claude-opus-4-8 its $10/$50 one, from Anthropic's archived pricing
// page, so past fast-mode requests on them, which priced at the standard rate,
// are re-costed. No golden fixture runs these models in fast mode.
//
// Epoch 67 -> 68: price Google's new Gemini Helium on google/ (Hydrogen's
// rates, with the January 12, 2027 paid cache writes) and on OpenCode Zen, and
// Zen's opencode/glm-5.3-fast, opencode/kimi-k3.1-pro-fast, and
// opencode/muse-ember-1.1. No golden fixture uses these models.
//
// Epoch 68 -> 69: price OpenCode Go's new opencode-go/glm-5.3-fast and
// opencode-go/kimi-k3.1-pro-fast; Zen's opencode/hy4,
// opencode/minimax-m3.1-flash, and opencode/nemotron-3.5-super-vl; and
// google-ai-plan/gemini-helium, OpenCode's new default Google AI plan model.
// No golden fixture uses these models.
//
// Epoch 69 -> 70: price Anthropic's new claude-opus-5-6 (fast mode included)
// and claude-sonnet-5-6, directly and on OpenCode Zen; OpenAI's gpt-6.2-cyber;
// and google-ai-ultra/gemini-helium, pi's new default Google AI Ultra plan
// model. No golden fixture uses these models.
//
// Epoch 70 -> 71: count the spend of a Grok subagent that outlives the turn that
// spawned it. Grok leaves it out of every turn's usage, and the child's own
// ledger was dropped as already counted, so it was counted nowhere. A Grok
// turn_end event now lists such children as unbilled_subagents, and they keep
// their ledger. The golden fixture's subagent finishes within its turn, so no
// golden moves.
//
// Epoch 71 -> 72: price Moonshot's new Kimi K3.2 Flash, directly
// (moonshotai/kimi-k3.2-flash) and on OpenCode Go
// (opencode-go/kimi-k3.2-flash). No golden fixture uses these models.
//
// Epoch 72 -> 73: read what Codex's paginated rollouts, its default since September
// 2026, log only as completed items: web searches, MCP calls, subagent activity,
// generated images, reasoning summaries, and prompts sent by another thread or a
// schedule. Sessions recorded in that format were missing all of them. codex.jsonl
// gains a turn with such items, so its golden moves.
//
// Epoch 73 -> 74: price Subquadratic's SubQ Savant 1.4 and 1.5 on OpenCode Go
// (opencode-go/subq-savant-1.4 and -1.5). No golden fixture uses these models.
//
// Epoch 74 -> 75: price Moonshot's Kimi K3.2 Flash on OpenRouter
// (openrouter/moonshotai/kimi-k3.2-flash). No golden fixture uses this model.
//
// Epoch 75 -> 76: price Subquadratic's SubQ Savant 1.4 and 1.5 on OpenCode Zen
// (opencode/subq-savant-1.4 and -1.5). No golden fixture uses these models.
//
// Epoch 76 -> 77: read sessions OpenCode 2 wrote. It keeps them in new tables with
// new shapes, which no build before this one uploaded. The opencode_v2 fixture and
// its golden are new. A turn the user stopped in OpenCode is now a turn_aborted
// event instead of an api_error; opencode.jsonl has none, so its golden holds.
//
// Epoch 77 -> 78: charge Gemini 3.7 Flash on OpenRouter its full $1.50/$7.50 from
// January 1, 2027, when Google's introductory rate ended, and price xAI's new
// grok-5-beta at its $1/$3 beta rate. No golden fixture uses these models.
//
// Epoch 78 -> 79: read sessions Grok 2 wrote, which the client turns into Grok 1's
// format. A prompt it marks synthetic, because no person typed it to the model, is
// context instead of a user turn. The grok_v2 fixture and its golden are new.
//
// Epoch 79 -> 80: price 15 models on OpenRouter that showed as "not priced", among
// them Grok 4.7, Kimi K3.1 Pro, Qwen4 Max, MiniMax M3.1 Flash, and the GPT-6 pro
// modes. No golden fixture uses these models.
const Epoch = 80
