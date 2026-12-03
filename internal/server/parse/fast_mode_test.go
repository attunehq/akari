package parse

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jssblck/akari/internal/server/store"
	"github.com/jssblck/akari/internal/server/storetest"
)

// TestClaudeFastModePricedEndToEnd drives fast-mode requests from a raw Claude
// transcript through the real rebuild and checks every place their price lands:
// each usage event's cost and stored flag, the session's cost and cache-savings
// rollups, the daily rollup (one row per model and speed), the per-session
// recompute, and the Insights cache-savings trend that reads that rollup.
//
// Three requests on one day carry identical tokens: Opus 5.5 fast, Opus 5.5
// standard, and Sonnet 5.5 marked fast (Sonnet has no fast mode, so it prices
// standard). The expected figures are written out by hand, not read from the
// pricing table, so a fast flag that failed to reach pricing anywhere along the
// path fails here.
func TestClaudeFastModePricedEndToEnd(t *testing.T) {
	t.Parallel()
	st := storetest.NewStore(t)
	ctx := context.Background()
	sid := seedSession(t, st, "claude-fast-mode")

	// Yesterday, so the Insights window below covers it.
	y := time.Now().UTC().AddDate(0, 0, -1)
	day := time.Date(y.Year(), y.Month(), y.Day(), 9, 0, 0, 0, time.UTC)
	line := func(id, model, speed string, at time.Time) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"content":[{"type":"text","text":"ok"}],`+
			`"usage":{"input_tokens":1000,"output_tokens":2000,"cache_creation_input_tokens":10000,"cache_read_input_tokens":100000,`+
			`"cache_creation":{"ephemeral_1h_input_tokens":4000,"ephemeral_5m_input_tokens":6000},"service_tier":"standard","inference_geo":"global","speed":%q}}}`+"\n",
			at.Format(time.RFC3339), id, model, speed)
	}
	raw := line("m_opus_fast", "claude-opus-5-5", "fast", day) +
		line("m_opus_std", "claude-opus-5-5", "standard", day.Add(time.Minute)) +
		line("m_sonnet_fast", "claude-sonnet-5-5", "fast", day.Add(2*time.Minute))
	if _, err := st.AppendChunk(ctx, sid, 0, []byte(raw)); err != nil {
		t.Fatal(err)
	}

	// Per request: 1k input, 2k output, 6k 5-minute writes, 4k 1-hour writes,
	// 100k reads.
	//   Opus 5.5 fast ($8/$40, writes $10/$16, read $0.40):
	//     cost 0.008 + 0.08 + 0.06 + 0.064 + 0.04 = 0.252
	//     saving 0.1*(8-0.40) + 0.006*(8-10) + 0.004*(8-16) = 0.716
	//   Opus 5.5 standard ($4/$20, writes $5/$8, read $0.20):
	//     cost 0.126, saving 0.38 - 0.006 - 0.016 = 0.358
	//   Sonnet 5.5, fast flag but no fast mode ($2/$10, writes $2.50/$4, read $0.10):
	//     cost 0.063, saving 0.19 - 0.003 - 0.008 = 0.179
	wantCost := map[string]float64{"m_opus_fast": 0.252, "m_opus_std": 0.126, "m_sonnet_fast": 0.063}
	wantFast := map[string]bool{"m_opus_fast": true, "m_opus_std": false, "m_sonnet_fast": true}
	const totalCost, totalSaving = 0.441, 1.253

	check := func(t *testing.T, when string) {
		t.Helper()
		rows, err := st.Pool.Query(ctx, `SELECT dedup_key, cost_usd, fast_mode FROM usage_events WHERE session_id = $1`, sid)
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for rows.Next() {
			var key string
			var cost float64
			var fast bool
			if err := rows.Scan(&key, &cost, &fast); err != nil {
				t.Fatal(err)
			}
			seen++
			if math.Abs(cost-wantCost[key]) > 1e-9 || fast != wantFast[key] {
				t.Errorf("%s: %s cost %v fast %v, want %v fast %v", when, key, cost, fast, wantCost[key], wantFast[key])
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if seen != len(wantCost) {
			t.Fatalf("%s: usage rows = %d, want %d", when, seen, len(wantCost))
		}

		d, err := st.SessionDetailByID(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(d.TotalCostUSD-totalCost) > 1e-9 {
			t.Errorf("%s: session cost = %v, want %v", when, d.TotalCostUSD, totalCost)
		}
		sess, err := st.SessionCacheStats(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		ins, err := st.Insights(ctx, store.AnalyticsFilter{Since: day.AddDate(0, 0, -7), Bucket: "day"}, store.AllInsightsPanels)
		if err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string]float64{
			"rebuild fold (sessions.total_cache_savings_usd)": d.TotalCacheSavingsUSD,
			"session recompute (SessionCacheStats)":           sess.SavingsUSD,
			"rollup trend (usage_daily)":                      ins.Trends.Economics.TotalCacheSavings,
		} {
			if math.Abs(got-totalSaving) > 1e-9 {
				t.Errorf("%s: %s = %v, want %v (fast requests at the fast rate)", when, name, got, totalSaving)
			}
		}
		if math.Abs(ins.Trends.Economics.TotalSpend-totalCost) > 1e-9 {
			t.Errorf("%s: trend spend = %v, want %v", when, ins.Trends.Economics.TotalSpend, totalCost)
		}

		// The daily rollup keeps speed as a grouping key: the two Opus requests
		// stay apart, each with its own cost.
		var n, fastRows int
		var opusFastCost float64
		if err := st.Pool.QueryRow(ctx,
			`SELECT count(*), count(*) FILTER (WHERE fast_mode),
			        coalesce(sum(cost_usd) FILTER (WHERE fast_mode AND model = 'claude-opus-5-5'), 0)
			   FROM session_usage_daily WHERE session_id = $1`, sid).Scan(&n, &fastRows, &opusFastCost); err != nil {
			t.Fatal(err)
		}
		if n != 3 || fastRows != 2 || math.Abs(opusFastCost-0.252) > 1e-9 {
			t.Errorf("%s: session_usage_daily rows = %d (%d fast, Opus fast cost %v), want 3 (2 fast, 0.252)", when, n, fastRows, opusFastCost)
		}
	}

	if err := Rebuild(ctx, st, sid, "claude"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	check(t, "after rebuild")
	if err := Rebuild(ctx, st, sid, "claude"); err != nil {
		t.Fatalf("repeat rebuild: %v", err)
	}
	check(t, "after repeat rebuild")
}
