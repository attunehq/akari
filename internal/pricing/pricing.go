// Package pricing computes estimated session cost from a model rate table compiled
// into the binary. There is no runtime catalog or refresh: updating rates means a
// new build. Rates are a snapshot in USD per one million tokens and are
// intentionally approximate. Cost reports separately whether this table knew a
// model's rate, because zero can also be a real estimated or provider-reported
// cost. Grok CLI turns that carry costUsdTicks skip this table (see the grok
// reducer).
//
// A model's price carries a time dimension: each model maps to a list of
// date-effective rates, and a lookup selects the entry in effect at the usage
// event's time. That lets one model ID price pre-change and post-change usage
// differently (an introductory promo that reverts on a date, or a mid-life
// reprice) without inventing a second ID. A single-entry list is the common case
// and reproduces a flat rate: the one window is in effect for all time.
package pricing

import (
	"math"
	"regexp"
	"strings"
	"time"
)

// A rate change in `table` is a reprice: pair it with a parse.Epoch bump (see
// internal/server/parse/epoch.go). Per-row cost and the per-session cache-savings
// rollup are both re-derived by the epoch rebuild, so the bump is all a reprice needs.

// Rate holds per-million-token prices for one model family.
//
// CacheWrite is the default cache-write rate: Anthropic's 5-minute write, and the
// only write rate every other provider publishes. CacheWrite1h is Anthropic's
// 1-hour write (2x input, against the 5-minute write's 1.25x). Claude Code
// requests the 1-hour cache and records which duration each write bought, so a
// usage event carries the 1-hour share of its writes separately. A rate that
// leaves CacheWrite1h unset prices any 1-hour writes at CacheWrite, which is all a
// provider without the distinction can mean.
type Rate struct {
	Input        float64
	Output       float64
	Reasoning    float64
	CacheWrite   float64 // cache creation (Anthropic: the 5-minute write)
	CacheWrite1h float64 // Anthropic's 1-hour cache write; zero means CacheWrite
	CacheRead    float64
}

// cacheWrite1h is the rate a 1-hour cache write pays: CacheWrite1h where the
// provider publishes one, CacheWrite otherwise.
func (r Rate) cacheWrite1h() float64 {
	if r.CacheWrite1h != 0 {
		return r.CacheWrite1h
	}
	return r.CacheWrite
}

// DatedRate is a rate that took effect on a date and stays in effect until the next
// window's From. From is inclusive; the zero value means "since the beginning", the
// open-ended first window every model has. A model's windows are sorted by From
// ascending, so a lookup walks them and keeps the last one whose From is at or
// before the event time.
type DatedRate struct {
	From time.Time // inclusive lower bound; zero value = in effect from the beginning
	Rate Rate
	// Long is the window's long-context tier, or nil when the window has none and
	// every request in it prices at Rate whatever its size.
	Long *LongContext
	// Fast is the window's fast-mode rate, or nil when the model has no fast mode
	// and a request that asked for it prices at Rate. Anthropic sells fast mode on
	// a few models at a premium that "applies across the full context window", so
	// a fast request pays Fast whatever its prompt size: Fast takes precedence over
	// Long (see DatedRate.rate). Cache columns follow the model's usual multipliers
	// on the fast input rate ("prompt caching multipliers apply on top of fast mode
	// pricing").
	Fast *Rate
}

// Tier is the per-request price modifiers a usage event carries beyond its model
// and time: whether its prompt reached the window's long-context cutoff
// (IsLongContext) and whether it ran in fast mode (Claude Code records
// usage.speed per request). Both are facts about one request that summed tokens
// cannot recover, so the rebuild stores each on the usage event
// (usage_events.long_context and usage_events.fast_mode) and the aggregate
// cache-savings paths group by them.
type Tier struct {
	LongContext bool
	Fast        bool
}

// LongContext is a prompt-size price tier. Some providers charge a higher rate for
// a request whose prompt reaches a size, and the higher rate then prices the WHOLE
// request (input, cache, and output alike), not just the tokens past the line. The
// cutoff is per model, not global: GPT-5.6 tiers at 272K, Claude Haiku 5.5 at 100K.
//
// Prompt volume is uncached input plus cache reads plus cache writes, the way both
// OpenAI and Anthropic count a request's prompt; output is never prompt-side.
//
// Providers word the boundary differently ("over 272K", "200K or more"), so the
// table stores the one unambiguous form, the smallest prompt that pays the tier,
// and an entry spells the provider's wording through a constructor (see over).
type LongContext struct {
	MinPrompt int64 // inclusive: a prompt of at least this many tokens pays Rate
	Rate      Rate
}

// over is the tier for a provider that charges it on prompts strictly over n
// tokens: a prompt of exactly n prices short, n+1 prices long. A provider that
// charges it from n inclusive ("n or more") writes LongContext{MinPrompt: n}.
func over(n int64, r Rate) *LongContext { return &LongContext{MinPrompt: n + 1, Rate: r} }

// flat wraps a single rate as a one-window list in effect for all time, the shape of
// a model whose price has never changed. It keeps the common table entry a bare Rate
// literal rather than a DatedRate slice.
func flat(r Rate) []DatedRate { return []DatedRate{{Rate: r}} }

var (
	// OpenAI reduced GPT-5.6 Luna and Terra pricing on July 30, then reduced Sol
	// pricing on August 21. These boundaries follow the effective dates in OpenAI's
	// API changelog and preserve the launch prices for earlier usage. Like every
	// boundary here they sit at UTC midnight, so they align with the day buckets the
	// aggregate cache-savings paths price against (see store/analytics_cache.go).
	gpt56LunaTerraReprice = time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC)
	gpt56SolReprice       = time.Date(2026, 8, 21, 0, 0, 0, 0, time.UTC)
	// Sol's reduced price was a promotion. OpenAI's pricing page listed it through
	// November 30, and from December 1 lists the launch price again, now with the
	// 272K long-context tier (2x input, 1.5x output). The page names no effective
	// date, so the boundary is the first day it stopped listing the promotion.
	// Source: https://developers.openai.com/api/docs/pricing, verified 2026-12-01.
	gpt56SolPromoEnd = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

// glm53FlashSticker is the first whole UTC day after Z.AI's 50% launch promotion.
// The provider ends the promotion at 2026-09-10 00:00 UTC+8. Pricing windows align
// to UTC day buckets, so Akari keeps the discounted rate through the remaining
// eight hours of September 9 UTC rather than splitting that aggregate day.
var glm53FlashSticker = time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)

// openrouterMiniMaxGroq is the first day OpenRouter was seen serving MiniMax M2.7
// only through Groq, at Groq's rate.
var openrouterMiniMaxGroq = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

// openrouterQwen38FlashReprice is the first day Alibaba's default OpenRouter
// endpoint was seen charging its raised Qwen3.8 Flash rate.
var openrouterQwen38FlashReprice = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

// openrouterQwen38FlashReturn is the first day Alibaba's default OpenRouter
// endpoint was seen back at Qwen3.8 Flash's list rate after that raise.
var openrouterQwen38FlashReturn = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

// deepseekPeakPricing is the first full UTC day of DeepSeek's peak/off-peak API
// pricing, which took effect at 16:00 UTC on 2026-08-16.
var deepseekPeakPricing = time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)

// deepseekV41Flash is the day DeepSeek released V4.1 Flash, retired V4 Flash,
// and began billing the deepseek-v4-flash name at the V4.1 Flash price.
var deepseekV41Flash = time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)

// OpenCode Zen windows (see the opencode/ block in table). zenVerified is the day
// the Zen rows were last checked against https://opencode.ai/docs/console/models/; a Zen row
// whose price had moved since its previous snapshot changes on this date, since
// Zen publishes no history to place the change more precisely. Zen discounts
// Gemini 3.6, 3.7, and 3.8 Flash by 50% "through December 31, 2026", and ran the
// same discount on Gemini 4 Carbon and Argon through November 30.
var (
	zenVerified            = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	zenGeminiFlashPromoEnd = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	zenGemini4PromoEnd     = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	zenGeminiFlash      = Rate{Input: 1.50, Output: 7.50, CacheRead: 0.15}
	zenGeminiFlashPromo = Rate{Input: 0.75, Output: 3.75, CacheRead: 0.075}
	zenGemini4          = Rate{Input: 4, Output: 20, CacheRead: 0.20}
	zenGemini4Promo     = Rate{Input: 2, Output: 10, CacheRead: 0.10}
)

// Google's Gemini API list prices, standard paid tier, verified 2026-12-11:
// https://aistudio.google.com/docs/pricing
// These models cache implicitly, and output includes thinking tokens. Hourly
// cache-storage fees are not a per-token rate and are not modeled. Gemini 4
// Argon is deprecated and Google bills it at Carbon's rate.
//
// Cache writes are free until January 12, 2027. From then on, "cache writes on
// all Gemini 4 models cost 1.25x your service tier's base input rate"; cached
// reads stay at 0.05x. Gemini 3.x keeps free writes. Verified 2026-12-12:
// https://aistudio.google.com/docs/caching#gemini-4-caching-pricing-changes
// and the pricing page above.
//
// Gemini Helium (gemini-helium), released 2026-12-18 to succeed Gemini 4
// Hydrogen, lists Hydrogen's exact prices. Its ID drops the "4", but Google's
// caching page lists it among the Gemini 4 models (implicit caching only, the
// 95% read discount, the 4,096-token floor), so it takes the same January 12
// cache-write charge. Verified 2026-12-19:
// https://aistudio.google.com/docs/pricing#gemini-helium and
// https://aistudio.google.com/docs/changelog (December 18 entry).
//
// Gemini 4 Carbon launched at an introductory $2/$10 "through November 30, 2026"
// (https://aistudio.google.com/docs/changelog, November 10 and December 1
// entries). Google never published the introductory cached-input rate; Akari
// keeps Carbon's 5% cache-read ratio, which is also the rate OpenCode Zen charged
// for Carbon during the same promotion. Argon's introductory period ended on the
// same date, but Google never published its rate, so Argon stays at the standard
// price for all time.
//
// Gemini 3.6 and 3.8 Flash list $0.75/$3.75 "through December 31, 2026" and
// $1.50/$7.50 "starting January 1, 2027". Gemini 3.7 Flash is deprecated and its
// API requests route to and bill as 3.8 Flash
// (https://aistudio.google.com/docs/deprecations).
var (
	googleGemini4IntroEnd     = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	googleGeminiFlashIntroEnd = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	googleGemini4PaidWrites   = time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)

	googleGemini4Carbon      = Rate{Input: 4, Output: 20, CacheRead: 0.20}
	googleGemini4CarbonIntro = Rate{Input: 2, Output: 10, CacheRead: 0.10}
	googleGeminiFlash        = Rate{Input: 1.50, Output: 7.50, CacheRead: 0.15}
	googleGeminiFlashIntro   = Rate{Input: 0.75, Output: 3.75, CacheRead: 0.075}
	googleGemini4Neon        = Rate{Input: 3, Output: 15, CacheRead: 0.15}
	googleGemini4Hydrogen    = Rate{Input: 1.50, Output: 7.50, CacheRead: 0.075}
	googleGemini35FlashLite  = Rate{Input: 0.30, Output: 2.50, CacheRead: 0.03}

	// The same Gemini 4 rates with paid cache writes (1.25x input).
	googleGemini4CarbonPaidWrites   = Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.20}
	googleGemini4NeonPaidWrites     = Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.15}
	googleGemini4HydrogenPaidWrites = Rate{Input: 1.50, Output: 7.50, CacheWrite: 1.875, CacheRead: 0.075}
)

// googleCarbon is Gemini 4 Carbon's price history on every Google route.
func googleCarbon() []DatedRate {
	return []DatedRate{
		{Rate: googleGemini4CarbonIntro},
		{From: googleGemini4IntroEnd, Rate: googleGemini4Carbon},
		{From: googleGemini4PaidWrites, Rate: googleGemini4CarbonPaidWrites},
	}
}

// googleGemini4 is another Gemini 4 model's price history on every Google
// route: free cache writes, then paid ones.
func googleGemini4(free, paid Rate) []DatedRate {
	return []DatedRate{
		{Rate: free},
		{From: googleGemini4PaidWrites, Rate: paid},
	}
}

// googleFlash is Gemini 3.6, 3.7, and 3.8 Flash's price history on Google's own
// API: the introductory rate through 2026, then the standard rate.
func googleFlash() []DatedRate {
	return []DatedRate{
		{Rate: googleGeminiFlashIntro},
		{From: googleGeminiFlashIntroEnd, Rate: googleGeminiFlash},
	}
}

// openaiLong is the long-context cutoff every tiered OpenAI model shares: "Short
// context: <=272K input tokens. Long context: >272K input tokens."
// https://developers.openai.com/api/docs/pricing
// GPT-5.4, GPT-5.5, and the GPT-6 family carry the tier from launch (each model
// page: "prompts with >272K input tokens are priced at 2x input and 1.5x output").
// GPT-5.6 gained it with its 2026 rate reductions, so only its post-reprice windows
// carry it; a long launch-era GPT-5.6 request keeps the launch rate.
const openaiLong = 272_000

// table maps a publicly disclosed canonical model ID to its date-effective rates.
// Matching is EXACT, not by prefix: a key prices only the model whose ID it is,
// never a whole family or major line. That is deliberate. Pricing has diverged
// within a major line before (Opus 4.1
// at $15/$75 then Opus 4.5 at $5/$25; GPT-5 at $1.25/$10 then GPT-5.5 at $5/$30), but
// each of those was a NEW model ID, so exact-match keys already price them apart. The
// date dimension here is the other axis: a rate that changes on a date under ONE ID (a
// promo that reverts, a mid-life reprice), which a second key cannot express.
//
// A prefix that looked uniform today would silently misprice the next version that
// repriced. With exact matching that whole bug class is impossible: a model we have not
// listed (a new minor, a new variant) prices at zero rather than inheriting a
// potentially wrong family rate.
//
// Keys are the canonical, dateless IDs. Lookup strips a trailing release-date
// snapshot before matching (see datedSnapshot), so both the alias
// (claude-opus-4-8) and the dated ID (claude-opus-4-8-20260115) resolve to one
// key. A model whose dateless ID carries no minor number (Opus 4.0's
// claude-opus-4-20250514 normalizes to "claude-opus-4") is keyed by that bare
// ID; under exact matching that is the model's own name, not a catch-all.
//
// Most models carry one flat window. A model with more than one lists its windows
// From-ascending, the first with a zero From (in effect from the beginning);
// TestTableWindowsSorted guards that shape. TestUnlistedModelsAreUnknown guards that
// future and sibling models stay unknown. When adding a model, add its exact ID; do
// not widen an existing key.
var table = map[string][]DatedRate{
	// Every Anthropic model writes the 5-minute cache at 1.25x input and the 1-hour
	// cache at 2x input; the 1h column is the "1h cache writes" column of
	// https://platform.claude.com/docs/en/about-claude/pricing, verified 2026-12-02.
	//
	// Fable and Mythos share pricing at each version: $10/$50 with a 1.25x cache
	// write. The 5.1 pair breaks the usual 0.1x cache read, which every other
	// Anthropic model follows, and charges 0.025x ($0.25/MTok) instead.
	"claude-fable-5":    flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 1.00}),
	"claude-mythos-5":   flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 1.00}),
	"claude-fable-5-1":  flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 0.25}),
	"claude-mythos-5-1": flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 0.25}),
	// The 5.2 pair drops to $8/$40 and keeps 5.1's 0.025x cache read:
	// https://platform.claude.com/docs/en/about-claude/pricing
	//
	// Fast mode (DatedRate.Fast) is sold on Fable 5.2, Mythos 5.2, Opus 5.6, Opus
	// 5.5, and Opus 5 (and was on Opus 4.6 through 4.8, below), at $16/$80,
	// $16/$80, $8/$40, $8/$40, and $10/$50. "Prompt caching multipliers" apply "on
	// top of fast mode prices", so each fast rate keeps its model's cache
	// multipliers on the fast input: 1.25x and 2x writes, and the model's own read
	// multiplier (0.025x on the 5.2 pair, 0.05x on Opus 5.6 and 5.5, 0.1x on Opus
	// 5). Opus 5.6 launched with fast mode on Google Cloud only; where Google sets
	// its own price, Akari still uses Anthropic's. "Fast mode pricing" section of
	// https://platform.claude.com/docs/en/about-claude/pricing, verified 2026-12-22.
	"claude-fable-5-2": {{
		Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheWrite1h: 16, CacheRead: 0.20},
		Fast: &Rate{Input: 16, Output: 80, CacheWrite: 20, CacheWrite1h: 32, CacheRead: 0.40},
	}},
	"claude-mythos-5-2": {{
		Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheWrite1h: 16, CacheRead: 0.20},
		Fast: &Rate{Input: 16, Output: 80, CacheWrite: 20, CacheWrite1h: 32, CacheRead: 0.40},
	}},

	// Opus: 4.0/4.1 at $15/$75, 4.5 through 5 at $5/$25. Opus 5.5 and 5.6
	// (released 2026-12-21) are $4/$20 with cache reads at 0.05x input instead of
	// the usual 0.1x.
	// https://platform.claude.com/docs/en/models/opus-5-5/overview
	// https://platform.claude.com/docs/en/models/opus-5-6/overview
	// Opus 5 is a drop-in upgrade at Opus 4.8's rate. "claude-opus-4" is
	// Opus 4.0's dateless ID (claude-opus-4-20250514 normalizes to it).
	"claude-opus-4":   flat(Rate{Input: 15, Output: 75, CacheWrite: 18.75, CacheWrite1h: 30, CacheRead: 1.50}),
	"claude-opus-4-0": flat(Rate{Input: 15, Output: 75, CacheWrite: 18.75, CacheWrite1h: 30, CacheRead: 1.50}),
	"claude-opus-4-1": flat(Rate{Input: 15, Output: 75, CacheWrite: 18.75, CacheWrite1h: 30, CacheRead: 1.50}),
	"claude-opus-4-5": flat(Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheWrite1h: 10, CacheRead: 0.50}),
	// Opus 4.6, 4.7, and 4.8 sold fast mode before Anthropic withdrew it: 4.6 and
	// 4.7 at $30/$150 (6x), 4.8 at $10/$50 (2x, deprecated and then retired on
	// 2026-11-30), each with the 0.1x read and 1.25x/2x writes on the fast input.
	// Anthropic's current page no longer lists them, so the source is its own
	// pricing page as archived, "Fast mode pricing" section:
	// https://web.archive.org/web/20260601063217/https://platform.claude.com/docs/en/about-claude/pricing
	// https://web.archive.org/web/20261130002126/https://platform.claude.com/docs/en/about-claude/pricing
	// The fast rate needs no end date: usage.speed records the speed a request
	// actually ran at, and a fast request to a model without fast mode errors or
	// runs (and records) standard, per
	// https://platform.claude.com/docs/en/build-with-claude/fast-mode
	"claude-opus-4-6": {{
		Rate: Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheWrite1h: 10, CacheRead: 0.50},
		Fast: &Rate{Input: 30, Output: 150, CacheWrite: 37.50, CacheWrite1h: 60, CacheRead: 3},
	}},
	"claude-opus-4-7": {{
		Rate: Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheWrite1h: 10, CacheRead: 0.50},
		Fast: &Rate{Input: 30, Output: 150, CacheWrite: 37.50, CacheWrite1h: 60, CacheRead: 3},
	}},
	"claude-opus-4-8": {{
		Rate: Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheWrite1h: 10, CacheRead: 0.50},
		Fast: &Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 1.00},
	}},
	// Opus 5, 5.5, and 5.6 carry fast mode (see the 5.2 pair above).
	"claude-opus-5": {{
		Rate: Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheWrite1h: 10, CacheRead: 0.50},
		Fast: &Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 1.00},
	}},
	"claude-opus-5-5": {{
		Rate: Rate{Input: 4, Output: 20, CacheWrite: 5, CacheWrite1h: 8, CacheRead: 0.20},
		Fast: &Rate{Input: 8, Output: 40, CacheWrite: 10, CacheWrite1h: 16, CacheRead: 0.40},
	}},
	"claude-opus-5-6": {{
		Rate: Rate{Input: 4, Output: 20, CacheWrite: 5, CacheWrite1h: 8, CacheRead: 0.20},
		Fast: &Rate{Input: 8, Output: 40, CacheWrite: 10, CacheWrite1h: 16, CacheRead: 0.40},
	}},

	// Sonnet: $3/$15 from 3.5 through 4.6, and $2/$10 for Sonnet 5, 5.5, and 5.6
	// (released 2026-12-21, verified 2026-12-22).
	// https://platform.claude.com/docs/en/about-claude/pricing
	// Sonnet 5.5 and 5.6, like Opus 5.5, read cache at 0.05x input ($0.10), not
	// 0.1x; Akari first shipped 5.5 at 0.1x, corrected 2026-11-20. Sonnet 5's
	// $2/$10 was announced as an introductory rate through 2026-08-31, and Akari
	// carried the scheduled 2026-09-01 revert to $3/$15 as a second window until
	// Anthropic cancelled it: $2/$10 is now the standard price, so the model is a
	// single flat window like every other Sonnet. Cache rates track input at the
	// usual Anthropic ratios (write 1.25x, read 0.1x). "claude-sonnet-4" is Sonnet
	// 4.0's dateless ID (claude-sonnet-4-20250514 normalizes to it).
	"claude-sonnet-5":   flat(Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheWrite1h: 4, CacheRead: 0.20}),
	"claude-sonnet-5-5": flat(Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheWrite1h: 4, CacheRead: 0.10}),
	"claude-sonnet-5-6": flat(Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheWrite1h: 4, CacheRead: 0.10}),
	"claude-sonnet-4":   flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheWrite1h: 6, CacheRead: 0.30}),
	"claude-sonnet-4-0": flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheWrite1h: 6, CacheRead: 0.30}),
	"claude-sonnet-4-5": flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheWrite1h: 6, CacheRead: 0.30}),
	"claude-sonnet-4-6": flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheWrite1h: 6, CacheRead: 0.30}),
	"claude-3-7-sonnet": flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheWrite1h: 6, CacheRead: 0.30}),
	"claude-3-5-sonnet": flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheWrite1h: 6, CacheRead: 0.30}),

	// Haiku: 5.5 is the current generation, 4.5 the only 4.x, 3.5 the one before.
	// Haiku 5.5 bills by prompt length: "for prompts up to 100,000 tokens"
	// $0.10/$0.50 (5m write $0.125, hit $0.01), and "for prompts over 100,000
	// tokens" $0.50/$2.50 (5m write $0.625, hit $0.05) for the whole request. The
	// prompt counts cache reads and writes. Verified 2026-11-23:
	// https://platform.claude.com/docs/en/about-claude/pricing
	"claude-haiku-5-5": {{
		Rate: Rate{Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheWrite1h: 0.2, CacheRead: 0.01},
		Long: over(100_000, Rate{Input: 0.50, Output: 2.50, CacheWrite: 0.625, CacheWrite1h: 1, CacheRead: 0.05}),
	}},
	"claude-haiku-4-5": flat(Rate{Input: 1, Output: 5, CacheWrite: 1.25, CacheWrite1h: 2, CacheRead: 0.10}),
	"claude-3-5-haiku": flat(Rate{Input: 0.80, Output: 4, CacheWrite: 1, CacheWrite1h: 1.6, CacheRead: 0.08}),

	// GPT-6 Astra standard short-context rates, verified 2026-09-04:
	// https://developers.openai.com/api/docs/pricing
	// Service tiers are not modeled. Codex includes reasoning in output; qualified
	// routes price it separately.
	//
	// Every GPT-6 model prices a prompt over openaiLong at its long-context tier for
	// the whole request: 2x input, cache read, and cache write, 1.5x output. Long
	// rates verified 2026-11-25 on the same pricing page.
	"gpt-6-astra":        {{Rate: Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheRead: 1}, Long: over(openaiLong, Rate{Input: 20, Output: 75, CacheWrite: 25, CacheRead: 2})}},
	"openai/gpt-6-astra": {{Rate: Rate{Input: 10, Output: 50, Reasoning: 50, CacheWrite: 12.50, CacheRead: 1}, Long: over(openaiLong, Rate{Input: 20, Output: 75, Reasoning: 75, CacheWrite: 25, CacheRead: 2})}},
	// GPT-6 Sol and Luna standard short-context rates, verified 2026-09-22:
	// https://developers.openai.com/api/docs/pricing
	// As with Astra, qualified OpenAI usage reports reasoning separately.
	"gpt-6-sol":         {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.40})}},
	"gpt-6-luna":        {{Rate: Rate{Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(openaiLong, Rate{Input: 0.20, Output: 0.75, CacheWrite: 0.25, CacheRead: 0.02})}},
	"openai/gpt-6-sol":  {{Rate: Rate{Input: 2, Output: 10, Reasoning: 10, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 15, Reasoning: 15, CacheWrite: 5, CacheRead: 0.40})}},
	"openai/gpt-6-luna": {{Rate: Rate{Input: 0.10, Output: 0.50, Reasoning: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(openaiLong, Rate{Input: 0.20, Output: 0.75, Reasoning: 0.75, CacheWrite: 0.25, CacheRead: 0.02})}},
	// GPT-6.1 Sol matches GPT-6 Sol except cached input, which is half as much.
	// Standard short-context rates, verified 2026-09-29, same source as above.
	"gpt-6.1-sol":        {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})}},
	"openai/gpt-6.1-sol": {{Rate: Rate{Input: 2, Output: 10, Reasoning: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, Reasoning: 15, CacheWrite: 5, CacheRead: 0.20})}},
	// GPT-6.1 Terra (released 2026-10-26) and GPT-6.2 Astra and Sol (released
	// 2026-11-17). Standard short-context rates, verified 2026-11-20 at the same
	// source. CacheWrite is the 30-minute write; the usage projection does not
	// distinguish the 12-hour write OpenAI added on 2026-10-20.
	"gpt-6.1-terra":        {{Rate: Rate{Input: 1, Output: 5, CacheWrite: 1.25, CacheRead: 0.05}, Long: over(openaiLong, Rate{Input: 2, Output: 7.50, CacheWrite: 2.50, CacheRead: 0.10})}},
	"gpt-6.2-astra":        {{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})}},
	"gpt-6.2-sol":          {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})}},
	"openai/gpt-6.1-terra": {{Rate: Rate{Input: 1, Output: 5, Reasoning: 5, CacheWrite: 1.25, CacheRead: 0.05}, Long: over(openaiLong, Rate{Input: 2, Output: 7.50, Reasoning: 7.50, CacheWrite: 2.50, CacheRead: 0.10})}},
	"openai/gpt-6.2-astra": {{Rate: Rate{Input: 8, Output: 40, Reasoning: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, Reasoning: 60, CacheWrite: 20, CacheRead: 0.80})}},
	"openai/gpt-6.2-sol":   {{Rate: Rate{Input: 2, Output: 10, Reasoning: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, Reasoning: 15, CacheWrite: 5, CacheRead: 0.20})}},
	// GPT-6.3 Astra (released 2026-12-11) lists at GPT-6.2 Astra's price in every
	// column: $8/$40 with $0.40 cached input and a $10 30-minute write; over
	// openaiLong, $16/$60 with $0.80 cached input and a $20 write. Verified
	// 2026-12-12: https://developers.openai.com/api/docs/models/gpt-6.3-astra
	"gpt-6.3-astra":        {{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})}},
	"openai/gpt-6.3-astra": {{Rate: Rate{Input: 8, Output: 40, Reasoning: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, Reasoning: 60, CacheWrite: 20, CacheRead: 0.80})}},
	// GPT-6 Cyber, OpenAI's security-research model for approved (Daybreak Red)
	// organizations, which Codex can select like any Responses model. $20/$100 with
	// $2 cached input and a $25 30-minute cache write; over openaiLong, $40/$150
	// with $4 cached input and a $50 write. The law, healthcare, and
	// Rosalind variants are domain models on open-ended promotional pricing, so
	// they stay unpriced. Verified 2026-12-02:
	// https://developers.openai.com/api/docs/models/gpt-6-cyber
	//
	// GPT-6.2 Cyber (released 2026-12-21, approved Daybreak Red organizations
	// only) doubles GPT-6 Cyber's prices except cached input, which stays at $2:
	// $40/$200 with a $50 write; over openaiLong, $80/$300 with $4 cached input
	// and a $100 write. Verified 2026-12-22:
	// https://developers.openai.com/api/docs/models/gpt-6.2-cyber
	"gpt-6.2-cyber": {{Rate: Rate{Input: 40, Output: 200, CacheWrite: 50, CacheRead: 2}, Long: over(openaiLong, Rate{Input: 80, Output: 300, CacheWrite: 100, CacheRead: 4})}},
	"gpt-6-cyber":   {{Rate: Rate{Input: 20, Output: 100, CacheWrite: 25, CacheRead: 2}, Long: over(openaiLong, Rate{Input: 40, Output: 150, CacheWrite: 50, CacheRead: 4})}},

	// OpenAI GPT-5 family as served through Codex.
	//
	// GPT-5.6 is a three-tier family: sol is the flagship, terra the mini-class
	// balance tier, and luna the nano-class throughput tier. "gpt-5.6" is the
	// documented default alias that routes to sol, so it carries the same dated rates.
	// There is no gpt-5.6-pro slug: GPT-5.6 Pro is a Responses reasoning mode on the
	// base model, so nothing new to price.
	//
	// GPT-5.6 is the first OpenAI family to BILL cache writes (creation tokens at
	// 1.25x input), a real break from the free-write convention every older OpenAI
	// model follows (see below).
	// The Codex reducer reads token_count's cache_write_input_tokens (zero on every
	// rollout observed so far, but live in the schema) and subtracts it from the
	// combined input alongside the cached reads, so the write premium prices
	// correctly the moment Codex reports a nonzero count (issue #126).
	"gpt-5.6": {
		{Rate: Rate{Input: 5, Output: 30, CacheWrite: 6.25, CacheRead: 0.50}},
		{From: gpt56SolReprice, Rate: Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 8, Output: 30, CacheWrite: 10, CacheRead: 0.80})},
		{From: gpt56SolPromoEnd, Rate: Rate{Input: 5, Output: 30, CacheWrite: 6.25, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, CacheWrite: 12.50, CacheRead: 1})},
	},
	"gpt-5.6-sol": {
		{Rate: Rate{Input: 5, Output: 30, CacheWrite: 6.25, CacheRead: 0.50}},
		{From: gpt56SolReprice, Rate: Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 8, Output: 30, CacheWrite: 10, CacheRead: 0.80})},
		{From: gpt56SolPromoEnd, Rate: Rate{Input: 5, Output: 30, CacheWrite: 6.25, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, CacheWrite: 12.50, CacheRead: 1})},
	},
	"gpt-5.6-terra": {
		{Rate: Rate{Input: 2.50, Output: 15, CacheWrite: 3.125, CacheRead: 0.25}},
		{From: gpt56LunaTerraReprice, Rate: Rate{Input: 2, Output: 12, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 18, CacheWrite: 5, CacheRead: 0.40})},
	},
	"gpt-5.6-luna": {
		{Rate: Rate{Input: 1, Output: 6, CacheWrite: 1.25, CacheRead: 0.10}},
		{From: gpt56LunaTerraReprice, Rate: Rate{Input: 0.20, Output: 1.20, CacheWrite: 0.25, CacheRead: 0.02}, Long: over(openaiLong, Rate{Input: 0.40, Output: 1.80, CacheWrite: 0.50, CacheRead: 0.04})},
	},
	// GPT-5.6 Cyber, the Daybreak Red security-research model on the GPT-5.6 line:
	// $12.50/$75 with $1.25 cached input, and cache writes at 1.25x input. Its
	// maximum input is 272K tokens, so a prompt can never reach the long tier and
	// it prices flat. Verified 2026-12-02:
	// https://developers.openai.com/api/docs/models/gpt-5.6-cyber
	"gpt-5.6-cyber": flat(Rate{Input: 12.50, Output: 75, CacheWrite: 15.625, CacheRead: 1.25}),
	//
	// CacheWrite is deliberately left unset (zero) for every OpenAI model before
	// GPT-5.6, and that is not a missing rate: those models do not bill cache
	// creation as its own line. Caching there is automatic and free to write, so a
	// token newly cached is charged once at the standard input rate, and only
	// re-reads of it are discounted (CacheRead). The Codex parser reports the
	// uncached, unwritten remainder as Input and the cached hits as CacheRead, and
	// these models report no cache-write count, so their write tokens stay priced
	// at Input. Adding a nonzero CacheWrite here would misstate their pricing.
	//
	// The -pro tiers carry no CacheRead on purpose: OpenAI disables prompt-cache
	// retention for them, so a repeated prefix is re-billed at full input ($30/M)
	// with no discounted cached read to price. Their cached-input column on the
	// pricing page reads "not available", not a number. Leave CacheRead unset; a
	// cached read never reaches a -pro model.
	//
	// GPT-5.5, GPT-5.4, and their -pro tiers price a prompt over openaiLong at 2x
	// input and cache read and 1.5x output for the whole request, from launch.
	// Long rates verified 2026-11-25: https://developers.openai.com/api/docs/pricing
	"gpt-5.5":     {{Rate: Rate{Input: 5, Output: 30, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, CacheRead: 1})}},
	"gpt-5.5-pro": {{Rate: Rate{Input: 30, Output: 180}, Long: over(openaiLong, Rate{Input: 60, Output: 270})}},
	// GPT-5.5 Cyber Preview, the earlier security-research model, is listed with a
	// short-context rate only and, like the rest of GPT-5.5, bills no cache write.
	// Verified 2026-12-02: https://developers.openai.com/api/docs/pricing
	"gpt-5.5-cyber-preview": flat(Rate{Input: 12.50, Output: 75, CacheRead: 1.25}),
	"gpt-5.4":               {{Rate: Rate{Input: 2.50, Output: 15, CacheRead: 0.25}, Long: over(openaiLong, Rate{Input: 5, Output: 22.50, CacheRead: 0.50})}},
	"gpt-5.4-mini":          flat(Rate{Input: 0.75, Output: 4.50, CacheRead: 0.075}),
	"gpt-5.4-nano":          flat(Rate{Input: 0.20, Output: 1.25, CacheRead: 0.02}),
	"gpt-5.4-pro":           {{Rate: Rate{Input: 30, Output: 180}, Long: over(openaiLong, Rate{Input: 60, Output: 270})}},
	"gpt-5.3-codex":         flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"gpt-5.3-codex-spark":   flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	// GPT-5.2 (Dec 2025) and GPT-5.1 (Nov 2025), the generations between GPT-5
	// and GPT-5.3-Codex. They are superseded and the -codex variants are shut
	// down, but sessions recorded on them still need a price. gpt-5.2, gpt-5.1,
	// and gpt-5.2-pro are on the pricing page (their dated snapshots
	// gpt-5.2-2025-12-11, gpt-5.1-2025-11-13, and gpt-5.2-pro-2025-12-11 normalize
	// to these keys); the -codex variants are priced on their own model pages,
	// https://developers.openai.com/api/docs/models/<id>. Verified 2026-11-22:
	// https://developers.openai.com/api/docs/pricing
	// The -chat-latest aliases are ChatGPT-tuned, not Codex models, so they stay
	// unpriced.
	"gpt-5.2":            flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"gpt-5.2-codex":      flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"gpt-5.2-pro":        flat(Rate{Input: 21, Output: 168}),
	"gpt-5.1":            flat(Rate{Input: 1.25, Output: 10, CacheRead: 0.125}),
	"gpt-5.1-codex":      flat(Rate{Input: 1.25, Output: 10, CacheRead: 0.125}),
	"gpt-5.1-codex-max":  flat(Rate{Input: 1.25, Output: 10, CacheRead: 0.125}),
	"gpt-5.1-codex-mini": flat(Rate{Input: 0.25, Output: 2, CacheRead: 0.025}),
	// Prior generation (GPT-5, Aug 2025 launch). gpt-5-2025-08-07 normalizes to
	// "gpt-5"; under exact matching that base key does not absorb gpt-5.4/gpt-5.5.
	"gpt-5":       flat(Rate{Input: 1.25, Output: 10, CacheRead: 0.125}),
	"gpt-5-codex": flat(Rate{Input: 1.25, Output: 10, CacheRead: 0.125}),
	"gpt-5-mini":  flat(Rate{Input: 0.25, Output: 2, CacheRead: 0.025}),
	"gpt-5-nano":  flat(Rate{Input: 0.05, Output: 0.40, CacheRead: 0.005}),
	// gpt-5-pro, GPT-4.1, GPT-4o, and o3 are models that Codex (-m), OpenCode,
	// and pi could select. OpenAI shut down the GPT-5 family and o3 on 2026-12-11
	// and shuts down GPT-4.1 and GPT-4o on 2027-01-14; the rows stay for past
	// sessions. Their dated snapshots (gpt-4.1-2025-04-14, gpt-4o-2024-08-06, and
	// so on) normalize to these keys. Like the other -pro tiers, gpt-5-pro and
	// o3-pro offer no cached input. Rates verified 2026-11-27:
	// https://developers.openai.com/api/docs/pricing
	// Shutdowns: https://developers.openai.com/api/docs/deprecations
	"gpt-5-pro":    flat(Rate{Input: 15, Output: 120}),
	"gpt-4.1":      flat(Rate{Input: 2, Output: 8, CacheRead: 0.50}),
	"gpt-4.1-mini": flat(Rate{Input: 0.40, Output: 1.60, CacheRead: 0.10}),
	"gpt-4o":       flat(Rate{Input: 2.50, Output: 10, CacheRead: 1.25}),
	"gpt-4o-mini":  flat(Rate{Input: 0.15, Output: 0.60, CacheRead: 0.075}),
	"o3":           flat(Rate{Input: 2, Output: 8, CacheRead: 0.50}),
	"o3-pro":       flat(Rate{Input: 20, Output: 80}),

	// The direct OpenAI, OpenCode Zen, and OpenRouter GPT-5.6 routes do not share
	// Codex's rates. The openai/ routes are OpenAI's own list price, so they carry
	// the same dated windows and long-context tier as the unqualified slugs above
	// rather than a flat current rate. The openrouter/ entries use OpenAI's own
	// endpoint on OpenRouter, which charges OpenAI's list price including the
	// long-context tier, so they follow the same dated windows. (OpenRouter's
	// cheapest GPT-5.6 Sol endpoint is the half-price flex tier, which an earlier
	// snapshot took for its list price; flex is opt-in per request, and Akari
	// cannot see the tier.) Source:
	// https://openrouter.ai/api/v1/models/openai/gpt-5.6-sol/endpoints, verified
	// 2026-12-10. The opencode/ entries live in the OpenCode Zen block below.
	"openai/gpt-5.6": {
		{Rate: Rate{Input: 5, Output: 30, Reasoning: 30, CacheWrite: 6.25, CacheRead: 0.50}},
		{From: gpt56SolReprice, Rate: Rate{Input: 4, Output: 20, Reasoning: 20, CacheWrite: 5, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 8, Output: 30, Reasoning: 30, CacheWrite: 10, CacheRead: 0.80})},
		{From: gpt56SolPromoEnd, Rate: Rate{Input: 5, Output: 30, Reasoning: 30, CacheWrite: 6.25, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, Reasoning: 45, CacheWrite: 12.50, CacheRead: 1})},
	},
	"openai/gpt-5.6-sol": {
		{Rate: Rate{Input: 5, Output: 30, Reasoning: 30, CacheWrite: 6.25, CacheRead: 0.50}},
		{From: gpt56SolReprice, Rate: Rate{Input: 4, Output: 20, Reasoning: 20, CacheWrite: 5, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 8, Output: 30, Reasoning: 30, CacheWrite: 10, CacheRead: 0.80})},
		{From: gpt56SolPromoEnd, Rate: Rate{Input: 5, Output: 30, Reasoning: 30, CacheWrite: 6.25, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, Reasoning: 45, CacheWrite: 12.50, CacheRead: 1})},
	},
	"openai/gpt-5.6-terra": {
		{Rate: Rate{Input: 2.50, Output: 15, Reasoning: 15, CacheWrite: 3.125, CacheRead: 0.25}},
		{From: gpt56LunaTerraReprice, Rate: Rate{Input: 2, Output: 12, Reasoning: 12, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 18, Reasoning: 18, CacheWrite: 5, CacheRead: 0.40})},
	},
	"openai/gpt-5.6-luna": {
		{Rate: Rate{Input: 1, Output: 6, Reasoning: 6, CacheWrite: 1.25, CacheRead: 0.10}},
		{From: gpt56LunaTerraReprice, Rate: Rate{Input: 0.20, Output: 1.20, Reasoning: 1.20, CacheWrite: 0.25, CacheRead: 0.02}, Long: over(openaiLong, Rate{Input: 0.40, Output: 1.80, Reasoning: 1.80, CacheWrite: 0.50, CacheRead: 0.04})},
	},
	"openrouter/openai/gpt-5.6-sol": {
		{Rate: Rate{Input: 5, Output: 30, CacheWrite: 6.25, CacheRead: 0.50}},
		{From: gpt56SolReprice, Rate: Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 8, Output: 30, CacheWrite: 10, CacheRead: 0.80})},
		{From: gpt56SolPromoEnd, Rate: Rate{Input: 5, Output: 30, CacheWrite: 6.25, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, CacheWrite: 12.50, CacheRead: 1})},
	},
	"openrouter/openai/gpt-5.6-terra": {
		{Rate: Rate{Input: 2.50, Output: 15, CacheWrite: 3.125, CacheRead: 0.25}},
		{From: gpt56LunaTerraReprice, Rate: Rate{Input: 2, Output: 12, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 18, CacheWrite: 5, CacheRead: 0.40})},
	},
	"openrouter/openai/gpt-5.6-luna": {
		{Rate: Rate{Input: 1, Output: 6, CacheWrite: 1.25, CacheRead: 0.10}},
		{From: gpt56LunaTerraReprice, Rate: Rate{Input: 0.20, Output: 1.20, CacheWrite: 0.25, CacheRead: 0.02}, Long: over(openaiLong, Rate{Input: 0.40, Output: 1.80, CacheWrite: 0.50, CacheRead: 0.04})},
	},
	// OpenAI's own GPT-6 endpoints on OpenRouter charge OpenAI's list price in
	// every column, long-context tier included, so these mirror the openai/ rows
	// above. OpenRouter states the tier as min_prompt_tokens 272000; OpenAI's own
	// pages say "above 272,000", which openaiLong follows. Verified 2026-12-12:
	// https://openrouter.ai/api/v1/models/openai/<id>/endpoints
	"openrouter/openai/gpt-6-astra":   {{Rate: Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheRead: 1}, Long: over(openaiLong, Rate{Input: 20, Output: 75, CacheWrite: 25, CacheRead: 2})}},
	"openrouter/openai/gpt-6-sol":     {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.40})}},
	"openrouter/openai/gpt-6-luna":    {{Rate: Rate{Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(openaiLong, Rate{Input: 0.20, Output: 0.75, CacheWrite: 0.25, CacheRead: 0.02})}},
	"openrouter/openai/gpt-6.1-sol":   {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})}},
	"openrouter/openai/gpt-6.1-terra": {{Rate: Rate{Input: 1, Output: 5, CacheWrite: 1.25, CacheRead: 0.05}, Long: over(openaiLong, Rate{Input: 2, Output: 7.50, CacheWrite: 2.50, CacheRead: 0.10})}},
	"openrouter/openai/gpt-6.2-astra": {{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})}},
	"openrouter/openai/gpt-6.2-sol":   {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})}},
	"openrouter/openai/gpt-6.3-astra": {{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})}},
	// OpenRouter also lists the GPT-6 models in OpenAI's pro reasoning mode, each
	// under its own -pro ID. OpenAI's endpoint charges the base model's price for
	// them in every column. Verified 2027-01-02, same source.
	"openrouter/openai/gpt-6-astra-pro":   {{Rate: Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheRead: 1}, Long: over(openaiLong, Rate{Input: 20, Output: 75, CacheWrite: 25, CacheRead: 2})}},
	"openrouter/openai/gpt-6-sol-pro":     {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.40})}},
	"openrouter/openai/gpt-6-luna-pro":    {{Rate: Rate{Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(openaiLong, Rate{Input: 0.20, Output: 0.75, CacheWrite: 0.25, CacheRead: 0.02})}},
	"openrouter/openai/gpt-6.1-sol-pro":   {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})}},
	"openrouter/openai/gpt-6.1-terra-pro": {{Rate: Rate{Input: 1, Output: 5, CacheWrite: 1.25, CacheRead: 0.05}, Long: over(openaiLong, Rate{Input: 2, Output: 7.50, CacheWrite: 2.50, CacheRead: 0.10})}},
	"openrouter/openai/gpt-6.2-astra-pro": {{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})}},
	"openrouter/openai/gpt-6.2-sol-pro":   {{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})}},

	// Provider-qualified coding models shared by pi and OpenCode. These rates are
	// the provider snapshots published through models.dev on 2026-08-28. Exact
	// keys are required because the same underlying model can cost differently at
	// each route. OpenCode reports reasoning separately from output and bills it at
	// the output rate; RateAt applies that default to provider-qualified entries.
	//
	// Z.AI and OpenRouter's GLM-5.3-Flash routes use the 50% launch price through
	// September 9, then return to the $0.15/$0.50 list price. OpenCode Go's catalog
	// publishes the same token rates for its route.
	//
	// GLM-5.3-FlashX (Sept 2026) sits between Flash and the full model at
	// $0.37/$1.25 with $0.075 cached input, on Z.AI's own route and at the same
	// rate on OpenRouter. Verified 2026-11-24:
	// https://docs.z.ai/guides/overview/pricing
	//
	// GLM-5.3-FlashX-Legal, FlashX tuned for legal work, sells at FlashX's rate
	// under the API model name glm-5.3-flashx-legal, on Z.AI and on OpenRouter.
	// Verified 2026-12-06: https://docs.z.ai/guides/overview/pricing,
	// https://docs.z.ai/guides/vlm/glm-5.3-flash ("Model Code"), and
	// https://openrouter.ai/api/v1/models/z-ai/glm-5.3-flashx-legal/endpoints
	"zai/glm-5.2": flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"zai/glm-5.3": flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"zai/glm-5.3-flash": {
		{Rate: Rate{Input: 0.075, Output: 0.25, CacheRead: 0.015}},
		{From: glm53FlashSticker, Rate: Rate{Input: 0.15, Output: 0.50, CacheRead: 0.03}},
	},
	"zai/glm-5.3-flashx":       flat(Rate{Input: 0.37, Output: 1.25, CacheRead: 0.075}),
	"zai/glm-5.3-flashx-legal": flat(Rate{Input: 0.37, Output: 1.25, CacheRead: 0.075}),
	// GLM-5.4 reached Z.AI's API (model name glm-5.4) at GLM-5.3's rate. Verified
	// 2026-12-02: https://docs.z.ai/guides/overview/pricing and
	// https://docs.z.ai/guides/llm/glm-5.4
	"zai/glm-5.4": flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	// Z.AI's older text models, still served on its own route. Cache storage is
	// free, so only cached reads carry a cache rate. The free Flash models
	// (GLM-4.7-Flash, GLM-4.5-Flash) stay unlisted rather than priced at zero.
	// Verified 2026-11-26: https://docs.z.ai/guides/overview/pricing
	"zai/glm-5.1":        flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"zai/glm-5":          flat(Rate{Input: 1, Output: 3.20, CacheRead: 0.20}),
	"zai/glm-4.7":        flat(Rate{Input: 0.60, Output: 2.20, CacheRead: 0.11}),
	"zai/glm-4.7-flashx": flat(Rate{Input: 0.07, Output: 0.40, CacheRead: 0.01}),
	"zai/glm-4.6":        flat(Rate{Input: 0.60, Output: 2.20, CacheRead: 0.11}),
	"zai/glm-4.5":        flat(Rate{Input: 0.60, Output: 2.20, CacheRead: 0.11}),
	"zai/glm-4.5-x":      flat(Rate{Input: 2.20, Output: 8.90, CacheRead: 0.45}),
	"zai/glm-4.5-air":    flat(Rate{Input: 0.20, Output: 1.10, CacheRead: 0.03}),
	"zai/glm-4.5-airx":   flat(Rate{Input: 1.10, Output: 4.50, CacheRead: 0.22}),
	// OpenRouter's GLM rows are Z.AI's own endpoint there, which charges Z.AI's
	// list price. GLM-5.2 previously carried a cheaper third-party host's rate;
	// corrected 2026-12-10 for all time. Source:
	// https://openrouter.ai/api/v1/models/z-ai/glm-5.2/endpoints
	"openrouter/z-ai/glm-5.2": flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"openrouter/z-ai/glm-5.3": flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"openrouter/z-ai/glm-5.3-flash": {
		{Rate: Rate{Input: 0.075, Output: 0.25, CacheRead: 0.015}},
		{From: glm53FlashSticker, Rate: Rate{Input: 0.15, Output: 0.50, CacheRead: 0.03}},
	},
	"openrouter/z-ai/glm-5.3-flashx":       flat(Rate{Input: 0.37, Output: 1.25, CacheRead: 0.075}),
	"openrouter/z-ai/glm-5.3-flashx-legal": flat(Rate{Input: 0.37, Output: 1.25, CacheRead: 0.075}),
	// Z.AI's own GLM-5.4 endpoint on OpenRouter charges its direct list price.
	// Verified 2026-12-12: https://openrouter.ai/api/v1/models/z-ai/glm-5.4/endpoints
	"openrouter/z-ai/glm-5.4": flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"opencode-go/glm-5.2":     flat(Rate{Input: 1.40, Output: 4.40, Reasoning: 4.40, CacheRead: 0.26}),
	"opencode-go/glm-5.3":     flat(Rate{Input: 1.40, Output: 4.40, Reasoning: 4.40, CacheRead: 0.26}),
	// Go added GLM-5.3 Fast on 2026-12-20 at Zen's price for it. Verified
	// 2026-12-20: https://opencode.ai/inference/go/v1/models
	"opencode-go/glm-5.3-fast": flat(Rate{Input: 2.80, Output: 8.80, Reasoning: 8.80, CacheRead: 0.52}),
	"opencode-go/glm-5.3-flash": {
		{Rate: Rate{Input: 0.075, Output: 0.25, Reasoning: 0.25, CacheRead: 0.015}},
		{From: glm53FlashSticker, Rate: Rate{Input: 0.15, Output: 0.50, Reasoning: 0.50, CacheRead: 0.03}},
	},

	// DeepSeek V4. OpenCode Zen matches the direct sticker rate for Flash but not
	// its smaller direct cache-read rate. OpenCode Go and OpenRouter select
	// different serving routes, so all four identities remain separate. DeepSeek
	// does not serve V4 on OpenRouter itself, so the openrouter/ rows keep the
	// listed price from when they were added (see docs/maintenance.md). The
	// opencode/ rows live in the OpenCode Zen block below.
	//
	// The direct deepseek/ rows follow DeepSeek's own pricing page. From
	// 2026-08-16 16:00 UTC DeepSeek charges peak and off-peak rates (peak is
	// double, 01:00-04:00 and 06:00-10:00 UTC on weekdays); Akari does not model
	// time of day and charges the off-peak rate. V4 Pro has been $0.66/$1.98 with
	// $0.022 cached input since then. On 2026-09-10 DeepSeek retired V4 Flash for
	// V4.1 Flash, sold as deepseek-flash at $0.15/$0.60 with $0.003 cached input,
	// and bills the old deepseek-v4-flash name at that price. The earlier windows
	// keep the rates these rows were added with; Flash's rate between the two
	// changes is not published. Corrected 2026-12-14. Sources:
	// https://api-docs.deepseek.com/quick_start/pricing
	// https://api-docs.deepseek.com/updates
	"deepseek/deepseek-flash": flat(Rate{Input: 0.15, Output: 0.60, Reasoning: 0.60, CacheRead: 0.003}),
	"deepseek/deepseek-v4-flash": {
		{Rate: Rate{Input: 0.14, Output: 0.28, Reasoning: 0.28, CacheRead: 0.0028}},
		{From: deepseekV41Flash, Rate: Rate{Input: 0.15, Output: 0.60, Reasoning: 0.60, CacheRead: 0.003}},
	},
	"deepseek/deepseek-v4-pro": {
		{Rate: Rate{Input: 0.435, Output: 0.87, Reasoning: 0.87, CacheRead: 0.003625}},
		{From: deepseekPeakPricing, Rate: Rate{Input: 0.66, Output: 1.98, Reasoning: 1.98, CacheRead: 0.022}},
	},
	// DeepSeek serves its V4.1 Flash 1214 snapshot on OpenRouter itself, at its
	// direct off-peak rate (its peak-hour overrides are not modeled). The MMDD
	// suffix is not a date shape the normalizer strips, so it carries its own
	// row. Verified 2026-12-14:
	// https://openrouter.ai/api/v1/models/deepseek/deepseek-v4.1-flash-1214/endpoints
	"openrouter/deepseek/deepseek-v4.1-flash-1214": flat(Rate{Input: 0.15, Output: 0.60, CacheRead: 0.003}),
	// DeepSeek also serves its V4 Pro 0813 snapshot there, again at its direct
	// off-peak rate. Verified 2027-01-02:
	// https://openrouter.ai/api/v1/models/deepseek/deepseek-v4-pro-0813/endpoints
	"openrouter/deepseek/deepseek-v4-pro-0813": flat(Rate{Input: 0.66, Output: 1.98, CacheRead: 0.022}),
	"opencode-go/deepseek-v4-flash":            flat(Rate{Input: 0.22, Output: 0.66, Reasoning: 0.66, CacheRead: 0.007}),
	"opencode-go/deepseek-v4-pro":              flat(Rate{Input: 0.66, Output: 1.98, Reasoning: 1.98, CacheRead: 0.022}),
	"openrouter/deepseek/deepseek-v4-flash":    flat(Rate{Input: 0.0868, Output: 0.1736, CacheRead: 0.01736}),
	"openrouter/deepseek/deepseek-v4-pro":      flat(Rate{Input: 0.772038, Output: 1.544076, CacheRead: 0.064337}),

	// Other current coding models from the pi and OpenCode catalogs.
	//
	// The direct moonshotai/ rows follow Moonshot's own page. K3-series cache
	// writes are billed by TTL (5-minute writes at the input rate, 1-hour writes
	// at double); pi records no write duration, so the 5-minute rate is the write
	// rate. K2-series models are being retired at the end of December 2026 and
	// keep their rows for past sessions. Verified 2026-12-16:
	// https://platform.kimi.ai/docs/pricing/chat
	//
	// Kimi K3.2 Flash (2026-12-22) is on that page at $0.30/$1.20 with $0.006
	// cached input and $0.30 5-minute writes, flat across its 1M context, though
	// Moonshot's own API sells it only on request so far. Verified 2026-12-23.
	// Moonshot also serves it on OpenRouter, since 2026-12-25, at the same price
	// but with no cache-write rate listed. Verified 2026-12-26:
	// https://openrouter.ai/api/v1/models/moonshotai/kimi-k3.2-flash/endpoints
	"moonshotai/kimi-k3":                    flat(Rate{Input: 3, Output: 15, CacheWrite: 3, CacheRead: 0.30}),
	"moonshotai/kimi-k3.1-pro":              flat(Rate{Input: 2, Output: 10, CacheWrite: 2, CacheRead: 0.20}),
	"moonshotai/kimi-k3.1-pro-highspeed":    flat(Rate{Input: 4, Output: 20, CacheWrite: 4, CacheRead: 0.20}),
	"moonshotai/kimi-k3.2-flash":            flat(Rate{Input: 0.30, Output: 1.20, CacheWrite: 0.30, CacheRead: 0.006}),
	"moonshotai/kimi-k2.6":                  flat(Rate{Input: 0.95, Output: 4, CacheRead: 0.16}),
	"moonshotai/kimi-k2.7-code":             flat(Rate{Input: 0.95, Output: 4, CacheRead: 0.19}),
	"moonshotai/kimi-k2.7-code-highspeed":   flat(Rate{Input: 1.90, Output: 8, CacheRead: 0.38}),
	"kimi-coding/k3":                        flat(Rate{Input: 3, Output: 15, CacheRead: 0.30}),
	"kimi-coding/kimi-for-coding":           flat(Rate{Input: 0.95, Output: 4, CacheRead: 0.19}),
	"kimi-coding/kimi-for-coding-highspeed": flat(Rate{Input: 1.90, Output: 8, CacheRead: 0.38}),
	"openrouter/moonshotai/kimi-k3":         flat(Rate{Input: 3, Output: 15, CacheRead: 0.30}),
	"openrouter/moonshotai/kimi-k3.2-flash": flat(Rate{Input: 0.30, Output: 1.20, CacheRead: 0.006}),
	// Moonshot's standard endpoint, not its highspeed one. It lists no cache-write
	// rate. Verified 2027-01-02:
	// https://openrouter.ai/api/v1/models/moonshotai/kimi-k3.1-pro/endpoints
	"openrouter/moonshotai/kimi-k3.1-pro": flat(Rate{Input: 2, Output: 10, CacheRead: 0.20}),
	"opencode-go/kimi-k3":                 flat(Rate{Input: 3, Output: 15, Reasoning: 15, CacheWrite: 3, CacheRead: 0.30}),
	"minimax/minimax-m2.7":                flat(Rate{Input: 0.30, Output: 1.20, CacheWrite: 0.375, CacheRead: 0.06}),
	// The direct minimax/ rows follow MiniMax's own page, which lists no
	// cache-write rate for M3 and later. M3 is a legacy model sold at a permanent
	// 50% off its standard tier, doubling past 512K input tokens. M2.7 is no
	// longer listed, so its row keeps the rate it was added with. Verified
	// 2026-12-16: https://platform.minimax.io/docs/pricing/overview
	"minimax/minimax-m4":           flat(Rate{Input: 0.80, Output: 3.10, CacheRead: 0.05}),
	"minimax/minimax-m4-highspeed": flat(Rate{Input: 1.60, Output: 6.20, CacheRead: 0.10}),
	"minimax/minimax-m3.1-flash":   flat(Rate{Input: 0.15, Output: 0.60, CacheRead: 0.015}),
	"minimax/minimax-m3": {
		{Rate: Rate{Input: 0.30, Output: 1.20, CacheRead: 0.06}, Long: over(512_000, Rate{Input: 0.60, Output: 2.40, CacheRead: 0.12})},
	},
	// MiniMax also resells DeepSeek's V4.1 Flash 1214 as DeepSeek-Flash, on
	// DeepSeek's own peak/off-peak schedule. Like the direct deepseek/ rows, Akari
	// charges the off-peak rate. Verified 2026-12-17:
	// https://platform.minimax.io/docs/pricing/overview ("Third-Party Models")
	"minimax/deepseek-flash": flat(Rate{Input: 0.15, Output: 0.60, CacheRead: 0.003}),
	// OpenRouter now serves MiniMax M2.7 only through Groq, at $0.60/$1.80 with no
	// cached-input rate. When the route changed is not published, so the window
	// opens on the day it was verified:
	// https://openrouter.ai/api/v1/models/minimax/minimax-m2.7/endpoints.
	"openrouter/minimax/minimax-m2.7": {
		{Rate: Rate{Input: 0.30, Output: 1.20, CacheRead: 0.06}},
		{From: openrouterMiniMaxGroq, Rate: Rate{Input: 0.60, Output: 1.80}},
	},
	// MiniMax serves M4 on OpenRouter itself, at $0.80/$3.10 with $0.05 cached
	// input, the same as OpenCode Go's catalog. Verified 2026-12-12:
	// https://openrouter.ai/api/v1/models/minimax/minimax-m4/endpoints
	"openrouter/minimax/minimax-m4": flat(Rate{Input: 0.80, Output: 3.10, CacheRead: 0.05}),
	// MiniMax serves M3.1 Flash there at its list price, and at half that from
	// 15:00 to 01:00 UTC. The table has no time of day, so it keeps the list price.
	// Verified 2027-01-02:
	// https://openrouter.ai/api/v1/models/minimax/minimax-m3.1-flash/endpoints
	"openrouter/minimax/minimax-m3.1-flash": flat(Rate{Input: 0.15, Output: 0.60, CacheRead: 0.015}),
	"opencode-go/minimax-m2.7":              flat(Rate{Input: 0.30, Output: 1.20, Reasoning: 1.20, CacheRead: 0.06}),
	// OpenRouter serves Gemini 3.7 Flash from Google at Google's own price, plus a
	// cache write: $0.75/$3.75 (cached $0.075, write $0.041667) while Google's
	// introductory rate ran, and $1.50/$7.50 (cached $0.15, write $0.083333) from
	// January 1, 2027. Akari first priced it at half that, the opt-in "flex"
	// endpoints' rate, which ordinary requests do not get; corrected 2026-12-06 for
	// all time, like GPT-5.6 Sol above. Verified 2027-01-01:
	// https://openrouter.ai/api/v1/models/google/gemini-3.7-flash/endpoints
	"openrouter/google/gemini-3.7-flash": {
		{Rate: Rate{Input: 0.75, Output: 3.75, CacheWrite: 0.041667, CacheRead: 0.075}},
		{From: googleGeminiFlashIntroEnd, Rate: Rate{Input: 1.50, Output: 7.50, CacheWrite: 0.083333, CacheRead: 0.15}},
	},
	// OpenRouter's Qwen rows are Alibaba's own default endpoint there. For Qwen3.8
	// Flash that was $0.113/$0.382 with $0.014 cached input and $0.177 cache
	// writes; the row previously carried Alibaba's us-east-1 regional rate.
	// Corrected 2026-12-10 for all time. By 2026-12-13 Alibaba had raised every
	// column by the same third, to $0.15/$0.507078 with $0.018584 cached input and
	// $0.234955 cache writes. When it changed is not published, so the new window
	// opens on the day it was verified. By 2026-12-14 the default and us-east-1
	// endpoints both listed $0.15/$0.47 with $0.016 cached input and $0.20 cache
	// writes, the list rate OpenCode Go and Zen charge, again opening on the day
	// it was verified. Source:
	// https://openrouter.ai/api/v1/models/qwen/qwen3.8-flash/endpoints
	"openrouter/qwen/qwen3.8-flash": {
		{Rate: Rate{Input: 0.113, Output: 0.382, CacheWrite: 0.177, CacheRead: 0.014}},
		{From: openrouterQwen38FlashReprice, Rate: Rate{Input: 0.15, Output: 0.507078, CacheWrite: 0.234955, CacheRead: 0.018584}},
		{From: openrouterQwen38FlashReturn, Rate: Rate{Input: 0.15, Output: 0.47, CacheWrite: 0.20, CacheRead: 0.016}},
	},
	// OpenRouter now lists Qwen3.8 Max under the snapshot name qwen3.8-max-0902,
	// at the same price; the bare name still routes. The MMDD suffix is not a
	// date shape the normalizer strips, so the snapshot carries its own row.
	// Verified 2026-12-06: https://openrouter.ai/api/v1/models
	"openrouter/qwen/qwen3.8-max":      flat(Rate{Input: 2, Output: 6, CacheWrite: 2.50, CacheRead: 0.25}),
	"openrouter/qwen/qwen3.8-max-0902": flat(Rate{Input: 2, Output: 6, CacheWrite: 2.50, CacheRead: 0.25}),
	// Alibaba's default endpoints for its newer Qwen models. Qwen4 Max's price
	// includes the 5% discount OpenRouter lists on it. Verified 2027-01-02:
	// https://openrouter.ai/api/v1/models/qwen/<id>/endpoints
	"openrouter/qwen/qwen4-max":          flat(Rate{Input: 1.425, Output: 4.275, CacheWrite: 1.78125, CacheRead: 0.07125}),
	"openrouter/qwen/qwen4-35b-a3b":      flat(Rate{Input: 0.06, Output: 0.36, CacheWrite: 0.075, CacheRead: 0.003}),
	"openrouter/qwen/qwen3.8-max-prime":  flat(Rate{Input: 4, Output: 12, CacheRead: 0.50}),
	"openrouter/qwen/qwen3.8-omni-flash": flat(Rate{Input: 0.15, Output: 0.47, CacheRead: 0.016}),
	"opencode-go/qwen3.8-flash":          flat(Rate{Input: 0.15, Output: 0.47, Reasoning: 0.47, CacheWrite: 0.20, CacheRead: 0.016}),
	"opencode-go/qwen3.8-max":            flat(Rate{Input: 2, Output: 6, Reasoning: 6, CacheWrite: 2.50, CacheRead: 0.25}),

	// OpenCode Go (provider "opencode-go"), OpenCode's subscription gateway. Go
	// publishes one per-token price per model, the same on every Go plan, which is
	// what its usage limits draw down; Akari values Go usage at that price the way
	// it values ChatGPT-plan usage at OpenAI's. Source: OpenCode's own Go catalog,
	// https://opencode.ai/inference/go/v1/models, verified 2026-12-13 (the Go docs
	// page, https://opencode.ai/docs/console/go/, links it as "the current list of
	// models"). Long-context tiers follow its "context gt N" overrides: Claude
	// Haiku 5.5 over 100K, the GPT Luna models over 272K, Grok 4.7 over 200K,
	// Qwen3.7 Plus over 256K, and MiniMax M3 over 512K. Go doubles DeepSeek V4 Pro,
	// V4.1 Flash, and V4.1 Flash Fast on weekdays 01:00-04:00 and 06:00-10:00 UTC; the table has no
	// time-of-day dimension, so those hours price at the base rate. Free and contributor-free models, and decision and embedding models,
	// are left unpriced.
	"opencode-go/claude-haiku-5-5": {
		{Rate: Rate{Input: 0.10, Output: 0.50, Reasoning: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(100_000, Rate{Input: 0.50, Output: 2.50, Reasoning: 2.50, CacheWrite: 0.625, CacheRead: 0.05})},
	},
	"opencode-go/deepseek-v4.1-flash": flat(Rate{Input: 0.15, Output: 0.60, Reasoning: 0.60, CacheRead: 0.003}),
	// Go sells the Fast variant at half Zen's price. Zen calls it temporary;
	// Go gives no end date.
	"opencode-go/deepseek-v4.1-flash-fast": flat(Rate{Input: 0.30, Output: 1.20, Reasoning: 1.20, CacheRead: 0.006}),
	"opencode-go/gemini-4-argon":           flat(Rate{Input: 4, Output: 20, Reasoning: 20, CacheRead: 0.20}),
	"opencode-go/glm-5.4":                  flat(Rate{Input: 1.40, Output: 4.40, Reasoning: 4.40, CacheRead: 0.26}),
	"opencode-go/gpt-5.6-luna": {
		{Rate: Rate{Input: 0.20, Output: 1.20, Reasoning: 1.20, CacheWrite: 0.25, CacheRead: 0.02}, Long: over(openaiLong, Rate{Input: 0.40, Output: 1.80, Reasoning: 1.80, CacheWrite: 0.50, CacheRead: 0.04})},
	},
	"opencode-go/gpt-6-luna": {
		{Rate: Rate{Input: 0.10, Output: 0.50, Reasoning: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(openaiLong, Rate{Input: 0.20, Output: 0.75, Reasoning: 0.75, CacheWrite: 0.25, CacheRead: 0.02})},
	},
	"opencode-go/grok-4.7": {
		{Rate: Rate{Input: 2, Output: 6, Reasoning: 6, CacheRead: 0.50}, Long: over(200_000, Rate{Input: 4, Output: 12, Reasoning: 12, CacheRead: 1})},
	},
	"opencode-go/hy4":           flat(Rate{Input: 0.834, Output: 2.501, Reasoning: 2.501, CacheRead: 0.042}),
	"opencode-go/hy4-flash":     flat(Rate{Input: 0.07, Output: 0.281, Reasoning: 0.281, CacheRead: 0.003}),
	"opencode-go/kimi-k3.1-pro": flat(Rate{Input: 2, Output: 10, Reasoning: 10, CacheWrite: 2, CacheRead: 0.20}),
	// Kimi K3.1 Pro Fast joined Go on 2026-12-20 at Zen's price for it.
	"opencode-go/kimi-k3.1-pro-fast": flat(Rate{Input: 4, Output: 20, Reasoning: 20, CacheWrite: 4, CacheRead: 0.40}),
	// Go added Kimi K3.2 Flash on 2026-12-22 at Moonshot's price. Verified
	// 2026-12-23: https://opencode.ai/inference/go/v1/models
	"opencode-go/kimi-k3.2-flash": flat(Rate{Input: 0.30, Output: 1.20, Reasoning: 1.20, CacheWrite: 0.30, CacheRead: 0.006}),
	"opencode-go/longcat-2.5":     flat(Rate{Input: 0.30, Output: 1.20, Reasoning: 1.20, CacheRead: 0.006}),
	"opencode-go/mimo-v2.6-flash": flat(Rate{Input: 0.14, Output: 0.28, Reasoning: 0.28, CacheRead: 0.0028}),
	"opencode-go/mimo-v2.6-pro":   flat(Rate{Input: 0.435, Output: 0.87, Reasoning: 0.87, CacheRead: 0.003625}),
	"opencode-go/minimax-m3": {
		{Rate: Rate{Input: 0.30, Output: 1.20, Reasoning: 1.20, CacheRead: 0.06}, Long: over(512_000, Rate{Input: 0.60, Output: 2.40, Reasoning: 2.40, CacheRead: 0.12})},
	},
	"opencode-go/minimax-m3.1-flash":         flat(Rate{Input: 0.15, Output: 0.60, Reasoning: 0.60, CacheRead: 0.015}),
	"opencode-go/minimax-m4":                 flat(Rate{Input: 0.80, Output: 3.10, Reasoning: 3.10, CacheRead: 0.05}),
	"opencode-go/muse-spark-1.2-contributor": flat(Rate{Input: 0.10, Output: 0.20, Reasoning: 0.20, CacheRead: 0.002}),
	"opencode-go/muse-spark-1.3-contributor": flat(Rate{Input: 0.10, Output: 0.20, Reasoning: 0.20, CacheRead: 0.002}),
	"opencode-go/muse-ember-1.1":             flat(Rate{Input: 0.07, Output: 0.35, Reasoning: 0.35, CacheRead: 0.002}),
	"opencode-go/qwen3.7-plus": {
		{Rate: Rate{Input: 0.40, Output: 1.60, Reasoning: 1.60, CacheWrite: 0.50, CacheRead: 0.04}, Long: over(256_000, Rate{Input: 1.20, Output: 4.80, Reasoning: 4.80, CacheWrite: 1.50, CacheRead: 0.12})},
	},
	// Go lists Qwen4 Max's 5-minute cache write ($1.875) and 1-hour write ($3).
	// OpenCode records no write duration, so the 5-minute rate is the write rate.
	"opencode-go/qwen4-max": flat(Rate{Input: 1.50, Output: 4.50, Reasoning: 4.50, CacheWrite: 1.875, CacheRead: 0.075}),
	"opencode-go/step-5":    flat(Rate{Input: 1, Output: 2.70, Reasoning: 2.70, CacheRead: 0.10}),
	// Go sells Subquadratic's SubQ Savant 1.4 and 1.5 (2026-12-22) at one price for
	// both, flat across their 4M context. Verified 2026-12-24:
	// https://opencode.ai/inference/go/v1/models
	"opencode-go/subq-savant-1.4": flat(Rate{Input: 0.10, Output: 0.50, Reasoning: 0.50, CacheRead: 0.01}),
	"opencode-go/subq-savant-1.5": flat(Rate{Input: 0.10, Output: 0.50, Reasoning: 0.50, CacheRead: 0.01}),

	// Google's own Gemini routes. "google" is the Gemini API key route in OpenCode
	// and pi. "google-ai-plan" (OpenCode) and "google-ai-ultra" (pi) are Google AI
	// plan sign-ins that bill these models to a subscription; like openai-codex,
	// Akari values that usage at the API list price (pi records it as $0). The
	// plan routes serve exactly these five models. Gemini Helium became the
	// default plan model in OpenCode 2.6.5 (2026-12-19) and pi 1.11.0 (2026-12-21):
	// https://github.com/anomalyco/opencode/releases/tag/v2.6.5
	// https://github.com/earendil-works/pi/releases/tag/v1.11.0
	// gemini-flash-lite-latest is a moving alias with no price of its own and
	// stays unpriced. Each route has its own keys because there are no
	// unqualified gemini-* keys to fall back to.
	"google/gemini-4-argon":                 googleGemini4(googleGemini4Carbon, googleGemini4CarbonPaidWrites),
	"google/gemini-4-carbon":                googleCarbon(),
	"google/gemini-4-neon":                  googleGemini4(googleGemini4Neon, googleGemini4NeonPaidWrites),
	"google/gemini-4-hydrogen":              googleGemini4(googleGemini4Hydrogen, googleGemini4HydrogenPaidWrites),
	"google/gemini-helium":                  googleGemini4(googleGemini4Hydrogen, googleGemini4HydrogenPaidWrites),
	"google/gemini-3.5-flash-lite":          flat(googleGemini35FlashLite),
	"google/gemini-3.6-flash":               googleFlash(),
	"google/gemini-3.7-flash":               googleFlash(),
	"google/gemini-3.8-flash":               googleFlash(),
	"google-ai-plan/gemini-4-carbon":        googleCarbon(),
	"google-ai-plan/gemini-4-neon":          googleGemini4(googleGemini4Neon, googleGemini4NeonPaidWrites),
	"google-ai-plan/gemini-4-hydrogen":      googleGemini4(googleGemini4Hydrogen, googleGemini4HydrogenPaidWrites),
	"google-ai-plan/gemini-helium":          googleGemini4(googleGemini4Hydrogen, googleGemini4HydrogenPaidWrites),
	"google-ai-plan/gemini-3.5-flash-lite":  flat(googleGemini35FlashLite),
	"google-ai-ultra/gemini-4-carbon":       googleCarbon(),
	"google-ai-ultra/gemini-4-neon":         googleGemini4(googleGemini4Neon, googleGemini4NeonPaidWrites),
	"google-ai-ultra/gemini-4-hydrogen":     googleGemini4(googleGemini4Hydrogen, googleGemini4HydrogenPaidWrites),
	"google-ai-ultra/gemini-helium":         googleGemini4(googleGemini4Hydrogen, googleGemini4HydrogenPaidWrites),
	"google-ai-ultra/gemini-3.5-flash-lite": flat(googleGemini35FlashLite),
	// Older models still on Google's pricing page and in OpenCode's and pi's
	// Gemini API catalogs. Text, image, and video input rates; audio input costs
	// more and is not modeled. Gemini 3.1 Pro charges its higher tier on prompts
	// "> 200k tokens", and the -customtools variant shares its price.
	"google/gemini-3.1-pro-preview": {
		{Rate: Rate{Input: 2, Output: 12, CacheRead: 0.20}, Long: over(200_000, Rate{Input: 4, Output: 18, CacheRead: 0.40})},
	},
	"google/gemini-3.1-pro-preview-customtools": {
		{Rate: Rate{Input: 2, Output: 12, CacheRead: 0.20}, Long: over(200_000, Rate{Input: 4, Output: 18, CacheRead: 0.40})},
	},
	"google/gemini-3-flash-preview": flat(Rate{Input: 0.50, Output: 3, CacheRead: 0.05}),
	"google/gemini-3.1-flash-lite":  flat(Rate{Input: 0.25, Output: 1.50, CacheRead: 0.025}),
	"google/gemini-2.5-flash-lite":  flat(Rate{Input: 0.10, Output: 0.40, CacheRead: 0.01}),

	// OpenCode Zen (provider "opencode"), OpenCode's pay-as-you-go gateway. Zen
	// sells each model at one fixed price, with no routing to cheaper hosts, so
	// these rates are exact rather than estimates (contrast OpenRouter, whose
	// entries are its listed price and whose upstream host is not logged). The
	// block mirrors the token-billed chat models on https://opencode.ai/docs/console/models/,
	// verified 2026-12-02 against the same rates in models.dev's opencode catalog.
	// Free models stay unpriced, like Z.AI's free tiers, and so do the embedding,
	// image, voice, and "decision" models no coding session reports. Zen's long-
	// context tiers price the whole request, like OpenAI's and Anthropic's.
	// Reasoning bills at output (RateAt fills it for provider-qualified keys).
	//
	// Rows whose price moved since the 2026-08-28 snapshot keep the old rate
	// before zenVerified, so usage already reported keeps its cost. glm-5.2 and
	// deepseek-v4-flash are no longer sold on Zen and keep their last rates. The
	// GLM-5.3, DeepSeek V4.1 Flash, and Mistral Large 4 rates are discounts Zen
	// publishes with no end date: when Zen drops one, add a dated window.
	//
	// Amazon Ergo 1.0 bills cache writes at 1.25x input. Verified 2026-12-08:
	// https://opencode.ai/docs/console/models/
	"opencode/amazon-ergo-1.0":  flat(Rate{Input: 1.10, Output: 3.30, CacheWrite: 1.375, CacheRead: 0.033}),
	"opencode/claude-fable-5":   flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheRead: 1}),
	"opencode/claude-fable-5-1": flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheRead: 0.25}),
	"opencode/claude-fable-5-2": flat(Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.20}),
	"opencode/claude-haiku-4-5": flat(Rate{Input: 1, Output: 5, CacheWrite: 1.25, CacheRead: 0.10}),
	"opencode/claude-haiku-5-5": {
		{Rate: Rate{Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(100_000, Rate{Input: 0.50, Output: 2.50, CacheWrite: 0.625, CacheRead: 0.05})},
	},
	"opencode/claude-opus-4-5": flat(Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheRead: 0.50}),
	"opencode/claude-opus-4-6": flat(Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheRead: 0.50}),
	"opencode/claude-opus-4-7": flat(Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheRead: 0.50}),
	"opencode/claude-opus-4-8": flat(Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheRead: 0.50}),
	"opencode/claude-opus-5":   flat(Rate{Input: 5, Output: 25, CacheWrite: 6.25, CacheRead: 0.50}),
	"opencode/claude-opus-5-5": flat(Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.20}),
	// Zen sells Opus 5.6 and Sonnet 5.6 at Anthropic's list prices. Verified
	// 2026-12-22: https://opencode.ai/docs/console/models/
	"opencode/claude-opus-5-6": flat(Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.20}),
	"opencode/claude-sonnet-4-5": {
		{Rate: Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.30}, Long: over(200_000, Rate{Input: 6, Output: 22.50, CacheWrite: 7.50, CacheRead: 0.60})},
	},
	"opencode/claude-sonnet-4-6":   flat(Rate{Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.30}),
	"opencode/claude-sonnet-5":     flat(Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.20}),
	"opencode/claude-sonnet-5-5":   flat(Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}),
	"opencode/claude-sonnet-5-6":   flat(Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}),
	"opencode/deepseek-v4-pro":     flat(Rate{Input: 1.74, Output: 3.48, CacheRead: 0.145}),
	"opencode/deepseek-v4.1-flash": flat(Rate{Input: 0.12, Output: 0.48, CacheRead: 0.0024}),
	// DeepSeek V4.1 Flash Fast and Ultra Fast, faster servings of V4.1 Flash, are
	// separate Zen models at their own undiscounted prices, both temporary.
	// Ultra Fast verified 2026-12-07, Fast 2026-12-15:
	// https://opencode.ai/docs/console/models/
	"opencode/deepseek-v4.1-flash-fast":       flat(Rate{Input: 0.60, Output: 2.40, CacheRead: 0.012}),
	"opencode/deepseek-v4.1-flash-ultra-fast": flat(Rate{Input: 1.20, Output: 4.80, CacheRead: 0.024}),
	"opencode/gemini-3.5-flash":               flat(Rate{Input: 1.50, Output: 9, CacheRead: 0.15}),
	"opencode/gemini-3.5-flash-lite":          flat(Rate{Input: 0.30, Output: 2.50, CacheRead: 0.03}),
	"opencode/gemini-3.6-flash": {
		{Rate: zenGeminiFlashPromo},
		{From: zenGeminiFlashPromoEnd, Rate: zenGeminiFlash},
	},
	"opencode/gemini-3.7-flash": {
		{Rate: zenGeminiFlash},
		{From: zenVerified, Rate: zenGeminiFlashPromo},
		{From: zenGeminiFlashPromoEnd, Rate: zenGeminiFlash},
	},
	"opencode/gemini-3.8-flash": {
		{Rate: zenGeminiFlashPromo},
		{From: zenGeminiFlashPromoEnd, Rate: zenGeminiFlash},
	},
	"opencode/gemini-4-argon": {
		{Rate: zenGemini4Promo},
		{From: zenGemini4PromoEnd, Rate: zenGemini4},
	},
	"opencode/gemini-4-carbon": {
		{Rate: zenGemini4Promo},
		{From: zenGemini4PromoEnd, Rate: zenGemini4},
	},
	"opencode/gemini-4-hydrogen": flat(Rate{Input: 1.50, Output: 7.50, CacheRead: 0.075}),
	"opencode/gemini-4-neon":     flat(Rate{Input: 3, Output: 15, CacheRead: 0.15}),
	"opencode/gemini-helium":     flat(Rate{Input: 1.50, Output: 7.50, CacheRead: 0.075}),
	"opencode/glm-5.3":           flat(Rate{Input: 0.56, Output: 1.76, CacheRead: 0.104}),
	"opencode/glm-5.3-flash":     flat(Rate{Input: 0.15, Output: 0.50, CacheRead: 0.03}),
	// GLM 5.3 Fast and Kimi K3.1 Pro Fast were faster servings at their own
	// prices. Zen dropped both on 2026-12-30 and Go no longer lists them, so the
	// rows keep their last rates for past sessions. Gemini Helium, these two, and Muse Ember
	// 1.1 verified 2026-12-19: https://opencode.ai/docs/console/models/
	"opencode/glm-5.3-fast":        flat(Rate{Input: 2.80, Output: 8.80, CacheRead: 0.52}),
	"opencode/gpt-5":               flat(Rate{Input: 1.07, Output: 8.50, CacheRead: 0.107}),
	"opencode/gpt-5-codex":         flat(Rate{Input: 1.07, Output: 8.50, CacheRead: 0.107}),
	"opencode/gpt-5-nano":          flat(Rate{Input: 0.05, Output: 0.40, CacheRead: 0.005}),
	"opencode/gpt-5.1":             flat(Rate{Input: 1.07, Output: 8.50, CacheRead: 0.107}),
	"opencode/gpt-5.1-codex":       flat(Rate{Input: 1.07, Output: 8.50, CacheRead: 0.107}),
	"opencode/gpt-5.1-codex-max":   flat(Rate{Input: 1.25, Output: 10, CacheRead: 0.125}),
	"opencode/gpt-5.1-codex-mini":  flat(Rate{Input: 0.25, Output: 2, CacheRead: 0.025}),
	"opencode/gpt-5.2":             flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"opencode/gpt-5.2-codex":       flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"opencode/gpt-5.3-codex":       flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"opencode/gpt-5.3-codex-spark": flat(Rate{Input: 1.75, Output: 14, CacheRead: 0.175}),
	"opencode/gpt-5.4": {
		{Rate: Rate{Input: 2.50, Output: 15, CacheRead: 0.25}, Long: over(openaiLong, Rate{Input: 5, Output: 22.50, CacheRead: 0.50})},
	},
	"opencode/gpt-5.4-mini": flat(Rate{Input: 0.75, Output: 4.50, CacheRead: 0.075}),
	"opencode/gpt-5.4-nano": flat(Rate{Input: 0.20, Output: 1.25, CacheRead: 0.02}),
	"opencode/gpt-5.4-pro":  flat(Rate{Input: 30, Output: 180, CacheRead: 30}),
	"opencode/gpt-5.5": {
		{Rate: Rate{Input: 5, Output: 30, CacheRead: 0.50}, Long: over(openaiLong, Rate{Input: 10, Output: 45, CacheRead: 1})},
	},
	"opencode/gpt-5.5-pro": flat(Rate{Input: 30, Output: 180, CacheRead: 30}),
	"opencode/gpt-5.6-luna": {
		{Rate: Rate{Input: 0.20, Output: 1.20, CacheWrite: 0.25, CacheRead: 0.02}, Long: over(openaiLong, Rate{Input: 0.40, Output: 1.80, CacheWrite: 0.50, CacheRead: 0.04})},
	},
	"opencode/gpt-5.6-sol": {
		{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.20}},
		{From: zenVerified, Rate: Rate{Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 8, Output: 30, CacheWrite: 10, CacheRead: 0.80})},
	},
	"opencode/gpt-5.6-terra": {
		{Rate: Rate{Input: 2.50, Output: 15, CacheWrite: 3.125, CacheRead: 0.25}},
		{From: zenVerified, Rate: Rate{Input: 2, Output: 12, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 18, CacheWrite: 5, CacheRead: 0.40})},
	},
	"opencode/gpt-6-astra": {
		{Rate: Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheRead: 1}, Long: over(openaiLong, Rate{Input: 20, Output: 75, CacheWrite: 25, CacheRead: 2})},
	},
	"opencode/gpt-6-luna": {
		{Rate: Rate{Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheRead: 0.01}, Long: over(openaiLong, Rate{Input: 0.20, Output: 0.75, CacheWrite: 0.25, CacheRead: 0.02})},
	},
	"opencode/gpt-6-sol": {
		{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.20}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.40})},
	},
	"opencode/gpt-6.1-sol": {
		{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})},
	},
	"opencode/gpt-6.2-astra": {
		{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})},
	},
	"opencode/gpt-6.2-sol": {
		{Rate: Rate{Input: 2, Output: 10, CacheWrite: 2.50, CacheRead: 0.10}, Long: over(openaiLong, Rate{Input: 4, Output: 15, CacheWrite: 5, CacheRead: 0.20})},
	},
	"opencode/gpt-6.3-astra": {
		{Rate: Rate{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.40}, Long: over(openaiLong, Rate{Input: 16, Output: 60, CacheWrite: 20, CacheRead: 0.80})},
	},
	"opencode/grok-4.5": {
		{Rate: Rate{Input: 2, Output: 6, CacheRead: 0.30}, Long: over(200_000, Rate{Input: 4, Output: 12, CacheRead: 0.60})},
	},
	"opencode/grok-4.6": {
		{Rate: Rate{Input: 2, Output: 6, CacheRead: 0.50}, Long: over(200_000, Rate{Input: 4, Output: 12, CacheRead: 1})},
	},
	"opencode/grok-4.7": {
		{Rate: Rate{Input: 2, Output: 6, CacheRead: 0.50}, Long: over(200_000, Rate{Input: 4, Output: 12, CacheRead: 1})},
	},
	"opencode/grok-build-0.1": flat(Rate{Input: 1, Output: 2, CacheRead: 0.20}),
	// Kimi K2.5 and K2.6 are still on Zen's price list (2026-12-03) though K2.5 is
	// also in its deprecated list; Zen publishes no cache-write rate for either.
	"opencode/kimi-k2.5":          flat(Rate{Input: 0.60, Output: 3, CacheRead: 0.10}),
	"opencode/kimi-k2.6":          flat(Rate{Input: 0.95, Output: 4, CacheRead: 0.16}),
	"opencode/kimi-k3":            flat(Rate{Input: 3, Output: 15, CacheWrite: 3, CacheRead: 0.30}),
	"opencode/kimi-k3.1-pro":      flat(Rate{Input: 2, Output: 10, CacheWrite: 2, CacheRead: 0.20}),
	"opencode/kimi-k3.1-pro-fast": flat(Rate{Input: 4, Output: 20, CacheWrite: 4, CacheRead: 0.40}),
	"opencode/minimax-m2.5":       flat(Rate{Input: 0.30, Output: 1.20, CacheRead: 0.06}),
	"opencode/minimax-m2.7":       flat(Rate{Input: 0.30, Output: 1.20, CacheRead: 0.06}),
	"opencode/minimax-m3":         flat(Rate{Input: 0.30, Output: 1.20, CacheRead: 0.06}),
	// Hy4, MiniMax M3.1 Flash (whose cache writes bill at the input rate), and
	// Nemotron 3.5 Super VL. Verified 2026-12-20:
	// https://opencode.ai/docs/console/models/
	"opencode/hy4":                   flat(Rate{Input: 0.834, Output: 2.501, CacheRead: 0.042}),
	"opencode/minimax-m3.1-flash":    flat(Rate{Input: 0.15, Output: 0.60, CacheWrite: 0.15, CacheRead: 0.015}),
	"opencode/nemotron-3.5-super-vl": flat(Rate{Input: 0.15, Output: 0.50, CacheRead: 0.02}),
	"opencode/mistral-large-4":       flat(Rate{Input: 0.68, Output: 2.09, CacheRead: 0.07}),
	"opencode/muse-ember-1.0": {
		{Rate: Rate{Input: 0.10, Output: 0.50, CacheRead: 0.004}, Long: over(200_000, Rate{Input: 0.30, Output: 1.50, CacheRead: 0.012})},
	},
	"opencode/muse-ember-1.1":    flat(Rate{Input: 0.07, Output: 0.35, CacheRead: 0.002}),
	"opencode/muse-spark-1.2":    flat(Rate{Input: 1.25, Output: 4.25, CacheRead: 0.15}),
	"opencode/muse-spark-1.3":    flat(Rate{Input: 1.25, Output: 4.25, CacheRead: 0.15}),
	"opencode/muse-wonder-1.0":   flat(Rate{Input: 4, Output: 20, CacheRead: 0.20}),
	"opencode/qwen3.5-plus":      flat(Rate{Input: 0.20, Output: 1.20, CacheWrite: 0.25, CacheRead: 0.02}),
	"opencode/qwen3.6-plus":      flat(Rate{Input: 0.50, Output: 3, CacheWrite: 0.625, CacheRead: 0.05}),
	"opencode/qwen3.8-flash":     flat(Rate{Input: 0.15, Output: 0.47, CacheWrite: 0.20, CacheRead: 0.016}),
	"opencode/qwen3.8-max":       flat(Rate{Input: 2, Output: 6, CacheWrite: 2.50, CacheRead: 0.25}),
	"opencode/glm-5.2":           flat(Rate{Input: 1.40, Output: 4.40, CacheRead: 0.26}),
	"opencode/deepseek-v4-flash": flat(Rate{Input: 0.14, Output: 0.28, CacheRead: 0.028}),
	// Qwen3.8 Omni Flash bills cache writes at the input rate. Verified 2026-12-10:
	// https://opencode.ai/docs/console/models/
	"opencode/qwen3.8-omni-flash": flat(Rate{Input: 0.113, Output: 0.382, CacheWrite: 0.113, CacheRead: 0.014}),
	// Zen sells SubQ Savant 1.4 and 1.5 at OpenCode Go's price for them. Verified
	// 2026-12-29: https://opencode.ai/docs/console/models/
	"opencode/subq-savant-1.4": flat(Rate{Input: 0.10, Output: 0.50, CacheRead: 0.01}),
	"opencode/subq-savant-1.5": flat(Rate{Input: 0.10, Output: 0.50, CacheRead: 0.01}),

	// xAI Grok, as served through the Grok CLI (grok.com accounts). The Grok
	// reducer prefers turn_completed costUsdTicks when present (1 tick = 1e-10
	// USD); these rates are the fallback for turns that omit ticks, and for
	// Grok models reached through OpenCode or OpenRouter. They were fitted from
	// CLI telemetry (Aug 2026) and match sticker billing on some turns, with
	// reasoning billed inside output. Live billed amounts often disagree (a
	// promo multiplier, a different route). Grok 4.5 differs from 4.6 and 4.7
	// only on cached reads. cacheCreationTokens is live in the schema but zero on every
	// observed turn, and no write rate is published or derivable until one is
	// nonzero, so CacheWrite stays unset like the pre-5.6 OpenAI keys.
	// Before wiring a Grok long-context tier, note that one Grok usage row can
	// total several requests in a prompt, so the per-row tier check would
	// misclassify it. Tiering needs per-request token counts first.
	// Grok 4.7 has the same standard rate as 4.6 below 200k prompt tokens:
	// https://docs.x.ai/developers/release-notes
	"grok-4.6": flat(Rate{Input: 2, Output: 6, CacheRead: 0.50}),
	"grok-4.7": flat(Rate{Input: 2, Output: 6, CacheRead: 0.50}),
	"grok-4.5": flat(Rate{Input: 2, Output: 6, CacheRead: 0.30}),
	// Grok 5 Beta, which xAI opens to selected enterprise teams only, sells at 50%
	// off its $2/$6 list price (cached $0.20) "during the beta", with no end date:
	// when the beta ends, add a dated window. Verified 2027-01-01:
	// https://docs.x.ai/developers/pricing
	"grok-5-beta":          flat(Rate{Input: 1, Output: 3, CacheRead: 0.10}),
	"opencode-go/grok-4.6": flat(Rate{Input: 2, Output: 6, Reasoning: 6, CacheRead: 0.50}),
	// OpenRouter reports one usage record per request, so its Grok row can carry
	// xAI's long-context tier, which xAI's own endpoint there charges from 200K
	// prompt tokens inclusive (xAI: "≥ 200k tokens"; OpenRouter:
	// min_prompt_tokens 200000). Verified 2026-12-11:
	// https://openrouter.ai/api/v1/models/x-ai/grok-4.6/endpoints and
	// https://docs.x.ai/developers/pricing
	"openrouter/x-ai/grok-4.6": {
		{Rate: Rate{Input: 2, Output: 6, CacheRead: 0.50}, Long: &LongContext{MinPrompt: 200_000, Rate: Rate{Input: 4, Output: 12, CacheRead: 1}}},
	},
	// Grok 4.7 has the same price and tier there. Verified 2027-01-02:
	// https://openrouter.ai/api/v1/models/x-ai/grok-4.7/endpoints
	"openrouter/x-ai/grok-4.7": {
		{Rate: Rate{Input: 2, Output: 6, CacheRead: 0.50}, Long: &LongContext{MinPrompt: 200_000, Rate: Rate{Input: 4, Output: 12, CacheRead: 1}}},
	},
	// Grok 4.3 and the Grok 4.20 models, an older and cheaper line that xAI
	// still serves: $1.25/$2.50 with $0.20 cached input below 200k prompt
	// tokens. The 4.20 IDs carry xAI's fixed release date (0309) as part of
	// the ID, not a snapshot suffix that normalize strips, so each is keyed as
	// written. The -latest aliases move with xAI's releases, so they stay
	// unpriced. Verified 2026-11-26: https://docs.x.ai/developers/pricing
	"grok-4.3":                     flat(Rate{Input: 1.25, Output: 2.50, CacheRead: 0.20}),
	"grok-4.20-0309-reasoning":     flat(Rate{Input: 1.25, Output: 2.50, CacheRead: 0.20}),
	"grok-4.20-0309-non-reasoning": flat(Rate{Input: 1.25, Output: 2.50, CacheRead: 0.20}),
	"grok-4.20-multi-agent-0309":   flat(Rate{Input: 1.25, Output: 2.50, CacheRead: 0.20}),
	// Grok Build 0.1, the early-access coding model (end of life 2026-11-19).
	// Standard rate below 200k prompt tokens, verified 2026-11-22:
	// https://docs.x.ai/developers/pricing
	"grok-build-0.1": flat(Rate{Input: 1, Output: 2, CacheRead: 0.20}),
}

// undisclosedRates holds exact rates for models whose identifiers are not safe to
// publish yet. Unknown models are undisclosed by default, so an EAP model needs an
// entry here only when Akari also knows how to estimate its cost. Moving an entry
// from here to table is the explicit release decision and requires a parse epoch bump.
var undisclosedRates = map[string][]DatedRate{
	// Invitation-only predecessor to the released Mythos 5 model.
	"claude-mythos-preview": flat(Rate{Input: 10, Output: 50, CacheWrite: 12.50, CacheWrite1h: 20, CacheRead: 1.00}),
}

// publicUnpricedModels is the exact allowlist for released models that have no
// rate-table estimate. It stays separate from table so disclosure never implies
// that Akari knows a price.
var publicUnpricedModels = map[string]struct{}{}

// directProviderFallbacks are transcript providers whose input, output, and
// cache rates are already represented by Akari's legacy unqualified keys.
// Router and gateway providers never inherit these direct rates.
//
// "openai" is OpenAI's own API, the route OpenCode and pi record as
// openai/<model>. Every unqualified OpenAI key is OpenAI's published list
// price, so openai/gpt-5.5 prices like gpt-5.5, long-context tier included. An
// explicit openai/ key still wins over the fallback, which is how the GPT-5.6
// and GPT-6 routes keep their own entries. If OpenAI ever prices a model
// differently in Codex than on the API, give the openai/ route its own key.
var directProviderFallbacks = map[string]bool{
	"anthropic":    true,
	"openai":       true,
	"openai-codex": true,
	"xai":          true,
}

// datedSnapshot matches a trailing release-date suffix in either the Anthropic
// form (-20250514) or the OpenAI form (-2025-08-07). Stripping it maps a dated
// model ID back to its canonical key so both forms price identically.
var datedSnapshot = regexp.MustCompile(`-(?:\d{8}|\d{4}-\d{2}-\d{2})$`)

// normalize lowercases, trims, and strips a trailing release-date snapshot from a
// model ID so both the alias and the dated form match one table key. It returns the
// empty string for input that normalizes to nothing (a bare date, whitespace), which
// the callers treat as unknown.
func normalize(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	return datedSnapshot.ReplaceAllString(model, "")
}

// windowAt returns the rate window in effect at time `at`, walking the
// From-ascending windows and keeping the last one whose From is at or before `at`.
// A zero `at` (an undated usage event) selects the first window, which is the flat
// rate for a single-window model and the earliest window for a multi-window one;
// parse-time pricing makes the same choice for an undated row, so a rollup and a
// from-scratch recompute agree.
func windowAt(rates []DatedRate, at time.Time) DatedRate {
	w := rates[0]
	for _, dr := range rates[1:] {
		if dr.From.After(at) {
			break
		}
		w = dr
	}
	return w
}

func ratesFor(model string) ([]DatedRate, bool) {
	rates, ok := table[model]
	if !ok {
		rates, ok = undisclosedRates[model]
	}
	return rates, ok
}

func publicModel(model string) bool {
	if _, ok := table[model]; ok {
		return true
	}
	_, ok := publicUnpricedModels[model]
	return ok
}

// ModelNamePublic reports whether a model identifier is safe to expose on a
// publicly shared overview. The catalog is an exact, fail-closed allowlist:
// unknown and explicitly undisclosed models return false. It uses the same
// normalization and direct-provider fallback as pricing.
func ModelNamePublic(model string) bool {
	model = normalize(model)
	if model == "" {
		return false
	}
	if publicModel(model) {
		return true
	}
	if provider, unqualified, found := strings.Cut(model, "/"); found && directProviderFallbacks[provider] {
		return publicModel(unqualified)
	}
	return false
}

// lookupWindows resolves a model string to its rate windows: normalized
// (lowercased, trimmed, and stripped of a trailing release-date snapshot), matched
// exactly against the table, with the direct-provider fallback for unqualified keys.
func lookupWindows(model string) ([]DatedRate, bool) {
	model = normalize(model)
	if model == "" {
		return nil, false
	}
	rates, ok := ratesFor(model)
	if !ok {
		if provider, unqualified, found := strings.Cut(model, "/"); found && directProviderFallbacks[provider] {
			rates, ok = ratesFor(unqualified)
		}
	}
	return rates, ok
}

// windowFor resolves a model to the rate window in effect at `at` (see
// lookupWindows and windowAt), and reports whether the model string was
// provider-qualified, which decides how an unset Reasoning rate fills in.
func windowFor(model string, at time.Time) (w DatedRate, qualified, ok bool) {
	rates, ok := lookupWindows(model)
	if !ok {
		return DatedRate{}, false, false
	}
	return windowAt(rates, at), strings.Contains(normalize(model), "/"), true
}

// longContext reports whether a request with this prompt volume pays the window's
// long-context tier. A window with no tier never does.
func (w DatedRate) longContext(input, cacheRead, cacheWrite int64) bool {
	return w.Long != nil && input+cacheRead+cacheWrite >= w.Long.MinPrompt
}

// rate is the window's rate for one tier, with a qualified route's unset
// Reasoning rate filled from Output. A fast request on a window with a fast rate
// pays it whatever its prompt size, since fast-mode pricing covers the full
// context window; a fast request on a window without one prices like a standard
// request, long-context tier included.
func (w DatedRate) rate(tier Tier, qualified bool) Rate {
	r := w.Rate
	switch {
	case tier.Fast && w.Fast != nil:
		r = *w.Fast
	case tier.LongContext && w.Long != nil:
		r = w.Long.Rate
	}
	if qualified && r.Reasoning == 0 {
		r.Reasoning = r.Output
	}
	return r
}

// RateAt returns the rate for a model at a point in time, and whether it was found.
// The model string is normalized (lowercased, trimmed, and stripped of a trailing
// release-date snapshot) and then matched exactly against the table. There is no prefix
// matching: a key prices only its exact model, so a model we have not listed reports
// known=false rather than inheriting a neighbor's price. The time selects the
// date-effective window (see windowAt). RateAt always returns the window's
// standard short-context rate; RateAtTier applies a request's tier.
func RateAt(model string, at time.Time) (Rate, bool) {
	return RateAtTier(model, at, Tier{})
}

// RateAtTier is RateAt with a request's tier applied: a fast request pays the
// window's fast rate where it has one, and otherwise a long-context request pays
// the window's long-context rate where it has one, each for the whole request. A
// window without the matching rate prices the request at its standard rate.
func RateAtTier(model string, at time.Time, tier Tier) (Rate, bool) {
	w, qualified, ok := windowFor(model, at)
	if !ok {
		return Rate{}, false
	}
	return w.rate(tier, qualified), true
}

// IsLongContext reports whether one request pays its model's long-context tier:
// the window in effect at `at` has a tier and the request's prompt volume
// (uncached input plus cache reads plus cache writes) reaches the tier's
// MinPrompt. An unknown model, or a window without a tier, is never long. This is
// the per-request price tier the rebuild stores on each usage event
// (usage_events.long_context), so the aggregate cache-savings paths can group by it.
//
// Classify one request, never an aggregate: two short prompts can sum past a
// cutoff without either belonging to the tier, so a summed bucket cannot
// re-derive the flag from its own sums.
func IsLongContext(model string, at time.Time, input, cacheRead, cacheWrite int64) bool {
	w, _, ok := windowFor(model, at)
	return ok && w.longContext(input, cacheRead, cacheWrite)
}

// Cost returns the estimated USD cost for a token count under a model at the time
// the usage occurred, and whether the model had a rate. Token counts are in
// tokens (not millions). cacheWrite is every cache-write token; cacheWrite1h is
// the share of them that bought Anthropic's 1-hour cache, priced at the 1-hour
// write rate while the rest pay CacheWrite. An unknown model returns zero and false. The time
// selects the date-effective rate window. fast reports that the request ran in
// fast mode, which prices it at the window's fast rate where the model has one
// (see DatedRate.Fast). The prompt volume selects the
// long-context tier for the models that publish one (see IsLongContext), and the
// tier prices the full request, so Cost classifies the request itself; callers
// always pass one request's counts, never an aggregate.
func Cost(model string, at time.Time, fast bool, input, output, cacheWrite, cacheWrite1h, cacheRead, reasoning int) (float64, bool) {
	w, qualified, ok := windowFor(model, at)
	if !ok {
		return 0, false
	}
	r := w.rate(Tier{
		LongContext: w.longContext(int64(input), int64(cacheRead), int64(cacheWrite)),
		Fast:        fast,
	}, qualified)
	const million = 1_000_000.0
	cost := float64(input)/million*r.Input +
		float64(output)/million*r.Output +
		float64(cacheWrite-cacheWrite1h)/million*r.CacheWrite +
		float64(cacheWrite1h)/million*r.cacheWrite1h() +
		float64(cacheRead)/million*r.CacheRead
	if reasoning != 0 {
		cost += float64(reasoning) / million * r.Reasoning
	}
	// Floating-point multiply-add behavior differs slightly across architectures.
	// Round to one trillionth of a dollar so one projection produces identical stored
	// costs and golden snapshots on every supported platform.
	return math.Round(cost*1e12) / 1e12, true
}

// CacheSavings returns the USD that prompt caching saved versus paying the full
// uncached input rate for the same prompt tokens. An unknown model returns zero.
// The time selects the date-effective rate window, so cached volume prices at the rate
// in effect when it was spent.
//
// Caching changes only the prompt side. A token served from cache (cacheRead) would
// otherwise be billed at the input rate; a token written to cache (cacheWrite) would
// otherwise be a plain input token too. So the saving is the rate gap on each, summed:
// cacheRead*(Input-CacheRead) + cacheWrite*(Input-CacheWrite), with the 1-hour
// share of the writes (cacheWrite1h, a subset of cacheWrite) at the 1-hour rate.
//
// For Claude the cacheWrite term is negative: cache creation is priced above input
// (the premium paid up front to make later reads cheap), so netting it in keeps the
// figure honest rather than advertising only the read discount. For OpenAI the Codex
// parser reports cache creation as ordinary input (CacheWrite is unset and cacheWrite
// tokens are nil), so the write term vanishes and the saving is the read discount
// alone. The result can be negative in principle (cache written but never re-read) and
// is returned unfloored, so a caller can surface that caching cost more than it saved.
//
// The tier carries the events' own price modifiers (IsLongContext and the fast-mode
// flag, stored per event by the rebuild as usage_events.long_context and
// usage_events.fast_mode), because a summed bucket cannot re-derive them: two short
// prompts can total past a cutoff without either belonging to the tier, and token
// counts say nothing of speed. A caller that rolls many events into one figure must
// therefore group by the stored tier alongside model and day (see
// store/analytics_cache.go) and pass each bucket's tier, so a mixed-tier bucket
// never prices one side at the other's rate.
//
// Counts are int64, not the int that Cost takes: this is the one pricing entry point
// fed rolled, fleet-wide aggregates, whose cache-read sum over a long window can run
// past a 32-bit range, where Cost only ever sees a single session's tokens. A caller
// that rolls many events into one figure must bucket them so every event in a bucket
// falls in one rate window (see store/analytics_cache.go), since a single time picks a
// single window for the whole sum.
func CacheSavings(model string, at time.Time, tier Tier, cacheRead, cacheWrite, cacheWrite1h int64) float64 {
	r, ok := RateAtTier(model, at, tier)
	if !ok {
		return 0
	}
	const million = 1_000_000.0
	saving := float64(cacheRead)/million*(r.Input-r.CacheRead) +
		float64(cacheWrite-cacheWrite1h)/million*(r.Input-r.CacheWrite) +
		float64(cacheWrite1h)/million*(r.Input-r.cacheWrite1h())
	return saving
}
