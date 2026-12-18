---
name: gui-times-read-as-time-ago
description: a time on a desktop card or row is written as time ago ("5m ago", "3h ago", the day from 30 days on) with the full date and time on hover, through the one shared helper
scope: architecture
sources: [gui/src/model.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/views/review.rs, gui/src/views/activity.rs, gui/src/views/checkout/history.rs]
check: make desktop-test
updated: 2026-12-18
---

# Write a time on a card as time ago, with the full date on hover

A card or a row in the desktop app (`gui/`) says when something happened as time ago: "now",
"5m ago", "3h ago", "2d ago", and the day ("Nov 18") from 30 days on, with the year when it is
another year. Hovering it shows the full date and time. Draw it with `ui::ago(id, at)` or
`ui::ago_after(id, lead, at)` ("updated 5m ago"), which use `model::fmt_ago` and put
`weekday_time` in the tooltip. Never write a second formatter.

Use the most useful time the app has. A task card shows when the task last changed (coop's
`updated_at`), with the filing day on hover too. Only when there is no time, it shows the day in
the task's id.

A table column of times that a person compares row by row (Blocked activity's attempts) keeps
the clock and day; see [[gui-reuse-existing-surfaces]] for time columns.

**Why:** the owner, 2026-12-18, on task cards that showed "Dec 17": "use relative date on tasks?
So like minutes, hours, days ago and if it's more than 30 days then date. For relative date on
hover show full date".

**How to apply:** in a diff, a new `fmt_day(` or `weekday_time(` drawn as a card's visible text
is a violation; use `ago`. `make desktop-test` runs `a_cards_time_is_its_last_change_or_the_day_filed`,
`relative_times_use_one_short_form` and `relative_times_past_thirty_days_are_a_day`, which fail
when a card's time or the helper's form changes. Review catches a new card that skips the helper.

## Changelog
- 2026-12-18 — written from the owner's note (task 2026-12-18-task-cards-say-how-long-ago-and-show-the-full-da,
  commit 8b001e769). The fix task kept no sweep list; the commit made task cards show the last
  change as time ago with the change time and the filing day on hover, and merged Review's own
  30-day rule into `fmt_ago`, which no longer counts seconds. Swept the absolute dates still drawn
  in `gui/src/views` (`fmt_day(`, `weekday_time(` outside a tooltip): Blocked activity's time
  column and range bounds (`activity.rs` `when`, `bound`) are a table of times, left; a task
  panel's "Filed <day>" has only a day, left; Overview's "Since <time>" belongs to the While you
  were away panel, which 2026-12-18-while-you-were-away-count-time-without-any-input removes.
  Discarded changes rows (`checkout/history.rs`) write "kind · <weekday time>" in the row: left
  for review, a history list where the exact time names the change.
- 2026-12-18 — Discarded changes rows (`checkout/history.rs`) now write "kind · <time ago>" through
  `fmt_ago_from` with the weekday and time on hover (task
  2026-12-18-discarded-changes-write-a-row-s-time-as-time-ago); test
  `a_discarded_change_says_how_long_ago`.
