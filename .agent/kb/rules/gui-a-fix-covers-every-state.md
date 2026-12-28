---
name: gui-a-fix-covers-every-state
description: a design fix agreed for one state of a desktop view is applied in every state of that view in the same change
scope: architecture
sources: [gui/src/views/boxes.rs, gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/tasks/forks.rs, gui/src/selftest.rs]
check: none
updated: 2026-12-27
---

# Apply an agreed design fix in every state of the view

When the owner corrects how one state of a view looks, the same correction goes into every other
state of that view in the same change: empty, loading, running, failed, out of date, conflict, one
project and several. A control must not move back to its old place when the state changes.

Keep the grouping the user chose when the project scope changes. In Tasks → Forks,
the column identifies a fork. Show its project as context in All projects. Let
people name a draft before adding it. A drop on an occupied column reaches the
same handler as a drop on empty space. Explain why an unavailable target cannot
take a task and leave the original plan intact on cancellation.

Keep the Boxes table directly below the summary tiles in every scope. Show
checkout storage estimates on hover over Containers. The low-disk warning
on Overview can still include them when disk space needs attention.

**Why:** the owner, 2026-12-19, after the Run checks button moved into the checks row only for a
fork whose checks never ran: "why button moved back here?", "why button moved out again? update all
states! it should be like we fixed it!". And after the grouped Review list applied only with
several projects in view: "design reverted??".

**How to apply:** list the view's states before editing (the `match` arms and `when` branches that
draw it) and change each. Then render or step through each state; `COOP_GUI_TASKS` steps and
`--demo --page <page> --shot` reach most of them. Say which states were not looked at.

## Changelog
- 2026-12-27 — Removed the permanent checkout storage row at the owner's
  request. All scopes share the same tile and table. The only other storage
  summary is part of the low-disk warning on Overview.
- 2026-12-27 — Checked State, Project, Label, Forks, Timeline and Screens in the
  Tasks grouping switch. Forks alone switched to Project in All projects. The
  Timeline's fork drops also needed a check against the destination project.
  Native tests exercise creation, moving a card and canceling a locked drop.
- 2026-12-19 — written after the polish round. Swept the fork Checks tab (never run, running,
  passed, failed, out of date, conflict, no checks configured): the Run checks button and the time
  of the last run sit in the first row in each. The Review list is grouped by repository for one
  project and for several; only a search lists by kind.
