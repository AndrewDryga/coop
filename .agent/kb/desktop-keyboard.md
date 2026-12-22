---
name: desktop-keyboard
description: how keyboard navigation is built in the desktop app, the one key table, and the GPUI traps
subsystem: gui
sources: [gui/src/keys.rs, gui/src/panels.rs, gui/src/controls.rs, gui/src/pieces.rs, gui/src/ui.rs, gui/src/ui/shortcuts.rs, gui/src/selftest.rs]
updated: 2026-12-22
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

## Changelog
- 2026-12-22: created with the key table, the keys line and the traps met while building tasks 1 to 12.
