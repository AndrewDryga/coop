---
name: desktop-motion
description: Keep activity labels still and animate the visible indicator smoothly without faster window polling.
scope: architecture
sources: [gui/src/charts.rs, gui/src/glyph.rs, gui/src/ui.rs, gui/src/views/tasks.rs]
check: make desktop-test
updated: 2026-12-25
---

# Keep activity text steady

The agent's search label used the clock refresh to change opacity. A reader
saw the text jump every half second. Put movement in the indicator beside it.
Use a timed transform for a pulsing element. For icons drawn on each frame,
interpolate through the loop boundary and reduce elapsed time to a cycle
before narrowing its precision. Keep the existing window refresh schedule.
Honor Reduce Motion and inactivity.

## Changelog

- 2026-12-25 — Checked shared dots, running task bars, clock-driven agent labels,
  spinners and animated glyphs. Tested consecutive frames at the loop boundary
  and after a week of uptime.
