---
name: gui-a-fix-covers-every-state
description: a design fix agreed for one state of a desktop view is applied in every state of that view in the same change
scope: architecture
sources: [gui/src/views/review.rs, gui/src/selftest.rs]
check: none
updated: 2026-12-19
---

# Apply an agreed design fix in every state of the view

When the owner corrects how one state of a view looks, the same correction goes into every other
state of that view in the same change: empty, loading, running, failed, out of date, conflict, one
project and several. A control must not move back to its old place when the state changes.

**Why:** the owner, 2026-12-19, after the Run checks button moved into the checks row only for a
fork whose checks never ran: "why button moved back here?", "why button moved out again? update all
states! it should be like we fixed it!". And after the grouped Review list applied only with
several projects in view: "design reverted??".

**How to apply:** list the view's states before editing (the `match` arms and `when` branches that
draw it) and change each. Then render or step through each state; `COOP_GUI_TASKS` steps and
`--demo --page <page> --shot` reach most of them. Say which states were not looked at.

## Changelog
- 2026-12-19 — written after the polish round. Swept the fork Checks tab (never run, running,
  passed, failed, out of date, conflict, no checks configured): the Run checks button and the time
  of the last run sit in the first row in each. The Review list is grouped by repository for one
  project and for several; only a search lists by kind.
