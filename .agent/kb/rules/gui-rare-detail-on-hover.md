---
name: gui-rare-detail-on-hover
description: in the desktop app detail a person rarely needs shows on hover of the line that sums it up (and on Tab), not as rows on the page
scope: architecture
sources: [gui/src/controls.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/views/review.rs, gui/src/views/review/actions.rs, gui/src/views/timeline.rs, gui/src/selftest.rs]
check: make desktop-test
updated: 2026-12-28
---

# Show rarely needed detail on hover of its summary line

When a line already sums something up ("Startup · 8.3s", a commit's checks mark), its parts go
in a card under the pointer, not in rows that unfold on the page. Use `controls::detailed(base,
says)`: the card shows on hover, and Tab reaches the same card, so the keyboard gets it too. A
card that holds controls (the GitHub Actions jobs with View run) opens on a rest of the pointer
and stays while the pointer is on the mark or the card, the same card a press opens.

A legend or other aid for a row of figures sits at the row's right end and is left out when the
row has no room for it. It never wraps into a second row.

Detail the person needs often, or acts on, stays on the page.

**Why:** the owner, 2026-12-18. On the startup steps unfolded under "Startup · 8.3s": "this can
be just on hover". On the checks mark's two-line tooltip next to the jobs card a click opened:
"just show full list on hover like on click". On the timeline legend under its figures: "legend
should be on the right and if there is not space to show it there just hide it".

**How to apply:** in a diff, a new toggle that unfolds a list of numbers under a summary line is a
violation; put the list in `detailed`. The self-test check "a rest on a commit's checks mark shows
its jobs, the card stays under the pointer and closes after it leaves" fails when that mark loses its
hover card. Review catches new places. An agent's startup is the exception the owner's later review
made: its row in the Background work list opens the steps in place.

## Changelog
- 2026-12-28 — the startup steps left the hover card for the Background work list (6578636e2); dropped its removed test and check.
- 2026-12-18 — written from the owner's notes (tasks 2026-12-18-conversation-show-the-startup-steps-on-hover-of,
  2026-12-18-review-show-the-full-list-of-checks-when-the-poi,
  2026-12-18-timeline-draw-the-queue-empties-date-like-the-ot; commits ad2a40c3a, 85b3cecca,
  120eba6b0). The fix tasks kept no sweep list; their commits changed: the conversation's
  Startup line no longer unfolds, its steps and times are its hover card through the new
  `controls::detailed`, and the unfold's state and rows are gone (this also removed
  `startup-timings`, the one inner list the wheel sweep in
  2026-12-18-tasks-board-a-wheel-over-a-column-scrolls-that-c found moving two areas at once).
  A rest on a commit's checks mark opens the jobs card. The timeline legend moved to the right
  end of the figures and is left out when it does not fit. Swept the fold toggles in `gui/src`
  (each `"chevron-down"`/`"right"` pair) for another list of figures under a summary line: none
  left. The others unfold what the person reads or acts on, so they stay: a conversation's
  finished run of tool steps and a step's command or output (`views/tasks.rs`), the New task
  form's Details, a Diagnostics row, the Boxes groups and helpers, a Needs you group, the
  Network rule's file change, Review's file and branch folds, and the checkout history.
