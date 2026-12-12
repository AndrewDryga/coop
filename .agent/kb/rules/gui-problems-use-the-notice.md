---
name: gui-problems-use-the-notice
description: in the desktop app a caution or an error is shown with the notice component, never as a bare sentence placed between other elements
scope: architecture
sources: [gui/src/ui.rs, gui/src/views/network.rs, gui/src/views/tasks.rs, gui/src/views/overview.rs, gui/src/views/accounts.rs, gui/src/views/review.rs]
check: none
updated: 2026-12-12
---

# Show a problem in the desktop app with the notice, not a loose sentence

When a page of the desktop app (`gui/`) has to say that something failed, is out of date or is
not complete, use `notice(Tone::Warn | Tone::Fail, title, detail)` from `gui/src/ui.rs`: a tinted
box with an icon, a short title and one line under it. Do not put a coloured sentence between
other elements, and do not add one as a paragraph of small print.

Prefer no notice at all when the figure itself can carry the fact. A count that is only a lower
bound reads `≥ 1,296`; that needs no sentence beside it.

**Why:** the owner, 2026-12-12, on a yellow line added to the Network page ("Some network details
are unavailable. Allowed and blocked counts include only recorded events."): "wtf is this?", then
"make sure we don't break design with shitty warnings like that. If we need to show an error it
should be done properly, designed nicely not just throw a sentence between random elements".

**How to apply:** a title says what is wrong in a few words; the detail says what the person
still sees or can do. A button that fixes it goes inside the notice, after the text. A status
word beside a row (`status(...)`), a tooltip on a disabled button and an empty-state panel are not
notices and stay as they are. Review catches a violation: search a diff for
`.text_color(theme::warning())` or `theme::danger()` followed by `.child("` with a sentence.

## Changelog
- 2026-12-12 — written with the component. Swept `gui/src`: moved seven places onto it or onto
  the figure itself: the Network page's totals (now `≥`), a network record that is not complete,
  a project whose tasks could not be read, the notes at the foot of five pages, a signed-out
  account, an agent that stopped in a conversation, and the unanswered-review line in the merge
  question (now a row with an icon inside that designed box).
