---
name: gui-reuse-existing-surfaces
description: reuse existing desktop controls and give detailed investigations a navigable page
scope: architecture
sources: [gui/src/views/draft.rs, gui/src/controls.rs, gui/src/views/setup.rs, gui/src/views/checkout.rs, gui/src/views/checkout/comments.rs, gui/src/views/checkout/selection.rs, gui/src/views/checkout/feed.rs, gui/src/views/timeline.rs, gui/src/views/accounts.rs, gui/src/views/network.rs, gui/src/views/activity.rs, gui/src/views/review.rs, gui/src/views/pull_request.rs, gui/src/git/pull_request.rs, gui/src/git/pull_request/evidence.rs, gui/src/shot_diff.rs, gui/src/views/tasks.rs, gui/src/ui.rs]
check: none
updated: 2026-12-17
---

# Keep each desktop detail in one place

Before adding a panel, look at the whole window and the next screenful. Leave
a summary alone when its details already appear on the page. When something
must stay visible during scrolling, pin the original row with its controls.
Check the transition into the next row and click through every pinned control.

Check shared controls at the minimum window size (1180 × 720) with long labels,
counts, hover states and menus open. Keep each tab label intact. When extra
buttons can move a menu past the window edge, anchor it to the toolbar.

Give investigations that need search, sorting and history their own page.
Start with the selection the reader clicked. Keep a clear route back.
Use the shared page header for the parent breadcrumb, title and scope.
Put project settings opposite the title. If settings and a pending review
share a panel, use one action there. Keep every waiting checkout reachable.
Let readers browse older records in the app. Draw activity from observed samples only.
Center the parent breadcrumb between its navigation icons. Use `header_text`
for project and branch labels that share the title's baseline, including
the fork and branch headings in Review. Center the fork arrow with the
agent icon. Check the rendered header at native scale.
Keep back navigation in the header. For a live file list, watch the visible checkout
and show the file count on its entry button. Disable the button when clean
and keep recovery actions reachable.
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

Hide the project in fork and commit metadata when the sidebar names it.
Use the same project and branch labels in the checkout and the back button.
When checks are due on a ready fork, offer Run checks first. Keep Discard
fork in the action menu with confirmation. Disable unavailable menu actions
and explain why on hover. Reuse the commit composer for PR summaries and
task screenshot cards for their previews. Keep file
lists in Files changed and commit lists in Commits. Use the same clickable
commit rows on branches and forks. Keep Sign and Push progress on their
buttons and open the terminal only on failure.

After publishing a pull request, return to the fork with a brief confirmation.
Make the PR link primary until there are changes to pull. Keep local merge
in the menu and explain what remains on GitHub when removing the fork.
Publish both sides of each screenshot comparison at full width with the
same highlights as the image viewer. Keep original images available.

Use the same range and paging controls for Network lists. A blocked host
can span many checkouts. Open its recorded attempts first and offer a rule
only in that detail, scoped to a known checkout and the selected port.

## Changelog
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
