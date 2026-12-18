---
name: gui-rows-leave-out-the-chosen-scope
description: a desktop card, row or group title does not repeat what the chosen scope already says, such as the chosen project's name; a worktree's rows keep their own name
scope: architecture
sources: [gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/needs.rs, gui/src/views/overview.rs, gui/src/ui.rs]
check: make desktop-test
updated: 2026-12-18
---

# Leave the chosen scope out of each row

When the sidebar has one project chosen, the page is about that project. A task card, a Review
row, a Needs you group title or any other row does not say that project's name again. A row that
belongs to a worktree of the project, or to another project in view, keeps its name: that tells
it apart. Under All projects every row names its project.

Decide it with the one shared rule: `views::review::shown_label(w, scope, label)` returns the
label to draw, or nothing when the scope already says it. Tasks asks it through
`views::tasks::names_project`, Needs you through `group_title`. A drag preview of a card keeps
the name: it says where the card came from while it moves.

**Why:** the owner, 2026-12-18, on a board where every card said "coop" with coop chosen: "if
project is selected stop saying project name on the task cards".

**How to apply:** in a diff, a row that draws a project name without asking `shown_label` (or
`names_project`) is a violation. `make desktop-test` runs `a_card_names_its_project_only_when_that_tells_it_apart`,
`a_row_hides_the_project_label_the_scope_already_names` and
`a_groups_title_leaves_out_the_chosen_project`, which fail when the shared rule names the chosen
project again. Review catches a new row that skips the rule.

## Changelog
- 2026-12-18 — written from the owner's note (task 2026-12-18-task-cards-leave-out-the-project-s-name-when-one,
  commit 056a08812; follow-up 2026-12-18-needs-you-leave-the-chosen-project-s-name-out-of,
  commit abc25b663). The cause: a project with worktrees put several folders in view, so the
  board counted many projects. Sweep:
  - Fixed: board cards (`card_meta`), draft cards, Screens rows, the Release menu (names a
    project only when more than one repository in view has tags), Needs you group titles (also
    on Overview's Needs you card).
  - Left: the card in the hand while dragging; Review's list rows, which already used
    `shown_label`; the task panel, which shows one task.
  - Open: the second line of each Needs you row (`need_row_in`, "orbit-web · Network access")
    still names the chosen project, in 2026-12-18-needs-you-rows-leave-the-chosen-project-s-name-o.
