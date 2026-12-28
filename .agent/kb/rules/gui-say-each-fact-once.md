---
name: gui-say-each-fact-once
description: the desktop app shows a fact once on a page: no notice, count or line that repeats what a row next to it already says
scope: architecture
sources: [gui/src/ui.rs, gui/src/views/review.rs, gui/src/views/timeline.rs, gui/src/views/accounts.rs, gui/src/views/boxes.rs, gui/src/views/tasks.rs, gui/src/views/overview.rs, gui/src/views/setup.rs, gui/src/start.rs]
check: none
updated: 2026-12-28
---

# Say each fact once on a page

A page of the desktop app (`gui/`) states a fact in one place. A row that says the checks
failed needs no warning notice above it that says the same. A count beside a heading is not
repeated in the sentence under it. A legend is left out when hovering the mark already names it.

Put the fact on the thing it describes (the row, the label, the button's tooltip), and remove the
second copy. When a state needs emphasis, color the row's own words (yellow for what waits for the
person) instead of adding a notice.

Keep the dashed placeholder in an empty task column. It shows where to drop a
task even when the heading says zero. The Accounts tile counts accounts needing
sign-in when there are any. It gives the total across providers at a glance.
Keep the Accounts sidebar row to one right-aligned figure. A sign-in takes
priority over usage. Put the breakdown on hover so the warning never squeezes
a chart down to a few dots.

**Why:** the owner, 2026-12-19, on the fork Checks tab and the Review list: "why we show that
warning duping the error below? make sure we don't do that in any state", "can we show it better
than add ugly warnings?", "1 to push already says the text below, can you fix it and find other
cases where we dupe info like this polluting the clean ui?". On the timeline: "do we even need
legend if now is obvious and others you can hover and quickly get it?".

**How to apply:** before adding a notice, a summary line or a count, read the rows it sits beside
in every state of the view (never run, running, failed, out of date, conflict). If a row already
says it, extend that row. Text buttons in a row that repeat on every row become icons with a tooltip.

## Changelog
- 2026-12-28 — Checked the other sidebar rows after the owner flagged Accounts.
  Tasks keeps its breakdown of open work. The Accounts tile keeps its sign-in
  count. `make desktop-unit` covers loading, sign-in and missing limits.
- 2026-12-19 — written after the polish round. Swept Overview, Review, Network, Boxes, Accounts
  and the Tasks timeline in demo renders. Removed: the Checks tab's lead line and its out-of-date and
  conflict notices, the branch summary that repeated "N to push", the timeline legend and two
  figures, the Tasks heading count on a fork's Summary, the service rows' second owner line on
  Boxes, and the second sentence of the signed-out account notice. Left for the owner: the counts
  in Overview's panel links and the captions under Network's tiles.
- 2026-12-19 — second round, blocked-site panel: its title became the destination's address, so the
  Host, Protocol and Port table under it was removed; a try's row names its protocol and port only
  when the tries differ; the footer's sentences moved into Allow's hover text.
- 2026-12-19 — third round: "These commits close 131 tasks" took a row to say one number and became
  "Tasks closed N" beside "Commits N"; the branch menu's "An agent is at work" line under the field
  repeated the button's hover text and was removed; "Pushing…" in a branch's list row was replaced
  by the push icon's own motion.
- 2026-12-25 — Checked 20 desktop states across chat, setup, access, tasks and
  services. Move queued timing to the clock's tooltip and accessible name. Keep
  one primary action per step and keep a shortcut when the footer offers a
  different step. Preserve real errors alongside the global offline notice.
- 2026-12-25 — Restored the empty task columns and the Accounts sign-in count
  after the owner reviewed the simplifications. Checked all four task states, the
  filtered and archive hints, and the zero, one and many sign-in cases.
