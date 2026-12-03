package store_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/jssblck/akari/internal/pricing"
	"github.com/jssblck/akari/internal/server/store"
	"github.com/jssblck/akari/internal/server/storetest"
)

// This file pins the load-bearing invariant the whole dashboard leans on:
//
//	sessions.total_* == sum over a session's usage_events, for every token class
//	and for cost; message_count == count of a session's messages rows; and
//	user_message_count == count of its role='user' messages rows.
//
// akari aggregates token and cost data from two bases. The usage_events ledger
// backs the analytics surfaces (the overview and project usage panels, the
// project sparklines); the sessions.total_* rollups back the projects index and
// every per-session figure (the session list, the session header). The two
// reconcile only because the rebuild folds the rollups from exactly the usage
// rows that survive its in-memory dedup (see writeUsage / rebuildTx), so the
// rollup equals the ledger by construction. That equality is unenforced at the
// schema level, so it is exactly the kind of thing that rots; these tests assert
// it directly, after a first rebuild and again after a repeat rebuild (the
// epoch-rollout path), and check that the cross-base views built on top of it
// reconcile. See docs/data-aggregation.md for the full inventory of aggregation
// sites and which base each reads.
//
// user_message_count is pinned here for the same reason: the archetype banding, the
// session-outcome fold, and the tools-per-turn denominator all read that rollup as if
// it equaled count(messages WHERE role='user'). It does, because rebuildTx sets it
// from exactly the user-role message rows the rebuild inserts, but that too is
// unenforced at the schema level, so the assertion below keeps every consumer of
// the rollup honest.

// usageRow is one usage_events insert for a test ingest, named so a delta reads
// like the transcript it stands in for. A zero At means an undated event (NULL
// occurred_at). Unknown model prices use the zero value.
type usageRow struct {
	Model           string
	In, Out, CR, CW int64
	CW1h            int64 // the 1-hour share of CW
	Fast            bool  // the request ran in fast mode
	At              time.Time
	Cost            float64
	DedupKey        string
	SourceOffset    int64
	SourceIndex     int
}

// ingestSession drives one session through the real pipeline (announce, append a
// raw chunk, rebuild the projection), so its rollups are folded by the production
// writeUsage / rebuildTx rather than hand-written. It returns the session id and
// the delta it rebuilt with, so a later repeat rebuild (the epoch-rollout path)
// can replay the identical fold. The delta comes from a stub reducer, so the raw
// bytes are a placeholder the reducer ignores; what is exercised is the store's
// fold, which is where the invariant is forged.
func ingestSession(t *testing.T, st *store.Store, userID, projectID int64, agent, src string, msgs []store.MessageDelta, usage []usageRow) (int64, store.ProjectionDelta) {
	t.Helper()
	ctx := context.Background()
	ann, err := st.Announce(ctx, store.AnnounceParams{
		UserID: userID, Agent: agent, SourceSessionID: src, ProjectID: projectID, Machine: "box",
	})
	if err != nil {
		t.Fatalf("announce %s: %v", src, err)
	}
	if _, err := st.AppendChunk(ctx, ann.SessionID, 0, []byte("placeholder transcript line\n")); err != nil {
		t.Fatalf("append %s: %v", src, err)
	}
	d := store.ProjectionDelta{Messages: msgs}
	for _, u := range usage {
		d.Usage = append(d.Usage, store.ProjUsage{
			Model:           u.Model,
			Input:           int(u.In),
			Output:          int(u.Out),
			CacheRead:       int(u.CR),
			CacheWrite:      int(u.CW),
			CacheWrite1h:    int(u.CW1h),
			CostUSD:         u.Cost,
			CostSource:      store.CostSourceRateTable,
			ModelNamePublic: true,
			// The tier the real reducer path stamps (parse.go), so a long-context
			// row folds into the rollups exactly as it would in production.
			LongContext:  pricing.IsLongContext(u.Model, u.At, u.In, u.CR, u.CW),
			FastMode:     u.Fast,
			OccurredAt:   u.At,
			DedupKey:     u.DedupKey,
			SourceOffset: u.SourceOffset,
			SourceIndex:  u.SourceIndex,
		})
	}
	rebuildWith(t, st, ann.SessionID, d)
	return ann.SessionID, d
}

// ingestOnly drives a session through the pipeline and drops the delta, for
// tests that never rebuild a second time.
func ingestOnly(t *testing.T, st *store.Store, userID, projectID int64, agent, src string, msgs []store.MessageDelta, usage []usageRow) int64 {
	t.Helper()
	sid, _ := ingestSession(t, st, userID, projectID, agent, src, msgs, usage)
	return sid
}

// ledgerTotals sums a session's usage_events directly, the base the analytics
// surfaces aggregate. It is the right-hand side of the invariant.
func ledgerTotals(t *testing.T, st *store.Store, sessionID int64) (in, out, cr, cw int64, cost float64, rows int) {
	t.Helper()
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT coalesce(sum(input_tokens),0), coalesce(sum(output_tokens),0),
		        coalesce(sum(cache_read_tokens),0), coalesce(sum(cache_write_tokens),0),
		        coalesce(sum(cost_usd),0), count(*)
		   FROM usage_events WHERE session_id = $1`, sessionID).
		Scan(&in, &out, &cr, &cw, &cost, &rows); err != nil {
		t.Fatalf("ledger totals for session %d: %v", sessionID, err)
	}
	return in, out, cr, cw, cost, rows
}

// rollupTotals reads a session's stored rollups, the base the projects index and
// every per-session figure read. It is the left-hand side of the invariant.
func rollupTotals(t *testing.T, st *store.Store, sessionID int64) (in, out, cr, cw int64, cost float64, msgs, userMsgs int) {
	t.Helper()
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT total_input_tokens, total_output_tokens, total_cache_read_tokens,
		        total_cache_write_tokens, total_cost_usd, message_count, user_message_count
		   FROM sessions WHERE id = $1`, sessionID).
		Scan(&in, &out, &cr, &cw, &cost, &msgs, &userMsgs); err != nil {
		t.Fatalf("rollup totals for session %d: %v", sessionID, err)
	}
	return in, out, cr, cw, cost, msgs, userMsgs
}

// assertRollupMatchesLedger pins the invariant for one session: every token class
// and the cost in sessions.total_* equal the sum over its usage_events, message_count
// equals the count of its messages rows, and user_message_count equals the count of its
// role='user' messages rows. `when` labels the phase (after ingest, after reparse) so a
// failure says which path broke it.
func assertRollupMatchesLedger(t *testing.T, st *store.Store, sessionID int64, when string) {
	t.Helper()
	lin, lout, lcr, lcw, lcost, _ := ledgerTotals(t, st, sessionID)
	rin, rout, rcr, rcw, rcost, msgs, userMsgs := rollupTotals(t, st, sessionID)
	if rin != lin || rout != lout || rcr != lcr || rcw != lcw {
		t.Errorf("%s: session %d rollup tokens (in=%d out=%d cr=%d cw=%d) != ledger (in=%d out=%d cr=%d cw=%d)",
			when, sessionID, rin, rout, rcr, rcw, lin, lout, lcr, lcw)
	}
	if rcost != lcost {
		t.Errorf("%s: session %d total_cost_usd = %v != ledger cost %v", when, sessionID, rcost, lcost)
	}
	var rowCount, userRowCount int
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT count(*), count(*) FILTER (WHERE role = 'user')
		   FROM messages WHERE session_id = $1`, sessionID).Scan(&rowCount, &userRowCount); err != nil {
		t.Fatalf("count messages for session %d: %v", sessionID, err)
	}
	if msgs != rowCount {
		t.Errorf("%s: session %d message_count = %d != count of messages rows %d", when, sessionID, msgs, rowCount)
	}
	if userMsgs != userRowCount {
		t.Errorf("%s: session %d user_message_count = %d != count of role='user' messages rows %d", when, sessionID, userMsgs, userRowCount)
	}
}

// adversarialUsage is a usage shape built to break a fold that is not careful:
// a priced cache-dominant Claude row, the SAME row repeated under a colliding
// dedup_key (Claude streams one assistant message across several lines that share
// it, so the ledger keeps one and the rollup must count one), a second priced model, an
// undated row (NULL occurred_at, which the rollup counts but the analytics time
// axis drops), and an unknown-price model (tokens with zero cost). If applyDelta folded pre-dedup rows, or zeroed a subset on
// reparse, or skipped a class, the invariant assertion would catch it.
func adversarialUsage() []usageRow {
	at := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
	priced := func(v float64) float64 { return v }
	return []usageRow{
		{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 50000, CW: 4000, At: at, Cost: priced(1.50), DedupKey: "msg_a", SourceOffset: 10, SourceIndex: 0},
		// Claude's repeat: identical numbers, same message id, different source
		// offset. It collides on (session_id, dedup_key) and folds to one row, so the
		// rollup must not double it.
		{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 50000, CW: 4000, At: at, Cost: priced(1.50), DedupKey: "msg_a", SourceOffset: 20, SourceIndex: 0},
		{Model: "gpt-5.5", In: 800, Out: 400, CR: 0, CW: 0, At: at.Add(time.Hour), Cost: priced(0.40), DedupKey: "msg_b", SourceOffset: 30, SourceIndex: 0},
		// Undated: no occurred_at, so the analytics time axis drops it but the rollup
		// counts it. This is the one legitimate rollup/analytics gap (see
		// TestUndatedUsageIsTheOnlyRollupAnalyticsGap).
		{Model: "claude-opus-4-8", In: 100, Out: 100, CR: 0, CW: 0, Cost: priced(0.05), DedupKey: "msg_undated", SourceOffset: 40, SourceIndex: 0},
		// Unknown-price model: tokens with a zero cost still fold into the rollup.
		{Model: "some-unpriced-model", In: 500, Out: 250, CR: 0, CW: 0, At: at.Add(2 * time.Hour), DedupKey: "msg_c", SourceOffset: 50, SourceIndex: 0},
	}
}

// TestSessionRollupMatchesLedger is the direct invariant test the audit calls for:
// for every session, sessions.total_* equals the sum over its usage_events, after
// a first rebuild and again after a repeat rebuild of the identical delta (the
// epoch-rollout path). It runs across several sessions, agents, models, cache
// tokens, duplicate usage, undated usage, and unknown model rates, so a fold that drops
// a class, double-counts a duplicate, or fails to clear-and-rewrite a class on the
// repeat rebuild is caught.
func TestSessionRollupMatchesLedger(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()

	user, err := st.Register(ctx, "grace", "h", "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	projA, err := st.UpsertProject(ctx, "github.com/ada/engine", "github.com", "ada", "engine", "engine", "remote")
	if err != nil {
		t.Fatalf("project A: %v", err)
	}
	projB, err := st.UpsertProject(ctx, "github.com/hopper/compiler", "github.com", "hopper", "compiler", "compiler", "remote")
	if err != nil {
		t.Fatalf("project B: %v", err)
	}

	msgs := []store.MessageDelta{
		{Ordinal: 0, Role: "user", Content: "do the thing"},
		{Ordinal: 1, Role: "assistant", Content: "done"},
	}
	type ingested struct {
		id    int64
		delta store.ProjectionDelta
	}
	var sessions []ingested
	add := func(projectID int64, agent, src string, usage []usageRow) {
		id, delta := ingestSession(t, st, user.ID, projectID, agent, src, msgs, usage)
		sessions = append(sessions, ingested{id, delta})
	}
	add(projA, "claude", "s-claude", adversarialUsage())
	add(projA, "codex", "s-codex", adversarialUsage())
	add(projB, "claude", "s-claude-b", adversarialUsage())
	// A session with no usage at all: the invariant must hold trivially (both sides
	// zero) rather than being skipped.
	add(projB, "claude", "s-empty", nil)

	for _, s := range sessions {
		assertRollupMatchesLedger(t, st, s.id, "after ingest")
	}

	// Rebuild every session again through the identical fold and re-check: the
	// clear must drop every old row and the rewrite must land on the same totals
	// rather than doubling.
	for _, s := range sessions {
		rebuildWith(t, st, s.id, s.delta)
		assertRollupMatchesLedger(t, st, s.id, "after repeat rebuild")
	}
}

// cacheSavingsUsage is a usage shape aimed at the savings rollup: a priced Claude row whose
// cache reads save money while its cache write costs money (the saving nets the two and can
// go negative), the SAME row repeated under a colliding dedup_key (the ledger keeps one, so
// the saving must not double), a second priced model that also carries cache reads, and an
// unknown model that carries cache reads and contributes zero savings. A fold that priced
// pre-dedup rows, dropped a model, missed the unknown-rate case, or mishandled the negative cache-write term
// would diverge from the per-model recompute the test reconciles against.
func cacheSavingsUsage() []usageRow {
	at := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
	priced := func(v float64) float64 { return v }
	return []usageRow{
		{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 500_000, CW: 40_000, At: at, Cost: priced(1.50), DedupKey: "sv_a", SourceOffset: 10},
		{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 500_000, CW: 40_000, At: at, Cost: priced(1.50), DedupKey: "sv_a", SourceOffset: 20},
		{Model: "gpt-5.5", In: 800, Out: 400, CR: 100_000, CW: 0, At: at.Add(time.Hour), Cost: priced(0.40), DedupKey: "sv_b", SourceOffset: 30},
		{Model: "some-unpriced-model", In: 500, Out: 250, CR: 200_000, CW: 0, At: at.Add(2 * time.Hour), DedupKey: "sv_c", SourceOffset: 40},
	}
}

// TestCacheSavingsRollupMatchesRecompute pins the per-session cache-savings rollup
// (sessions.total_cache_savings_usd, folded per surviving usage row by the rebuild) against
// SessionCacheStats, the from-scratch per-model recompute over the same rows. Pricing is
// linear in tokens, so the per-row fold and the per-model recompute must land on the same
// dollars after a first rebuild and again after a repeat
// rebuild. It is the savings analogue of TestSessionRollupMatchesLedger: a fold that doubles
// a deduped row, drops a model, mishandles the unknown-rate case, swaps the read and
// write terms, or fails to clear-and-rewrite on the repeat rebuild diverges from the
// recompute here. The rollup is what the session header's Cache tile reads in O(1), so this
// is the guard that the O(1) tile shows the same figure the per-row scan would.
func TestCacheSavingsRollupMatchesRecompute(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()

	user, err := st.Register(ctx, "grace", "h", "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	proj, err := st.UpsertProject(ctx, "github.com/ada/savings", "github.com", "ada", "savings", "savings", "remote")
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	msgs := []store.MessageDelta{{Ordinal: 0, Role: "user", Content: "go"}}

	// reconcile pins the rollup to the independent recompute for one session, so a failure
	// says which phase (first or repeat rebuild) and which session broke it.
	reconcile := func(t *testing.T, id int64, when string) {
		t.Helper()
		d, err := st.SessionDetailByID(ctx, id)
		if err != nil {
			t.Fatalf("%s: session detail %d: %v", when, id, err)
		}
		recompute, err := st.SessionCacheStats(ctx, id)
		if err != nil {
			t.Fatalf("%s: session cache stats %d: %v", when, id, err)
		}
		if math.Abs(d.TotalCacheSavingsUSD-recompute.SavingsUSD) > 1e-9 {
			t.Errorf("%s: session %d rollup savings %v != recompute %v", when, id, d.TotalCacheSavingsUSD, recompute.SavingsUSD)
		}
	}

	sMixed, deltaMixed := ingestSession(t, st, user.ID, proj, "claude", "s-mixed", msgs, cacheSavingsUsage())
	sEmpty, deltaEmpty := ingestSession(t, st, user.ID, proj, "claude", "s-empty", msgs, nil)

	reconcile(t, sMixed, "after ingest")
	reconcile(t, sEmpty, "after ingest")

	// Beyond reconciling with the oracle, pin the boundary values directly.
	dMixed, err := st.SessionDetailByID(ctx, sMixed)
	if err != nil {
		t.Fatalf("mixed detail: %v", err)
	}
	if dMixed.TotalCacheSavingsUSD <= 0 {
		t.Errorf("mixed session should have a positive saving from its priced cache reads; got %v", dMixed.TotalCacheSavingsUSD)
	}
	dEmpty, err := st.SessionDetailByID(ctx, sEmpty)
	if err != nil {
		t.Fatalf("empty detail: %v", err)
	}
	if dEmpty.TotalCacheSavingsUSD != 0 {
		t.Errorf("empty session should carry a zero saving; got %v", dEmpty.TotalCacheSavingsUSD)
	}

	// Rebuild both again through the identical fold: the clear must drop the old
	// rows and the rewrite must re-fold to the same figure, so the rollup does not
	// double or drift.
	for _, s := range []struct {
		id    int64
		delta store.ProjectionDelta
	}{{sMixed, deltaMixed}, {sEmpty, deltaEmpty}} {
		rebuildWith(t, st, s.id, s.delta)
		reconcile(t, s.id, "after repeat rebuild")
	}
}

// datedCacheSavingsUsage is a GPT-5.6 Sol session split across the 2026-08-21 rate boundary: a
// cache read in the launch $5/$30 window (input 5, cache read 0.50, so 100k reads save 0.45) and
// an equal read in the reduced $4/$20 window (input 4, cache read 0.40, so 100k reads save 0.36).
// The 100k volume stays under GPT-5.6's 272k long-context cutoff so both reads price at the
// base tier and only the dated-window split is exercised.
// The two windows share one model ID, so a fold that ignored the event time would price both
// rows at one rate and diverge from the recompute.
func datedCacheSavingsUsage() []usageRow {
	launch := time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)   // before the reprice
	reduced := time.Date(2026, 10, 15, 10, 0, 0, 0, time.UTC) // after it
	return []usageRow{
		{Model: "gpt-5.6-sol", In: 0, Out: 0, CR: 100_000, CW: 0, At: launch, DedupKey: "dw_launch", SourceOffset: 10},
		{Model: "gpt-5.6-sol", In: 0, Out: 0, CR: 100_000, CW: 0, At: reduced, DedupKey: "dw_reduced", SourceOffset: 20},
	}
}

// TestCacheSavingsRollupMatchesRecomputeAcrossDatedWindow is the end-to-end guard for
// date-effective pricing on the savings rollup. It drives a GPT-5.6 Sol session with cache reads
// on both sides of the 2026-08-21 boundary through the rebuild fold (writeUsage, which
// prices each row at its exact OccurredAt) and reconciles sessions.total_cache_savings_usd
// against SessionCacheStats (the per-(model, UTC day) recompute), after a first rebuild and
// again after a repeat rebuild. The two price on different bases (exact instant versus
// UTC-day bucket) and must still agree, which they do only because the rate boundary is
// UTC-midnight aligned; the windowed total (0.81 = 0.45 launch + 0.36 reduced) is pinned
// directly so a fold that collapsed the two windows to one rate would fail here rather than
// reconcile with a matching but wrong recompute.
func TestCacheSavingsRollupMatchesRecomputeAcrossDatedWindow(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()

	user, err := st.Register(ctx, "grace", "h", "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	proj, err := st.UpsertProject(ctx, "github.com/ada/windowed", "github.com", "ada", "windowed", "windowed", "remote")
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	msgs := []store.MessageDelta{{Ordinal: 0, Role: "user", Content: "go"}}

	// The launch read saves 100k*(5-0.50)/1M=0.45; the reduced read saves 100k*(4-0.40)/1M=0.36; total 0.81.
	// A flat single-window price would give 0.90 (both launch) or 0.72 (both reduced).
	const wantSaving = 0.45 + 0.36

	reconcile := func(t *testing.T, id int64, when string) {
		t.Helper()
		d, err := st.SessionDetailByID(ctx, id)
		if err != nil {
			t.Fatalf("%s: session detail %d: %v", when, id, err)
		}
		recompute, err := st.SessionCacheStats(ctx, id)
		if err != nil {
			t.Fatalf("%s: session cache stats %d: %v", when, id, err)
		}
		if math.Abs(d.TotalCacheSavingsUSD-recompute.SavingsUSD) > 1e-9 {
			t.Errorf("%s: session %d rollup savings %v != recompute %v", when, id, d.TotalCacheSavingsUSD, recompute.SavingsUSD)
		}
		if math.Abs(d.TotalCacheSavingsUSD-wantSaving) > 1e-9 {
			t.Errorf("%s: session %d rollup savings %v != windowed want %v (0.45 launch + 0.36 reduced)", when, id, d.TotalCacheSavingsUSD, wantSaving)
		}
	}

	s, delta := ingestSession(t, st, user.ID, proj, "codex", "s-windowed", msgs, datedCacheSavingsUsage())
	reconcile(t, s, "after ingest")

	rebuildWith(t, st, s, delta)
	reconcile(t, s, "after repeat rebuild")
}

// TestCacheSavingsReconcileAcrossBasesOnMixedTierDay pins every cache-savings base against
// the others on a day that mixes price tiers, cache-write durations, and fast mode. One session holds, on one UTC day, a short and
// a long GPT-5.6 Sol request (cutoff over 272k) and a short and a long Claude Haiku 5.5
// request (cutoff over 100k), each pair sized one token either side of its cutoff. Four
// figures price that day:
//
//   - sessions.total_cache_savings_usd, the rebuild's per-row fold,
//   - SessionCacheStats, the per-session recompute over the ledger at (model, day, tier),
//   - CacheStats, the scoped event-grain read over usage_ledger,
//   - the Insights cache-savings trend, which reads the usage_daily rollup.
//
// They agree only if the tier each request paid survives every aggregation: the rollup holds
// one row per tier, and every grouped read prices each tier at its own rate. Summing the day
// first and classifying the sum would price both Sol requests long (their sum is far past
// 272k), which is the failure a (session, day, model) rollup without the tier would have.
// The expected total is pinned directly so the four cannot agree on a wrong number, and the
// whole check runs again after a repeat rebuild (the epoch-rollout path).
func TestCacheSavingsReconcileAcrossBasesOnMixedTierDay(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()

	user, err := st.Register(ctx, "grace", "h", "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	proj, err := st.UpsertProject(ctx, "github.com/ada/tiers", "github.com", "ada", "tiers", "tiers", "remote")
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	msgs := []store.MessageDelta{{Ordinal: 0, Role: "user", Content: "go"}}

	// Yesterday, so the Insights window below covers it. Any date after the 2026-08-21
	// Sol reprice is in the tiered window. Sol's rates change across dated windows, so
	// the expected savings are read from the price table at this instant: the point
	// here is that every base agrees and each tier gets its own rate, not the rates.
	y := time.Now().UTC().AddDate(0, 0, -1)
	day := time.Date(y.Year(), y.Month(), y.Day(), 9, 0, 0, 0, time.UTC)
	usage := []usageRow{
		// Sol at the cutoff: 172,000 uncached + 100,000 reads = 272,000, short.
		{Model: "gpt-5.6-sol", In: 172_000, Out: 1_000, CR: 100_000, At: day, DedupKey: "sol_short", SourceOffset: 10},
		// One token over: 272,001, long.
		{Model: "gpt-5.6-sol", In: 172_001, Out: 1_000, CR: 100_000, At: day.Add(time.Hour), DedupKey: "sol_long", SourceOffset: 20},
		// Haiku at the cutoff: 20,000 uncached + 80,000 reads = 100,000, short.
		// Reads save 0.08M * (0.10 - 0.01) = 0.0072.
		{Model: "claude-haiku-5-5", In: 20_000, Out: 1_000, CR: 80_000, At: day.Add(2 * time.Hour), DedupKey: "haiku_short", SourceOffset: 30},
		// One token over: 100,001, long. Reads save 0.08M * (0.50 - 0.05) = 0.036.
		{Model: "claude-haiku-5-5", In: 20_001, Out: 1_000, CR: 80_000, At: day.Add(3 * time.Hour), DedupKey: "haiku_long", SourceOffset: 40},
		// Opus 5.5 cache writes split by duration: 400k at the 5-minute rate ($5,
		// $1 over the $4 input) and 600k at the 1-hour rate ($8, $4 over). The
		// writes cost 0.4 + 2.4 = 2.8 more than plain input. Pricing the summed
		// writes at one rate, the failure a rollup without the split would have,
		// gives -1.0 (all 5-minute) or -4.0 (all 1-hour).
		{Model: "claude-opus-5-5", In: 10, Out: 1_000, CW: 1_000_000, CW1h: 600_000, At: day.Add(4 * time.Hour), DedupKey: "opus_split", SourceOffset: 50},
		// The same model and day in fast mode, at $8 input and a $0.40 read: 1M
		// reads save 7.60 where the standard rate would save 3.80. Folding it into
		// the standard row above, the failure a rollup without the speed key would
		// have, prices it at the standard rate.
		{Model: "claude-opus-5-5", In: 10, Out: 1_000, CR: 1_000_000, Fast: true, At: day.Add(5 * time.Hour), DedupKey: "opus_fast", SourceOffset: 60},
	}
	want := pricing.CacheSavings("gpt-5.6-sol", day, pricing.Tier{}, 100_000, 0, 0) +
		pricing.CacheSavings("gpt-5.6-sol", day, pricing.Tier{LongContext: true}, 100_000, 0, 0) +
		0.0072 + 0.036 - 2.8 + 7.60
	if solShort, solLong := pricing.CacheSavings("gpt-5.6-sol", day, pricing.Tier{}, 1, 0, 0), pricing.CacheSavings("gpt-5.6-sol", day, pricing.Tier{LongContext: true}, 1, 0, 0); solShort <= 0 || solLong <= solShort {
		t.Fatalf("Sol cache-read savings per token on %s: short %v, long %v; want a positive short rate below the long one", day, solShort, solLong)
	}

	check := func(t *testing.T, id int64, when string) {
		t.Helper()
		d, err := st.SessionDetailByID(ctx, id)
		if err != nil {
			t.Fatalf("%s: session detail: %v", when, err)
		}
		sess, err := st.SessionCacheStats(ctx, id)
		if err != nil {
			t.Fatalf("%s: session cache stats: %v", when, err)
		}
		scoped, err := st.CacheStats(ctx, store.AnalyticsFilter{ProjectID: proj})
		if err != nil {
			t.Fatalf("%s: cache stats: %v", when, err)
		}
		ins, err := st.Insights(ctx, store.AnalyticsFilter{ProjectID: proj, Since: day.AddDate(0, 0, -7), Bucket: "day"}, store.AllInsightsPanels)
		if err != nil {
			t.Fatalf("%s: insights: %v", when, err)
		}
		for name, got := range map[string]float64{
			"rebuild fold (sessions.total_cache_savings_usd)": d.TotalCacheSavingsUSD,
			"session recompute (SessionCacheStats)":           sess.SavingsUSD,
			"event-grain scoped read (CacheStats)":            scoped.SavingsUSD,
			"rollup trend (usage_daily)":                      ins.Trends.Economics.TotalCacheSavings,
		} {
			if math.Abs(got-want) > 1e-9 {
				t.Errorf("%s: %s = %v, want %v (each tier, write duration, and speed priced at its own rate)", when, name, got, want)
			}
		}

		// The rollup keeps the tier as a grouping key: one row per (model, tier) on the day.
		var rows, longRows, fastRows int
		if err := st.Pool.QueryRow(ctx,
			`SELECT count(*), count(*) FILTER (WHERE long_context), count(*) FILTER (WHERE fast_mode)
			   FROM session_usage_daily WHERE session_id = $1`, id).Scan(&rows, &longRows, &fastRows); err != nil {
			t.Fatalf("%s: count rollup rows: %v", when, err)
		}
		if rows != 6 || longRows != 2 || fastRows != 1 {
			t.Errorf("%s: session_usage_daily rows = %d (%d long, %d fast), want 6 (2 long, 1 fast): one per model and tier", when, rows, longRows, fastRows)
		}
	}

	s, delta := ingestSession(t, st, user.ID, proj, "codex", "s-tiers", msgs, usage)
	check(t, s, "after ingest")

	rebuildWith(t, st, s, delta)
	check(t, s, "after repeat rebuild")
}

// TestProjectsIndexReconcilesWithAnalytics is the cross-view reconciliation the
// audit asks for: the projects index (ListProjects, rollup base) and the project
// usage panel (Analytics, ledger base) show the same project's lifetime tokens and
// cost on two different pages. With all usage dated, the two bases must agree to
// the token and the cent, or a reader gets two numbers for one project. This test
// keeps every event dated so the only remaining difference (undated usage) is held
// at zero; the undated gap itself is pinned separately below.
func TestProjectsIndexReconcilesWithAnalytics(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()

	user, err := st.Register(ctx, "grace", "h", "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	projA, err := st.UpsertProject(ctx, "github.com/ada/engine", "github.com", "ada", "engine", "engine", "remote")
	if err != nil {
		t.Fatalf("project A: %v", err)
	}
	projB, err := st.UpsertProject(ctx, "github.com/hopper/compiler", "github.com", "hopper", "compiler", "compiler", "remote")
	if err != nil {
		t.Fatalf("project B: %v", err)
	}

	at := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
	priced := func(v float64) float64 { return v }
	// All dated, with duplicates and cache tokens, but nothing undated.
	dated := func(prefix string) []usageRow {
		return []usageRow{
			{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 50000, CW: 4000, At: at, Cost: priced(1.50), DedupKey: prefix + "-a", SourceOffset: 10},
			{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 50000, CW: 4000, At: at, Cost: priced(1.50), DedupKey: prefix + "-a", SourceOffset: 20},
			{Model: "gpt-5.5", In: 800, Out: 400, At: at.Add(time.Hour), Cost: priced(0.40), DedupKey: prefix + "-b", SourceOffset: 30},
		}
	}
	msgs := []store.MessageDelta{{Ordinal: 0, Role: "user", Content: "hi"}}
	ingestOnly(t, st, user.ID, projA, "claude", "a1", msgs, dated("a1"))
	ingestOnly(t, st, user.ID, projA, "codex", "a2", msgs, dated("a2"))
	ingestOnly(t, st, user.ID, projB, "claude", "b1", msgs, dated("b1"))

	projects, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	byID := map[int64]store.ProjectSummary{}
	for _, p := range projects {
		byID[p.ID] = p
	}

	for _, pid := range []int64{projA, projB} {
		p, ok := byID[pid]
		if !ok {
			t.Fatalf("project %d missing from index", pid)
		}
		a, err := st.Analytics(ctx, store.AnalyticsFilter{ProjectID: pid, Since: time.Time{}, UserIDs: nil})
		if err != nil {
			t.Fatalf("analytics for project %d: %v", pid, err)
		}
		if p.TotalInput != a.TotalIn || p.TotalOutput != a.TotalOut ||
			p.TotalCacheRead != a.TotalCacheRead || p.TotalCacheWrite != a.TotalCacheWrite {
			t.Errorf("project %d: index rollup tokens (in=%d out=%d cr=%d cw=%d) != analytics ledger (in=%d out=%d cr=%d cw=%d)",
				pid, p.TotalInput, p.TotalOutput, p.TotalCacheRead, p.TotalCacheWrite,
				a.TotalIn, a.TotalOut, a.TotalCacheRead, a.TotalCacheWrite)
		}
		if p.TotalTokens() != a.TotalTokens() {
			t.Errorf("project %d: index TotalTokens %d != analytics TotalTokens %d", pid, p.TotalTokens(), a.TotalTokens())
		}
		if p.TotalCostUSD != a.TotalCost {
			t.Errorf("project %d: index cost %v != analytics cost %v", pid, p.TotalCostUSD, a.TotalCost)
		}
	}

	// The instance-wide overview totals must equal the sum of the per-project index
	// rollups, so the Overview page and the Projects index never disagree on the
	// fleet total.
	all, err := st.Analytics(ctx, store.AnalyticsFilter{ProjectID: 0, Since: time.Time{}, UserIDs: nil})
	if err != nil {
		t.Fatalf("instance analytics: %v", err)
	}
	var sumIn, sumOut, sumCR, sumCW int64
	var sumCost float64
	for _, pid := range []int64{projA, projB} {
		p := byID[pid]
		sumIn += p.TotalInput
		sumOut += p.TotalOutput
		sumCR += p.TotalCacheRead
		sumCW += p.TotalCacheWrite
		sumCost += p.TotalCostUSD
	}
	if all.TotalIn != sumIn || all.TotalOut != sumOut || all.TotalCacheRead != sumCR || all.TotalCacheWrite != sumCW {
		t.Errorf("instance analytics tokens (in=%d out=%d cr=%d cw=%d) != sum of index rollups (in=%d out=%d cr=%d cw=%d)",
			all.TotalIn, all.TotalOut, all.TotalCacheRead, all.TotalCacheWrite, sumIn, sumOut, sumCR, sumCW)
	}
	if all.TotalCost != sumCost {
		t.Errorf("instance analytics cost %v != sum of index rollups %v", all.TotalCost, sumCost)
	}
}

// TestUndatedUsageIsTheOnlyRollupAnalyticsGap pins the single documented reason the
// rollup base and the ledger-analytics base can differ: the analytics surfaces
// filter occurred_at IS NOT NULL (an undated event has no day to plot), while the
// rollups count every surviving usage row. So an undated event raises the projects
// index (rollup) figure above the all-time project usage panel (analytics) figure
// by exactly its own tokens and cost, and nothing else. Pinning the gap to exactly
// the undated amount turns any OTHER divergence (a dropped class, a stray filter)
// into a test failure.
func TestUndatedUsageIsTheOnlyRollupAnalyticsGap(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()

	user, err := st.Register(ctx, "grace", "h", "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	proj, err := st.UpsertProject(ctx, "github.com/ada/engine", "github.com", "ada", "engine", "engine", "remote")
	if err != nil {
		t.Fatalf("project: %v", err)
	}

	at := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
	priced := func(v float64) float64 { return v }
	const undatedIn, undatedOut, undatedCR, undatedCW = 100, 200, 300, 400
	undatedCost := 0.25
	usage := []usageRow{
		{Model: "claude-opus-4-8", In: 1000, Out: 2000, CR: 50000, CW: 4000, At: at, Cost: priced(1.50), DedupKey: "dated", SourceOffset: 10},
		{Model: "claude-opus-4-8", In: undatedIn, Out: undatedOut, CR: undatedCR, CW: undatedCW, Cost: priced(undatedCost), DedupKey: "undated", SourceOffset: 20},
	}
	sid := ingestOnly(t, st, user.ID, proj, "claude", "s1", []store.MessageDelta{{Ordinal: 0, Role: "user", Content: "hi"}}, usage)

	// The rollup counts the undated event; assert it so the gap below is measured
	// against a rollup that genuinely includes it.
	assertRollupMatchesLedger(t, st, sid, "after ingest")

	projects, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	var p store.ProjectSummary
	for _, pr := range projects {
		if pr.ID == proj {
			p = pr
		}
	}
	a, err := st.Analytics(ctx, store.AnalyticsFilter{ProjectID: proj, Since: time.Time{}, UserIDs: nil})
	if err != nil {
		t.Fatalf("analytics: %v", err)
	}

	if got := p.TotalInput - a.TotalIn; got != undatedIn {
		t.Errorf("input gap = %d, want exactly the undated %d", got, undatedIn)
	}
	if got := p.TotalOutput - a.TotalOut; got != undatedOut {
		t.Errorf("output gap = %d, want exactly the undated %d", got, undatedOut)
	}
	if got := p.TotalCacheRead - a.TotalCacheRead; got != undatedCR {
		t.Errorf("cache-read gap = %d, want exactly the undated %d", got, undatedCR)
	}
	if got := p.TotalCacheWrite - a.TotalCacheWrite; got != undatedCW {
		t.Errorf("cache-write gap = %d, want exactly the undated %d", got, undatedCW)
	}
	if got := p.TotalCostUSD - a.TotalCost; got < undatedCost-1e-9 || got > undatedCost+1e-9 {
		t.Errorf("cost gap = %v, want exactly the undated %v", got, undatedCost)
	}
}
