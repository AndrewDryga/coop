---
name: gui-problems-use-the-notice
description: in the desktop app a caution or an error is shown with the notice component, never as a bare sentence placed between other elements
scope: architecture
sources: [gui/src/pieces.rs, gui/src/ui.rs, gui/src/ui/settings.rs, gui/src/views/setup.rs, gui/src/views/network.rs, gui/src/views/tasks.rs, gui/src/views/overview.rs, gui/src/views/accounts.rs, gui/src/views/review.rs, gui/src/views/checkout/history.rs]
check: none
updated: 2026-12-28
---

# Show a problem in the desktop app with the notice, not a loose sentence

When a page of the desktop app (`gui/`) has to say that something failed, is out of date or is
not complete, use `notice(Tone::Warn | Tone::Fail, title, detail)` from `gui/src/pieces.rs`: a tinted
box with an icon, a short title and one line under it. Do not put a coloured sentence between
other elements, and do not add one as a paragraph of small print.

Prefer no notice at all when the figure itself can carry the fact. A count that is only a lower
bound reads `≥ 1,296`; that needs no sentence beside it.

When a command fails on a row that already shows its status, replace that status with a
short reason and link to the log. Show the error only on the item that failed. Skip the
extra banner and toast while the error is in view.

For a Git warning, name the checkout or fork that needs attention and say what to do
there. Link to another tab only when it helps resolve the problem.

**Why:** the owner, 2026-12-12, on a yellow line added to the Network page ("Some network details
are unavailable. Allowed and blocked counts include only recorded events."): "wtf is this?", then
"make sure we don't break design with shitty warnings like that. If we need to show an error it
should be done properly, designed nicely not just throw a sentence between random elements".

**How to apply:** a title says what is wrong in a few words; the detail says what the person
still sees or can do. A button that fixes it goes inside the notice, after the text. A status
word beside a row (`status(...)`), a tooltip on a disabled button and an empty-state panel are not
notices and stay as they are. Review catches a violation: search a diff for
`.text_color(theme::warning())` or `theme::danger()` followed by `.child("` with a sentence.

Name an explicitly selected runtime in recovery actions. A missing program
needs an install action. A stopped service needs a start action. Check the
selection before saving it and explain when a restart takes effect.

## Changelog
- 2026-12-28 — The stuck-task notice names work saved in a private checkout and offers to add it to
  the project, review it or give it to an agent (`saved_notice`). Two or more buttons go in a row
  under the text.
- 2026-12-18 — Design-review sweep. Removed Review's second notice (`note`/`callout`); its
  asked-for-changes states use the new `Tone::Info`. Moved onto the notice: an unreadable fork,
  the drift line, out-of-date checks (with Run checks), a worktree's push failure (with View
  log), the stuck-claim box (button renamed Free this task), the conversation's checkout note,
  the Network map's approval line, a record of another host, an unreadable record, a rule
  coop cannot add, and a discarded file that cannot be read. A blocked Restore is a disabled
  button with the reason on hover. Setup lines keep their shape with two marks: a yellow
  triangle waits for a press, a red x-circle failed. Text links in a starting conversation
  became buttons; loading lines became `scramble()`.
- 2026-12-16 — Checked the uncommitted fork warning in Summary, Checks and the demo.
  Replaced the explanation about counts with how to include edits in the merge. Removed
  the link that took people to another copy of the warning.
- 2026-12-16 — Review showed a green push status, a banner and a toast for one failure.
  Checked single and bulk pushes, the terminal retry menu, signing and merge feedback.
  Push failures now use the branch status and link to the retained output.
- 2026-12-16 — A missing Apple Container produced a generic warning after a
  switch from Docker. Checked Settings, the shared page notices and project
  setup, including the setup footer that previously offered OrbStack.
- 2026-12-12 — written with the component. Swept `gui/src`: moved seven places onto it or onto
  the figure itself: the Network page's totals (now `≥`), a network record that is not complete,
  a project whose tasks could not be read, the notes at the foot of five pages, a signed-out
  account, an agent that stopped in a conversation, and the unanswered-review line in the merge
  question (now a row with an icon inside that designed box).
- 2026-12-18 — the file split: the shared display pieces moved from `ui.rs` and `views/tasks.rs` to `pieces.rs`, the scroll helpers to `scroll.rs`.
