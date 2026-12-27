---
name: usage-recorded-token-value
description: Usage reports native quota and recorded token value independently; historical account ambiguity and missing tariffs stay explicit
subsystem: usage
sources: [internal/agent/usage.go, internal/agent/usage_report.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/antigravity_usage.go, internal/agent/grok.go, internal/box/usage.go, internal/box/native_selection.go, internal/box/run.go, internal/cli/usage.go, internal/cli/usage_reports.go, internal/session/usage.go]
updated: 2026-12-26
---

`coop usage [<provider>[@credential]]` never starts a model run. Local recorded value is not billing;
explicitly configured provider reports are a separate API-spend inspection.
Adapters own exact quota authority, native history decoding and current standard-price mappings.
Quota and recorded value can fail independently; no percentage implies missing token use.

`ReadUsageHistory` streams every declared history file and sees old records needed as cumulative
baselines. It has no lifetime byte/entry budget; Claude/Codex bound individual JSONL records and
skip oversized records without dropping later requests. Snapshot JSON retains a size bound.
Unchanged transcripts reuse cached token records; see [[usage-history-cache]].
Quota/report timeouts never cancel a cold local history scan; signals still cancel both.
`ValueUsageHistory` uses one rolling 30-day window and unrounded, request-ID-deduplicated values.
Claude message revisions, Codex paired response/cumulative rows, Antigravity transcript model steps
(keyed by the transcript's first step time and step index) and Grok
parent/child aggregates have different identity and token inclusion semantics. Grok child usage
is included only when its parent accounting is demonstrably absent; all Grok history remains
partial. Unknown model, cache TTL or long-context tariff inputs stay unpriced.

Provider quota is account-wide; the dollar estimate is not. The CLI reads co:op-managed credential
roots, session-private ACP roots and adapter-declared native host homes (default plus supported
override). Antigravity has no override, only `~/.gemini`; the others select the provider root.
Web/mobile usage and other machines remain outside local coverage. Native records
without a unique historical managed account owner stay `Unassigned local usage`. Shared/shared
copies retain one source owner; unique managed account ownership wins, retaining better event
versions from copied histories. Conflicting named owners stay unassigned. Deduped-away shared rows
are unavailable, not a fabricated known zero.
The compact view leads with quota bars, then the 30-day API estimate as a dim, aligned Sigma total
as `Σ≈$N/30d` when one is priced; unavailable/unpriced results show no account total in the summary.
Provider Subtotal and bold grand Total sum unrounded deduplicated rows, including unassigned
editor history once. Missing, ambiguous, partial and unpriced coverage marks aggregates partial;
no known recorded amount means no money aggregate, not a fabricated zero. Exact-account selection
omits aggregate rows. Timing is a separately measured dim gray suffix with two spaces, no dot.
Sign-ins without
provider limits (API key, setup token, Vertex) report `UsageQuota.Auth` and render as one line
beside their total. Exact-account selection adds plan, coverage, pricing and retained-record
details without a blanket disclaimer footer. It writes credit balances as the summary does and
gives a balance no reset unless one is reported; the summary names the earliest reset expiry
beside the count, the account view lists each reported expiry once, on a line of its own.
Shared editor ACP roots have no historical account binding; copies shared by two named credentials
become unattributed instead of being charged to today's default or displayed as account zero.
The view calls that shared row `Unassigned editor usage`; this does not change its account binding.
`ReadUsageSnapshot` opens existing SQLite read-only, including live WAL, without `Store.Open`,
schema migration or checkpoint. The query selects creation and rotation events once for the
sessions in the requested window. A target can predate the window. A rotation during a turn
and an implicit default both leave the target ambiguous. Old aggregate usage is unpriced coverage,
never dollars added to overlapping native requests. Custom service roots are not auto-discovered.

Canonical quota reads use the host account authority's Current callback and renewal path for all
four providers; no quota helper receives a copied refresh grant. Antigravity's quota call
(`antigravityCanonicalQuota`) is still a `QUALIFY:` stub that fails until a live sign-in shows the
`retrieveUserQuotaSummary` answer; an API-key account reports `API key`. An account with no canonical record has no quota to read
(the adapters answer `ErrUsageSignIn`), and the caller names `coop login`.
Encrypted-only legacy caches remain unavailable. API keys have no subscription quota but can have
valued history. Discovery includes ordinary repository homes and both local and private remote ACP
homes; account-independent editor history remains unassigned.

Codex 0.159.2 quota GET `/backend-api/wham/usage` supplies nullable
`rate_limit_reset_credits.available_count`. An optional bounded GET of
`/backend-api/wham/rate-limit-reset-credits` supplies its own authoritative count and available
Codex reset expiry details. List length is never the count; it may be capped. Detail failures keep
usable quota/count, and missing expiry is not guessed. Only expiry timestamps survive adaptation;
opaque IDs, profile information and upstream prose are discarded. No inspection request redeems
a reset or opts into reserve capacity. Credentials and account headers remain host-only.

Claude Code 2.1.285 reads optional reset grants using OAuth GET
`/api/oauth/usage?cedar_ember=1&skip_spend=1`. The adapter keeps the ordinary usage response for
limits/extra usage, then makes a bounded optional reset read with the same canonical authority.
For an eligible account with a complete valid grants array it sums `resets_left`, matching the
native client, never grant-list length. `usable_now` describes current redemption eligibility,
not remaining resets. Missing/ineligible/malformed metadata remains unknown; failure never
discards ordinary quota. Only positive remaining grants contribute reported `ends_at` expiry.
This is inspection only: no organization reset route, grant IDs, event properties or redemption.

## Changelog
- 2026-12-26 — Checked retained target attribution and exact-account filtering after deduplication.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: history from agy transcripts
  (`antigravityUsageHistory`), no home override, and a quota call that is still a `QUALIFY:` stub.
- 2026-11-06 — the account view now formats credit balances like the summary and lists each
  reported reset expiry once; verified against renderUsage and usageBucketText.
- 2026-11-04 — removed the Gemini quota container helper (`ReadUsageQuotaNative`, the pinned bundle
  module and its tarball tripwire) and the Claude, Codex and Grok profile-folder quota renewals:
  they served only accounts never cut over, which are refused by name now.
- 2026-10-15 — moved the cache facts to [[usage-history-cache]], which also covers the new
  per-folder pruning; this card keeps a pointer.
- 2026-10-15 — audit said the Gemini helper still mounts the pre-v11 profile; verified that only
  pre-cutover accounts reach it (box/usage.go, native_selection.go, native_home.go) and pinned
  the routing before and after cutover. Its hashed bundle module was hard-coded and unchecked
  (0.59.0 → 0.62.0 renamed it by hand) and came from a leftover build the CLI never loads; it now
  names the hub `gemini.js` imports, checked offline in the 0.62.0 clients image (imports, exports
  both names), and a tripwire on the locked tarball fails on any bump.
- 2026-10-14 — fixed lifetime 256 MiB/root and 128 MiB/JSONL truncation, added private persistent
  per-file token caches and independent quota deadlines. Regressions cover later requests across
  the old limits, oversized record recovery, cold/warm reuse, rewrite/append/truncate/replacement,
  corrupt/unsafe caches, interrupted reads, rolling prices/windows and Grok parent changes.
  The full scan also exposed missing gpt-6-sol/gpt-5.6-terra tariffs (26,354 native events).
  Added these and the sibling gpt-5.6-luna rates from official OpenAI standard pricing, including
  cache writes and the 272K context boundary; cached histories reprice without transcript reads.
- 2026-10-13 — added adapter-declared host history roots and generalized shared deduplication.
  Optional host-only usage-reports.json sources read organization/team billing, or explicitly
  selected Google project/SKUs, for 30 completed UTC days. Strict source schema, fixed endpoints,
  bounded responses/pages, USD units and failure paths are fixture-tested. Scope/exclusions and
  fetch time remain visible; reports never join rolling local estimates or personal accounts.
- 2026-10-12 — verified Claude reset query, grants schema and remaining-count sum in the exact
  locked native client and the live selected-account OAuth response. Added optional failure-safe
  mapping with missing/null/invalid/overflow/expiry/authority regressions.
- 2026-10-12 — verified reset endpoints and response keys against pinned upstream backend-client
  source/tests; added nullable count, reported expiry and read-only failure coverage. Verified
  compact style and aggregates against focused CLI deduplication/rounding/partial/layout fixtures.
- 2026-10-09 — verified canonical quota callbacks, repository history discovery and unassigned
  private remote ACP homes against box/usage.go and cli/usage.go.
- 2026-10-02 — summary totals now appear only when priced; verified against usageTotal.
- 2026-10-02 — sign-ins without limits now report `UsageQuota.Auth` instead of a reason sentence;
  verified against the four adapters and renderUsage.
- 2026-10-02 — summary non-currency estimates now share the dim Σ column; verified against
  renderUsage in internal/cli/usage.go. Collector, pricing and attribution unchanged.
- 2026-10-02 — verified the read scope against `AgentProfileDir` and `usageCredentials`; documented
  the approved quota-first summary and existing exact-account detail view. Collector, pricing,
  attribution and exit-status semantics are unchanged; focused CLI fixtures cover both views.
- 2026-10-01 — created after verifying the adapters, account dedup, read-only WAL snapshot and
  helper/run lifecycle. Focused fixtures cover pricing boundaries, exact credential selection,
  failed cleanup, ambiguous attribution, orphan child accounting and asynchronous persistence.
  Actual host quota/history reads worked for available accounts; live Gemini OAuth helper is
  unverified because configured accounts select API-key/Vertex modes.
