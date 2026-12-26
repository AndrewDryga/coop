---
name: gui-type-roles
description: desktop text takes its size and line height together from theme.rs, one weight per role from the shipped files, Menlo only for what a person copies or types, Inter Display only for titles and tile figures, even-width figures, and real punctuation in the app's own words
scope: architecture
sources: [gui/src/theme.rs, gui/src/controls.rs, gui/src/pieces.rs, gui/src/ui.rs, gui/src/input.rs, gui/src/views/tasks.rs, gui/src/views/review.rs, gui/src/model.rs]
check: make desktop-test
updated: 2026-12-25
---

# Desktop text keeps its role's style

Every text in the desktop app plays one role, and each role has one style.

| role | family | size and line | weight |
|---|---|---|---|
| Page title | Inter Display | `title_page()`: TEXT_TITLE, LINE_TITLE | SEMIBOLD |
| Side panel, dialog and markdown H1 title | Inter Display | `title_xl()`: TEXT_XL, LINE_XL | SEMIBOLD |
| Tile figure | Inter Display | `pieces::figure`: TEXT_FIGURE, LINE_FIGURE | SEMIBOLD |
| Panel heading | Inter | `type_lg()` | SEMIBOLD |
| Card and empty-state title | Inter | `type_lg()` | MEDIUM |
| Row title in a dense list | Inter | `type_md()` | MEDIUM |
| Body, tooltip, notice | Inter | `type_base()` | NORMAL |
| Meta line, section label | Inter | `type_sm()` | NORMAL; a label SEMIBOLD |
| Chip, tag, count | Inter | `type_xs()` | SEMIBOLD chip, MEDIUM tag |
| Keycap, count under an icon | Inter | `type_mark()` | MEDIUM |
| Reading text, markdown H2 and H3 | Inter | `type_read()`: TEXT_LG, LINE_READ, up to `MEASURE` wide | NORMAL; H2 SEMIBOLD, H3 MEDIUM |
| Hash, path, branch, host, code, diff, console | Menlo | one step under the line, through `mono()` or `short_id()` | NORMAL |

- **Size and line height go together.** Set them with the `Typeset` methods (`type_sm()`, …).
  A line that takes another line height says why on the line: `// tighter:`, `// looser:` or
  `// shares` the line box of what is beside it. Never `relative(..)` or a number.
- **Weights are NORMAL, MEDIUM and SEMIBOLD,** the files `theme::fonts()` ships. A role keeps
  its weight: a state shows by color, a mark or words, never by bolding the text.
- **Menlo is for what a person copies or types exactly**; words in it move to Inter. Inter
  Display is for titles and tile figures only. Each is allowed only inside the functions listed
  in `MONO_IN` and `DISPLAY_IN` in theme.rs; a new use adds its function there with its role.
- **Figures keep one width, names keep their hyphen.** An element that holds figures (a count, a
  time, a column of numbers) sets `tnum()`, as `pieces::num` does. The window root sets
  `features_ui()`, which turns nothing on: Inter's `tnum` also swaps the hyphen for a figure-wide
  one, so it never goes on a name, a label or a sentence. Reading
  text sets `features_read()`, titles `features_title()`, tile figures `features_figure()`.
  A set replaces its parent's, so name the whole set. Numbers go through `fmt_count`, `fmt_big`,
  `fmt_bytes` and `fmt_dur`, which join a number and its unit with a non-breaking space.
- **Mixed sizes or families on one row** sit on one baseline only through their line heights:
  GPUI's text reports no baseline, so `items_baseline` lines up box bottoms. Set the row
  `items_start` and give the smaller text `theme::line_beside(..)`.
- **A mark beside text centers on the first line.** Use `first_line_mark` with the
  label’s line height when it can wrap. Keep that pair together when a taller button
  centers the message in its row. A centered single-line control can still center
  its contents directly.
- **A path is cut at its start** (`clipped_path`), so the file name stays.
- **The app's own sentences use real punctuation:** ’ for an apostrophe, “ ” around a name, …,
  – for a range, − for minus, × between figures, and `\u{a0}` where a line must not break (a
  number and its unit, shortcut keys after their words, "PR #12", "step 2 of 5"). Text from an
  agent, a project, a file or a command, text written for an agent or a task file, YAML, shell,
  and commands shown to the person keep their marks: such a literal says `// text:` and why on
  its last line or the line above it.

GPUI 0.3 has no letter spacing and no italic Inter is shipped: emphasis in an agent's message
falls back to the system font in a field and does not show in `StyledText`.

## Why
The owner asked for every text style, figure and mark in the desktop app to be set with care
(task 2026-12-19-desktop-typography-polish-every-text-style-figur). The audit found 44 fractional
line heights, six weights where three files ship, Menlo on words, and 325 straight marks in the
app's own sentences.

## How to apply
Reuse the helpers above before writing a style. `make desktop-test` runs the source tests in
`gui/src/theme.rs`: `text_takes_its_size_and_line_height_from_the_theme_together`,
`every_role_keeps_one_shipped_weight`, `mono_and_display_stay_in_their_functions` and
`the_apps_sentences_use_real_punctuation`, each with a case that proves it finds the fault.

## Changelog
- 2026-12-20 — Written with the typography task. Swept the whole gui/src tree: every line height
  paired, 3 font files dropped, 5 places with words in Menlo moved to Inter, about 300 literals
  given real punctuation and about 70 marked `// text:`. All four tests pass on the tree.
- 2026-12-20 — The picture review found "atlas-api" drawn as "atlas - api" in every view: the
  window root had `tnum`, and Inter's `tnum` widens the hyphen. The root went back to no feature;
  figures keep `tnum()` where they are drawn.
- 2026-12-20 — The second picture review left eight small faults. Fixed: an account row with the
  "default" tag stood 1 point taller (the row is now `HEIGHT_INLINE` high); a decision's row in
  Needs you joined project and detail with a plain tight dot (now en spaces and `dot_sep`'s
  color); a numbered list's "1." and "2." had different widths (the mark takes the `FIGURES`
  span, `tnum` in a field; a task file's highlights cannot set features, so it keeps them
  proportional); notes in Review were split word by word with a gap wider than a space (a note
  with no commit ID is one text now); the caret at a line's start covered the first letter
  (it stands in `CARET_ROOM` before the text, which fields without padding take with a negative
  margin). Decided against: the "double-storey a on page titles" (every Inter Display title goes
  through `features_title`; a re-render shows the single-storey a in page, panel and fork titles);
  the Overview chart's "0 B/s" cut by the bottom bar (the page scrolls there, and scrolled to the
  end the label shows whole). All views were taken again after the hyphen fix as this task's
  `before.png`.
- 2026-12-25 — The existing-folder warning icon was 5.5 points above its title.
  Checked notices, task cards, message queues, tool steps, checklists, approvals,
  search, reviews, sign-in feedback and toasts. Kept single-line controls and
  avatars centered in their own rows. `notice_mark_tracks_the_first_line_beside_taller_actions`
  checks single and multiline titles in the desktop suite.
