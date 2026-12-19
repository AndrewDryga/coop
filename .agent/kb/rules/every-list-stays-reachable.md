---
name: every-list-stays-reachable
description: every list in the desktop app and the CLI reaches every item, and its work grows with what is shown, not with project size
scope: architecture
sources: [gui/src/pieces.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/views/activity.rs, gui/src/views/setup.rs, gui/src/views/review.rs, gui/src/views/checkout/feed.rs, gui/src/model.rs, internal/tasks/cmd.go]
check: none
updated: 2026-12-18
---

# Every list stays reachable and fast as projects grow

The owner, 2026-12-14: "For everything we should have either a convenient nav or way to scroll
through items and not degrade with bigger projects."

- **Reach every item.** A collection the desktop app shows or the CLI prints gives a way to reach
  each item: scrolling, paging with a visible row that loads more, a "+N more" that opens the rest,
  search or a filter. In the CLI that is the count and the exact flag or command that shows the
  rest (`Showing 5 of 2494 completed tasks. See all: coop tasks ls --done --all`).
- **Never cut silently.** No `.take(N)` without a count of what was left out, no row clipped at a
  container edge, no control pushed off screen, no oldest-N where the newest matter.
- **Work follows what is shown.** Per frame (desktop) or per run (CLI), cost grows with the rows on
  screen, not with the number of tasks, commits, projects or log lines. Cache what a frame would
  rebuild, read files off the UI thread, and read only the part a list shows.

For a review, the scrollbar tells the reader how much work remains. Load every
file's diff automatically in the background and reserve the full row count
before scrolling. Keep drawing virtualized. A large file can have a clearly
marked preview limit, but it must leave every later file reachable.

Reuse what exists instead of inventing a new control:

- `Shell::rows_shown(key, page, available)` in `gui/src/ui.rs` pages a long list as it scrolls.
- `uniform_list` (as in `views/activity.rs`, `views/setup.rs`) draws only the visible rows.
- `menu_card` in `pieces.rs` opens the rest of a "+N more" list as a menu.
- The CLI's `doneListCap` line in `internal/tasks/cmd.go`: count, then the command for all.

**Check:** none. `git grep -n '\.take(' -- gui/src/ui.rs 'gui/src/views/*.rs'` finds 86 uses on
2026-12-14; most are `Option::take`, a short id cut to 7 or 8 characters, or a page that already
goes through `rows_shown`, so a lint on `.take(` would flag mostly correct code. Review catches a
silent cut; each fix task names the count its list must show.

## Changelog

- 2026-12-16: Checked commits, forks, review rounds and Uncommitted changes.
  Fixed zero-height unseen rows in both diff lists, the global Review cutoff
  and local previews that grew the list on scroll. Setup has a separate preview.
- 2026-12-14: written from the owner's standard. Sibling sweep: the 2026-12-14 scale survey filed
  the fixes as separate tasks (projects past 40, Activity's oldest 40 log entries, the bottom tab
  bar, long diff lines and file lists in Review, agent conversations, Timeline, Network runs,
  `coop tasks ls`, `coop tasks watch`, `coop fork ls`, `coop net runs`, `coop eval runs`,
  `coop secrets ls`); each carries its own acceptance.
- 2026-12-18 — the file split: the shared display pieces moved from `ui.rs` and `views/tasks.rs` to `pieces.rs`, the scroll helpers to `scroll.rs`.
