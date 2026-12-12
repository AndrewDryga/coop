---
name: desktop-interactions
description: GPUI input dispatch, overlay isolation and checks for the desktop app
subsystem: gui
sources: [gui/src/controls.rs, gui/src/input.rs, gui/src/main.rs, gui/src/ui.rs, gui/src/views/lightbox.rs]
updated: 2026-12-12
---

The desktop app has its own Rust build. From `gui/`, `cargo test --locked` exercises
shared controls and readers. `cargo build --locked` followed by
`target/debug/coop-gui --selftest` drives the hidden macOS window. Set
`COOP_GUI_SNAPS` to an existing directory to inspect the rendered checkpoints.

GPUI pairs press and release for a focusable Div with a click handler. The
`action` helper supplies its tab stop and visible focus. A key-down event alone
misses both that activation and the platform text input path. The answer probe
uses `dispatch_keystroke` to enter characters, then checks the resulting text.

`side_panel` occludes the covered mouse targets. A nested action still has
ancestors and calls `stop_propagation` when its parent has a different action.
The screenshot viewer takes over the render tree so covered controls and deferred
menus also leave the focus order. A test presses before a panel opens and
releases after it opens, then checks hover and click on the covered position.

A soft wrap shares an offset between two rows. Use the same row calculation for paint,
pointer selection and Up or Down. A GPUI Div only receives pointer moves inside its
visible hitbox. An active selection uses window capture to continue past a clipped
edge. Caret reveal follows movement, edits, focus and reflow. A wheel gesture alone
must leave the scrolled position alone.

When reading live status, the CLI can skip a task with `needs_host` in either Todo or
In progress. Keep its handoff separate from a decision. Build the timeline with all
open dependencies before filtering its rows.

## Changelog
- 2026-12-12 — checked wrap boundaries, drag capture and timeline waits against the GPUI and Coop readers.
- 2026-12-12 — verified against the shared controls, GPUI event tests and a disposable CLI project.
