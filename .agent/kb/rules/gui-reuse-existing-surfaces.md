---
name: gui-reuse-existing-surfaces
description: reuse existing desktop controls, add no panel or row an existing element can carry, and give detailed investigations a navigable page
scope: architecture
sources: [gui/src/diagnostics/view.rs, gui/src/views/boxes.rs, gui/src/git/pull_request/worktree.rs, gui/src/live.rs, gui/src/git/pull_request/actions.rs, gui/src/views/review/actions.rs, gui/src/views/draft.rs, gui/src/controls.rs, gui/src/views/setup.rs, gui/src/views/checkout.rs, gui/src/views/checkout/comments.rs, gui/src/views/checkout/selection.rs, gui/src/views/checkout/feed.rs, gui/src/views/timeline.rs, gui/src/views/accounts.rs, gui/src/views/network.rs, gui/src/views/activity.rs, gui/src/views/review.rs, gui/src/views/pull_request.rs, gui/src/git/pull_request.rs, gui/src/git/pull_request/evidence.rs, gui/src/shot_diff.rs, gui/src/views/tasks.rs, gui/src/ui.rs, gui/src/views/tasks/forks.rs, gui/src/views/presets.rs]
check: none
updated: 2026-12-27
---

# Keep each desktop detail in one place

Before adding a panel, look at the whole window and the next screenful. Leave
a summary alone when its details already appear on the page. When something
must stay visible during scrolling, pin the original row with its controls.
Check the transition into the next row and click through every pinned control.

Add no panel or row for what an existing element can carry. A need the person
has not opened gets a small dot over its own icon, not a "While you were away"
panel. A row that stays in view above a scrolling list (All projects) sits in
the plain layout above the list, with a small fixed gap (`theme::SPACE_6`)
outside the scroll box, never floating over the rows. A row whose details are
all in the table opens nothing: no card at the foot that repeats it. A header
button stays in view while another panel is open beside it; it hides only while
its own panel is open.

Check shared controls at the minimum window size (1180 × 720) with long labels,
counts, hover states and menus open. Keep each tab label intact. When extra
buttons can move a menu past the window edge, anchor it to the toolbar.

Compare the same view at rest, with the pointer over it and with keyboard
focus. Keep label bounds fixed across selection, focus and busy states.
Draw the focus ring inside the control. Match the end segments to the inner
radius of their shared frame. Leave room for both the tooltip and its target.

A tooltip states what happens, in the third person ("Opens the log", "Closes the
panel. The request keeps waiting."), then its shortcut after two spaces
("Goes back  ⌘["). Never the label alone, never an order ("Close", "Copy").
Never a command, except on a button that opens a terminal (`command_tip(`). Every
icon-only control has one. A control that cannot be pressed stays a Tab stop and
shows its reason under it while it has the keyboard (`controls::disabled`).

For a repeating status animation, use GPUI scene timing when only the painted
icon or bar changes. Check the cadence in a focused window with no input.
Keep the indicator still when the window loses focus or GPUI reduces motion.
Use the shared loading state for an empty pane while its first read is pending.
Keep the heading and controls available. During a refresh, keep usable content
in place and show any progress inline.

Give investigations that need search, sorting and history their own page.
Start with the selection the reader clicked. Keep a clear route back.
Use the shared page header for the parent breadcrumb and title. Show the scope
only when it can change. Keep time formats consistent when expanding a group.
Show exact times on hover and in event details when the column uses relative time.
Place the action that opens a page of details across from the parent title.
Keep live recovery actions reachable when filtering the history below them.
Put project settings opposite the title. If settings and a pending review
share a panel, use one action there. Keep every waiting checkout reachable.
Let readers browse older records in the app. Draw activity from observed samples only.
Center the parent breadcrumb between its navigation icons. Use `header_text`
for project and branch labels that share the title's baseline, including
the fork and branch headings in Review. Center the fork arrow with the
agent icon. Check the rendered header at native scale.
Use the shared commit metadata row for list and detail views. Compare
the hash and digits on the text baseline and center icons on that line.
Keep separators inside groups when the row wraps.
Keep back navigation in the header. For a live file list, watch the visible checkout
and show the file count on its entry button. Keep the Uncommitted changes
split button in place on branches, worktrees and forks. While loading or
clean, disable only the main action. Keep Discarded changes and Open in
editor under its arrow as the count changes.
Use the destination’s title for the same action everywhere. Name a
different target explicitly when both are visible, as with the project
checkout and the fork’s own edits.
In a continuous diff, clicking a filename reveals its changes in place.
Keep the other matching files and the user's selection intact.
Place review comments under the lines they quote. Keep navigation,
diff controls and the final review action together above the diff.
Use the same final comment form and Discard action for both reviews.
Track Viewed only on committed diffs. In a checkout, navigate all matching
files in order. Keep checkout actions on branch and fork pages. Group
secondary actions under the primary button's arrow.

Keep hunk actions over the first changed line. Give long code its usual
hover preview and keep the original range available on the selection control.
Inset every hover fill inside the toolbar outline. Keep the Stage toggle
the same width in both states and highlight every staged addition and removal
in the diff itself. Keep unchanged context neutral.

Edit queued messages in the conversation's full composer so paste, file drops
and screenshots work as they do for a new message. Preserve the existing draft
and the message's position in the queue.

Keep a blocked action compact. Show the count and a route to the files, with
the tools to resolve the issue there. On a timeline distinguish measured state
durations from the age of an item and the execution time of its agent.

Show the same live startup stages, timings and log actions in tasks, Review
conversations and Super Agent. Match the log to the conversation even when forks
share a launch directory. Count only actual queue time as waiting for a startup slot.
Keep preparatory work off the path of the first message.

Leave the chosen project out of rows ([[gui-rows-leave-out-the-chosen-scope]]).
Use the same project and branch labels in the checkout and the back button.
When checks are due on a ready fork, offer Run checks first. Keep Discard
fork in the action menu with confirmation. Disable unavailable menu actions
and explain why on hover. Reuse the commit composer for PR summaries and
task screenshot cards for their previews. Keep file
lists in Files changed and commit lists in Commits. Use the same clickable
commit rows on branches and forks. Keep Sign and Push progress on their
buttons and open the terminal only on failure.

Use the same paired title and caption layout for a fork linked to a PR
and a worktree tracking a branch. Align both titles and both captions on
shared baselines. Center the arrow and tile on the pair. Name the destination
branch above its repository. Show push state on the branch icon and put
the full upstream in its tooltip. Reuse the PR checks button for that
revision. Keep the default branch comparison on the commit list.
Share the sidebar layout with branches. Put project and worktree
on the first line, status below and the comparison count on the right.
Use the branch commit row with real signature and time after a push too.
Keep Remove worktree and Discard fork in their action menus until a PR
merges at the current tip. Then offer **Delete locally…** first and keep
**Open on GitHub** in the menu. Confirm the checkout and local data at risk
before deletion. Keep the menu available when the primary action is disabled.

Highlight one row in Review. A visible commit owns the selection. Keep
the Back destination separate. A folded branch can represent its hidden
commit.

Show PR status on visible worktree rows before selection. Use the same
result for the badge, unmerged count and detail pane. Keep it across
navigation and refreshes while the tracked branch and tip still match.

When a worktree has a PR, reuse the fork destination, status, checks and
GitHub action. Keep the worktree and its branch on the left. A pushed
worktree with changes and no PR opens the same editable preview. Keep the
checkout menu separate and leave branch actions in the split button.

Use the Review heading for PR previews. Link the title and parenthesized
number together. Make the local fork the strongest label. Use quiet text
for the destination. Flank the link with separate PR state and Actions
icons with hover details. Show the destination repository and base branch
below the link. Reveal the source branch on hover and show both branches
in the publishing preview. Shorten the source branch first there.
After publishing a pull request, return to the fork with a brief confirmation.
Keep the local fork left of the arrow. Group the PR details to its
right. Use the shared Actions indicator for
commits and PRs. Start loading checks as soon as Review knows the
repository. Keep the first badge independent of local history scans.
Open one checks panel with results, timings, run links
and an action for the project Super Agent. Reserve the space for results
while loading. Show the job counts and rows together so links stay under
the pointer. Keep local checks separate.
Use the same state in the selected fork row. Keep the PR link available
when pulling, pushing or reopening takes priority. Keep local merge
in the menu and explain what remains on GitHub when removing the fork.
Publish both sides of each screenshot comparison at full width with the
same highlights as the image viewer. Show completed tasks, steps and
screenshots directly in the GitHub description without per-task disclosures.

Label each pending Network request **Needs approval** in the shared status
style. Name the checkout and its kind. Keep ordinary settings below requests
and open the exact project, worktree or fork the person selected.

Use the same range and paging controls for Network lists. A blocked host
can span many checkouts. Open its recorded attempts first and offer a rule
only in that detail, scoped to a known checkout and the selected port.

Use the same Start split button in project and queue headers. Keep secondary
fork actions under the arrow. Open the existing review and confirmation before
discarding a fork. Make both task screenshot headings open the same viewer.

Show each native provider once in the preset picker. Use its options for
account selection. A custom model server has its own models and stays in the
provider list. Keep conversation settings beside the drawer size control.

On mixed task boards, show decisions and active work first. Keep ready work
in queue order ahead of stopped sessions and future tasks. Keep fork drop
targets stable and preserve the order of tasks the user staged.

## Changelog
- 2026-12-27 — Checked Project, Label, Forks, State, Timeline and Screens.
  Only the three mixed boards need the action order. A stopped claim used
  to outrank questions because both live and abandoned tasks were In progress.
- 2026-12-27 — Checked lead, helper and fallback menus and both Super Agent
  headers. A login had become a second provider and a conversation toggle
  occupied the title row.

- 2026-12-27 — Checked State, Project and Forks columns and the pinned and
  inline task headings. A draft can be discarded without changing its tasks.

- 2026-12-18 — the owner's notes of the day. On the sidebar: "all projects should be out of
  scrollzone so its always on top", then feedback that the fixed row looked like a card floating
  over the list (tasks 2026-12-18-sidebar-keep-all-projects-above-the-scrolling-li, commits
  e5f13989a and 75b38cd91: the row sits above the scroll box with a 6 pt gap, and the self-test
  check "the project list scrolls under All projects, which stays in place above it with a gap"
  requires it). On Diagnostics: "If there are no details more than we can show in table already
  no point to open anything at all" (2026-12-18-diagnostics-a-row-opens-the-action-s-real-output,
  commit 9053b66a9: the foot card is gone; a row opens the kept output or nothing; failure rows
  are named by what the person was doing, or "App message", not "Failed"). On the While you were
  away panel, feedback of 2026-12-18: "Remove the standalone While you were away panel entirely.
  It duplicates existing Overview information and wastes vertical space. Instead, overlay a
  small, subtle unread dot on existing Needs you item icons" (pending in
  2026-12-18-while-you-were-away-count-time-without-any-input, not yet on main). On Network:
  "network settings button should be visible in this state, it disappears only when it's
  submenu is open" (2026-12-18-network-keep-the-network-settings-button-in-view, commit
  8397dab92). On the Review header: "button on [the right] is not positioned pixel perfect"
  (2026-12-18-page-header-line-up-the-panel-button-with-the-ti, commit 0df347858). Sweep: every
  control beside a `Shell::header` title measured within half a device pixel of the arrows
  (Boxes Diagnostics, Show logs in Finder, Network's pending approvals, Start preview, the
  Uncommitted changes heading); only Review's list button needed its gap fixed. Moved the line
  about the project in fork and commit metadata to [[gui-rows-leave-out-the-chosen-scope]].

- 2026-12-18 — Tooltip wording rule. Swept every `tip(` and icon button label: 45 orders and bare labels became results; four × gained tooltips; `command_tip(` has one use, Push in a terminal.

- 2026-12-17 — Checked time columns in Diagnostics, Network and Blocked activity. Only Diagnostics changed format on expansion. Removed its fixed scope label.

- 2026-12-17 — Compared Boxes and Diagnostics with Network and Blocked activity. Moved Diagnostics to the header and checked the breadcrumb, filters and minimum window width.

- 2026-12-17 — Checked Branch, Worktrees, Not pushed and Shipped. When a worktree also appears under Not pushed, only the row under Not pushed takes the branch highlight.

- 2026-12-17 — Checked selected and unselected worktrees, commit navigation, PR preview and Actions. The single selected watch lost merged badges and restored obsolete counts on sibling rows.

- 2026-12-17 — Checked primary actions and confirmation paths on merged forks and worktrees. Compared Network requests across projects, worktrees and forks with the sidebar count.

- 2026-12-17 — Checked the worktree heading and sidebar against fork Review, the PR preview and the branch menu. Both now use the same PR controls.

- 2026-12-17 — Compared commit details, Shipped rows and fork commits. Checked the mixed fonts, Actions and Task icons, counts and wrapping at native scale.

- 2026-12-17 — Checked branch, worktree, fork and commit headers. Restored the shared checkout menu on clean forks and removed the duplicate recovery shortcut from Files changed.

- 2026-12-17 — Compared the worktree destination with the linked PR header, shared the status and checks controls and checked the push tooltip and Actions panel against the tracked revision.

- 2026-12-17 — Compared worktree and branch rows, pushed and unpushed commit lists, and the shared checks path for shipped commits and PRs. Measured time to the first badge on a live project.

- 2026-12-17 — Compared linked forks, local forks, project branches and worktrees at 1180 and 1600 px. Checked the disabled Push menu, removal confirmation, Cancel and PR hover targets.

- 2026-12-17 — Checked linked and local fork headings and the publishing preview.
  Moved the generated branch name into the linked destination's tooltip.

- 2026-12-17 — Compared linked and local fork headers, PR previews and the shared Actions badge. Removed competing labels and checked the branch row at narrow widths.

- 2026-12-17 — Compared the PR preview with other first reads in Review, checkout,
  Tasks, Overview and Network. Checked the compact indicators in Actions and Network.
- 2026-12-17 — Checked branch, commit and fork Actions entry points for intermediate workflow lists and the linked PR heading for competing labels.

- 2026-12-17 — Checked the PR preview, destination and Actions badges across fork, branch and shipped commit rows.
- 2026-12-17 — Compared the seven pages, drawers, dialogs, setup and review
  states at native scale. Checked focus rings, tab indicators, segmented
  controls, tooltips and narrow toolbars across their callers.
- 2026-12-17 — Checked the Tasks and Accounts bars, setup progress and chart dots.
  The Tasks bar sampled its fade on unrelated redraws. Verified scene timing and
  kept quota and waiting segments static.
- 2026-12-17 — Checked the fork and preview, both commit lists, shipped history, selected commits and generated descriptions.
- 2026-12-17 — Checked the selected fork, its header and preview for open, closed and merged PRs and incoming commits.
- 2026-12-17 — Checked new, open, closed and merged previews and the fork heading. Consolidated the repeated repository and PR details.
- 2026-12-17 — Checked branch, fork and commit headers, both draft pickers, task and PR screenshot pairs, and empty checkout navigation.
- 2026-12-17 — Checked the six fork tabs and their menus against Blocked
  activity, both transcript navigation controls and the setup diff views.
- 2026-12-17 — Compared Connections with Recorded runs, and checked By host,
  Every attempt and Needs you. Removed the host row's guessed Allow action.
  Needs you already names a specific checkout.
- 2026-12-17 — Checked Summary, Checks, Files changed and both commit lists. Push, Sign and push and Sign now share failure-only output.
- 2026-12-17 — Checked branch, fork and commit headings, Auto review and both feedback menus. Shared the split button and final comment form.
- 2026-12-17 — The owner flagged duplicate Network controls and the CLI handoff. Checked the map, header, Needs you, worktrees, Connections and run details.
- 2026-12-17 — The fork header renamed Uncommitted changes to Project
  changes. Checked the fork, branch, commit, empty Review and merge
  refusal paths. The parent action shares its label with the page.
  The fork-only action says Review fork edits.
- 2026-12-17 — Checkout comments were detached from the code. Checked
  PR, commit and checkout diffs. Shared the Viewed, wrap and Review
  controls and kept project feedback separate from fork conversations.
- 2026-12-17 — The owner flagged a redundant success screen, ambiguous Merge
  and tiny comparison images. Checked publish, retry, incoming updates,
  local merge and discard, both image upload paths and the image viewer.
- 2026-12-16 — The target branch in Review sat four pixels high at 2×.
  Checked both fork and branch headings and the checkout breadcrumb.
  Measured matching text baselines and centered icons in the fork render.
- 2026-12-16 — The owner flagged a terminal showing only successful signing.
  Checked Review and Needs you. Both lead to the same branch action. Push
  and Sign and push still stream progress across branches.
- 2026-12-16 — Checked sidebar jumps in Review and Uncommitted changes.
  Removed the single-file mode and its return button from the checkout.
- 2026-12-16 — Checked the Stage, Discard and navigation controls together
  and the shared Review row. Comment selection keeps its own color.
- 2026-12-16 — The parent page looked low beside the arrows. Checked Review
  and Network. The checkout diff also had a separate control row for every
  hunk. Checked both diff renderers and kept the toolbar local to the checkout.
- 2026-12-16 — Checked Review and Network after the owner spotted a low
  project name, branch and chevron. GPUI's flex baseline aligned boxes
  with different font metrics. The shared header now measures the fonts.
- 2026-12-16 — Checked all three transcript callers. Review lacked the timing
  breakdown, and a fork could open its parent's build log.
- 2026-12-16 — Checked direct task chats, chats handed to forks and Super Agent.
  All three now use the desktop scheduler and report the selected child's startup.
- 2026-12-16 — Checked Review's fork, branch, commit and empty views against
  Network's Blocked activity. Removed the extra back and refresh controls from
  Uncommitted changes and kept Undo available after the last file goes away.
- 2026-12-15 — Checked merge refusal, fork diffs, setup commits and timeline
  stage and wait bars. Local changes owns checkout edits. Task bars use recorded moves.
- 2026-12-15 — The inline queue editor could not accept a screenshot. Checked
  the task, fork and Super Agent composers and moved all three to the full input.
- 2026-12-12 — owner feedback on duplicate account limits, the inline network
  breakdown and the second file path in Review. Checked the account cards,
  map and record counts, fork and commit diffs, and Overview. Overview's
  links take the reader to the page that owns the details.
