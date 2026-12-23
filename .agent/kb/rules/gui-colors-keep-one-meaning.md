---
name: gui-colors-keep-one-meaning
description: each desktop color keeps one meaning - cyan working, green finished or healthy, yellow waits for the person, amber the main button and the selected tab, red a failure or the one destructive button; an unread mark is neutral
scope: architecture
sources: [gui/src/theme.rs, gui/src/controls.rs, gui/src/ui.rs, gui/src/views/timeline.rs, gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/overview.rs, gui/src/views/checkout.rs, gui/src/views/checkout/comments.rs, gui/src/views/lightbox.rs]
check: make desktop-test
updated: 2026-12-23
---

# Give each color one meaning

A color in the desktop app (`gui/`) is a state the person learns once. Use the theme name for the
meaning, not the hue:

| color | meaning | theme name |
|---|---|---|
| cyan | work in progress: a running agent, loop, check or task, and every pulse | `theme::working()` |
| green | finished or healthy | `theme::success()` |
| yellow | waits for the person: a blocked task, a decision, a sign-in, an approval, a draft not sent | `theme::attention()` |
| amber | the page's main button and the selected tab's underline, nothing else | `theme::amber()` |
| red | a failure, or the button that destroys work | `theme::danger()` |

Everything else is neutral: a figure, a date, a queued or held state (muted), a selection (the
shared chosen look, never amber), an unread mark (the text color, not cyan: unread is not work in
progress). A ticked checkbox and a chosen menu row's check use the control cyan; that marks a
control, not a state.

Red goes on the one control that destroys, not on its surroundings. A confirm card for a
destructive action is the neutral raised surface with the subtle border; its red button is the
only red ([[gui-confirm-by-what-is-lost]]).

**Why:** the owner, 2026-12-18, on the timeline's "queue empties" date drawn in cyan: "remove color
here". On the file discard question's red card, feedback of 2026-12-18: "Remove the red tint from
the confirmation card background and border. Use the standard neutral surface and subtle border
consistent with the rest of the app. Keep the existing red Discard button as the only destructive
accent." The meanings themselves are the owner's answer of 2026-12-18 to the color decision: yellow
means it waits for the person, amber stays for the main button and the selected tab.

Do not take the yellow away to make a page calmer. The owner, 2026-12-23, after the "1 waiting"
count, the decision card and the stopped queue were made neutral: "It must be there!" and "it's
something user needs to see. You went too far into 'removing yellow'". A question or decision that
is open keeps its yellow count and tint, and a queue that sends nothing until the person acts keeps
its warning header, also when they stopped the agent themselves.

**How to apply:** in a diff, a raw `theme::cyan()` or `theme::amber()` outside the table's uses,
a colored figure or date, and a red fill or border around a destructive button are violations.
`git grep -n "amber()" gui/src` should list only the main button, the tab underlines, the
composer's Send and Add, the diff line's comment button, the throughput chart's sent series and
the terminal's ANSI yellow. `make desktop-test` runs `every_need_kind_has_its_own_icon_and_one_color`
(every Needs you row in the waits-for-you color) and `confirm_questions_use_the_shared_card` (no
view tints its own red or amber strip). Review catches the rest.

## Changelog
- 2026-12-23 — open questions, decisions and a paused queue keep their colour; restored in the app.
- 2026-12-18 — written from the owner's notes (tasks 2026-12-18-timeline-draw-the-queue-empties-date-like-the-ot,
  commit 120eba6b0; 2026-12-18-uncommitted-changes-ask-the-file-discard-questio feedback round 1,
  commit ca8578ee0) and the color tasks before them (2026-12-17-give-things-that-wait-for-the-person-one-color-a,
  2026-12-18-finish-the-color-meanings-remove-the-remaining-w, commit d5901dd65). Sweep:
  - Fixed: the timeline's queue date is no longer cyan. `confirm_card` draws `Tone::Fail` on the
    neutral surface, so every destructive question follows (discard or delete a fork, remove a
    worktree, discard a draft, delete tasks, discard a picture comment, discard files). Of 81
    `amber()` uses, the sidebar's chosen icons, the Simulated label, Leave the demo, drafts and
    their comment marks, the merge confirm card, warnings and chart marks took their meaning's
    color; Waiting to investigate and held timeline bars became muted; Needs you's blocked host
    became yellow.
  - Left amber: the main button and its menu half, the tab underlines, the composer's Send and
    Add, the diff line's "+" comment button, the throughput chart's sent series, the terminal's
    ANSI yellow.
  - Open: the unread dot on Needs you icons is drawn in the text color in
    2026-12-18-while-you-were-away-count-time-without-any-input, not yet on main.
