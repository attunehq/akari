-- Record whether each usage event ran in Anthropic's fast mode.
--
-- Fast mode sells faster output on a few Claude models (Fable 5.2, Mythos 5.2,
-- Opus 5.5, Opus 5) at a premium rate for the whole request, with the usual cache
-- multipliers applied on top. Claude Code records it per request (usage.speed is
-- "fast" or "standard"), but Akari ignored it and priced every request at the
-- standard rate. Like the long-context tier (0061), speed is a fact about one
-- request that a day's summed tokens cannot recover, so the rebuild stores it on
-- each event and the daily rollup groups by it, letting the cache-savings paths
-- price each side at its own rate while the trend still reads the cheap rollup.
-- The column holds the transcript's flag as recorded; the pricing table decides
-- what it costs, so a fast request on a model without fast mode prices standard.
--
-- Add-only and safe during a rolling deploy, exactly like 0061: NOT NULL with a
-- constant default is a catalog-only change, and existing rows read FALSE, which
-- is how they were priced before. A binary that predates the column names its
-- columns on every insert and writes FALSE; parse.Epoch moves in the same release,
-- so every session stays due until a new binary re-derives it with the real flag.
-- No backfill: the flag lives only in the raw transcript, and the epoch rebuild is
-- the one mechanism that re-derives the corpus.
ALTER TABLE usage_events ADD COLUMN fast_mode BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE session_usage_daily ADD COLUMN fast_mode BOOLEAN NOT NULL DEFAULT FALSE;

-- The union views gain the column at the end, the only change CREATE OR REPLACE VIEW
-- permits; the definitions are otherwise 0062's verbatim. Provider rows carry
-- FALSE: a vendor billing event reports its cost already applied and records no
-- per-request speed.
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
         ue.cache_write_1h_tokens,
         ue.fast_mode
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
         0,
         false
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
         sud.cache_write_1h_tokens,
         sud.fast_mode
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
         0::bigint,
         false
    FROM provider_usage_events p
   WHERE p.session_id IS NULL
   GROUP BY 2, 3, p.user_id, p.provider;
