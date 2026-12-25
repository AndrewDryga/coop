---
name: desktop-keyboard
description: how keyboard navigation is built in the desktop app, the one key table, and the GPUI traps
subsystem: gui
sources: [gui/src/keys.rs, gui/src/panels.rs, gui/src/controls.rs, gui/src/views/tasks.rs, gui/src/pieces.rs, gui/src/ui.rs, gui/src/ui/shortcuts.rs, gui/src/selftest.rs, gui/src/views/overview.rs, gui/src/views/review/undo.rs, gui/src/views/review/uncommit.rs]
updated: 2026-12-25
---

The window is up to four panels (`panels::Panel`: sidebar, page, detail, drawer). `Shell::panel`
says which has the keyboard, and each panel has a focus handle the app owns. Control-Tab moves
between them; arrows move inside a list, a board or a strip, which is one Tab stop.

## The flag
`controls::keys_in_use()` is true after a key-down and false after a mouse press or the wheel.
The focus ring, the keys line and the focused control's tooltip are drawn only while it is true.
GPUI's own `focus_visible` is cleared by a mouse move, so the app does not use it.

## One key table
`gui/src/keys.rs` is the only place a key is named in prose. `keys::rows(place)` gives the rows
of what has the keyboard, `keys::line(place)` the short keys line of the bottom bar, and
`keys::EVERYWHERE` the first group of the ⌘/ guide. A row the keymap binds carries its keystroke
and action, and a unit test fails when the keymap differs. A task that adds a key adds its row.
Add a row only for a key that works today.

## Traps
- A control's own focus handle is private. Anything the app must focus or ask about needs a handle
  the app owns (`cx.focus_handle()`, `track_focus`).
- A control holds ONE key context. `.key_context("Name")` beside `.tipped(..)` loses one of the
  two: use `.tipped_in("Name", text)`.
- A key bound to an action (Tab, Return, Escape, arrows) never reaches a key-down listener, so
  `is_held` is not known for it. `Shell::fresh_press` tracks held keys through key-up.
- A keyboard click fires on key-up and only when `!window.default_prevented()`. The window's
  `capture_key_up` refuses Return and Space on a guarded button this way.
- `window.context_stack()` panics during the first frame's render.
- Keys sent inside one window update run after it: a self-test presses one key per update.
- In the self-test, a key the keymap binds to Quit ends the run with exit 0 and no failure line.
  Always read the last line: "all checks passed".
- The self-test window is not the active window, so `charts::still()` is true there: anything
  that waits on a clock shows at once. Test the clock itself (`Shell::focus_rested`, `Shell::rest`).

## Guarded buttons
A button that grants or destroys is wrapped in `controls::grants` or `controls::destroys`. The app
never puts the keyboard on one, and Return presses it only after the person's own Tab and a short
rest (`GUARD_REST`). A source test in `controls.rs` lists the handlers that must sit on one.

Chat offers that start or stop work use `guard_offer` in `views/tasks.rs`. The offer position,
action and target identify the keyboard stop. The two presses of Stop share a focus handle.
Stop now and a changed target each get a new one. `controls::guarded_offer` takes a handle
from the app so a long conversation leaves the frame’s spare handles for other controls.
A page link or a button that opens a separate confirmation keeps ordinary keyboard navigation.

`OfferLook::stop_key` binds a confirmation to the same offer, wording and destination.
A box label keeps its resolved project and run ID separately from the displayed text. The
second press checks the current runs before sending the resolved ID. A project-qualified
name can only match a run of that project. The focused confirmation names
the resolved project and box, or states when the loop will stop. Escape clears
the pending press and restarts the keyboard guard on the focused button.
A Return or Space just after Escape cannot arm it again.

## Accessibility

GPUI exposes interactive text as a native label. Give repeated fields their
row IDs even if their values are normally different. Two running boxes in one
project used to give the project text the same accessibility ID. A debug build
stopped when native accessibility requested the tree. Release builds omitted
the second label.

Chat offers use the resolved action and target for their accessible name.
Use the same question check as the press to distinguish a restored draft
from an immediate answer. The first Stop press and confirmation name the
same box. An unavailable offer or a completed action reads as a label.
Undo names the commit and project before it describes what the fork will do.

## Changelog

- 2026-12-25 — Verified two simultaneous runs in one project, the Stop
  confirmation and its expiry, Undo and Cancel, and a chat link opening
  the approval panel using macOS accessibility actions in a demo window.
- 2026-12-23 — Reproduced immediate rearming after Escape. Covered reverse focus, Space, Return, cancellation and the exact simulated Stop destination.
- 2026-12-23 — Checked chat starts, stops, navigation, changed targets and long conversations
  against the common keyboard guard and the project and run selection in the task view.
- 2026-12-22: created with the key table, the keys line and the traps met while building tasks 1 to 12.
