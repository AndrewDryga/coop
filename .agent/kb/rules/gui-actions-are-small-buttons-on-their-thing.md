---
name: gui-actions-are-small-buttons-on-their-thing
description: a desktop action is a small button on the thing it changes, never a centered full-width bar or bare colored text; a way back is a small button at the page's left; the answer a person owes is the main control of its panel; in a passing status line the action is a quiet dashed link
scope: architecture
sources: [gui/src/controls.rs, gui/src/ui.rs, gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/checkout.rs, gui/src/views/checkout/comments.rs, gui/src/views/review/actions.rs, gui/src/views/setup.rs, gui/src/views/preview.rs, gui/src/selftest.rs]
check: make desktop-test
updated: 2026-12-18
---

# Put an action on the thing it changes, as a small button

Where an action sits and how it looks say what it changes and how much it matters:

1. **An action is a small button on the thing it changes.** Use the shared button
   (`ButtonSize::SMALL.button(…)`, `.ghost(…)`, `small_icon_button`) at the right end of that
   thing's row or heading. Never a bar across the page with its label centered, and never bare
   colored or muted text that acts (the quiet link in point 4 is the one exception). Colored text with an arrow is a link that goes to another
   page (`page_link`), not an action. An action that moves a branch (Undo last commit) belongs
   to the branch's row, not to one commit's row.
2. **A way back is a small button at the page's left**, as wide as its label ("‹ coop main"),
   with "Goes back to …" in its tooltip.
3. **The answer a person owes is the main control of its panel.** On a blocked task the foot is
   the answer: a label, the field and Send answer, with Ask an agent instead as a button beside
   it. Other controls in the panel (agent pickers, settings) do not lead.
4. **In a passing status line, the action is a quiet link**: `controls::quiet_link`, muted text
   with a dashed underline that brightens on hover, at the line's text size ("View logs" beside a
   startup step). A framed button there outweighs the line it belongs to. A failure line or a
   notice keeps its framed button.

**Why:** the owner, 2026-12-18. On the bar back to a branch: "this should be a small button on
the left not in center and full width". On a blocked task's foot: "this is stupid you show AI
agent controls then some subtle button, this should be designed properly". On the action beside
Shipped: "fetch and rebase should be a button". On the undo icon in a commit's row: "i hate this
button placement, any good ideas? maybe on top right of this box or even in [the branch's row]".
On "View logs" beside a startup step: "view logs is too much here, make it a link with dashed
underline, subtle, wtf you put a button there".

**How to apply:** in a diff, look for a new `.w_full()` or `justify_center()` on a control's row,
a `.text_color(…)` text child with an `on_click`, and a framed button inside a muted status
line. `make desktop-test` runs the self-test checks "the way back to the branch is a small button
at the left" and "the undo button at the end of a branch's row takes back its newest commit",
which fail when those two return to a bar or to the commit's row. Review catches the rest.

## Changelog
- 2026-12-18 — written from the owner's notes (tasks 2026-12-18-make-the-way-back-a-small-button-at-the-left-not,
  2026-12-18-blocked-task-make-the-answer-the-main-control-of,
  2026-12-18-review-move-undo-last-commit-from-the-commit-s-r,
  2026-12-18-review-draw-the-update-action-beside-shipped-as,
  2026-12-18-conversation-draw-view-logs-on-a-startup-step-as; commits ad82f212d, b70f4efd1,
  9f2737360, 4413b2dc9). Sweeps:
  - Way back: Review's `commit-back` bar became a small button at the left (fixed). The sidebar's
    "Leave the demo" bar became the shared small button at the left (fa4d6b699). Left: the fork
    commit's "‹ Commits" (already as wide as its label at the left), setup's 28-point back icon,
    the checkout's empty-state "Back to Review" (a normal button beside Stay), and `ghost_frame`
    users inside rows.
  - Actions drawn as buttons: Update from the remote beside Shipped is framed in every state on
    main, so no change. Stay beside the Back to Review countdown became the shared button
    (6a7a3c070). Push all, Dismiss, the Boxes and Accounts group heads, the Todo column's Start
    and Stop, Viewed and Stage file are framed already. `page_link` on Overview and the PR title
    link go to another page: links, fine.
  - Open, in 2026-12-18-draw-plain-text-actions-as-the-shared-small-butt: Stage all, Unstage all,
    Stage matches and Unstage matches in Uncommitted changes (bare muted text); the comment
    actions Edit, Remove, Reply, Resolve and the rest drawn by `comment_link` in Review and in
    `checkout/comments.rs`; the "Ask Super Agent" ghost beside the GitHub Actions title. The
    "Startup · N.Ns" toggle was replaced by a hover card (see [[gui-rare-detail-on-hover]]).
  - Undo last commit moved to the end of the branch's row and into the branch menu under that
    name, disabled with its reason when it cannot run.
  - Quiet links: View logs and Build log beside a startup step use `quiet_link`. Left framed: the
    Cancel beside a stalled start (an action on a warning), View log beside a push failure and in
    the preview's failure notice (failure lines), setup's Show the build and Show the output (the
    row's action slot beside Stop), the agent side panel's Output (a card's action row).
