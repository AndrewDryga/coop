---
name: gui-confirm-by-what-is-lost
description: in the desktop app an action asks first by how much it loses - destroys work uses the shared confirm card, interrupts running work needs a second press within 6 seconds, restorable acts at once
scope: architecture
sources: [gui/src/pieces.rs, gui/src/ui.rs, gui/src/controls.rs, gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/boxes.rs, gui/src/views/checkout/selection.rs, gui/src/views/lightbox.rs]
check: make desktop-test
updated: 2026-12-19
---

# Confirm an action in the desktop app by how much it loses

Pick the confirmation by what the action loses, not by the page it is on:

1. **Destroys work or is hard to get back** (discard a fork, delete locally, remove a worktree,
   delete a task or several picked tasks, discard files, a typed draft): `confirm_card(Tone::Fail, question,
   detail, cancel, act)` from `gui/src/pieces.rs`. The question, what is lost, Cancel, and the
   `danger_button` last, the only red: the card itself stays neutral. Cancel carries `.track_focus(&shell.confirm_focus)`, so the card takes the
   keyboard on Cancel and Return never destroys anything.
2. **Interrupts running work and loses nothing** (stop an agent, a box or a loop, kill a box): a second press
   on the same control within 6 seconds, through `Shell::arm` (it draws the control again the
   moment the 6 seconds end). The armed control is red; an icon-only one says "Press again to
   stop" in its tooltip. "Stop after this task" lets the task finish, so it acts at once.
3. **Can be restored** (uncommit, discard a hunk, remove a queued message): acts at once and says
   how to get it back.

A merge, and a push or a Fetch and rebase that reach more than one branch or project, ask in the
same card with `Tone::Warn` or `Tone::Info` and list what they reach. While a card belongs to a
header or section button, that button is `idle` with "Confirm below or press Escape", so one button
decides. Never weaken a confirmation that exists: a destructive action keeps a step of at least
the same strength.

**Why:** the desktop design review of 2026-12-17 found the same weight of action confirmed four
ways: three hand-built inline strips, a confirm inside a menu, a second press with no visible end,
and nothing (an 18-point tab × stopped a working agent). The owner's design decision of
2026-12-18 set the three tiers above.

**How to apply:** `make desktop-test` runs `confirm_questions_use_the_shared_card`, which fails
when a view tints its own strip (`bg(alpha(theme::danger(), 0.08))` or the amber one); the
self-test checks that the discard card, the delete task card, a draft's discard card and the file
discard card focus Cancel, that Return there keeps the task or the files, and that a working agent's
tab × needs a second press. Review catches a new action placed in the wrong tier.

## Changelog
- 2026-12-18 — written with `confirm_card`. Swept `gui/src`: moved merge, discard a fork, delete
  locally and remove a worktree onto the card; added the card for Push all with more than one
  branch and for Fetch and rebase with more than one project; the tab × of a working agent arms
  first; every armed control redraws when its 6 seconds end; the file discard says the files can
  be restored. Left for later (queued in the task's log): delete a task and kill a box still use
  the second press (tier 2 strength) instead of the card; the file discard confirm stays inside
  its menu.
- 2026-12-18 — Delete task moved onto the card: a task's menus ask with its title, a selection of
  several picked tasks asks once with the count (new Delete row in the selection's menu). Kill a
  box stays a second press: it interrupts running work, so it is listed under tier 2.
- 2026-12-18 — A typed draft moved onto the card: the New task form's Discard draft asks in its
  footer and a draft card's × under that card, both naming the draft by its title or first
  words, with Cancel focused; an empty draft still goes at once. Swept `gui/src/views` for other
  hand-built "Discard ...?" questions: left are the file discard inside its menu and the
  lightbox's "Discard this comment?" (a typed comment), left for a later task.
- 2026-12-18 — The picture viewer's "Discard this comment?" moved onto the card (Tone::Fail,
  Cancel focused, its detail names the comment by its first words); Escape closes the question
  before the viewer. Left: the file discard inside its menu.
- 2026-12-18 — The file discard in Uncommitted changes moved onto the card, inside the file menu's
  place: it names one file by its name through `path_line` and several by their count, Cancel
  focused, Escape cancels. The menu keeps the set the question named; Discard runs only while that
  set is still exactly the highlighted files on the same snapshot, and another selection closes
  the question. `confirm_questions_use_the_shared_card` now reads `checkout/selection.rs`. Nothing
  is left on a hand-built question.
- 2026-12-18 — owner feedback: a destructive card is neutral (raised surface, subtle border); its
  red button is the only red. Changed in `confirm_card`, so every `Tone::Fail` question follows.
- 2026-12-18 — the file split: the shared display pieces moved from `ui.rs` and `views/tasks.rs` to `pieces.rs`, the scroll helpers to `scroll.rs`.
- 2026-12-19 — third round: deleting a branch asks inside the branch menu, in the row of the branch,
  not in a card over the page ("design it nicely right in there"). A question about one row of a
  menu is answered in that menu.
