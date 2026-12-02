-- Record how much of each usage event's cache writes bought Anthropic's 1-hour
-- cache.
--
-- Anthropic prices a cache write by how long it keeps the prefix: 1.25x input for
-- the 5-minute cache, 2x for the 1-hour cache. Claude Code requests the 1-hour
-- cache and records the split per request (usage.cache_creation), but Akari
-- stored only the total and priced every write at the 5-minute rate, undercounting
-- each 1-hour write by 0.75x input. cache_write_1h_tokens is the 1-hour share of
-- cache_write_tokens, which stays the total so every token count reads as before.
-- The aggregate cache-savings paths (the scoped and per-session recomputes over
-- usage_events and the trend over the daily rollup) need the split beside the
-- total, since a summed write count cannot say which duration each write bought.
--
-- Each column takes its table's type for cache_write_tokens: INT on the per-request
-- ledger, BIGINT on the daily rollup.
--
-- Add-only and safe during a rolling deploy, exactly like 0061: NOT NULL with a
-- constant default is a catalog-only change, and existing rows read 0, which is
-- how they were priced before. A binary that predates the column names its
-- columns on every insert and writes 0; parse.Epoch moves in the same release, so
-- every session stays due until a new binary re-derives it with the real split.
-- No backfill: the split lives only in the raw transcript, and the epoch rebuild
-- is the one mechanism that re-derives the corpus.
ALTER TABLE usage_events ADD COLUMN cache_write_1h_tokens INT NOT NULL DEFAULT 0;
ALTER TABLE session_usage_daily ADD COLUMN cache_write_1h_tokens BIGINT NOT NULL DEFAULT 0;

-- The union views gain the column at the end, the only change CREATE OR REPLACE VIEW
-- permits; the definitions are otherwise 0061's verbatim. Provider rows carry 0:
-- vendor billing exports report one cache-write total with the cost already
-- applied, so there is no split to record.
CREATE OR REPLACE VIEW usage_ledger AS
  SELECT ue.session_id,
         ue.model,
         ue.input_tokens,
         ue.output_tokens,
         ue.cache_write_tokens,
         ue.cache_read_tokens,
         ue.reasoning_tokens,
         ue.cost_usd,
         ue.cost_source,
         ue.model_name_public,
         ue.occurred_at,
         s.project_id,
         s.user_id,
         s.agent,
         s.machine,
         ue.long_context,
         ue.cache_write_1h_tokens
    FROM usage_events ue
    JOIN sessions s ON s.id = ue.session_id
   UNION ALL
  SELECT NULL::bigint,
         p.model,
         p.input_tokens,
         p.output_tokens,
         p.cache_write_tokens,
         p.cache_read_tokens,
         0,
         p.cost_usd,
         p.cost_source,
         p.model_name_public,
         p.occurred_at,
         NULL::bigint,
         p.user_id,
         p.provider,
         NULL::text,
         false,
         0
    FROM provider_usage_events p
   WHERE p.session_id IS NULL;

CREATE OR REPLACE VIEW usage_daily AS
  SELECT sud.session_id,
         sud.day,
         sud.model,
         sud.input_tokens,
         sud.output_tokens,
         sud.cache_read_tokens,
         sud.cache_write_tokens,
         sud.cost_usd,
         s.project_id,
         s.user_id,
         s.agent,
         s.machine,
         s.relationship_type,
         s.signals_stale,
         sud.long_context,
         sud.cache_write_1h_tokens
    FROM session_usage_daily sud
    JOIN sessions s ON s.id = sud.session_id
   UNION ALL
  SELECT NULL::bigint,
         (p.occurred_at AT TIME ZONE 'UTC')::date,
         p.model,
         sum(p.input_tokens)::bigint,
         sum(p.output_tokens)::bigint,
         sum(p.cache_read_tokens)::bigint,
         sum(p.cache_write_tokens)::bigint,
         sum(p.cost_usd),
         NULL::bigint,
         p.user_id,
         p.provider,
         NULL::text,
         ''::text,
         true,
         false,
         0::bigint
    FROM provider_usage_events p
   WHERE p.session_id IS NULL
   GROUP BY 2, 3, p.user_id, p.provider;
