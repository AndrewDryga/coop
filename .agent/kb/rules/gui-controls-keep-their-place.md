---
name: gui-controls-keep-their-place
description: a desktop control that cannot be used now stays where it is, dim, with its reason on hover; it is never removed or turned into text, and a button that can never work is not drawn at all
scope: architecture
sources: [gui/src/controls.rs, gui/src/pieces.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/views/review.rs]
check: none
updated: 2026-12-23
---

# Keep a control in its place when it cannot be used

In the desktop app (`gui/`), a control that has nothing to do right now stays in its place, dim,
and says why on hover (`controls::disabled`, `idle_button`, `icon_button_if`). Do not remove it, and
do not redraw it as a line of text. A row whose buttons come and go moves the next button under the
pointer, so the second of two quick presses hits the wrong one.

A button an agent offers follows the same rule: pressed, it keeps its frame and gets a tick; off for
now, such as while a loop runs, it is dim with the reason. An offer that names a task, fork or
project that does not exist can never work, so it is not drawn (`OfferLook::gone`).

**Why:** the owner, 2026-12-23, after a pass for fewer icons and notices removed the conversation's
arrows at its end: "i want all buttons to be visible but some disabled ... If you remove as you
click they switch positions breaking it". On offers drawn as muted lines with a reason: "those
things don't look like actions anymore, also why ... i would receive not working actions/buttons
from an agent?"

**How to apply:** in a diff, look for `.when(can, |d| d.child(button))` in a row of controls, and for
a control replaced by a `div` when it is off. "Fewer icons" is reached by dropping a control for
good or moving it, with the owner's word, never by hiding it now and then.

## Changelog
- 2026-12-23 — written from the owner's notes on commits 7cbbe7109 and 8635b4e83. Fixed: the four
  conversation arrows, the button that stops an idle agent, and offered buttons in chat. Not swept:
  the hunk arrows of Uncommitted changes and the arrows of the screenshot viewer, which that same
  pass also hides when there is one item.
