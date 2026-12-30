---
name: desktop-interactions
description: GPUI input dispatch, overlay isolation and checks for the desktop app
subsystem: gui
sources: [internal/cli/acp_checkout.go, gui/src/acp/activity.rs, internal/cli/acp_box_wait.go, internal/tasks/dir.go, gui/src/charts.rs, gui/src/git/pull_request/worktree.rs, gui/src/git/pull_request/actions.rs, gui/src/views/review/actions.rs, gui/src/views/draft.rs, gui/src/views/checkout/history.rs, internal/cli/status.go, gui/src/views/checkout/comments.rs, gui/src/views/checkout/feed.rs, gui/src/git/checkout/hunks.rs, gui/src/views/checkout/selection.rs, gui/src/views/checkout/composer.rs, internal/cli/desktop_commit.go, gui/src/approve/settings.rs, gui/src/approve.rs, internal/cli/fork_acp.go, gui/src/views/pull_request.rs, gui/src/git/pull_request.rs, gui/src/git/pull_request/publish.rs, gui/src/git/pull_request/evidence.rs, internal/forkctl/review_json.go, gui/src/ui/settings.rs, gui/src/updater.rs, gui/package.sh, gui/src/shelltool.rs, internal/cli/status_containers.go, internal/runtime/runtime.go, gui/src/changes.rs, gui/src/diagnostics.rs, gui/src/diagnostics/view.rs, gui/src/acp/switch.rs, gui/src/git/checkout/undo.rs, gui/src/git/checkout/undo/preview.rs, gui/src/views/needs.rs, gui/src/views/boxes.rs, gui/src/acp.rs, gui/src/git.rs, gui/src/git/checkout.rs, gui/src/views/checkout.rs, internal/tasks/snapshot.go, internal/tasks/reopen.go, internal/tasks/state_periods.go, gui/src/brief.rs, gui/src/queue.rs, gui/src/controls.rs, gui/src/housekeeping.rs, gui/src/input.rs, gui/src/main.rs, gui/src/selftest.rs, gui/src/probes.rs, gui/src/live.rs, internal/cli/cli.go, gui/src/ui.rs, gui/src/scroll.rs, gui/src/pieces.rs, gui/src/ui/blocked.rs, gui/src/views/lightbox.rs, gui/src/demo.rs, gui/src/model.rs, gui/src/views/review.rs, gui/src/views/review/uncommit.rs, gui/src/views/activity.rs, gui/src/views/network.rs, gui/src/views/tasks.rs, gui/src/links.rs, gui/src/views/timeline.rs, gui/src/markdown.rs, gui/blocked/main.go, gui/run, internal/loop/telemetry.go, internal/networkstate/execution.go, gui/src/views/switcher.rs, gui/src/views/all_projects.rs, gui/src/voice.rs, gui/src/search.rs, gui/src/setup.rs, internal/cli/init_plan.go, gui/src/ui/box_review.rs, internal/box/build_review.go, internal/cli/build_review.go, internal/networkstate/project_builds.go, gui/src/views/presets.rs, internal/cli/desktop_budget.go, gui/src/ui/automatic.rs]
updated: 2026-12-29
---

The desktop app has its own Rust build. From the root, `make desktop-unit` runs
the native checkout notification test alone and the other unit tests in parallel.
Under heavy filesystem load macOS can miss a write even on a live subscription.
The test waits for a marker, then requires the edited path, the right index
and the restored path on the same subscription. An unrelated notice cannot pass it.

From `gui/`, `cargo build --locked` followed by
`target/debug/coop-gui --selftest` drives the hidden macOS window. Set
`COOP_GUI_SNAPS` to an existing directory to inspect the rendered checkpoints.

The [README gallery](rules/readme-shots-use-current-app.md) uses that same Shell.
`--demo` supplies sample data, while `--shot` draws the window contents without
macOS window controls. A render error can print a message and still exit zero.
Use a fresh directory and check the output size. AppKit can shrink a window to
fit the screen.

The sample Screens list queues thumbnails one at a time. Before saving a
frame, `loading_pictures` waits for thumbnail generation and GPUI decoding,
including the original image when Quick Look fails. A fixed delay can
leave the second row full of placeholders on a busy Mac.

Overview and Needs you use `needs::in_order`. Several questions for one
task share a row, so use `needs::row_count` to check what fits. The default
demo has one project awaiting approval. The Network window test adds the
other requests with `demo::multiple_approvals` before exercising the menu.
When renaming a demo task, remember that `demo::enrich` derives labels from
its title. The longest column in the Label view can be **No label**
(`column-l-none`). The wheel test checks it alongside the named columns.

Cargo enables `shots` by default. The packaged binary uses
`--release --no-default-features`. Rust type-checks the `COOP_GUI_TASKS` handlers
in both builds, even when a handler only runs during a screenshot. See
[the desktop build check](rules/desktop-package-build.md).

The hidden interaction suite lives in `selftest.rs`. The separate `probes.rs`
drives real projects and may write, merge or push. Launch one probe at a time
with a disposable project. The parser rejects mixed demo, shot and probe runs.
Setup opens on folded file groups. Both the live setup probe and the simulated
check expand a group and select a file before checking the displayed changes.

Under load one self-test step and its two draws can take seconds. A check waits with
`draw_until` for what the window shows (a field's `drawn()` bounds and text, say) instead of a
fixed timer. Time-based app rules run on the wall clock too: a held wheel gesture ends after 3 s
without an event (`WHEEL_HELD` in `scroll.rs`), so events whose meaning depends on arriving together
go in one `send`. A hover uses `point_until`: what it points at moves while the window runs (the
throughput chart scrolls with the clock, the simulation moves timeline rows, and the timeline builds
only the rows near its view), so the pointer comes from blank space and then follows the target's
place each frame until its card shows. Going straight from an open card to another mark left the
second card unopened under load. A simulated toast can cover fixed click points, so a check that
clicks there clears it first. A control whose place depends on how text above it wraps is pressed
where it was drawn: wrap it in `controls::probe(.., || key)` and read `controls::take_place(key)`
after a draw (the account card's Sign in). `probe` notes nothing and never builds the key unless
`--selftest` set `controls::set_probing`; `placed` is for a place the app itself reads (a disabled
control's reason). Places the last frame did not draw are dropped at `next_frame`, so a check reads
a place within a frame of drawing it, and a wheel that must start a new gesture either moves the
pointer more than 6 px or waits out `WHEEL_PAUSE`. The timeline's commit-mark hovers hold the simulation:
a task it finishes moves rows after the list was scrolled to the target's row.
The simulated world moves on with the clock (`demo::spawn`): its loops take queued tasks and
finish the ones others wait on, and the self-test reaches a check later under load. A check that
reads the world it changed holds the simulation still with `hold` (the `Shared::active` flag, which
the simulation reads under the world's lock before each step) and builds the data it needs itself.

GPUI 0.3 keeps an input kind per window (`Window::dispatch_event` in window.rs): a
`KeyDown` sets it to keyboard, only `MouseMove` and `MouseDown` set it back to mouse, and every
other event keeps the one before. `Hitbox::is_hovered` returns false while it is keyboard, and both
`drag_over` styles and `on_drop` listeners ask it. A file from Finder arrives as
`PlatformInput::FileDrop`, which GPUI turns into a held-button `MouseMove` (`Entered`, `Pending`) or a
`MouseUp` (`Submit`) only after it chose the input kind from the `FileDrop` itself. So after a key
press a held file lit nothing and its drop was lost. `pointer_watch` in `ui.rs` sees that held-button
move in the capture phase while a drag is active and the kind is keyboard, and dispatches the same
move again as `PlatformInput::MouseMove` with `window.defer`, which ends the keyboard kind before the next system event. A
`Submit` with no `Entered` or `Pending` before it after a key press would still be lost; macOS sends
`Entered` first. No agent can make a real Finder drag: the self-test sends the same events.

The shared page header aligns the bottom edges of its text boxes. GPUI's
macOS line layout uses the magnitude of the font descent, while the raw
font metric is negative. `header_text` uses the same magnitude to match the
title baseline across Inter, Inter Display and Menlo. The parent page name
is a navigation control and centers with the arrows.

GPUI pairs press and release for a focusable Div with a click handler. The
`action` helper supplies its tab stop and visible focus. A key-down event alone
misses both that activation and the platform text input path. The answer probe
uses `dispatch_keystroke` to enter characters, then checks the resulting text.

`track_focus(&handle)` makes the element use that handle's own tab stop, and it ignores the
`tab_index(0)` that `interactive` set: a plain `cx.focus_handle()` drops the button from Tab's
order. A kept handle on a button (`confirm_opener`) is made with `.tab_stop(true)`.

GPUI does not scroll a focused element into view, and the focus handle `tab_index` makes is
private to the Div. `Shell::tab` dispatches `controls::Reveal` once to the focused element:
`interactive` answers with the bounds its own canvas noted, and each `scrolled` area on the way
out moves just enough to show them. A bubbling action stops at its first listener unless the
listener calls `cx.propagate()`, and the innermost control answers first, so a row around a focused
button keeps out. A `uniform_list` takes `.reveals_uniform(&handle)` and a `list` (not an
`InteractiveElement`) takes `.reveals_list(&state)` on the Div that holds it; a `ListState` moves
by `scroll_by(from - to)`, since it keeps its place as a row and a distance into it.

GPUI places a tooltip one point from the pointer and can flip it vertically.
`pointer_gap` reserves space on both sides of the card so a tooltip leaves
the action beneath it visible. The inset focus ring in `interactive` preserves
the content bounds and selected edge. The controls test measures the same
icon and segments before focus, on hover and after a selection change.

GPUI can dispatch a shortcut with no key context when a button or the window
has focus. A negated context predicate alone then fails to match. Review checks
the actual context stack for a focused text input. Its virtual list can clamp
several file headers to the same scroll offset, so the requested row remains
the navigation cursor until the reader scrolls or the diff changes.

Review keeps the diff's laid-out items in `Shell::diff_layout` until the rows, the comments,
a fold or the open comment field change. Comments are `Arc<Vec<Comment>>` per landing: change
them only through `Arc::make_mut`. The layout holds the list it was made from, so any change
makes a new list and the pointer comparison sees it.

The list reserves a file row at its natural height. Its sibling canvas uses
measured list bounds to place that one header, with the next header pushing
it away. The title blocks clicks but passes wheel events through to the list.

`gui/run` bundles `coop-network-history` next to the GUI binary. The helper
projects a local operator's retained evidence once per read. Match older
stages by full network run ID within the checkout. A launch agent identifies
the box, which may also have run other tools. Keep the archive separate
from the map and its bounded traffic series.

The console PTY advertises ANSI progress. `ConsoleText` parks rows below the cursor
during a redraw and restores them as the cursor moves down. `rows` joins the visible
text and styles for selection. Count new rows only when output extends the screen.
Full-screen applications still use an external terminal.

Claude and Antigravity receive a one-time code through the masked field. The
client can echo the answer even when the outer terminal has echo disabled.
`ConsoleText` matches it across reads before the reader can display or copy it.
A repeated sign-in for the same target reuses the running tab. Ended attempts
lose their links even while selection pauses the reader. Retry uses the saved
target and starts a new command without any of the old input.

The console's terminal is as wide as its panel: the reader reports how many letters of its
one-width face fit (`TextInput::columns`), `sync_console` sends that to the running command
(`live::resize_terminal`) and a new command starts at it (`live::terminal_cols`). Rows stay 40.
A tab moves to the next eighth column. Charset choices and strings for the terminal itself
print nothing. A pen carries underline, inverse and strikethrough through `markdown::TERM`,
which changes how three shared flags are read; a colour by number or by parts becomes the
nearest of the 16 named ones, and a ground's colour is left out. A reader of 24 lines or more
shapes each line once (`input::shape_area`), so a new line of output does not shape the other
799 again. A burst of 200 new lines since the last draw is drawn ten times a second, and new
output holds the window at 30 frames a second for 300 ms. Check a change against a reference
emulator: record a command's bytes at 120 by 40 and compare `ConsoleText::rows` with pyte's
screen. The two differ only where a real terminal breaks a row at its last column.

Log readers freeze the displayed text while paused. Count complete lines at
ingestion because the terminal and fork readers evict old lines. A task add
returns a path ending in `task.md`. Reopen the card by that folder, since two
queues can produce the same ID. A scaffold can start with an HTML comment
before its title and labels.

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

GPUI moves an area that scrolls one way on a turn across it too (`paint_scroll_listener`: an
`overflow_x_scroll` area reads an up-and-down turn as sideways) unless `restrict_scroll_to_axis`
is set, and no area stops the event. So the shared `scrolled` and `scrolled_sideways` set it, and
the wheel rule (`Scroll::wheel`) counts only a turn mainly along the area's own way. A scrolling
area built from bare `overflow_*_scroll` stays outside that rule and moves with its neighbours.

An area (`TextInput::area`, every reader) keeps its measured size and its shaped lines through
`input::kept`, by text, runs, type size, width and line height. A long text is compared as the
same copy (`Same`: address and length), not letter by letter, and every change makes a new copy;
a short one lives inside each copy and is compared by its letters. Taffy
measures one element at more than one width in a frame, so each keeps three widths of one text
and lets go of the others' when the text changes; with one, a 10,000-line reader shaped twice a
frame (93 ms a frame in the test platform, 0.08 ms kept). A shaping error is not kept. Paint draws
only the lines inside the content mask (`in_view`); selection, Up and Down, and copy still read
every line in `last_area`. A line is the unit: one very long line that wraps to many rows is
painted whole, as GPUI's `WrappedLine::paint` draws every row of it.

When reading live status, the CLI can skip a task with `needs_host` in either Todo or
In progress. Keep its handoff separate from a decision. Build the timeline with all
open dependencies before filtering its rows.

co:op's diagnostic for another checkout is generated by `box.CommandIn`. Parse the
whole hint and use `Command::current_dir` with the two supported argument lists.
The first diagnostic can arrive before the fork appears in status, so resolve its
button against the rendered world and recheck at activation. A fork's ACP thread
starts from the parent. Both Tasks and Review must resolve the checkout from the
thread's fork name, including when the command in its message has no directory.

Fork status has independent signals. Read `state` for readiness, `detached_running`
for background loop controls and `phases.ready` for the progress meter. A candidate
can be stale or conflicting. The older `tasks.done` count includes work still in
review. Activity alone cannot establish that a fork answered a change request.
A `changed` fork carries `drift` and `drift_line`: Review again (`Fork::reviews_again`) is offered
only for the drifts whose line names `coop fork <name> --loop`; the others show coop's line. A merge
that exits 3 (`MERGE_CHECKOUT_CHANGED`) was refused for the person's checkout before any step, so
Checks shows the tracked file count, opens the project checkout and offers Merge again.
Only this refusal needs a second subscription to the parent. The fork header
always uses the selected fork's watcher, including untracked files. Its
Uncommitted changes action opens Files changed. The split button's arrow
still opens the checkout menu on a clean fork. A file count update leaves
the open menu in place.
The checkout menu reads the matching watcher's discard list. Keep recovery
disabled until the list has entries. The clean checkout counts down on the
existing window tick. Losing focus or opening another surface pauses it.
Stay cancels it until new edits arrive. Fork edits stay in Files changed.
The parent diff has no fork comment targets. The Git
writer rechecks loop status, branch, index and selection, and builds a commit from
HEAD in a private index. A discard moves files aside before restoring them and
reports the recovery directory if it stops partway through.

Checkout and Review share pinned file headings and initial height hints.
GPUI clears hints on first layout and resize. Restore them after placing
the visible headings. Use their prepaint positions within the window.
Subtracting large absolute list offsets loses precision deep in a diff.
The open checkout watcher reads patches in batches and publishes every row
count together. Evicting text keeps its row count. The closed view reads
only the file list. Confirmed file discards hide the targeted paths
immediately in the list and feed. Keep the snapshot for validation
and restore visibility if the write fails. The bundled CLI checks local
and background loops with `__desktop-checkout-status`. Full status also
reads tasks, containers and history and can add seconds to each write. A filename click scrolls to its header and replaces any
pending hunk jump. Track the current scroll position separately from
the highlighted files and the checked commit selection. Control and
Command toggle highlights. Shift ranges use the visible file order. Refresh slots by
path and exact snapshot contents to keep hunk actions bound to their file.

Hunk IDs are relative to an exact preview digest. Compute the digest before
removing selectable hunk headers for display. Anchor one toolbar per Git
header to the first changed line, even if more edits follow within the hunk.
For each added or deleted line, use the nearest preceding anchor and the
preview digest to check partial staging. Use the composer's checked set
for the tint, since pending discard targets can differ from that selection.
Staged edits in reverse
and working edits forward share the index as their base. Check both round trips
before combining changes. Preserve the unselected edits and reject overlaps.
For partial discard, Restore checks both the remaining file and its index entry.
The hunk toolbar discards just one hunk immediately. The file menu
confirms its own highlighted paths in place. Keep discard controls out
of the commit composer. Discards and restores restart the watcher with
the current diff mounted and unchanged previews cached. Match the newest discard receipt,
private index and expected file fingerprint before carrying picks across
a hunk discard. Verify the ordered edits and their Git layers before
renumbering them. Restoring from history can then invert that mapping.

The checkout watcher reads the latest receipt, or the full seven-day list
while Discarded changes is open. It checks each path once per snapshot and
batches index reads. Restore rechecks the selected receipt under the index
lock, even when another discard is newer. Keep each group together.
Single hunks keep a checksummed reverse edit in `hunk.json` for the file
and, if changed, the index. Save the selected unified hunk alongside it so
a later edit cannot change the preview. Older reverse edits can span just
part of a line. Reconstruct them only against the verified remaining bytes.
The displaced original stays until publication.
Rebuild in the disposable Git view and check the original fingerprint before
installing. Whole files and older receipts still use `files/` and `staged.patch`.
History rebuilds the saved staging area in a temporary index with private
objects. Diff against the recorded commit and saved files. Only the expanded
file loads its preview, independently of Restore eligibility.

Checkout comments keep the selected excerpt and the hash of the exact
preview. Hidden hunk starts include leading context. Draw each comment
under the last quoted row. The toolbar cycles through live anchors in
diff order and expands folded files. It also opens the saved excerpt
for a comment on an earlier diff. The two Review menus share their
final note and Discard controls. Only committed diffs track Viewed.
Park inline and final drafts by project and directory in the window.
Enqueue a separate Super Agent message so chat drafts, attachments,
paused messages and PR comments stay independent.

Generate message uses the same candidate tree in a temporary object store.
Only a zero-context diff and selected paths go to the CLI. It checks protected
paths, credentials and offline mode, then runs the provider in an empty workspace.
Both picker layouts use ModelList from `coop models --json`. Its optional
`default_model` supplies the label of the unpinned choice. Keep the stored
model empty for that choice, including when it has a visible name.
The shared draft toolbar stores commit-message and pr-summary separately in
picks.json. A PR falls back to the commit preference until its first choice.
Use the shared menu controls without calling pick_run, which saves other defaults.
Accept a reply only for the same provider, model, account, field, snapshot and
selection with no typed text. The composer owns the draft request.
Stop releases it and the worker signals the CLI to cancel its box
context. A superseded reply cannot clear a newer draft.

The demo and live reader share `Fork::review_need` and `World::shipped_in`.
Keep a reviewed assignment open in the parent until Merge. Only commits that
close tasks belong in `World::shipped`, which the figures count. A reply to a
review can advance the branch without closing another task. Review's Shipped
list reads `World::history` instead: every commit of each checkout's HEAD,
60 at a time, with the Coop-Task trailer marking the ones that closed a task.
The watcher reads it again when HEAD moves; `live::more_history` reads the next
page when the list is drawn at its end. That call runs while the window holds
the world lock, so it must not lock `Live::parts` on that thread: `Live::update`
takes parts, then the world, and the window froze when both met. Look commits up
with `World::commit`, which falls back from `shipped` to `history`. While more
commits can come (rows not drawn yet, or `history_more` names a project), the
list ends with a `ui::scramble` row, so its end never looks like the history's.

Use `Change::Status` for worktree details, warnings, release labels and the GitHub URL.
It refreshes projects while keeping the existing commit lists. Changes to project
membership, names or history still need a full rebuild. Review groups commits by
repository once per render. Keep the original row indices for folding and paging.

`read_log` and `live::commit_show` pass `--diff-merges=first-parent`: git log prints no diff
for a merge, and git show's combined diff holds only hand-resolved lines, so a clean merge read
as +0 −0 and "No text changed". The walk itself stays without `--first-parent`. Every app git
call goes through `gui/src/git.rs` (see [[trusted-git-view]]): `git::read`/`git::reader` for
readers, `git::op` for the person's Fetch, Pull, Push and console commands, and
`live::command_for`/`output_for`/`spawn_in_terminal` route any argv whose program is `git` there.
A test that fetches, pulls or pushes a folder remote calls `git::tests::person_over_ssh` first:
ops refuse a local path, and the test person's stand-in ssh reaches it instead.
`git::op` takes only fetch, pull, push (not `-u`) and `worktree remove`; a refused argv comes back
from `output_for` as exit 128 with `fatal: <reason>`, so a new app button that runs another git
verb must first teach `op` to keep what it writes.
Uncommit is a local checkout write. The two Not pushed lists share a hover
control whose hit area survives the first pointer movement. Only the actual
branch tip qualifies, even during search. Under the index lock, verify the
expected upstream and move the branch from the reviewed SHA to its sole
parent in one ref transaction. Reserve the real ORIG_HEAD lock first because
the operation view keeps reflogs private and copies recovery files only on
a best-effort basis. Remove the tip from the ahead list and history in one
publish. Status and history refresh separately, so refreshing status alone
can make the removed commit look shipped. Keep the header watcher active
and reread the clicked project even in All projects.

Never add a `Command::new` of git in gui/src; the planted-program tests in `gui/src/git/tests.rs`
drive each entry point.
`commit_show` also reads the opened commit's body (`%b`, less the Coop-Task and Co-Authored-By
trailers, into `Shell::commit_body`); the paged log never reads bodies. `Project::github` comes
from origin's URL once per watcher, and a subject's trailing `(#N)` or GitHub's "Merge pull
request #N from …" links its pull request only then. Shipped lists a commit a repository and its worktree share under the repository, and
`repo_name` labels a worktree-only commit with the repository's name. In a focused project
`shipped_title` names the upstream only when contributing worktrees agree and the list of
commits ahead of it does not reach the status command's limit. GPUI's `line_clamp`
clamps wrapped rows, not lines after a break, so the folded body also keeps its first lines.
Shot hook: `--land commit:<project>/<text>` opens the newest commit whose subject holds the text.

In Worktrees, `Branch.ahead` compares the checkout with its configured upstream.
After a push, `Worktree.missing` can still contain commits. Read it before
the slower history scans. One `git log --cherry-pick --right-only --no-merges`
against the remote default branch (`origin/HEAD`, falling back to `origin/main`)
excludes equivalent patches. Parse the raw headers for the commit time and
signature presence. The Signed label records presence only. Keep the full ID
for Actions and diff lookup. Only the commit row abbreviates it.

Review keeps `commit_from` for the Back link. A visible Shipped row
takes precedence over its branch. Match both the project and commit ID.
For worktrees with outgoing commits, the Not pushed group owns the branch
highlight, including when folded over the selected commit.

Review checks visible worktrees without waiting for a click. Each row and
its detail pane share a watch keyed by checkout, repository, local and
remote branch, base and upstream commit. Two background reads can run
alongside the selected branch. Keep hits, misses and failures across
navigation. Recheck visible rows after 30 seconds and keep the last
confirmed status through temporary failures. Drop a watch when the
checkout disappears or its tracked identity changes. Open PRs follow the branch.
Closed and merged PRs require the exact tracked tip. The live PR supplies its
own base and checks. A merged PR for the default branch can precede a local
fetch or represent a squash, so the comparison list then says Commits.
When the merged PR matches the current tip, both Review headers promote
**Delete locally…** and keep **Open on GitHub** in the action menu.
A worktree with unpushed commits keeps its push action. A fork with a
different remote tip keeps the ordinary discard warning. Both local
removals still require confirmation in the selected checkout.

A new worktree PR previews the range from the remote default branch to the
pushed tip. On confirmation the app checks for a concurrent PR, verifies
both remote refs and the local upstream again, and sends only the PR form.
There is no fork receipt or extra push.

The worktree heading and Super Agent use the exact tracked `origin` tip
for Actions. A patch comparison can omit the tip. Resolve `@{upstream}`
and its full ref together, match it to the current branch status and
apply the usual publication checks before any SHA lookup. Refresh after
a fetch, pull or push. A push also expires the repository's poll timer.

The search above Review's list (`Shell::review_search`) filters each section in render with `holds`,
which compares ASCII without allocating, because Shipped runs it over every commit read; a
worktree's repository name comes from `repos`, made once per frame. Not pushed counts and Push all
use every unpushed branch (`unpushed_all`), not only the ones the search lists. Under a
search the list's end is always in view, so `near_end` no longer reads the next page: a
**Search older commits** row calls `more_history` on a press, or a search would read the whole
history; while `live::reading_history` holds, the row reads "Reading older commits…".
Shot hooks: `COOP_GUI_TASKS=review-search=<typed>` and `long-project` (a project with
forks under a 60-character name).
A Shipped row's meta line is wider than the column with a dated age and a long name: the name
shrinks first (`min_w_0`) and `row_squares` drops the five squares whole past seven count digits.
Shot hook: `COOP_GUI_TASKS=big-commits` (every commit +25814 −6815; `COOP_GUI_DO=end` scrolls to them).
Fork Commits uses the branch row and reads the reviewed SHA from the
parent for ordinary forks and from the fork for isolated ones. Its own
read-only list leaves comments and Viewed attached to Files changed.
Sign and Push only copy the operation log into a terminal on failure.
The commit header's short SHA copies the full one on a click (`Shell::copy`, with a toast).
`commit_metadata` gives the header and Shipped list a common 18 px line.
The header groups the author, SHA and age separately from checks, counts
and the task link so the latter can move to a second line together.
Update from the remote (Shipped's button) runs `live::pull_rebase` in one job for every project in view
that follows a remote and runs no loop, listed in `Shell::pulling` until it
reports once. A repository and its worktrees share remote branches, so their
pulls run one after another: at once, one fails with "cannot lock ref". Push and
the pull wait for each other. Read git's reason with `git_failure`, not
`command_failure`, which reads coop's output and took a pull's fetch lines for
the reason. The push menu's Fetch and Pull go through the same runner as `pull_rebase`
(`live::fetch_or_pull`, `remote_git`): `git::op`, setsid, `GIT_TERMINAL_PROMPT=0`, an
empty `GIT_ASKPASS` (which also skips `core.askPass`), `SSH_ASKPASS_REQUIRE=never`, and a
`GIT_SSH_COMMAND` with BatchMode and keepalives unless the person set `GIT_SSH`,
`GIT_SSH_COMMAND` or a global `core.sshCommand` (`Run::config` reads it as the command sees it).
`http.lowSpeed*` covers https only; `REMOTE_LIMIT` (five minutes) kills git's process group in
every case. A repository's own `core.sshCommand` and `credential.helper` never run; on failure
`remote_git` appends one line naming the repository's dropped transport keys (`Run::dropped`). A
rebase that stops is aborted when the `Run` drops, and `remote_git` says so in the output. A failed toast keeps the last 64 KiB the command printed in
`Toast::output`, copied in the click handler. Shot hooks `pull=<folder>` and `fetch=<folder>`
(shots builds only) run them for real on a scratch clone. Review reads the newest commit first. An active
check keeps its output, while a saved result for that commit supersedes the
window's finished run for an older revision.

`OpState::say` keeps every line `read_checks` can tell a step by (`OpState::coop_line`): the start
of the checks, each check's start and end, and, since the last check started, the first line with
each of `PHRASES`. A check's output can repeat those phrases, and a later one is output. Of the
output between two kept lines, the newest `OUTPUT_KEPT` to twice that, after one line counting the rest. The
read comes from the kept lines, so ranges index `lines` as kept. `OpState::read` caches the parse
by (`said`, exit, JSON present): `said` counts every line, because the kept count can repeat. A
reader that follows a run as it grows counts by `said` too. Each second the finished runs of forks
gone from a project the window reads are dropped from `check_runs`.

`Shell::rows_shown` grows a list a page at a time near its end and draws one page again once the
list is scrolled back to its top (`page_rows`). A change of page keeps the counts, as it keeps the
scroll places; a change of scope clears every count, and opening another landing clears the fork
summary's and the branch's. A fork's summary pages its
commits and then its files under the one scroll `fork-summary`, so the two share one count.

A task filed with Create and investigate is a backlog folder whose card the board
draws in Todo. `Shell::held_for_todo` decides that, so code that reads `more.backlog`
as the Backlog column, such as a drag source or a drop target, has to ask it too. The
investigation is known by that folder's path, because a task's key changes when another
queue holds the same ID, and it ends when the folder leaves the backlog. Conversations
are kept by that key, so the investigation moves its conversation to the new one. A box has no
tool that promotes a task, so the agent offers `promote <id>` in an `actions` block and
the window runs `coop backlog promote`. `investigation_report` reads only the replies
after the person's last message, and an `ask` block beside the offer holds the task.
coop's own notices are `Item::Coop` too, so only the app's first message and the
person's messages count as a boundary. `coop tasks add` takes Context, Acceptance and
Approach together or not at all, so a form with part of them is filed by its title and
its text goes in the first message. A conversation that fails to start keeps no pending
message, and `Thread::earlier` carries only `You` and `Agent` items, so `say_to_task`
sends the instruction again with the person's next message. One status reading can miss
a task while its `task.md` is being written: end an investigation only after the task
has been away for a minute. `say_to_task` switches the place whose agent picks are in
use, so a start that comes from the frame timer puts the earlier place back.

In screenshot mode `--shot-after` waits before the `COOP_GUI_TASKS` hooks run. To
capture what a started agent did, end the hooks with `wait=<seconds>`. `run-as=<agent>`
picks the agent in memory, where `pick_run` would write the person's saved choice.
`then-as=`, `then-say=` and `then-wait=` change the agent and send a message after that
wait, for a first agent that could not start.

The Super agent drawer's side column lists `DRAWER_NEEDS` of the project's needs and then a
"+N more" row that scopes the window to the project and opens Needs you. Shot hooks:
`needs=<n>` copies atlas-api's first need until it has n; each `wheel=<x>x<y>x<dy>` turns the wheel
once at that point and draws a frame, so a `click=` after it hits what scrolled into view.

`ClippedLabel` in `controls.rs` compares GPUI's final layout text with the full
value on hover. This catches ellipses at either end and on a clamped last line.
The text owns the tooltip and its enclosing row owns the click. Scope repeated
labels with a row ID so their hover state stays separate.

A commit mark on the timeline shows `Shipped::card` in its tooltip. The marks themselves take
no pointer: `stacks` groups a row's marks whose middles are under 10 points apart, and each group
gets one target (`commit-spot`) whose tooltip is `commit_tip` for one commit or `commits_tip`
listing each (the self-test reads `stack_card`); a press opens the newest. The task bar's `span_facts` tooltip totals `state_periods` from
the timed log notes made at task creation and on folder moves. A stage measures
execution only. Older cards can have stages without any lifecycle history. GPUI lays a tooltip out at min-content size, where text
measures as one unwrapped line, then paints it wrapped at the card's `max_w`: `wraps` shapes the
text and gives the card its full width when it would wrap. Shot hook: `stacked=<n>`. The history reader
in `watch_project` reads HEAD with `git rev-parse HEAD --tags --remotes --symbolic-full-name
HEAD`; the last line is HEAD's branch. That output is
the cache key for where each commit went. When it changes, `release_states` runs one
`git name-rev --tags` and one `git rev-list @{upstream}..HEAD` for all listed commits.
`name-rev` names the nearest tag that contains a commit, such as `v1.2.0~3`. With
`--no-undefined` it would fail the whole call when one commit has no tag. A screenshot
can open a tooltip with `hover=<x>x<y>` in `COOP_GUI_TASKS`. The self-test finds a
mark through `timeline_marks` and reads the shown card back from `commit_card`.
The timeline builds only the rows in view, with a gap for the rest, so it fills
`timeline_marks` and `timeline_releases` for every row before it builds any. A Done group
counts every finished task in the window; `done=<n>` and `down=<px>` in `COOP_GUI_TASKS` add
finished tasks and scroll the rows for a picture of that.

`HistoryReader::pass` in `watch_project` reads the 15-day task commits as headers first (no
diff), then their numstat through `count_changes`, newest first: `COUNTED_FIRST` commits, then
`COUNTED_NEXT` at a time, publishing every counted commit after each read, before the tags, the
landings and the forks. Diffs dominate the cost (seconds per hundred commits of a repository with
large source files), and a sha fixes its counts, so `HistoryReader::changed` keeps them and a later
pass, including the five-minute reload, diffs only new commits. A commit is published only once
counted, so no row shows +0 −0 while its counts are read. `ForkCommits::read` takes the landings'
patch ids and diffs only the window commits they lack.

A commit's filled mark sits where it reached main, and a ring where it was written.
Git does not record when a commit joined a branch, so `Landings` walks main's reflog
(`git log -g --date=unix`; `%ct` is the commit's time, not the move's, which is in `%gd`).
A change keeps one landing across new shas: re-signs, rebases and cherry-picks follow its
`git patch-id --stable`, and a move that takes a patch id off and puts it back keeps its
time. A commit, cherry-pick or amend move needs no `rev-list`; any other move gets one
`rev-list --left-right`, and the patch ids of all touched commits come in one batch. Each
reflog line is read once: `Landings::last` holds the newest. An empty commit has no patch
id and goes by its sha. A symbolic origin/HEAD whose target ref is missing is not listed by
`for-each-ref`, so `main_branch` then falls back to the local main.

A fork's workspace is a clone with its own objects, and its base is the clone's
origin/HEAD, which `coop fork merge` moves to the landed commit. `ForkCommits` reads each
listed fork with one `git rev-parse HEAD origin/HEAD` a pass; only when that moves does it
run `load_commits` over `<base>..<HEAD>` and one patch-id listing there. main's task
commits in the 15-day window get one patch-id listing in the checkout, again only when
main's tip moves (`Landings::tip`, the newest reflog line). The two sides meet by patch id
in the app, so nothing is fetched between them. A fork commit whose change main or the
checkout's branch has is not drawn; main's copy says "from fork". `seen` keeps each fork
patch id for the session, because after the merge the fork's range is empty. Fork commits
go to `World::unlanded`, never `shipped`, so the figures count only landed work. A fork
workspace that git cannot read is left out without a message.

A release is a tag named as a semantic version. `Releases` in `watch_project` runs one `git
for-each-ref refs/tags` only when the `rev-parse` refs output moves, and parses nothing when that
listing is unchanged. for-each-ref takes `%1f`, not log's `%x1f`. An annotated tag's time is its
tagger date and its commit is `%(*objectname)`; a lightweight tag uses the commit's own. Each
release in the last 180 days gets one `rev-list --format` for its commits and distinct Coop-Task
trailers since the release before it, kept by that pair of commits. The timeline draws a release
line in the `under` layer from below its project's header row to its last row, and the labels in
the header row merge with `merge_labels` when they would overlap. The self-test reads them from
`timeline_releases` and the hovered tooltip from `release_card`.

Lookups a page makes per card or row over the whole world go through `World::task_commit` (the
commit that closed a task) and `World::idea_at` (a backlog idea by folder). Their `WorldIndex` is
built on the first use after the revision changed, so a change must go through `Shared::update`
or bump `World::revision` itself, as the self-test does when it edits `shipped`.

A click on a task or fork artifact checks its path against that checkout and the size and
modification time against the original listing before preview or reveal. `links::gallery`
rechecks the other pictures and adjusts the selected index when an earlier one has gone.
The check is at dispatch time. Quick Look and Finder still receive paths.

A task's or fork's artifacts are read with their size and change time (`model::Artifact`) when the
list is read, so a frame reads no file. `Shell::thumbs` keeps each thumbnail (`Thumb`: waiting,
failed or made) with the change time it was made for, and a tile shows one only when its time
matches the file's. A list asks `want_thumbs` as it is drawn (`artifacts()`, the Screens feed, the
Compare picker when it opens) with all its files; the ones without a thumbnail for their change
time go into `thumb_queue` after that list's files already there, or ahead of every other list, and
one worker makes them one at a time, notifying when the queue empties. Quick Look runs only for a
file inside a project's or a fork's folder, links followed (`in_folders`; the demo has no folders);
any other file is `Failed`. A thumbnail made again drops the old one from GPUI's image cache. The
Screens tiles and the Compare picker draw the same way (`thumb_or_picture`): the thumbnail, a mark
while it is made, and the picture itself only when Quick Look has none, since GPUI keeps every
decoded picture until `remove_asset` drops it. Every place that draws a thumbnail (Screens tiles and
the Compare picker through `Shell::tile_picture`, document tiles in `artifacts()`, the link hover
card) records it in `Shell::drawn_thumbs`; at the start of `Shell::render`,
`DrawnThumbs::next_frame` gives back the thumbnails the last frame did not draw and the render
drops each with `remove_asset`. Dropping the cache's `Arc<RenderImage>` is enough: GPUI's window
atlas (`WindowImageAtlasCache`) removes a tile whose image has no other owner at the end of the
frame. Only thumbnail files are tracked, never a picture drawn whole, which the viewer may hold;
the files stay on disk, so drawing one again only decodes it. The Screens feed lays out every row
it has paged in, and an `img` loads in layout even off screen, so a row more than a view's height
from the view (`near_view`, from the feed's `ScrollHandle` child bounds of the last layout) draws
marks in place of its tiles; only a row with no bounds yet (one just paged in) draws regardless, so a
page-in decodes the new rows, not every row again (the self-test also bounds the tiles drawn per frame).
Measured on 200 pictures scrolled to the end: about 660 MB footprint before, about 120 MB after.
Self-test: "the Screens view lets go of the thumbnails of rows scrolled far past". The viewer reads a picture's size from its header
the first time it shows it. GPUI keeps a decoded `img(path)` by its path alone, so a screenshot
drawn again under its name would keep its old picture: `Shell::forget_redrawn` records each shown
picture's change time and drops it with `ImageSource::remove_asset` the first time it sees it (a
tile may have drawn it already) and whenever it changed; the open viewer then reads its size and
compares it again. It runs when the viewer opens, when the open task's files are read again (its
screenshots and its image files; a change of its screenshots' seen keys triggers a read,
`docs_version`) and when a fork's review is read. Self-tests: "a screenshot drawn again, also
before the viewer first saw it, shows its new picture" and "a long file list asks for a thumbnail
of every file".

`housekeeping::daily` runs once a day in live mode only (the self-test and the demo never sweep),
stamped by `~/.cache/coop-gui/housekeeping`. It goes by modification time: the lightbox rewrites a
diff mask on each compare, and `thumbnail` dates a reused picture as used. A thread file is named
`<FNV-1a of the project folder>-<task id>.json`; the saved status files give each project's folder
and queue roots, so a project with no saved status, or a queue that cannot be read, keeps its
conversations. A project's own and a fork's conversation files are never removed.
The same sweep removes a file in a known project's `.agent/tmp/attachments` older than 7 days whose
name appears in no thread file and not in `drafts.json`, searched as written and as unescaped JSON
strings. It lists the old attachments first and then reads each saved file once, keeping only the
names no file read so far holds, so it never holds more than one file's text. When any of those
exists but cannot be read, it removes no attachment. A fork's folder is left to its checkout.

After a project is restored or chosen in the sidebar, `warm_selected_agent` waits 1.5 seconds and
for account data, resolves a possible saved preset and reads the transcript off the UI thread. It
gives up after a minute. Skip it in All projects. Recheck the scope, folder, queue
and open threads before starting ACP so a drawer opened during the read wins.
Opening Super Agent reuses the session or prepares it on demand. `BeganWriting` does the same after
an idle shutdown. A paused queue stays paused. `State::Preparing` accepts one submission.
`send_as` and `opened` use the wire lock so that submission either
joins startup or goes straight to the waiting session. Task chats prepare on first input.
Skip a queued task, an existing fork or a different command until Send. Preparing remains
available for input while the window updates its timers. Startup events redraw without
rereading the task files. The desktop marks all conversations with `COOP_DESKTOP_ACP=1`
so the supervisor waits for the first successful prompt write before warming one alternative.
Only direct ACP processes take the recovery descriptor. Task, Review and Super Agent
share startup timings and actions by conversation key. The checkout phase runs
through OpenEditorCheckout. The later mounts phase prepares the container files.
The clock beside the phase shows its age and the full startup time. Forks report their image and
cleanup stages from their own supervisor. The command runs in the parent directory,
so match the conversation itself when opening its log. A build in the parent belongs
to a different checkout. The drawer uses the supervisor's confirmed selectors for
compatible switches. The main session uses the timeout in Settings, initially 30 idle minutes.

The background work list shows each step’s duration. The Startup log stamps each line
with the local clock and seconds since the attempt began, measured from `Startup.started`.
`ConsoleText::startup_line` parses each message separately before adding its prefix.
Copy and reopen keep the same times. Retry resets elapsed time and keeps the console
revision advancing so the open tab redraws. See `acp-warm-pool-identity` and `acp-target-commit`.

For Super Agent a queued message owns its attachment tags until the transcript records
its delivery ID. Save the queue before startup and the receipt before writing ACP bytes.
An uncertain write stays out of automatic retries. Each regular desktop session holds
an exclusive file lock. After an interruption, wait for a successful container inventory
and check queued IDs against the corresponding checkout's transcript. Explicit launches
use separate project transcripts. A recovered queue survives a missing listing.

Worker events in `changes.rs` wake the idle window. Active charts and progress use the
animation clock. The Tasks bar uses a timed GPUI sprite so the scene can pulse between
shell renders. Its SVG mask matches the segment width because GPUI preserves the aspect
ratio. Reserve three points for each other visible segment before rounding the width.
`Shell::loading_state` centers a label and a turning `Glyph::Loading` inside the waiting pane.
Draw a working mark with `charts::working(glyph, size, color)`: it moves the glyph's own
`Glyph::motion` and holds its still form under Reduce Motion. A mark drawn from the clock never
calls `window.request_animation_frame`: that rebuilds the whole window at the display's rate (120
a second for one icon, a quarter of a core). It calls `charts::mark_moved`, and the frame loop
draws at `charts::MARK_FRAME` while `charts::marks_moving`. Only a motion that ends by itself
(`opening`, `eased`, a tooltip's fade) asks for the next frame. A window that is not the active
one draws worker events ten times a second at most. Only the Network page and a Boxes log draw 30
frames a second by themselves; the Overview draws 15 like the rest, because any running box (an
open agent session is one) keeps its motion on all day. A worker that polls a slow command for what
only the screen shows asks `charts::window_active()` and polls less often behind another app (the
container figures, the list of network records, the accounts' sign-in state). `Shell::window_active` sets it from the
activation observer, because a window behind another app may draw no frame for minutes. Before
adding a timed poll of `coop`, look for a file time or a change in what is already read that says
the answer changed: `coop net runs --all-projects` every ten seconds was 9% of a core.
The last day's reader leaves records unopened that were last written before that day
(`VisitExecutions`' `skip`), and still looks at every file's time, so `day_due`
reads them again only after a run started, ended or went on. `RouteChanges` hears routing changes
from macOS in place of a `/sbin/route` every two seconds. A press or a form runs coop
through `live::pressed` (`run_coop` for most), never a bare `output()`: it stops a command that hangs at
`press_limit` and answers like a failed command, so each caller's own error line shows the reason. Git has the same: `git::Run::output` for a
command of the person's (it also keeps the view until git has ended), `live::local_git` for a step
of a commit, discard or undo, and `git::read` for a read. Measure before changing any of this:
`COOP_GUI_PERF=<frames>` with `--shot` prints the cost of one frame of that page, and
`COOP_GUI_FPS=<seconds>` opens a real window behind the others and prints how many times it built
its page each second (`COOP_GUI_FPS_FRONT=1` makes it the active window). A command that follows
a log (`live::follow_log`) is ended by `live::stop_followers` when the app quits. Work that only
counts time (a busy thread, a running console, a running operation) is not motion: `Shell::counts_time`
gives it a 500 ms tick (`WORK_TICK`) for elapsed-time labels, its text arrives through
`changes::wake`, and its dot (`charts::pulse`) is two SVG masks that GPUI animates with a timed
transformation. Anything drawn from `now()` on a canvas must call `charts::mark_moved`, or it
stops moving when nothing else asks for frames (`pieces::scramble` does). GPUI defaults to full motion,
so `main.rs` reads Reduce Motion from NSWorkspace at startup and on window activation.
A time axis is motion too: the throughput chart and the Network page's per-host seconds take
their right edge from `charts::time_edge`, which trails the clock while moving and sits on the
newest sample when held still. Compute an edge from `now()` directly and the chart slides under
Reduce Motion; the self-test compares the chart's own box (`Shell::chart_box`) to catch it.
Start live readers before window creation and restore scope on the first matching project update.
A status read updates tasks, branches and forks. Only Git readers and project changes replace
commit lists. Review keeps history indices by Git log key, selected projects, worktrees and
outgoing commits. Invalidate pending Actions requests after publishing to avoid a stale response
delaying new checks. Housekeeping has a separate deadline. Keep diagnostics label-only and
bounded, with file writes off the GPUI thread. The writer publishes an immutable
snapshot of the latest 160 records for the virtual list. ACP records the same result
for the last phase and the startup total. Count the total once in Activity and show
individual phases in Startup steps. Project names are basenames, so matching a start
to a finish by project alone can mix concurrent starts. Live recovery actions stay
outside history filters. History rows have session-only IDs because several events
can share a timestamp. Link output through weak references to the exact terminal
or operation. Agent retries reuse the output buffer, so check the thread key and
startup instant before opening it. The on-disk history contains only metadata.

Runtime health checks take precedence
over the fallback TCP probe. A TCP probe requires an exact execution and configured
loopback publication. A successful connection says nothing about application responses.

The fork PR preview reads completed tasks from `fork review --json --stat`.
Use task titles, IDs, checked steps and matching commit subjects. Omit private notes.
Read pictures beneath the matching task projection and re-encode them for
preview. Attach the previewed bytes to the description or use the previewed
image branch when attachments are unavailable.
The final click rechecks the review and the parent project's GitHub origin.
Publish by object ID in a private Git directory. Never use the fork's remotes.
Review looks for the visible fork's saved PR while reading the local diff.
The receipt identifies the checkout by path and Git directory identity.
It can show a link immediately. GitHub supplies the title and state.
The comparison waits for the reviewed commit before enabling Pull.
Keep up to 16 comparisons in memory for 30 seconds. A return visit
must match the receipt, checkout, base and commit to reuse one.
Regaining focus checks again after five seconds. The timer, focus and
manual retry share a fresh PR read. For an open PR, reuse a positive
commit count only when the receipt and both commit IDs still match.
Pull always compares again. A failed read keeps the previous PR and
incoming commit count. Without a saved link the
PR watch reads only local metadata.

The separate Actions reader polls while Review is visible and active.
Publish the GitHub origin before reading local history, even when the
first commit list is still loading. Clear it when the history reader stops.
On first selection, read 20 runs. If GitHub has more, show known failures
as partial and fill in the latest 100 before showing success. Refreshes
and other repositories visible in All projects go straight to 100.
Verify the origin once per refresh, including both pages. Allow one
read per repository, up to three at once. Reserve the last slot for
the selection. The repository page and historical commits each have
a 45-second refresh interval and a 90-second expiry on failure. A new
page supersedes individual results for the commits it contains.
Match the PR's remote SHA. GitHub can omit pull request numbers on closed
PR runs, so also match the branch and repository when the list is empty.
For an older selection, query by SHA only for a published head, a commit
already in the response or an ancestor of a GitHub-reported push.
Keep PR titles and workflow results out of Pull's identity check.

Clicking an Actions badge validates the origin once and reads jobs for up
to four matching runs concurrently. Refill a slot as each read finishes.
Collect the jobs offscreen, then publish counts and rows together.
Keep the panel height stable through the request. A second click to reopen
the same pending request reuses it. Keep the workflow link when a job list
is missing or incomplete.
Build GitHub links from the verified repository and numeric IDs. Share the
same failure-first report with the project agent through the review queue
and its status snapshot. Match the checkout, repository and revision before
reusing results. Treat job names as data and omit logs and step output.

Look up the head branch before retrying an uncertain create. Pull updates the
saved commit but keeps the original PR branch name. For a closed PR, check
the saved number, branch and current commit before preparing any pictures.
For newer local commits, keep the saved branch, list the outgoing commits
and require explicit confirmation to push. Check ancestry and the saved
receipt, then push with a lease on that tip only while the PR is open.
Only the Reopen action runs `gh pr reopen`. A closed PR can retain
a deleted branch's SHA. When the ref is absent, restore that verified
tip with an empty lease, then check the ref and PR again. Confirm by
number even when the command fails. Keep merged PRs read-only.
Reopen also previews the current task list, commit subjects and screenshots.
After verifying the new tip, compare the live description with the preview
before calling `gh pr edit`. The `coop:changes` comments bound the generated
section. Keep existing prose outside it. Check attachment support on the
specific CLI command and read back the saved body after a lost response.

Review watches the visible checkout and any external Git directory for a linked
worktree. Its worker subscribes before reading and coalesces events during a
read. The button and open file list share the porcelain parser, including the
case where a staged deletion and an untracked replacement name the same file.
Only the open page fingerprints files. Follow the preview by path across list
reordering, and retain checks only for identical changes on the same base and
index. A merge refusal still counts tracked edits only.

Discard stores the selected bytes, a staged binary patch and a receipt under a private
Git view root. Build the expected files against a private index before displacement.
Install with non-replacing links relative to checked directories. Undo verifies the
checkout, branch, HEAD, current contents and saved bytes under the index lock.
Prune completed snapshots after seven days. Retain partial recovery folders.

Super Agent and automatic review store Speed separately in each project's `picks.json` entry.
Keep speed out of the shared defaults in `run.txt` and out of the launch arguments. Changing
speed alone keeps the same session. `Thread::prompt` waits for
the adapter to confirm the requested speed before sending the message. The live session's
config options tell `speed_picker` which switches the model and account support.

The focused, idle Super Agent prepares its brief in the background. The per-project
cache serializes that work with the final refresh. Directory stamps guard conversation
reuse and unchanged status and manifest files keep their dates. `Shell::write_brief` uses
`Thread::before_next`. On a cold send it runs alongside startup. The prompt waits for this
writer before reaching the agent, keeping file work off the window's thread. It
takes the world lock twice, for the fork list and for `brief::status`, and reads the fork refs
between them (`brief::copies`, the project's `packed-refs` once). A conversation's snapshot in
`conversations/` is dated as its saved file and is not read again while the dates match and the
saved file is over two seconds old, since a coarse clock gives two quick saves one date. A job
that panics is caught, so the message still goes out.

A message sent while its conversation's agent is busy goes to `Shell::queues` (`queue.rs`), keyed
by the conversation (`queue::To`: a task, a fork or the project conversation), never by the view.
`Shell::deliver_queued` runs each frame and sends the oldest of a line only when `queue_seen`
reads the agent as `Answered`: Waiting with no `Thread::cut`, which records an error or a
`cancelled` stop reason from the last turn. It goes through `say_to_task`, `say_to_fork` or
`say_to_agent`, so a project message gets its brief from `write_brief`, and `send_as` keeps its
one-prompt guard. Stop, a cut turn, a Failed or Off agent, a missing file or a send that returned
false pauses the line; only **Send next** (`resume_queue`) sends again, so a queued message never
restarts a stopped agent. A paused line still `waits`, so Return queues behind it. A message the
window sends puts back the alert and the follow flags it found, and the pause reason takes the
alert's text. Messages carry ids (`Queued::id`) so a press acts on the row it saw. A line holds
while `Line::editing` names a message in the normal composer. `Queues::draft_key` keeps the edit
separate from the parked draft across navigation and restarts. Return saves the text and tags
in place, Escape cancels, and either restores the draft. A queued message keeps its own
text, tagged files and checkout; a tagged file in a task folder that moved is found again with
`files::moved_task_file` at delivery. Lines are saved in `drafts.json` under `queued` (keyed like
the drafts, `To::key`) and come back paused. Only live lines age out after a minute of confirmed absence. Review comments and question answers stay for the next press of Send.
The selftest drives delivery with `deliver_queued` directly, because the frame timer does not run
there.

A person's message is read through `markdown::mentions`: each `[@name](path)` keeps its brackets
as unseen `CHIP | UNSEEN` text, so the reader paints the picture or sheet sign there and a copy
reads as written. A path that `local` cannot find under the conversation's folder, or under the
task folder's other state (`moved_task_file`), gets the target `gone:<path>` and a struck name;
`Shell::open_link` answers it with a warning. A reader emits `HoverLink` when the pointer comes
to rest on a link or leaves it; its own move handler sees only moves over it, so the paint adds a
window-level move and scroll listener while a link is hovered. `Shell::link_hover` keeps the
reader (weak) with the target, so one reader's "left" does not clear another's preview. Each
reader with links records where it was painted (`input::painted_links`); `keep_link_hover`, at
the start of `Shell::render`, drops the preview when its reader was not painted in the last frame
or moved (a keyboard view switch, a streaming auto-scroll) and calls `forget_hover` so the next
move shows it again. `link_preview` draws the card from `thumbs` (Quick Look, made on hover) only
for a picture inside a project or fork folder (`in_a_checkout`): agent text can name any path. In `--shot`, the first
frame after `wheel=` lays rows out again, so a `click=` right after it misses: click once
elsewhere first.

`live::publish` runs on every network watch line, container sample and second of a live run.
What it builds from the projects alone (the world's projects with each fork's tasks, Shipped,
unlanded commits, the Review history and the needs) is kept in `Parts::built`, rebuilt only after
`Live::update`, or when the first future `not_before` passes. `Live::update_aux` keeps it, so
use it only for a change to records, containers, focus or notes: a project change made through
it stays invisible until the next `update`. A task whose `not_before` passed is cleared in
`Parts` itself, so its shared `TaskList` is copied once and not at every publish.

Every live observation rewrites a network record. Watch the run index for new runs and
keep the periodic fallback so each observation does not trigger a full archive read.
Keep all run summaries in the shared `NetRuns` index. `RecordedRuns` caches
the scoped row numbers across samples. Only visible rows and their immediate
neighbors render. Opening one pins its full ID for inspection. Connections
uses the same pager and indexes each published log by scope. Applying a
limit before scope filtering can hide a quiet project's entire history.

Blocked activity keeps attempts for missing checkouts. Match their recorded
paths against projects and forks, never against a live basename. Diagnose
the selected run and host with `net blocked`. The digest from `net settings
--json --add-rule` binds a file edit to that checkout. Access still needs
the separate approval review.
Docker stats samples only the containers the desktop tracks. `network_loop` drops the
oldest ended records past `RECORDS_KEPT` on every pass, live or not; the live, focused and opened
ones stay. `net_box` keeps only the records still held plus the running containers, and the
window's eased values go when no frame drew them for half a minute.

Network status uses the same verified worktree approval as new runs. Read the effective rules
from the status document. The desktop’s worktree label alone proves nothing about access.
The host generation counter covers approval changes. The main checkout’s marker in the
worktree watch also catches a broken registration or a deleted marker.
Selecting a project also scopes its worktrees (`Scope.also`), and the rail's
Approve counts every project in scope that waits. On the Network page only the selected
project's own request marks rows "Needs approval": `allowed` takes its rules first and skips
other projects' pending rules, so a worktree listed before its repository cannot mark the
repository's approved rule. The approval panel's header adds "worktree of <repo>" (`main_of`).
Shot hook: `COOP_GUI_TASKS=worktree-wait=<project>` adds the worktree `<project>-rollout`,
listed before its repository as on the owner's Mac.
The Network header and sidebar share `pending_access`. Desktop status
adds `fork_approvals` keyed by workspace path. This is a menu hint only.
The drawer reads the actual review from the selected checkout. The watch
tracks fork settings and approval records. Pending checkouts come first,
followed by the selected project's settings if it has no pending request. The shot hook `service-rules=<project>` removes service rules.

The bundle uses `__desktop-status --projects` for discovery and a separate
`__desktop-status --json --watch --all-projects` stream for content. The window
already reads worktrees, closing commits and accounts elsewhere. Keep the public
status document complete. Desktop status reads container names while the
Boxes reader samples resource use. Resolve task queues once per document.
Snapshot reads overlap task histories with registry lookups. Two readers
at most fill a slice by queue index so missing logs cannot shift rows.
Each watch worker hashes its document without the timestamp. Retain the
digest between updates and send the original timestamp in the compact
JSON line. With `COOP_DESKTOP_BEAT=1` the desktop watch also prints `{"beat":true}` every half
minute, and stops when no read has ended for ten minutes. `live::watch_lines` starts a watch again
that is silent for three minutes after a beat. The public watch never prints it. Public one-shot status still uses indented JSON.
A single-project desktop read also registers the checkout
so adding an existing project brings it into the watch. Never start automatic
builds from cached status.

On the first watch read of a large archive the window opts into a preview
with COOP_DESKTOP_PROGRESSIVE=1. A loading_archive list supplies the IDs
of completed tasks, including duplicates, for waits and disambiguation.
Only an unloaded row takes a preview. It cannot advance freshness, start
a build, replace a pending update or enter the disk cache. Full status
follows on the same stream. One-shot approval refreshes always read full
status. Open searches repeat when a project or its archive arrives.

After edits, the desktop schedules at most three background status reads
and gives the selected project priority. An edit during a read schedules
one follow-up for that project. Approval navigation still awaits its own
fresh read. The desktop batches the ten provider hosts into a single
policy read on startup, refreshes after ten minutes and retries failed
reads after one minute.

Task text and picture metadata load on the background executor. Replacing
`Shell::docs_load` cancels an earlier delivery, including a slower read of the
same task. Keep the run panel's connection indexes current even when the full
console covers the Network page.

The rail lists every project coop knows (`pick_projects` in `live.rs`); only the git readers
(`watch_project`) stop at `MAX_PROJECTS`, plus the added and running ones and the last three
opened (`OPEN`, kept in `projects_loop`'s `recent`) with their git worktrees (`opened_paths`).
A scope change wakes discovery and the selected history reader. Keep the broader
`poke` for mutations that need fresh approval or runtime data. A reader that stops
drops what it read (`forget_history`), and its writes check `active`, so no old history stays
behind; `Project::history_unread` is set until a reader's first pass, and Review's empty list then
says "Reading the history…". A row with no reader gets its status from `follow_all`, whose first
lines come before the row exists, so `projects_loop` restores the saved status for new rows with no
reader (`restore_status`, all of them in one `apply_documents` update). A project the saved order
does not name goes first when it is read (new) and last when it is not (never listed before), so
the order a person dragged stays put. The rail draws its rows through `rows_shown("projects", 60,
…)`, always as far as the selected row; `reconcile_scope` keeps that key, so a click past the
first page does not shrink the list, and `rows_shown` grows a list that fits without scrolling.
Shot hooks: `COOP_GUI_TASKS=projects=<n>,rail-scroll=<points>`.

`views::tasks::said` draws a conversation in the task panel, the Super agent drawer and the
fork's review. It draws only the rows near the view of the place `Shell::talk_place` names. A row
is one message or one run of steps, cut once per change into `TalkRows`. Each drawn row records
its height in `Shell::talk_heights` with a signature of what it showed. A row left out becomes
blank space of that height, which still records the tops of the person's messages for the arrows.
A row whose signature or width changed is drawn again, so a place drawn first draws every row
once. Caches of a conversation's text are keyed by `Thread::key()`, not its address, which a later
thread can reuse. They are refreshed by `Thread::version(ix)`, which is 0 once an item cannot
change: only the newest item grows, and a step gets its title and result late only during its
own answer.

A chat action has a window key and a saved identity. `Shell::offers_taken` holds
the request while a command runs. `Thread::remember_offer` stores the outcome in
the conversation file under the message index, block position, action kind and
a digest of the request. `hand_over` carries these records forward and `hand_back`
drops the discarded rows. Both rendering and dispatch consult `offer_outcome`.

An older file has no receipts. Only its original rows can match a unique,
complete task title in the originating project's root queue. The lookup uses
the task snapshot, so a later archive refresh can resolve a completed task.
A match is saved once and survives renaming. A new suggestion is independent.

Each second `Shell::forget_threads` lets go of a task's conversation that is not open, not held by
an investigation and `Thread::idle`: its agent ended, its answer was read, it was not told to
work here, and its file exists with no save on the way. A thread holding the person's unsent
work (`Shell::unsent_in`: note replies, question picks and answers, pending offers) stays, since
that work is keyed by `Thread::key()` and a thread read back gets a new key. A run's last save
lands before its state reads Off, and a quit waits for saves in progress (`acp::finish_saves`).
Opening the task reads it back through `kept_thread`, and `talks_let_go` keeps the card's
conversation mark. The same pass drops readers, parsed and mentioned text, rows, heights and
open steps of every conversation no map holds; a note's readers are keyed by its thread for that.
`snippets` keeps the lines of the last eight files notes showed.
`Shell::blocks` keeps each message parsed once per version and folder (`ParsedMessage`), and links
it again, without parsing, when the generation of `Shell::names` or the list picked from it
changes. `markdown::LinkNames` looks each word up once, keeping per name the first entry that
counts anywhere and the first that counts only as code. A parse looks at each path on disk once,
and a message keeps the file links of its parse: a path that becomes a file later links only when
that message changes.

The mixed task boards rank the filtered cards once per snapshot. Use the
recorded standing to distinguish an actual fork decision from work waiting
on that decision. Project and Label keep their column indexes for identity.
Forks receives the same sorted cards before applying draft assignments in
the person's chosen order. Keep the live lanes paired with their drop targets.

The Tasks board filters and sorts once per change: `views::tasks::board_for` keeps a `Board` in
`Shell::board` while each project's `TaskList` is the same snapshot (`TaskList::same`, an `Arc`
compare), and the search, picked labels, grouping and ideas held for Todo are unchanged. The lists
hold `At` places, not references, because the world lock is taken again each frame. A board wider
than the window builds cards only in the columns in view and one on each side
(`column_in_view`); the others draw their header and width. The scroll place read in render is
the last frame's, so it is clamped to the end of the columns there are now, and the width is the
window's, which a grown window or a closed side panel cannot outrun.
A filter that narrows the board belongs in `BoardKey`, or the kept board goes stale: the picked
release (`Shell::task_release`) enters it as each project's Coop-Task ids (`BoardKey::shipped`).
Those ids come from the git reader's `Releases::read`, the same `rev-list` that gives a release
label's tooltip its task count, and `Project::unreleased` is that read over newest-tag..HEAD
(all of HEAD without a tag), redone when the tags or HEAD move. Shot hooks: `release=<tag>`,
`release=unreleased`, `releases`.
A card shows `CARD_LABELS` labels, each cut to a chip's width, and a "+N" chip for the rest; the
tooltips hold the full names. Shot hook: `COOP_GUI_TASKS=labels=<n>` gives the tasks n labels,
one of them long, and up to six on a card.
The label filter above the board is one line: `label_row` keeps every label in order when they
fit, else the picked ones and the most used that fit (widths worked out from the text), and a
"+N labels" chip opens `label_menu`. A menu that lists a whole collection under a filter field
opens with `Shell::toggle_filter_menu`, which empties and focuses the one `Shell::menu_filter`.
The counts are `Board::counts`, made in the same pass as the board. Shot hook:
`labels-menu=<typed>` opens that menu with the text in its filter.
The New task form offers its projects as chips up to `PROJECT_CHIPS`, and past that as
`project_picker`, the same filtered menu. Both menus filter with `matching`. Shot hooks:
`projects=<n>` copies the demo's projects until there are n, and `project-menu=<typed>` opens the
form's project menu (after `new`). Subproject does the same with the project's queues, Root included,
through `queue_picker` (`create-queue`); an unavailable queue is a row outside the Tab order. Shot
hooks: `long-queues=<project>` gives the project Root and six long paths that share a prefix, and
`queue-menu=<typed>` opens the subproject menu (after `new`).

The quick switcher (cmd-k, `views::switcher`) is the run menu `"switch"` drawn over the page with
the shared `menu_filter`. Its entries are built once into `Shell::switcher` while the task lists
(`TaskList::same`), the names, paths and branches and the consoles are unchanged, and dropped
while it is closed, so a closed console is not held; the rows for a typed text are worked out once
per text, all entries filtered but only `SHOWN` sorted and drawn. Each row tracks its own focus
handle (`Shell::switch_rows`), so the row Up or Down reached is scrolled into view under the
filter field. Return in the filter opens `first`. Up and Down move focus through any open menu:
from a row the window's `StepUp`/`StepDown` (or the diff's `LineUp`/`LineDown` while a menu is open)
go to `Shell::arrow`, which calls `tab`; from `menu_filter` itself `menu_card` captures the text
field's `Up`/`Down` first. Any other field in a menu, such as the review's note, keeps them. `toggle_switcher` clears `run_menu_shut`, whose
0.3 s guard against a click outside reopening a menu would otherwise swallow a quick second cmd-k.
Shot hook: `COOP_GUI_TASKS=switch=<typed>`.

Only the originating project's summary belongs in its Super Agent brief.
Old sessions without a scope marker keep their visible transcript behind a fresh
boundary. Offers, including groups, box prefixes, screenshot lists and saved
receipts, must resolve within the originating project at display and dispatch.
Excluding a project retires the previous All Projects session and rewrites its
overview. Ordered writers keep an older refresh from restoring excluded data.

Start fresh may retain the idle supervisor and private checkout of a project
or task chat. Forks and All Projects keep separate launch paths.
A new conversation key and a durable fresh boundary precede the request.
The host checks ownership and policy, retires the old session and asks the
provider for a new session ID. On refusal, close the supervisor normally
and use a cold start. Only an unsent prompt can follow that transition.

The All Projects Super Agent (`views::all_projects`) is one more entry in `Shell::project_threads`,
kept under `KEY` (`"//all"`): no project name starts with two slashes, so no project shares its history
file (`threads/all-projects.json`), its draft or its queue line (`agent\t//all`). With no project in
scope `agent_project` and `line_project` answer `whole_agent`: `KEY`, or the only project when
there is one, never a checkout picked for the person. Command-J (`ask_agent`) closes the drawer only
when it already shows that conversation; another project's gives way to it. Its
agent runs `coop acp` in `workspace()` (`~/.local/state/coop-gui/all-projects`, no repository; a
real `coop acp claude` there opened a session with no approval asked, 2026-12-21). `agent_dir` is the
one place that maps the key to that folder; `project_path(KEY)` is `None` on purpose, so anything
that needs a project does nothing for it. `write_all_brief` writes `brief::overview` there before a
message: `status.md` and `projects/<name>.md`, only what the app lists and only for projects not
in `Shell::all_left_out` (folder paths, saved in the config folder's `all-projects.json`). In that
conversation `offer_look` takes no project from the open task: every offer must start with a
project that takes part (`all_projects::offer_refused`), only the kinds in `all_projects::OFFERS`
are live, and a worktree never takes part. Every reader of an offer finds its project with
`all_projects::named_project` (the longest listed name, so `os/api/quota` is project `os/api`);
gating with one parse and acting with another let an offer reach a project it was not checked for.
`brief::write_overview` writes through `git::Held` (the folder held open, no link followed),
because the agent can write in that folder. `handoff <project> <message>` opens a preview in the
conversation (`preview_handoff`, `handoff_card`); `send_handoff` checks the project's
name, folder and membership again and sends through `send_review_message`, and only then marks the
offer taken. Its replies link `<project>/<task id>` and `<project>/<fork>`. Shot hook:
`COOP_GUI_TASKS=all-agent`, `all-agent=handoff`, `all-agent=out`.

A leading `?` in the switcher is a text search (`views::switcher::text_query`, `search.rs`). The
in-memory index retains at most 16,384 filters (8 MiB plus map overhead) for five
minutes. Each filter records hashed three-byte sequences in searchable text,
including decoded tool details. Possible matches and short or Unicode-only
queries read the file. Every lookup still opens the current file without
following links and checks its identity, size and times. A recent change,
unstable read or incomplete scan cannot populate the index. Git skips dot
paths on the way in, and the result filter still checks names. `Shell::text_search_typed` waits 180 ms after the last key, then
`search::run` reads on a background thread and gives up when `TextSearch::stop` is set by newer
text or by the palette closing (`shut_run_menu` calls `TextSearch::forget`). It searches only the
projects in scope and only what the app lists: the files of listed tasks, the saved conversations
of listed tasks, forks and the project (`thread_prefix(dir)` keys them by checkout path, so two
checkouts with one folder name stay apart), review notes held in `Shell::comments`, `git log
--grep` over 200 commits and `git grep` over tracked and untracked files, both through
`git::reader` with fixed strings. `private_name` drops dot paths and names that look like
credentials; coop notices in a conversation are not searched. A hit is `search::Place`, opened by
the `Pick::Hit` arm of `switcher::open`, which goes through the same `open_task`, `open_fork`,
`open_commit` and `open_link` checks as a click. A conversation hit uses the saved position and text mark to find the message.
Measure repeat queries over 3,000 tasks, 300 conversations and 2,000 files with the ignored test `search::tests::timing_on_a_large_archive`. In demo mode `search::simulated`
answers. Shot hook: `COOP_GUI_TASKS="key=cmd-p,type=?words,wait=1"`.

`menu_card` keeps a menu inside the window by margins it measured on the frame before: `ml`/`mr`
past the right edge, `mt`/`mb` past the bottom. An owner's own `mt` or `mb` replaces that margin,
and the card, measured as moved when it was not, would move further on every frame: an owner sets
its gap with `below_gap`/`above_gap` (`MenuGap`), never `mt`/`mb`.

The open task's documents (task, subtasks, decision, state) are cut into `Prose` blocks by
`parse_prose` and drawn by `draw_prose`. `kept_prose` keeps the blocks in `Shell::task_prose` by
the document's `Doc` slot and a hash of the file's text, so an edit made in place (a docs refresh,
the `grow` shot hook) shows at once. The hash, not `docs_version`, is the version for that
reason. The decision's text without its choices is another document (`decision-choices`).

Screenshots a person opened are remembered in `seen.txt` under `live::state_dir()`, one key per
line, appended off the window's thread and only while `Shell::save_seen` (live mode, not a `--shot`
run). `shot_key` is the task folder's name, the path inside its `screenshots/`, the size and the
modification time, so a mark survives the folder moving between states and a picture drawn again
counts as new. A task's pictures come from the status JSON's `screenshots` list, and
`apply_document` stamps their keys on the reader thread; a picture with no key is not counted. The
lightbox marks the picture it opens and the one it compares against. The Screens group
(`TaskGroup::Screens`) shows finished tasks with unopened pictures from `Board::pictured`, so
a frame only checks marks; its tiles are Quick Look thumbnails from `want_thumbs`, keyed by the
change time in each picture's seen key (`shot_modified`), because GPUI's image cache keeps every
decoded picture until it is dropped; rows far from the view draw marks, so the decoded tiles follow
the rows on screen. A tile shows a mark while its thumbnail is made and the
picture itself only when Quick Look has none. The Super agent's
`screens <id> …` offer sets `screens_pick`, which shows those tasks numbered by its order whatever
their state, scope or search, and names the ids that match no task (`picked_tasks`). In `--shot`
mode a thumbnail loaded after the first frame needs `wait=…,grow` to be drawn; the hooks
`screens=<dir>`, `seen=`, `seen-half=`, `show-seen`, `feed-scroll=`, `pick-screens` and
`agent=screens` set up the view. Fork review tiles carry no eye marks yet.

A task the Screens view listed with unopened pictures stays listed, dimmed, after its last one is
opened. `tasks::render` adds each such task to `Shell::screens_visit`, and `listed_in_screens` keeps
listing a task in that set. A task listed only by Show seen is not added, so turning Show seen off
takes it away. The first frame on another page or group empties the set. Mark seen takes its task
out of the set and Mark all seen empties it, so both remove tasks at once. A tile opened from the
view goes through `open_screen`, which sets the lightbox's `about` to the project with no name (the
Super agent's message) and `task` to the task, so the viewer's Comment opens that project's drawer
and the note names the task. While the viewer is open the window draws only the viewer, so the
drawer takes the keys (`agent_focus`) when the viewer closes. `free_tag` gives a picture whose file
name is already in that message a number (`v1-2.png`); the same file keeps its one name. A comment
sent from a self-test leaves its "Added to …" toast over the window's foot, so the check clears
`toast` before the clicks that follow. Shot hooks: `visit-seen=<title>`, `screen=<title>` (opens and
draws a box), `send-note=<text>` and `close-viewer`.
Each Screens card has its own id (`screens-task-<project>/<id>`). GPUI keeps a stateful element's
press and hover state by its id path through the stateful elements around it, and `screenshots()`
names tiles by their place in one task, so cards without an id gave the next card's tiles the same
ids: a press lit up the tile below and the click never arrived. Any list that repeats a component
with indexed ids needs an id on each repeat.

Agents name a view folder's pictures loosely: `after.png` beside `before.png`, a before named more
fully than its result (`approval-fork/before-console.png` with `after.png`), more states as
`after-<word>.png`. `shot_place` reads one path, so `shot_places` reads each folder's pictures
together: `after.png` is the folder's first result, and when the folder's own view lacks a before
(or its results) and exactly one other view there has only that side, it joins the folder's view.
Both sides are read across the task, so a view that has its pair elsewhere (a flat
`after-console.png`) stays whole. Two candidates are left apart, not guessed. `shot_views` and the
viewer's Compare both use it, and `shot_views` puts each folder's views that have a before first.

An agent's Reopen offer runs `coop tasks reopen … --json` through `Shell::reopen_offer`, which
reads the exit status, not the message: `REOPEN_SEVERAL_COMMITS` (3, documented in `coop help
tasks reopen`) turns the offer into a `FollowUp` under it, and any other failure frees the offer to
press again. `FollowUp::start` is the duplicate guard; `followup_task` builds the `coop tasks add`.
The Review page reads the same code in `send_review` and flips `review_as_new`. Shot hooks:
`agent=reopen`, `agent=reopen-made`. Its state lives in `Shell::reopening` by offer key and shows
at the button, never as a toast: `Reopening` while coop runs, then `REOPEN_BUSY` (4: another co:op
process held the ref-authority lock for the whole of coop's own 20-second wait, nothing changed) or
a failure as a notice under it, read by `model::reopen_end`, which shows only the JSON error's
cause (never its headline, rows or a cause-less internal error) and keeps the rest for the copy
button. The wait is in Go (`lockForReopen`), not the app: it retries only `RefAuthorityBusy` and
refuses when the task's folder, task.md or log.md changed meanwhile. Hooks: `agent=reopen-running`,
`agent=reopen-busy`, `agent=reopen-failed`. When the commits the app read (`World::shipped`, 15
days) show more than two carrying the task's trailer (`model::reopen_cannot_take`, counted per task
in `ProjectFacts::tagged`), `offer_look` sets `followup`: the offer reads "File a follow-up task"
and a press files it through the same `FollowUp` (`reopen_followup`, `create_followup`) without
running the reopen. Two or fewer seen stays Reopen, since coop takes a pair. Hooks:
`agent=reopen-known`, and `agent=reopen-plain` for its before picture.

The bottom bar decides which tabs fold from its middle part's width in the previous frame,
`Shell::strip_w`. A canvas measures it and refreshes the window when it changes, so the first
frame shows every tab and the next one folds. The "+N more" sits inside the measured part, which
has `flex_1`, so its own width does not feed back into the measurement.

A finished board card keeps the date and commit on their own line. Only unread screenshots
get a badge beside the labels. The Screens group and individual pictures keep their seen marks.

In Boxes, `Columns::fixed_width` accounts for all eight gaps, the table
border and row padding. A helper's row with no role or ports gives that space
to the container name. Keep the metric widths shared with the header. A service's
state shows once, as the mark before its name (`box_mark`), whose hover explains it
(`state_words`). A project's header has no chip for a stopped or starting project: its
button says it, with a moving mark (`ButtonSize::working`) while the services start.

Only the persistent service has Compose checkout labels. In `publish`,
resolve the checkout first, then match the files helper by its synthetic
`fs:` key before any project filter. Copy only the group. A key claimed by
multiple services must stay detached even in All projects, where matching
on that key alone would count one helper under each service.

`markdown::ask_block` takes `(recommended)` off the end of a choice, in any letter case, and keeps
the choice's place in `Block::Ask::recommended`; the text shown and sent never holds it. A question
that takes one answer keeps the first marked choice only. `Shell::use_recommendations` fills only
the questions of its card with no pick and nothing written (`recommendations_left`) and sends nothing.

A console's tab and its command are apart. The tab's × (`close_console_tab`) hides the tab of a
command that still runs (`hide_console`) and leaves it in `Shell::consoles`, so the background work
list, the Boxes page and `active_console` still find it. `WorkMarks::put_away` marks such a
command, and `close_consoles` stops it with the open tabs; a command that never had a tab goes on.
**Stop** in the console's header ends the command on the second press through `remove_console`. A
running sign-in is the exception: its × cancels it, since nobody can answer a hidden one.

## Runtime selection

Finder does not source shell startup files. The desktop reader's `--runtime`
uses the CLI configuration and detection order with the GUI child PATH.
The reader reports a path and an optional issue code. An installed but
stopped Apple service keeps its path for the start action. Settings checks
explicit choices in a child process before saving them. Existing workers
keep their engine until restart. GPUI restarts via macOS `open`, which
inherits the process environment, so returning to Default needs a fresh launch.
Publish the first complete inventory before waiting for stats. Until the
first sample, leave usage blank and keep actions requiring a confirmed
idle engine gated. Never add placeholder zeros to the charts.
Each container row retains that executable for its log. The sandbox check
uses `image.network_ready` from `coop init --check --json`. An Apple image
tag alone cannot attest the private store's stock build and network smoke.

When both engines are installed, automatic detection leaves time for the
Apple status probe if Docker stalls. Each agent inherits its supervisor's
engine. The status watch refreshes detection across projects and shares a
container listing only for the same engine. Collapse listing failures in
`push_status_problem` before rendering the project list or Boxes.

The menu installer probes the login shell separately from the child PATH.
Only the standard Applications bundle may request administrator approval for
the fixed system link. Check the command visible in a fresh shell afterwards.

`Project::counts` includes future work for deletion warnings. Display
`active_counts()` in the rail and queue. Publishing expires due dates and
rebuilds the board, so a scheduled card stays visible and starts counting
without a task edit.

## App updates

The app version and build come from NSBundle. Cargo uses a placeholder. Sparkle owns
scheduled checks and downloads, including installation on normal quit. Keep the delegate
alive alongside its controller. A retained immediate-install block pauses the update cycle,
so the sidebar and About must keep offering an explicit restart. The action depends on
the label the person clicked even if a download just finished.

The desktop can own services after their tabs close. For an unattended restart use the
unfiltered live world, inventory time from the list command, active threads, pending work
and draft checkpoint. A stats sample cannot refresh the inventory time. A cached project
is current only once this process has seen its status from the watch. A runtime switch
can hide services, so leave restart to the user for that session.

Unsent inline comments on commits, checkout notes kept after leaving the
page and pull request previews can live only in the window. Check those
before restarting. Switching to the demo replaces the GPUI root. The new
root holds the same session lock until the live window returns or quits.

## Review a box build

The build panel shares the file rows and frame from Network. The desktop starts
`coop build --review-json` in the selected checkout. Only that process holds the
saved inputs. The window keeps its one-use answer in memory and closes stdin on
dismissal. The answer expires after ten minutes. A changed checkout, runtime or
saved copy requires a fresh review. The keyboard guard resets with each review.
The waiting chat variant keeps running sessions in place. An explicit host build
reconnects supervised editors when their image changes.

Only a fresh co:op notice on the current connection can activate a build
button in chat. An identical notice may reuse the saved row on reconnect.
The host tells idle threads when the build wait clears. Missing project
status alone cannot retire a request, especially in a fork.

A successful build may keep one bounded, private text comparison per checkout
and runtime family. A matching approval gates its use. The comparison grants
no access. Missing text falls back to full files, with Finder for inputs that
cannot be shown inline. Fork retirement removes this comparison.

## Buttons that act on a second press

GPUI keeps the tooltip it was about to open before a press, with the words of that moment. Give every
such button its tooltip with `ui::tipped_twice`, which asks the window whether the second press is
awaited when it draws the words.

## Network settings

Hidden files have their own panel (`Shell::open_hidden_files`, `approval_hidden`), opened from Loadout →
Secrets. It reads the same `coop approve --json` and draws only that list. The access review has the
section only when a file shown to boxes changed, beside a request or in a fork. `open_approval` goes to
the panel when only hidden files wait, and `waits_on_network` leaves them out. A row coop marks `secret`
has a key icon and adds `--secret`; one press answers every row (owner's decision, 2026-12-29). The
list has no fold: files of a folder follow a line that names it, and a shown file has a green eye and a bright name. Reset appears only for `hidden_files_error_reason`
`damaged_record`, and coop refuses it for a record it can read. Each answer carries that file's path and
digest, and the refresh replaces only this list, so the digest of the review beside it still names
what the person read.

Keep ports together in a policy rule. The loading panel and the final review
use the same destination formatter. Only the map splits a rule into endpoints.
It tracks each host and port separately so traffic on one port leaves the other
visible. Link indices must still follow first sighting order when publishing.

The Network approval session also opens for a project with no pending access.
The settings preview replaces the permission buttons until the person cancels
or saves. The CLI can preview a mode-only approval against the proposed file.
Save and approve binds both digests to the click. After saving, check the
mode and services toggle as well as the fresh review from the same checkout.
The approval digest covers grants and the previous approval but excludes the
services toggle. A file-only save or a mismatch leaves any review unanswered.
Use the new document for the heading even if the previous status still mentions
missing service rules.

The macOS accessibility tree needs explicit text or a role on an identified
GPUI element. A string drawn in a review can be silent. Give repeated rows
and successive questions distinct parent IDs. Read the full rule including
its direction and port, and use the displayed notice after error cleanup.
Expose active answers through the existing click handlers. A busy or
unavailable choice only describes its state. In the simulated Network panel
check the refusal, Review again, the refreshed question and the final result
with VoiceOver. Also check that Return alone leaves a preview pending.

## Update from the remote and uncommitted changes

Update from the remote runs `git pull --rebase --autostash` (`live::pull_rebase`). When the
person's uncommitted changes no longer apply on the new commits, the update stands, the files hold
conflict marks, and Git prints the commit it kept the changes as (`Created autostash: <id>`). The
app tells an overlap by that line plus unmerged files after an update that worked, never by Git's
sentence about the conflict: Git 2.47 says "Applying autostash resulted in conflicts", Git 2.56
"Your local changes are stashed, however applying them resulted in conflicts", and the CI runner
has the newer one. That commit is in no stash list:
the app's protected Git view keeps no reflog, so nothing but the printed ID names it, and
`git gc` may prune it once it is older than Git's prune age. `Shell::keep_branch_conflict` writes
the overlap to `kept-changes.json` in the app's state folder (checkout, branch, files, commit ID),
and a start in live mode reads back every record whose files still hold conflict marks
(`kept_conflicts`), so the branch's row names the commit after a restart. An update that works, or
marks resolved while the app was closed, removes the record. Read such an ID with `git show` or
`git diff <id>^1 <id>`: `git stash show` takes an abbreviated ID made only of digits for a stash
number.

## Blocked activity

Blocked sites counts distinct named destinations of refused attempts in the
selected 24 hours, including request refusals at reachable sites. Unnamed
attempts count only toward tries. Before the archive arrives, use the same
retained records as the tiles. Keep the map's blocked connections separate
because a refused request can reach a site the project already allows.

A selected project without fresh status gets a priority reread. An idle
build alone sets COOP_DESKTOP_IDLE_BUILD=1. The desktop lock budget treats
all foreground builds equally, including supervised rebuilds. Approval
still comes from the launch checks. The editor can connect to a holding
session before an agent starts. Its hold-* steps update the same Startup
log and clock even after the handshake. A new transport resets the wait.

The conversation's Quick settings menu owns Auto forks. An Agent row in
Loadout selects a native provider or a model server. Account and effort
live together in the options menu for leads and Codex helpers.

## Changelog
- 2026-12-28 — choosing a project warms its Super Agent too (`warm_selected_agent`); a handoff opens a preview card in the conversation; the bar tooltip is `span_facts`; auxiliary changes go through `Live::update_aux`, and the Screens group reads `Board::pictured`.
- 2026-12-28 — an `ask` choice can carry `(recommended)`; one button per card picks them.
- 2026-12-28 — a service row's state is its mark alone; a project's header lost its Stopped and Starting chips.
- 2026-12-28 — closing a running command's tab hides the tab; Stop is in the console's header.
- 2026-12-28 — Traced grouped needs from the sample projects to Overview and
  checked how the window test opens a second project's approval.
- 2026-12-27 — Traced the native README captures and the demo branch's editor action.
- 2026-12-27 — Checked fresh project conversations, a refused reset and a queued prompt.
- 2026-12-27 — Scoped project conversations and checked All Projects exclusions, old replies and automatic fork ownership.
- 2026-12-27 — Checked task ordering, label filters, saved plans and the
  drag targets in all three mixed views.
- 2026-12-27 — Traced the restored selection, build slot, waiting editor,
  console and account choices through native desktop events.

- 2026-12-27 — Matched the Network tiles and initial activity list for
  current and retained runs.

- 2026-12-27 — Separated the private checkout and mount steps. The chat uses
  public tool updates to group subagents within a turn. A queue resize can
  change the view height with no new transcript revision.

- 2026-12-27 — Recorded the Startup log clock, elapsed time and retry behavior.
- 2026-12-26 — Checked delivery of native checkout events separately from concurrent Git writes.
- 2026-12-26 — Checked the sign-in tab, code entry, terminal echo and retry.
- 2026-12-26 — Checked restored and repeated box requests, idle builds and the action handlers.
- 2026-12-25 — Documented the native box review, comparison fallback and keyboard isolation.

- 2026-12-25 — Documented chat action results, legacy task matching and retry after failure.

- 2026-12-25 — Recorded the bounded search filters and freshness checks.

- 2026-12-25 — Documented the first watch update for projects with large archives.

- 2026-12-25. Recorded when status updates can keep history and how Review preserves row identity.

- 2026-12-25. The real setup probe assumed the first file opened automatically.
  Shared the group and file actions with the simulated window check.

- 2026-12-25. Verified native VoiceOver review, decline, retry and approval with simulated data.

- 2026-12-24. The simulated click test checks that a host dotfile link shows its actual name without reading out its contents and waits for a deliberate press. The current in-project file is the target even when the box has a cover.

- 2026-12-23 — Recheck task and fork artifacts at click time and keep the selected picture when a sibling moves.
- 2026-12-19 — an overlap left by Update from the remote is written down and read back at start;
  it is told by unmerged files, since Git 2.56 reworded the autostash conflict.
- 2026-12-18 — `Reveals` brings Tab's reveal to `uniform_list` and `list`; the innermost control's place wins.
- 2026-12-18 — Tab scrolls the focused row into view through `Reveal`, once per move.
- 2026-12-18 — A tracked focus handle replaces the element's tab stop; `confirm_opener` handles are tab stops.
- 2026-12-18 — `menu_card` also moves up past the bottom edge; owners set the gap with `MenuGap`.
- 2026-12-18 — Self-test presses by measured place (`placed`/`take_place`); timeline commit-mark hovers hold the simulation.
- 2026-12-17 — Checked GitHub refreshes, desktop policy and status reads, and container inventory before the first resource sample.
- 2026-12-17 — Checked desktop launch, status updates, Review history invalidation and Actions requests after a push. The simulated self-test needs the development build's setup fixtures.
- 2026-12-17 — Checked event selection, shared terminal labels and startup retries for Diagnostics log links.

- 2026-12-17 — Traced startup records, memory readings and recovery actions through the Diagnostics view and Boxes navigation.

- 2026-12-17 — Checked Network status, the approval drawer and worktree rows against the bundled CLI. Matching worktrees now show the effective approved rules.

- 2026-12-17 — Separated the Review highlight from the Back destination and verified both on a detached checkout.

- 2026-12-17 — Traced worktree badges through selection, preview and GitHub checks. Each tracked checkout now shares one PR result across those views.

- 2026-12-17 — Traced local removal through both Review headers and the Network chooser through desktop status and fork review.

- 2026-12-17 — Checked the linked worktree header and creation preview alongside fork publishing. Traced the branch lookup and the retry after a lost response.

- 2026-12-17 — Measured the commit detail row at 2× and matched the Actions and Task icon boxes.

- 2026-12-17 — Kept checkout actions separate from merge and PR actions across fork count updates. The button and its menu use the same scoped watcher.

- 2026-12-17 — Traced worktree checks through the tracking ref, shared PR controls and agent context. Verified the tracked tip across an unpushed commit and a tracking ref update.

- 2026-12-17 — Measured first badge latency from opening Review. Moved origin and worktree reads before history scans and checked the signature and age of a pushed worktree commit.

- 2026-12-17 — Traced a pushed worktree with a patch missing from the default branch. Checked the upstream status, patch list, commit IDs and removal menu.

- 2026-12-17 — Traced fork selection, saved PR reads, Actions polls and job expansion.
  Separated the PR heading from its comparison and shared Git validation across jobs.

- 2026-12-17 — Checked both Not pushed lists, the command tooltip, private Git view and checkout subscriptions for Uncommit.

- 2026-12-17 — Traced fork counts, editor, recovery and merge refusals. Scoped the header to the fork and the parent subscription to a refused merge.

- 2026-12-17 — Shared a scene-timed indicator across preview, diff and list reads.
- 2026-12-17 — Measured navigation on local snapshots and traced discovery, background task reads and scoped refreshes.
- 2026-12-17 — Checked native layouts at 1180 × 720 and 1560 × 960, including
  drawer widths, timeline labels, account rows, setup repair and check output.
  Traced hover placement and keyboard focus through the shared controls.
- 2026-12-17 — Measured the Tasks bar on a quiet page and checked the segment widths in mixed queues.
- 2026-12-17 — Kept the Actions panel in place while job lists load.
- 2026-12-17 — Added on-demand workflow jobs and scoped the agent snapshot to the reviewed revision.
- 2026-12-17 — Checked Actions results on shared commit rows and the linked PR head. Confirmed missing PR numbers on historical runs.
- 2026-12-28 — Checked the hidden-file list alone, beside a request and after a refused answer.
- 2026-12-17 — Traced the PR watch through focus, local refresh, retries and publication.
- 2026-12-17 — Traced the branch restore and the separate fast-forward after GitHub confirms the PR is open.
- 2026-12-17 — Checked the shared branch label, draft controls, screenshot cards and clean checkout timer in Review.
- 2026-12-17 — Checked desktop launch paths, draft guards, network publication
  and the transition from a policy snapshot to the full approval.
- 2026-12-17 — Traced scoped connection paging and blocked attempts through
  the checkout-specific rule preview, save and approval review.
- 2026-12-17 — Verified description refresh on reopen, including advances of the local fork, old descriptions and interrupted edits.
- 2026-12-17 — Checked fork and branch commit rows, isolated fork reads, and the single and bulk Push consoles.
- 2026-12-17 — Checked both diff feeds, branch selection, review drafts and linked PR updates with additional local commits.
- 2026-12-17 — Checked fork PR discovery, reopening after Pull, and confirmation after a lost response.
- 2026-12-17 — Checked Network header actions, scoped run history and the Discarded changes label.
- 2026-12-17 — Checked which checkout each fork action opens and how Checks avoids a duplicate button.
- 2026-12-17 — Checked inline checkout comments, navigation and the final review note.
- 2026-12-16 — Checked previews of blocked discards, old hunk data and
  grouped files against the saved commit after HEAD moved.
- 2026-12-16 — Checked mode edits, file-only saves and changed approval requests.
- 2026-12-16 — Verified independent discard recovery, conflict checks and compact hunk storage.
- 2026-12-16 — Measured the loop probe against full project status and
  traced discard rollback, preview reuse and commit draft cancellation.
- 2026-12-16 — Traced checked hunks through discard, the filesystem refresh
  and inline Undo. Separated highlighted file paths from commit checks.

- 2026-12-16 — Checked checkout comment ranges, project delivery and independent drafts.
- 2026-12-16 — Traced sidebar navigation through folded files and delayed hunk previews.
- 2026-12-16 — Checked staged lines across multiple runs and both Git sections.
- 2026-12-16 — Traced both diff scrollbars and documented how to keep the full list reachable from the first frame.
- 2026-12-16 — Checked the navigation label and the first changed row of staged and working hunks.
- 2026-12-16 — Measured the shared Review and Network breadcrumb baselines at 2×.
- 2026-12-16 — Checked repeated hunk discards, selection reconciliation and Undo order.
- 2026-12-16 — Checked configured model labels in both picker layouts.
- 2026-12-16 — Checked pinned file headers, hunk navigation and the independent commit model.
- 2026-12-16 — Traced hunk selection through commit, discard, undo and isolated commit drafts.
- 2026-12-16 — Traced a release-only startup fixture compile error to the two Cargo configurations.
- 2026-12-16 — Checked settings on the map and in the shared approval panel.
- 2026-12-16 — Added Review's fork timing disclosure and separated fork and parent logs.
- 2026-12-16 — Traced the task, fork and Super Agent launch paths and shared their startup feedback.
- 2026-12-16 — Recorded the fork PR preview and separate screenshot branch.
- 2026-12-16 — Documented Review's checkout watcher and selection rules.
- 2026-12-16 — Recorded how persistent service helpers follow project scope.
- 2026-12-16 — Added the runtime reader's recovery states and switch behavior.
- 2026-12-16 — Recorded how Boxes budgets space for nested container names.
- 2026-12-15 — recorded native menu, preferences, updater and idle restart behavior.
- 2026-12-15 — clarified scheduled counts, runtime refresh and CLI link installation.
- 2026-12-15 — documented event-driven updates, startup timing, service readiness, recovery and local diagnostics.
- 2026-12-15 — prepare the restored project's Super Agent once in the background.
- 2026-12-15 — Focused projects can start an approved rebuild from fresh
  status. The CLI rechecks the staged build. The terminal opens only on request.
- 2026-12-15 — Selected checkout changes and task timeline state durations.
- 2026-12-15 — moved Super Agent preparation to drawer open, kept unsent prompts out of retries,
  and limited background network history reads and Docker sampling during startup.
- 2026-12-15 — documented the focused Shipped heading and full composer for queued edits.
- 2026-12-15 — documented per-project speed selection and the session acknowledgement.

- 2026-12-15 — shortened labels share a full-text hover target across the desktop.
- 2026-12-15 — the console handles cursor motion and erase sequences for in-place progress.
- 2026-12-15 — timeline: one target per stack of close commit marks, tooltips on every bar, wrapped tooltip text.
- 2026-12-15 — the history reader counts task commits newest first, keeps counts by sha, and shares patch ids.
- 2026-12-15 — Shipped rows keep their counts inside the list column; the header's short sha copies the full one.
- 2026-12-15 — fixed date and commit positions on finished task cards.
- 2026-12-15 — thumbnails not drawn in the last frame are dropped from GPUI's cache; far Screens rows draw marks.
- 2026-12-15 — the sidebar's Network row counts the waiting panel's rows (`Project::network_ask`).
- 2026-12-15 — a project whose services need rules is a row of the Network page's waiting panel; `service-rules=` hook.
- 2026-12-15 — the New task form's subproject menu past five queues, and its shot hooks.
- 2026-12-15 — a fork's drift and its Review again; a merge refused for an uncommitted checkout (exit 3).
- 2026-12-18 — a Reopen known to be refused files a follow-up at once.
- 2026-12-18 — a Reopen offer's state at its button; `coop tasks reopen` waits out a busy checkout (exit 4).
- 2026-12-15 — a refused Reopen offers a follow-up task, by `coop tasks reopen`'s exit code 3.
- 2026-12-15 — the Release filter: its ids in `BoardKey`, read with the release counts; Unreleased since the newest tag.
- 2026-12-15 — `shot_places`: a view folder's loosely named before and after read as one view.
- 2026-12-15 — every app git call goes through `gui/src/git.rs`; a stopped Fetch and rebase is undone.
  `git::op` refuses verbs whose writes a throwaway view would lose; failures name dropped keys.
  Ops reach remotes over https, ssh or git only; tests use `git::tests::person_over_ssh`.
- 2026-12-15 — each Screens card's id, and why repeated components need one.
- 2026-12-14 — the Screens view's visit set, a header that opens its task, viewer comments to the Super agent.
- 2026-12-14 — areas keep their measured size and shaped lines, and paint only the lines in view.
- 2026-12-14 — the quick switcher's cached entries and capped rows, and Up/Down in menus.
- 2026-12-14 — Review's list search: what it matches, and why older commits are read on a press.
- 2026-12-14 — the rail lists every project; git readers stay capped, the open one is read, rows page through `rows_shown`.
- 2026-12-14 — the bottom bar's folded tabs: the measured width and why the count sits inside it.
- 2026-12-14 — the commit page's body, author, pull request link and repository name.
- 2026-12-14 — the push menu's Fetch and Pull share the pull runner and `git_failure`; a failed toast copies all output.
- 2026-12-14 — a merge commit's counts and diff are read against its first parent.
- 2026-12-14 — file tags in sent messages: unseen brackets, missing and moved files, the hover preview and its shot hooks.
- 2026-12-14 — file tag previews: dropped when their reader was not painted, thumbnails only inside checkouts.
- 2026-12-14 — messages queued while an agent answers: the per-conversation line, its delivery, pauses and the `cut` turn outcome.
- 2026-12-14 — queued messages: ids, saved with the drafts, swept with their conversation, moved task files.
- 2026-12-14 — opened screenshots: the seen store and its key, the Screens group, its thumbnails, and the Super agent's `screens` offer.
- 2026-12-14 — the Super agent brief is written on the message's thread, skips unchanged conversations; the attachment sweep reads one file at a time.
- 2026-12-14 — the drawer's "+N more" needs row, and the `needs=` and `wheel=` shot hooks.
- 2026-12-14 — the self-test holds the simulation still while a check reads the world it changed.
- 2026-12-14 — self-test hovers follow their target with `point_until` (the throughput chart, timeline marks).
- 2026-12-14 — self-test waits: `draw_until`, `TextInput::drawn`, the wheel at a list's end, timeline hovers, toasts.
- 2026-12-14 — the open task's parsed documents are kept until their text changes.
- 2026-12-14 — the Tasks board's cached lists and the columns built only near the view.
- 2026-12-14 — a fork's commits and files and a branch's commits page with `rows_shown`, which shrinks back at the top.
- 2026-12-14 — check runs keep a bounded tail of each step's output, cache their read, and go with their fork.
- 2026-12-14 — idle task conversations and the caches of conversations no longer held are let go each second.
- 2026-12-14 — conversations draw only the rows near the view; their caches go by thread key and item version.
- 2026-12-14 — the diff's item list is cached by rows, comments and folds; comments are shared.
- 2026-12-14 — network records, `net_box` and eased values stay bounded while runs are live.
- 2026-12-14 — the projects part of `publish` is built only when a project changes (`update` against `update_net`).
- 2026-12-14 — a worktree's waiting approval: per-checkout approvals, the row rule, the panel label and the shot hook.
- 2026-12-14 — verified desktop selection and isolated Apple network readiness.
- 2026-12-14 — the unused-attachment cleanup and its fail-closed read of conversations and drafts.
- 2026-12-14 — the daily cache and thread cleanup, and what it keeps.
- 2026-12-14 — release lines: the tag reader, the per-pair counts, and the merged header labels.
- 2026-12-14 — fork commits: the per-fork reader cached by HEAD and base, the patch-id match with main, and the dashed ring.
- 2026-12-14 — landing on main: the reflog walk by patch id, and the ring, line and dot.
- 2026-12-14 — commit tooltips: the cached release reader, the card and the hover check.
- 2026-12-13 — ran an investigation with a real agent in a disposable project: a queue task, a half-written backlog idea, and a first agent that could not start.
- 2026-12-12 — traced sticky file headers and the local network history reader.
- 2026-12-12 — exercised diff navigation, paused output and same-ID creation across queues in a disposable project.
- 2026-12-12 — compared the demo at minimum size with the fork diff, simulated cancellation and repeated review, and replayed saved checks.
- 2026-12-12 — verified the fork facts against the CLI projection and native replay.
- 2026-12-12 — traced fork fixes from command hints to the host terminal and checked shared conversation routing.
- 2026-12-12 — checked wrap boundaries, drag capture and timeline waits against the GPUI and co:op readers.
- 2026-12-12 — verified against the shared controls, GPUI event tests and a disposable CLI project.
- 2026-12-13 — a task panel's Changes list scrolls in its card; `ScrollHandle::bounds_for_item` gives a row's laid-out place, so a check adds `offset()` before it clicks a row in a scrolled list.
- 2026-12-14 — Shipped on Review reads the paged `World::history`; recorded the world-then-parts lock order a call from a page's render must respect.
- 2026-12-14 — Shipped's loader row, Fetch and rebase as one tracked job, and `git_failure` for git's own messages.
- 2026-12-14 — the timeline windows its rows and records marks and release labels for all of them first.
- 2026-12-14 — artifacts read with their size and change time; thumbnails keyed by change time and used by the Compare picker; picture sizes read when shown.
- 2026-12-14 — `WorldIndex`: per-revision lookups of a task's closing commit and an idea by folder.
- 2026-12-14 — messages linked again without parsing when names change; one-pass `LinkNames`.
- 2026-12-14 — a screenshot drawn again under its name: `forget_redrawn` and the change-time-keyed thumbnails.
- 2026-12-14 — thumbnails: one queue and worker in list order, asked for by drawn lists; only inside project and fork folders; picker draws like Screens.
- 2026-12-18 — self-test-only places behind `controls::probe` and `--selftest`; PLACES drops places not drawn in the last frame.
- 2026-12-18 — a file dragged in after a key press: GPUI's input kind ignores `FileDrop`; `pointer_watch` sends a pointer move.
- 2026-12-18 — one-way scrolling areas read turns across them unless `restrict_scroll_to_axis`; the Tasks board moved with its columns.
- 2026-12-18 — the file split: the shared display pieces moved from `ui.rs` and `views/tasks.rs` to `pieces.rs`, the scroll helpers to `scroll.rs`.
- 2026-12-20 — helper commands: the network record list is read on a change, not every ten seconds; container polling slows behind another app.
- 2026-12-20 — frame rates: moving marks draw at 30 a second through the frame loop, the perf and FPS hooks, log followers end at quit.
- 2026-12-20 — `Shell::spinner` and `charts::pushing` gave way to `charts::working`, which moves each glyph by its own `Glyph::motion`.
- 2026-12-20 — a held chart's time axis: `charts::time_edge` puts the right edge on the newest sample under Reduce Motion; the self-test compares the throughput chart.
- 2026-12-20 — console: terminal width follows the panel, tab stops, underline/inverse/strike, 256 and 24-bit colours to the nearest named one, per-line shaping, burst cap.
- 2026-12-20 — work that only counts time ticks at 500 ms (`Shell::counts_time`), the working dot is a GPU-animated SVG; reply to selected words (`Shell::passage`, `quoted_reply`); `World::closes` tells apart one task id done in two queues.
- 2026-12-20 — file-access review in the approval panel: `approve::Session::start_files` reads and saves with `--case-exposure`; whether it waits is coop's answer (`approve::probe_files`, asked after a failed launch and kept per project folder), never text a launch printed; `publish` adds its Needs you row.
- 2026-12-21 — dictation (`gui/src/voice.rs`): one `voice::Session` at a time in `Shell::voice`, tied to the draft key of the conversation it started in (`voice_target`); `voice::tools(shell, slot, cx)` is the `tools` of `pieces::message_box` (slots as `suggest_list`: 0 task, 1 Super Agent, 2 fork). Only `Heard::Final` after Stop is inserted, once, through `TextInput::insert`; a session id guards late callbacks and `voice_watch` cancels when the conversation changes. `native` asks macOS for permission only inside `listen`, requires on-device recognition, and is offered only when the bundle's Info.plist has both usage strings (`native::possible`): macOS ends a program that asks without them, so the dev binary shows no microphone. The app is signed with `assets/entitlements.plist` (audio input) because of the hardened runtime. Tests drive `voice::Fake`; the real microphone path has never run in a test. Shot hook: `COOP_GUI_TASKS=voice` or `voice=idle`.
- 2026-12-21 — text search in the switcher (`?`): `search.rs`, no index, cancellable, `Pick::Hit`.
- 2026-12-21 — a conversation hit carries `search::Said` (place in the file, mark of the text); `Shell::show_said` sets `talk_goto`, and `views::tasks::said` scrolls to the row once the rows above it are measured, then lights it (`talk_marked`). Saved and loaded item counts differ, so `ui::said_at` matches by text nearest to the place. A pressed picture link is refused only when it was inside a root and now leads out (`link_left_its_root`); an attached picture outside every root still opens.
- 2026-12-21 — the All Projects Super Agent: its key, its folder, the overview, offers that name a project, the handoff preview.
- 2026-12-28 — the open task's files take replies: `Doc::of_task` readers carry the chat's reply mark (`Doc::para`), and `detail` names `thread_input` as the composer for `DOC_READERS`, so `reply_to_paragraph` and `reply_to_passage` quote there. `Shell::task_wide` hides the Tasks board (`views::tasks::task_page`, the header's `nav-list` button, `toggle_list`, Escape before `close_task`); `TaskFile` picks the file and `TaskDocs::spec` holds spec.md.
- 2026-12-28 — an open task can take the Tasks page (`Shell::task_wide`, `task_page`, `TaskFile`): Review's `nav-list` button and `ToggleList` hide the board, Escape restores it before it closes the task. Task text hands a fence, a line of pictures and a `$$` equation to `rich_view` as `Prose::Markdown`, after `document::plain` makes `ask`/`actions`/`review` fences text; `rich_view` must keep its name, because `theme::tests` allows the mono face by function name. `diagram::states` reads a state diagram into the flowchart's `Flow`.
- 2026-12-28 — the Timeline groups by state, fork or label (`Shell::timeline_by`, the Tasks header's second control; the board keeps its own grouping in `task_group`, and `board_by` is what the Board button returns to). `timeline::sets` turns the chart's tasks into `Line::Set` rows; a folded group draws all its tasks on one lane and stands in `bars` for each of them, so an arrow between two folded groups runs row to row. A group's row is a `ListStep::Set` on the board's cursor and Return folds it (`timeline_fold`). A task with two labels has a row under both: the second is not a keyboard step (`repeats`), because two equal steps would send Down from the second back to the row after the first. Shot hooks: `rows=label|state|forks|project`, `unfold=<group>`.
- 2026-12-29 — idle polling: the day's runs follow the run list (`day_due`), the route follows `PF_ROUTE` notices, accounts slow down behind another app.
- 2026-12-29 — `live::pressed` limits the commands of presses and forms; `VisitExecutions` can skip old records.
- 2026-12-29 — the desktop status watch beats, and a silent one is started again.
- 2026-12-29 — git commands of presses have limits too: `Run::output`, `live::local_git`.
- 2026-12-29 — hidden files: one line per file under a folder line, no fold, one press for a secret too, `ButtonSize::busy_mark` keeps the saving button as wide as Show and Hide.
- 2026-12-29 — an Auto session's account: coop names it in `_meta.coop.account` of the `coop_account` option, `Thread::account` reads it and the Account menu marks it; `limit_move` draws coop's limit notice as one quiet line; `__desktop-loadout` counts each project's hidden files for the Secrets tile.
