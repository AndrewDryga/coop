---
name: gui-draw-only-what-the-person-can-use
description: the desktop app draws no line that only says nothing is wrong and no note the person cannot act on; an empty state shows nothing, or what the person can do next
scope: architecture
sources: [gui/src/views/overview.rs, gui/src/views/network.rs, gui/src/views/activity.rs, gui/src/views/needs.rs, gui/src/views/timeline.rs, gui/src/live.rs, gui/src/diagnostics.rs, gui/src/ui.rs, gui/src/model.rs]
check: none
updated: 2026-12-27
---

# Draw only what the person can use

Two kinds of line do not belong in the desktop app (`gui/`):

1. **A line that only says nothing is wrong**: "All running normally", "No permissions need
   approval." When all is well, draw nothing in that place. An empty
   list or panel shows nothing, or what the person can do next ("Nothing is running" with a New
   task button).
2. **A note the person cannot act on**: "Some records are incomplete", "Queue empties Dec 24
   09:26" on a page that is not about the queue, "· message not kept". If the fact changes a
   number, the number carries it (`≥ 1,296`); otherwise leave it out.

A list's own empty state that says what the list holds ("No uncommitted changes", "Nothing
blocked") stays: it is the list's content, not an extra line. A row's own state word ("Signed
in", "Everything is on the remote") also stays.

**Why:** the owner, 2026-12-18, on Overview's green "All running normally" and the approval
panel's "No permissions need approval.": "delete all running normally here" and "no point to
show them". On "Queue empties" in Overview's Running card: "drop 'Queue empties' its overloading
screen with non important details". On "Some records are incomplete" beside Search activity:
"drop it".

**How to apply:** before you add a line, ask what the person does after reading it. If the
answer is nothing, do not draw it. A problem the person can fix uses the notice
([[gui-problems-use-the-notice]]). In a diff, look for a new `.child("…")` or `empty_state(…)`
whose words say all is well, and for a muted side note beside a figure or a search field. No test
catches a new line of this kind; review does.

Keep the Needs you panel in Overview even at zero so Running keeps its width.
Center the same short empty title as the Needs you page without an icon.
Omit the trailing chevron beside a group's action button.

A count that opens a list must use the same scope, period and grouping.
A reachable site can still have blocked requests.

## Changelog
- 2026-12-27 — Checked Overview and Needs you. Keep group rows expandable
  and retain the disclosure arrow when there is no action button.
- 2026-12-27 — The owner asked for text beside the empty inbox icon.
  Checked both Needs you views and the neighboring Running panel. Overview
  and Needs you now share the title. The count tile keeps its number alone.
- 2026-12-27 — Checked the Network tiles against By site, All tries and the
  map. The old tile omitted sign-in refusals that By site included.
- 2026-12-27 — The owner asked for a stable empty column. Checked the Overview
  pair, its narrow layout, the Network and Account limits pair, and the separate
  Needs you page. The window test checks both panel widths after the last row clears.
- 2026-12-18 — written from the owner's notes (tasks 2026-12-18-remove-lines-that-only-say-nothing-is-wrong-all
  and 2026-12-18-drop-two-side-notes-queue-empties-on-overview-s, commits 323d04fa4 and
  a818e04c3). Swept `gui/src` for normally, healthy, up to date, no … need, nothing needs,
  everything is, in sync, no pending:
  - Fixed: Overview "All running normally"; the settled approval panel's foot; the Network
    pending-approvals menu's "No pending approval" row; "Queue empties" on Overview; "Some records
    are incomplete" on Blocked activity; the network record panel's "This record is not complete"
    notice; the app-wide "Network history is incomplete." problem line.
  - Left: `approve.rs` prints "No permissions need approval." to the console, not the window; the
    `≥ N` counts and the `≥`/`≈` spend figures (part of the number, reason only on hover); Accounts
    "Signed in" and "No limits reported for this account." (a row's state); Review's
    "Everything is on the remote" and "All committed changes are in <base>." (a row's state); the
    empty states of Needs you, Blocked activity, Uncommitted changes, Diagnostics filters and the
    background work menu (a list's own content); the timeline's queue empties figure (the
    timeline is about the queue).
  - Previously removed the empty Overview panel in
    2026-12-18-overview-remove-the-panel-that-only-says-nothing (its tile caption is fixed there;
    the hint sentences under the empty states of Needs you and Blocked activity are reported to
    the lead in the same task). Review's GitHub checks "· Partial results" is left for the
    lead's call.
- 2026-12-18 — the Diagnostics history rework (task
  2026-12-18-diagnostics-history-stop-writing-a-failed-comman, commit 72819a25b) first wrote
  "Failed · message not kept" on a row. The lead's review sent it back: the row now shows the
  failure's sentence for this session and the word alone after a restart, with no note about
  what is missing.
- 2026-12-18 — the empty Needs you page and every empty state of Blocked activity ("Nothing
  blocked", "No matches", "No named sites", "History unavailable") dropped the sentence under
  their title (task 2026-12-18-empty-needs-you-and-blocked-activity-drop-the-hi), as the text
  rewrite did for the others: the title says what the list holds, and none of the sentences came
  with a control. `empty_state` now notes its title and sentence for the self-test, which checks
  both pages show a title and no sentence.
