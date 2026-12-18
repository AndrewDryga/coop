---
name: gui-a-gesture-moves-one-area
description: in the desktop app a wheel turn or trackpad gesture over a scrolling area moves that area only, never the page around it too; a pinch zooms what can zoom
scope: architecture
sources: [gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/views/boxes.rs, gui/src/views/timeline.rs, gui/src/views/review.rs, gui/src/views/lightbox.rs, gui/src/selftest.rs]
check: make desktop-test
updated: 2026-12-18
---

# Move only the area under the pointer

One wheel turn or trackpad gesture moves one area: the innermost one under the pointer that can
move that way. A list inside a page that scrolls the same way keeps the gesture until it ends;
the page moves only on a new gesture. A turn across an area that scrolls one way only (a column
inside the sideways Tasks board) goes to the area that scrolls that way, not to both.

Give every scrolling area the shared rule: `.scrolled(&scroll)` for one that scrolls up and down,
`.scrolled_sideways(&scroll)` for one that scrolls sideways, and `ui::wheel_owner` for an area
that keeps its own place (a diff file scrolled sideways). Never a bare `overflow_y_scroll()` inside
another scrolling area.

A view that zooms (the timeline, the picture viewer) zooms on a trackpad pinch about the pointer,
as it does with Command and the wheel, within the same limits as its buttons.

**Why:** the owner, 2026-12-18, on the Tasks board: "when i hold here mouse and scroll up and
down it both scrolls the task list down and vertically entire screen, fix it". On the timeline:
"can i zoom in and out using touchpad gestures or by holding some button + mouse scrolling?"

**How to apply:** in a diff, look for a new `overflow_y_scroll()` or `overflow_x_scroll()` without
`.scrolled(` or `.scrolled_sideways(`, and for a zoom that reads the wheel but not a pinch.
`make desktop-test` runs the self-test checks "a wheel over a column moves that column only, and
a sideways one the board only" and "a trackpad pinch over the timeline's chart zooms it in, and
one over the titles does not", and the unit tests `a_pinch_zooms_about_the_pointer_within_the_limits`
and `a_sideways_wheel_moves_one_file_within_its_widest_line`.

## Changelog
- 2026-12-18 — written from the owner's notes (tasks 2026-12-18-tasks-board-a-wheel-over-a-column-scrolls-that-c
  and 2026-12-18-timeline-zoom-with-a-trackpad-pinch; commits be2ee6b9b and c805c9362). The
  cause on the board: GPUI reads a turn across a one-way scrolling area as one along it, and the
  board sat outside the shared wheel rule. Sweep:
  - Fixed: the Tasks board and its columns; the Boxes table (`box-columns`), now
    `scrolled_sideways`; tables inside a conversation, which the shared rule now stops from moving
    the conversation on a sideways turn they cannot take; the timeline zooms on a pinch over the
    chart (not over the titles), through the same `zoom_about` as Command and the wheel.
  - Left, already one area per gesture: Review's diff files (`wheel_owner`), the timeline rows,
    menus (`menu_scrolled`), the task panel's inner lists, the Network lists and the refused
    request's output box (in a fixed footer), and the top-level areas with nothing scrolling
    inside them.
  - The startup timings list (`startup-timings`, a bare `overflow_y_scroll` inside the
    conversation) moved two areas; it is gone since its steps became a hover card (ad2a40c3a).
