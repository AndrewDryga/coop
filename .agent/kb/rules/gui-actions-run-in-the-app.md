---
name: gui-actions-run-in-the-app
description: a desktop button acts inside the app; a terminal appears only after a failure that needs one or when the person asks for one, and background work opens no console tab by itself but is listed in the bottom bar
scope: architecture
sources: [gui/src/ui.rs, gui/src/onboard.rs, gui/src/views/review.rs, gui/src/views/timeline.rs, gui/src/diagnostics/view.rs, gui/src/git.rs, gui/src/selftest.rs]
check: make desktop-test
updated: 2026-12-18
---

# Run an action in the app, and open a terminal only when one is needed

A button in the desktop app (`gui/`) does its work inside the app and shows its progress on the
button or its row. It opens a terminal (a console tab, `Shell::console`) only in two cases:

1. **After a failure that needs one**: Git asks for a password or a passphrase, an agent's sign-in
   is interactive, a command coop printed as the fix after a failure. The failure's reason offers
   the terminal beside it ("Push in a terminal").
2. **When the person asks for one**: View log, Show output, View terminal, a Diagnostics row that
   opens the output the app kept.

Long work the app starts by itself or from a button (a box build, a service or preview start, a
first loop's build, setup's builds, a branch action) runs with `Shell::start_console`, which opens
no tab. It is listed in the bottom bar's background work list (`Shell::background_work`): running
first, then the ones that ended in the last hour. A row there opens that action's output. A
failure shows a toast with Show output.

Approvals never use the console at all; see [[desktop-approvals-are-native]].

**Why:** the owner, 2026-12-18, on the branch menu's "Push in a terminal": "why in terminal? push
without it will be better and terminal is not needed unless it fails". The same day, on console
tabs that opened by themselves: "We should also have some way to show queue of background tasks
running right now (like box build) for which we should not open terminal right away but click on
something, see queue of them, and click on item to see terminal of that action. Would be also
good to see such recently finished tasks there." On Diagnostics: "would be cool instead of opening
that useless box in the footer to open actual terminal with failure (or side details)".

**How to apply:** in a diff, a new call to `console(` or `show_console(` from a button handler is
a violation unless the button is one of the two cases above. Background work calls
`start_console`, never `console`. `make desktop-test` runs the self-test checks "Background work
opens no tab by itself, and its list opens a finished action's output" and "Push in the branch's
menu pushes in the app with no terminal", which fail when those two places open a tab again.
Review catches a new button that does.

## Changelog
- 2026-12-18 — written from the owner's notes (tasks 2026-12-18-review-push-from-the-branch-s-menu-without-a-ter,
  2026-12-18-show-running-and-recently-finished-background-wo,
  2026-12-18-diagnostics-a-row-opens-the-action-s-real-output; commits 9d40f3936, 79a1b4a56,
  9053b66a9). Swept every place in `gui/src` that opens a console:
  - Fixed: the branch menu's Push runs in the app, and "Push in a terminal" shows only beside a
    push that failed for a password; box builds (`start_box_build`, `prepare_focused_box`,
    `build_box`), service starts (`watch_services`), a first loop's build (`start_loop`) and
    setup's builds (`setup_build`, `setup_prepare_with`) open no tab and are in the background
    work list; a failed Sign or Push (`settle_op`) shows a toast with Show output instead of the
    log tab; a Diagnostics row opens the kept output, and a row with nothing more is inert.
  - Left, with a reason: following a loop's or a fork's log (`open_log`, `show_run_output`,
    `run_picked`, `run_group`, the timeline's `drop_on_fork`), the person asked to
    watch; `sign_in_console` and `setup_start_apple`, which are interactive; `run_coop_fix`, a fix
    after a failure; `approve_in_console` and `services_in_console`, only for a review coop marks
    `needs_terminal`; `setup_connect` and `setup_run_fix`, which ask something.
  - Open: setup's "Fetch the full history" (`setup_fetch_history`) still runs in a console, in
    2026-12-18-setup-run-fetch-the-full-history-in-the-app-not. A branch with no upstream is
    pushed only through "Push in a terminal", and Create pull request says to run `git push -u`
    in a terminal, in 2026-12-18-review-publish-a-new-branch-from-the-app-with-no.
