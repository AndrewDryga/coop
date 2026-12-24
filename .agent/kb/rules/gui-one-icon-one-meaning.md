---
name: gui-one-icon-one-meaning
description: in the desktop app one icon has one meaning and one meaning has one icon; the table of fixed meanings and their glyphs
scope: architecture
sources: [gui/src/glyph.rs, gui/src/theme.rs, gui/src/charts.rs, gui/src/pieces.rs, gui/src/icon_sheet.rs, gui/src/ui.rs, gui/src/controls.rs, gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/overview.rs, gui/src/views/network.rs, gui/src/views/needs.rs, gui/src/views/boxes.rs, gui/src/views/setup.rs, gui/src/views/timeline.rs, gui/src/views/activity.rs, gui/src/diagnostics/view.rs]
check: make desktop-test
updated: 2026-12-23
---

# Give each icon one meaning, and each meaning one icon

An icon in the desktop app (`gui/`) is read like a word. When one glyph means two things, or two
glyphs mean one thing, the person has to stop and work out which. Take the glyph for a meaning
from this table. A meaning that is not here gets a glyph no other meaning uses, from the same
Lucide set, or a drawing of our own on Lucide's grid (24 units, stroke 1.75, round caps and joins,
nothing outside 2..22) when the thing is co:op's own: a `Glyph` variant in `gui/src/glyph.rs`, its
picture in `theme::icon_svg`, and a row here in the same commit. Judge a new picture on the icon
sheet (`COOP_GUI_ICONS=1x` or `2x` with `--demo --shot`) at 11, 13, 15 and 17 points beside its
neighbors: no shape may close up at 11. Pictures of one family (`merge`, `branch`, `pull-request`)
must differ at the smallest size the app draws them: `branch` and `fork` are drawn at 13 points
and up, `merge` at 11 only in the Merging button beside its word, and `bot@working` at 13 and up.

| meaning | glyph |
|---|---|
| passed or healthy (checks, a step, a box ready, signed in) | `circle-check-big`, green: the check breaks the ring, so it differs from failed by outline |
| done task | `box-check` |
| a task a commit closed (a commit row) | `task-closed` (ours): the commit's line through a done task |
| ticked item, chosen row, copied | `check` (`done_mark`, `check_mark`) |
| merged | `merge` |
| changes to review (the Review page, a review step) | `diff`: Lucide's `file-diff`, a page with a plus and a minus; not `git-compare`, which read as a pull request |
| failed | `x-circle`, red |
| warning | `alert` |
| information (a notice, an info event) | `info`, in `Tone::Info`'s color |
| blocked (a task, a host) | `ban` |
| an approval waits | `shield-asks` (ours): the rules' shield with a question |
| the network rules | `shield-rules` (ours): a shield with two written lines |
| running, with no icon of its own | the pulse (`charts::pulse`), cyan; work with an icon moves it (see Motions) |
| queued, or waits for a time or another task | `clock`, muted |
| not started, idle, skipped or cancelled | `ring` |
| fork | `fork` (ours): a Y, the project's node splitting into the project going on (a node) and its copy (a box); the Y keeps it apart from the L of a branch or a merge |
| branch or worktree | `branch` |
| push, to push, traffic sent | `arrow-up-from-line` |
| fetch, clone, traffic received | `arrow-down-to-line` |
| high priority | `flame` |
| low priority | `snowflake` |
| a box, the Boxes page | `box` (ours): one cube, three strokes |
| a plain run in a box (`coop run`, a task's run) | `box-run` (ours): the box's outline with a play mark |
| a loop run | `loop-track` (ours): a track with one arrowhead and the task in hand riding on it |
| Needs you | `tray` (ours): an open tray with what waits above it |
| the console, a command | `terminal`, with a prompt large enough for 13 points |
| the Super Agent | `super-agent` (ours): the agent's head with a star for an antenna |
| value at API prices | `banknote` |
| a startup step | `bolt` |
| discard (destroys work) | `trash` |
| close, remove from a list, clear | `x` |
| stop | `power` |
| opens below (a menu, an open fold) | `chevron-down`; a closed fold is `right` |
| previous and next | `left`/`right` across (`left` is also back), `up`/`down` down a list |
| send a message | `send-horizontal` |
| dictate a message | `mic` |
| sort order | `arrow-up-narrow-wide` ascending (oldest first), `arrow-down-wide-narrow` descending (newest first) |
| AI writes or suggests | `sparkles` |
| commits that wait to be signed (a Needs you row) | `stamp` |
| several files at once (a discard of several files) | `files` |
| a preset of agents | `blocks` |
| an MCP server | `plug` |
| a skill | `book-open` |
| an SSH server | `server` |
| a native role (a subagent inside the lead's own CLI) | `corner-down-right` |
| collapse a drawer to its tab below | `panel-bottom-close` |
| traffic no rule or run accounts for | `circle-dashed` |
| an arrow to the left: what lies off the left edge, a branch merging into the one on its left | `arrow-left`, the pair of `arrow` |

## States

A state is a drawing of its own, never only a color, so it is still told apart in grey. A view
names the meaning and its state, `icon(Glyph::Sidebar.at(State::Off), …)`; `Glyph::states` lists
the states each meaning has, `theme::icon_svg` draws each as `<file>@<state>`, and
`glyph::tests::every_state_has_its_own_drawing` fails when one lacks its drawing or two draw the same.

| meaning | states |
|---|---|
| the rail's pages (Overview, Needs you, Tasks, Review, Loadout, Network, Boxes, Accounts, All projects) | `chosen`: the page shown now, its closed parts filled |
| Needs you | `empty`: the tray with nothing above it; `chosen-empty` |
| the side list | rest: shown (chevron points left, to hide); `off`: hidden (chevron points right) |
| wrap | rest: on (the line returns); `off`: the line runs past the right edge |
| fold every file | rest: unfolded (`chevrons-down-up`); `off`: folded (`chevrons-up-down`) |
| look | `unseen`: the pupil filled, not opened yet; `done`: a check for a pupil, opened |
| copy | `done`: `copy-check`, for the time the button says it copied |
| the console | `open`: a filled bar along the top over the prompt, the log shown |
| opens below | `open`: the chevron turned up, Show fewer |
| options | `changed`: a filled dot at the top line's end, not the defaults |
| stop | `armed`: the stop square, filled inside; the next press stops or kills (a tab's close and a box's stop). Not a crossed shape: that is Failed |

Pairs that are two meanings stay two glyphs: Start and Pause, Maximize and Minimize, a closed fold
(`right`) and an open one (`chevron-down`), the two sort arrows, a question asked and answered.

## Motions

Work under way draws the motion of its own icon, `charts::working(glyph, size, color)`, never a
motion drawn by hand in a view. `Glyph::motion` names what moves; the canvas reads the parts from
the icon's own SVG (`glyph::elements`), so the mask and the motion share one drawing. Each motion
moves one property of one part, starts and ends on the resting picture, runs only while the work
runs, and under `charts::still()` (an unfocused window, Reduce Motion) draws a still form that
differs in shape from the resting picture. The timings are the four in `glyph::timing`;
`glyph::tests::icon_motions_take_their_beat_from_the_named_timings` fails on a raw period or
`Duration` in the motion code, and on a timed transformation anywhere that names no beat and is
not on its short list (the Tasks bar's fade).

| work | glyph and motion | still form |
|---|---|---|
| push, sign and push | `arrow-up-from-line`: the arrow travels up and out (TRAVEL) | a second arrowhead 5 units under the first |
| fetch, pull, clone, update, checking for a PR | `arrow-down-to-line`: the arrow arrives from above (TRAVEL) | a second arrowhead 5 units above |
| send a message or an answer | `send-horizontal`: the plane leaves to the right (TRAVEL) | a second plane 5 units behind |
| merging, also on a fork's activity row | `merge`: a bright stretch runs along the curve into the trunk (FLOW) | the curve faint, a bead resting on it |
| a loop at work (Overview's Running list, the Loop output tab) | `loop-track`: a bright stretch goes round the track (FLOW) | the track faint, a bead resting on it |
| background work | `activity`: a bright stretch crosses the line (FLOW) | the line faint, a bead resting on it |
| loading, a step or a check running (the Checks tab, a fork's activity row), the Conversation tab while the agent answers, any busy button with no work of its own | `spinner`: the arc turns (TURN) | the arc turned half way |
| a box or a service starting, a preview starting | `box`: the seams draw from the middle out (BREATH) | the outline with the upright seam only |
| an agent working on a task | `bot@working`: three eyes light in turn (BREATH) | the head with three eyes |
| AI writing a message, a summary, a review | `sparkles`: the small spark grows (BREATH) | the spark grown, the star filled |

Retry and Restart do not move: a restart returns at once, and a "Retrying…" notice keeps the
Warning sign because it says something is wrong; its words say it is retrying. The Conversation
tab keeps the spinner, because the agent's eyes do not read at 11 points.

A change of state swaps one drawing for the other at once; it does not animate (decided
2026-12-20). The check drawing itself in over Copy, or a fold turning a quarter, would need each
of some 30 controls to keep the moment it changed, to add 160 ms that Reduce Motion drops anyway;
the two drawings already differ in shape.

The pulse (`charts::pulse`) stays for running things with no icon of their own: a project's dot,
a tab, a status word, an agent shown by its company mark. `glyph::tests::every_motion_has_a_still_form_of_its_own`
fails when a moving glyph's still form is its resting picture, and the self-test holds two frames
500 ms apart equal under Reduce Motion on the Overview: the sidebar's marks and the Running list's
kind marks, each column the full height, and the Network chart, whose right edge sits on the newest
sample while held (`charts::time_edge`). It holds the simulated data still for those frames,
because a simulation step changes a running row's newest action, which is new data, not motion.

Signed and not signed are words with a status dot, not a glyph. A tile or a heading whose words
already name the thing draws no icon: an icon there is decoration, and one picture on every tile of a
row tells none of them apart. A need row draws the thing that
waits (`need_look`), each kind its own glyph, all in the waits-for-you color.

**Why:** the owner, 2026-12-18, on a Review commit row with two green checks in circles: "look
green icons means task closed in one place and commit signed in other? can you make sure our
icons are unique per case not reused? iconography should be top tier, like typography (fix it too
if needed)!"

**How to apply:** in a diff, every new `icon(Glyph::…, …)` names the meaning from the table; a glyph used for a second meaning, or a second glyph for a listed meaning, is a
violation. Two glyphs that read alike at 13 points (a green ticked box and a green check in a
circle) count as one glyph: do not put them on the same row. `make desktop-test` runs
`every_need_kind_has_its_own_icon_and_one_color`, which fails when two need kinds share a glyph.
`glyph::tests` fail when two variants draw one picture, when a variant has no picture or a
picture no variant, and when a file builds an `icons/` path itself; `ui::icon` takes only a
`Glyph`, so a file name does not compile at a call site. Review still checks that a view picks the
variant for its meaning.

## Changelog
- 2026-12-18 — written from the owner's note (task 2026-12-18-give-every-icon-one-meaning-across-the-app-and-c,
  still in progress). Phase 1 listed every glyph the app draws in the task's `artifacts/icons.md`:
  723 uses at 636 places in 29 files, 74 of 75 Lucide glyphs in use, 25 clashes (the worst:
  `check-circle` with 7 meanings, `branch` with 5, `up` with 6, `clock` with 6, `x` with 5).
  Phase 2a (commit b35c21f4c) added `git-fork`, `arrow-up-from-line`, `arrow-down-to-line` and
  `trash` and fixed about 75 places on Review, Tasks, Needs you, Overview, Network, Boxes, Setup,
  Accounts, the drafts, the switcher, the pull request page and the comments: the closed task on
  a commit row (the owner's picture), done tasks, merged, fork, push, discard, running, waiting,
  folding and previous/next. Phase 2 is pending in the same task: the rest listed in its log
  under "Left for 2b" (the Review list's unpushed branch, Actions skipped, the rail's Clone, the
  startup and Diagnostics folds, the console tab's fork glyph and its red `x` for stop, the
  timeline's drop target and commit color, Blocked activity's two empty-state glyphs, the Tasks
  section headings and form labels as words only), then the `Glyph` enum and its tests.
- 2026-12-18 — phase 2b, first part (same task): the rest of "Left for 2b" landed: the Review list's
  unpushed branch takes `arrow-up-from-line`, a skipped or cancelled action `ring`, the rail's Clone
  `arrow-down-to-line`, a console tab's fork `git-fork` and its stop `power` in red, the timeline's
  drop target `git-fork` and a done task's commit muted, Blocked activity's empty state `ban`, an
  info event `info` through `Tone::look`, the Diagnostics fold `right`/`chevron-down`, and the Tasks
  section headings, form labels and the detail's headings as words through `section_label`. Agent
  marks and pulses now take `ICON_*` sizes. Swept the tree for the listed meanings after the
  change: no second glyph found. Kept on purpose: Diagnostics' `terminal` on command events (a
  click opens the console tab, the same meaning as the console). The `Glyph` enum is still pending.
- 2026-12-18 — phase 2b, second part (same task): `gui/src/glyph.rs` names every picture by its
  meaning (the `Glyph` enum, one variant per Lucide file) with its tests; `ui::icon` and every
  helper that takes a glyph (`IconSize::button/quiet`, `icon_button`, `stat_tile`, `empty_state`,
  `comment_header`, `need_look`, `Tone::look`, `Page::icon`, `RoleMode::icon`, the `look`s of
  pull requests, actions and diagnostics) take a `Glyph`. New pictures: `send-horizontal` for the
  composer's send, Send now and "Sending next" (they drew `up`, which means previous); the two
  sort arrows for Activity's Time column and the Diagnostics columns (they drew `up`/`down`).
  Unused pictures `bulb`, `box`, `chevron-up`, `wand` and `columns` are gone. Swept after the change:
  `bolt` still means both a startup step (Diagnostics) and the 30-day value at API prices
  (Accounts), and a low-priority task draws `down`; both are left for the lead to decide.
- 2026-12-18 — the last three shared pictures (task 2026-12-18-icons-give-the-last-three-shared-pictures-a-mean):
  the Accounts tile "30-day value at API prices" draws `coins` (`Glyph::Value`), and `bolt` is
  the startup step only; a low-priority task draws `snowflake` (`Glyph::LowPriority`, the cold
  side of `flame`), and `down` is "next, down a list" only; a plain run or a task's run draws
  `container` (`Glyph::Run`) on Overview and as an agent's fallback mark, and `boxes` is the Boxes
  page only. No picture is left with two meanings.
- 2026-12-19 — third round: the unseen mark on Tasks → Screens is the eye in the accent color, not
  a dot; a dot stays the mark of a state. The pull and push icons carry their own counts under them.
- 2026-12-20 — the whole-app sweep (task 2026-12-19-desktop-icons-the-right-picture-everywhere-custo):
  every glyph now sits on one sheet at 11, 13, 15 and 17 points (`COOP_GUI_ICONS=2x|1x` with
  `--shot`, screenshot build only). Found and fixed: six borrowed meanings (unsigned, files,
  preset, native role, dock, unattributed) got their own pictures; twelve shared pictures were
  split; decoration icons left headings and labels; co:op's own things (box, run, fork, loop,
  rules, approvals, Needs you, closed task, Super Agent) got drawings on Lucide's grid. States
  (chosen, empty, off, done, open, changed, armed, unseen, working) became drawings named through
  `Glyph::at`, and running marks became `charts::working` motions with still forms of their own.
  Left as they were: the priority flame and snowflake, menus without icons, the Network page's
  empty states, and the pulse for running things with no icon of their own.
  A review of the sheet at real size then found an armed Stop read as Failed, so armed became the
  stop square; the open console and changed options read as their rest forms, and three still
  forms (merge, background, AI) as their idle icons, so each got a bolder shape.
- 2026-12-20 — look-alikes (task 2026-12-20-desktop-icons-tell-apart-the-look-alike-icons-at):
  Review's `diff` became a page with a plus and a minus, apart from the pull request's nodes;
  `fork` became a Y that ends in a node and a box, apart from the L of a branch or a merge; `task-closed`'s box grew so its check stays
  open at 13; `bot@working` has three eye strokes, not dots; Overview's "Tasks done today" card
  draws `box-check`, not `commit`.
- 2026-12-20 — the Reduce Motion self-test (task 2026-12-20-desktop-self-test-find-what-changes-between-fram):
  the change outside the Running marks was the simulation stepping between the two frames, which
  rewrote the editor row's newest action; the check now holds the simulation still and compares
  the full-height column again. The Overview's Network chart still slides with the clock under
  Reduce Motion, outside the compared columns.
- 2026-12-20 — the remaining motions (task 2026-12-20-desktop-icons-wire-the-remaining-motions-and-dra):
  the Loop output tab moves `loop-track`; a fork's activity row moves its merge or its checks in
  place of the pulse; tab marks name their work (`Mark::Busy(glyph, …)`); Retry lost its unused
  motion; the timing source check landed; transitions were decided against. The network rule's
  states are the three glyphs Rules, ApprovalWaits and Blocked, all on the sheet: no further
  drawing.
- 2026-12-20 — the Network chart under Reduce Motion (task 2026-12-20-desktop-hold-the-overview-s-network-chart-still):
  its right edge sat `lag` behind the clock; held, it now sits on the newest sample, and the
  self-test compares the chart's own box.
- 2026-12-23 — Loadout replaces Secrets in the rail (task 2026-12-23-desktop-loadout-page): `backpack`
  for the page, because sliders already mean Options; `plug` for an MCP server and `server` for an
  SSH server. The key stays one secret.
- 2026-12-23 — `book-open` for a skill, on the Loadout page's Skills tile
  (task 2026-12-23-share-skills-between-projects-and-import-them-fr).
- 2026-12-23 — `settings` (two switches) for the General page of Settings, because sliders already mean
  Options, and `keyboard` for its Keyboard page (task 2026-12-23-desktop-settings-window-with-presets).
