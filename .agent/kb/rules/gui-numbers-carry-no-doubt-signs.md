---
name: gui-numbers-carry-no-doubt-signs
description: the desktop app shows the number it has: no "≥" and no word such as "incomplete" or "recorded" beside a count or a cost that could not be read in full
scope: architecture
sources: [gui/src/model.rs, gui/src/live.rs, gui/src/views/network.rs, gui/src/theme.rs]
check: make desktop-test
updated: 2026-12-20
---

# Numbers carry no doubt signs

A count or a cost in the desktop app (`gui/`) is the best number the app has, written plainly.
When co:op reports a lower bound, a lost record or a part without a price, the app still shows the
number. It adds no "≥" before it and no second wording for the same figure ("recorded blocks"
instead of "blocked").

A figure the app has no value for at all stays "—".

**Why:** the owner, 2026-12-20, on Overview's "All ≥ 8 blocked" and "≥ 4 sites · ≥ 8 tries":
"why did you add those equality signs?" and "there should not be incomplete anything, we show
exact number and do not show those signs even if we don't know exactly (just do best effort)".

**How to apply:** format a number through `fmt_count`, `fmt_bytes` or `fmt_money` with nothing in
front of it. Do not branch the wording on a partial or lower-bound flag.

## Changelog
- 2026-12-20 — written the day of the correction. Swept `gui/src` for "≥": removed it from
  `NetTotals::connections_label` and `bytes_label`, `model::recorded`, the 30-day cost total in
  `live.rs`, and the demo's total; a record's line says "blocked", never "recorded blocks". The
  `connections_lower` and `bytes_lower` fields had no other reader and were removed. Left: the "≈"
  before a 30-day cost estimate, which marks an estimate from list prices, not a missing part; the
  owner has not ruled on it. The test `no_number_carries_an_at_least_sign` in `gui/src/theme.rs`
  fails when the sign comes back.
