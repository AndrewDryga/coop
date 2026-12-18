---
name: desktop-selection-scope
description: keep Git actions and commit drafts within the reviewed selection
scope: architecture
sources: [gui/src/git/pull_request/worktree.rs, gui/src/setup.rs, internal/cli/init_commit.go, gui/src/views/checkout/history.rs, gui/src/views/checkout/selection.rs, gui/src/views/checkout/composer.rs, gui/src/views/checkout/feed.rs, gui/src/ui.rs, gui/src/git/checkout.rs, gui/src/git/checkout/hunks.rs, gui/src/git/checkout/undo.rs, gui/src/git/checkout/undo/preview.rs, gui/src/views/checkout.rs, gui/src/git/tests.rs, internal/cli/desktop_commit.go, internal/cli/sign.go, gui/src/views/review.rs, gui/src/views/review/uncommit.rs, gui/src/views/pull_request.rs, gui/src/git/pull_request.rs, gui/src/git/pull_request/publish.rs, gui/src/git/pull_request/sync.rs, internal/forkctl/desktop.go]
check: none
updated: 2026-12-17
---

# Keep actions within the reviewed selection

Bind a partial selection to the exact diff the user reviewed. Recheck the
file and index before writing, reject ambiguous overlaps and preserve other
staging. A hunk's Discard removes only that hunk. Keep verified neighboring
picks. Name the recovery view Discarded changes so opening it sounds safe. Show the actual
discarded edits there, including when Restore is blocked. Derive previews
from saved or verified bytes. File highlights scope the right-click
menu. Modifier clicks change highlights only. Stage explicitly and confirm
file discards in the menu. Leave discard out of the commit composer.
Show a path only for a single file. Summarize a group by count and
distinguish new files that will be deleted from files being restored.
Bind each Restore to its exact discard. Show conflicts before a click and
check the files and staging again under the Git lock. Keep a compact reverse
edit for a text hunk once the discard completes.
Use square edges for hovered, current and selected files in the checkout
sidebar so adjacent highlights meet without gaps.
Build an AI draft from the same candidate as Commit and isolate the
provider from the working directory. Show Stop while drafting. Cancel
the request and drop stale replies.

Keep the commit provider and model independent of chat, task and review
preferences. Changing file focus must preserve selected blocks in other files.
Jump to the file within the continuous diff.

Keep a fork's uncommitted files beside the committed diff in Files changed.
Hide the switch when the fork is clean. Bind edits to that fork's folder
and branch and keep its draft, discard history and counts separate from
the parent checkout. Match both project and fork for header actions, including
Open in editor. If a merge stops on parent edits, offer that checkout in
Checks and name it explicitly.

Sign new desktop commits with the host key before moving the branch. Preserve
the selection on failure. Never retry unsigned or re-sign earlier commits
as a side effect of creating a commit.

Keep Review signing within the unpushed range. Include unsigned merges,
preserve parent order and rewrite only commits that need a signature or
whose parent IDs change. An unsigned count cannot predict a rewrite count.

Bind Uncommit to the checked-out branch and the full ID of its newest
unpushed commit. Filtering the list must never move that action to an
older row. Preserve the index and working tree on every click.

For fork pull requests, allow independent changes to the target branch
when the reviewed commits and merge base still match. If the preview
goes stale, offer Reload preview in place. Keep manual title and summary edits
and the screenshot choice. Require a fresh click to publish. Draft a summary
only on request, from task titles, finished steps and commit subjects.
Keep the summary editable and ignore late results after edits or reload.
Attach only the previewed pictures to the PR description. Show any
fallback image branch before confirmation. A Git LFS cache or filter
alone must never trigger a fork upload. Send only the objects named
by new pointers in the reviewed commits.

Offer Reopen for the matching closed, unmerged PR. Check its number,
repository, target, source branch and reviewed commit again on confirmation.
If the branch is missing, restore the last published tip with a create-only
lease. Verify the branch and PR before reopening. Wait for GitHub to
confirm the PR is open before pushing any newer commits.
Refresh the description from the current preview, including completed
tasks, commits and selected screenshots. Keep the discussion and preserve
handwritten text outside the generated section unless the user edits it.
Recheck the description for concurrent edits. A preview, Create or retry
must never reopen a PR on its own. When a fork advances locally, list the
outgoing commits and name the push on the confirmation button. Require
a fast-forward from the saved PR tip and guard the write with that exact
expected branch value.

Show the selected fork's saved PR while the review and GitHub reads run
concurrently. Keep the heading separate from the actions. Reuse a comparison
only for the same checkout, receipt, target and reviewed commit. Show the incoming
commit count on Pull and verify the exact update before fast-forwarding
the clean, idle fork. Hold the host lifecycle lock during desktop writes
to a fork.

For a worktree PR, check the repository and the actual source of its
upstream ref before querying GitHub. Match an open PR by branch. Match
a closed or merged one only at the tracked commit. Before creating one,
verify the preview against the published branch and target again. Keep
the push separate and never reuse a draft across branches.

## Changelog

- 2026-12-17 — Checked published worktrees, private local commits and fork receipts. Covered branch reuse, mismatched remotes and duplicate creation in the worktree PR tests.

- 2026-12-17 — Checked fork selection, repeat visits, Actions, preview and Pull.
  The linked heading used to wait for both the local review and GitHub in sequence.

- 2026-12-17 — Checked both unpushed lists, search results, fork history and shipped commits. Only the newest local commit offers Uncommit.

- 2026-12-17 — Checked branch and fork headers, Files changed, editor, recovery and the refused merge path. A clean fork inherited 41 changes from the parent header watcher.
- 2026-12-17 — Checked deleted and moved heads, Create, Reopen, pushes to open PRs and retries after a denied reopen.
- 2026-12-17 — Traced project, fork, setup and tool version commits. Checked signed retries and isolation from repository signing programs.
- 2026-12-17 — Checked Create, Reopen, Reopen and push, open PR pushes and retries. Reopen refreshes the reviewed description even at the same commit.
- 2026-12-17 — Checked new, open, closed and merged PRs and retries against the saved fork branch. Covered remote movement before a push.
- 2026-12-17 — Checked both fork PR entry points, saved links after Pull,
  creation retries, merged PRs and branches changed since closure.
- 2026-12-17 — Checked the recovery label in Review, the checkout, the fork and the hunk tooltip.
- 2026-12-17 — Checked both commit and PR drafting. They share model
  selection, cancellation and isolation. Only commit drafts use a patch.
- 2026-12-16 — Checked PR creation, retry, Merge, checkout edits and the
  parent branch's Fetch and rebase. Only the linked fork gets a counted
  Pull, independent of the project's upstream.
- 2026-12-16 — The owner asked to commit fork edits in Files changed.
  Checked the project badge, merge refusal, editing, history and navigation
  from Summary. The fork and parent can both have edits at once.
- 2026-12-16 — A Rust-only fork hit an LFS error with screenshots enabled.
  Checked the PR code push, image branch, native attachments and retries.
  The ordinary branch push has a separate Git LFS path.
- 2026-12-16 — The owner hit repeated preview and branch errors when the
  checkout had unrelated commits. Checked creation, retries, existing
  pull requests and both code and screenshot uploads. When GitHub would
  show a different set of commits, direct the user to the branch.
- 2026-12-16 — The owner hit a refusal when the only unsigned commit was
  a merge. Checked Sign, Sign and push, bulk push, the demo and automatic
  signers. Review uses one explicit signer. The automatic passes still
  defer merge rewrites for review. See [[host-signing-starts-at-first-unsigned]].
- 2026-12-16 — The owner wanted to inspect discarded files and lines in
  history and remove the Undo button. Checked the page header, inline hunk
  controls, clean checkout entry, blocked receipts and group recovery.
- 2026-12-16 — The owner needed direct recovery of independent discards
  and flagged repeated full-file backups. Checked header and inline Undo,
  the clean checkout route, file groups, watcher and staged hunk recovery.
  Exercised out-of-order restore, stale targets and retained bytes.
- 2026-12-16 — The owner wanted bulk discard to stay compact even for
  100 files. Checked the file menu, hunk action and Undo handling.
  Only the file menu listed paths. It now counts the entire selection.
- 2026-12-16 — The owner flagged rounded corners between adjacent files.
  Checked hover, current file and multi-selection. All share one row
  background. Checkboxes and the surrounding panel keep their own shapes.
- 2026-12-16 — The owner found the extra composer discard redundant and
  wanted immediate file feedback and draft cancellation. Checked the
  file menu, hunk toolbar, composer, shared chat stop control and CLI.
  Preserve the reviewed snapshot until the write succeeds or rolls back.
- 2026-12-16 — The owner saw other staged hunks disappear on discard and
  wanted separate file highlights. Checked the sidebar, file headings,
  hunk controls, composer, context menu and watcher. Preserve staged
  siblings only after matching the write receipt and remaining edits.
- 2026-12-16 — Checked the hunk toolbar, composer and file menu. The owner
  found repeated hunk confirmations disruptive. Only a single hunk skips
  confirmation. Tested consecutive discards and newest-first recovery.
- 2026-12-16 — The owner requested separate draft settings and scrolling across
  files. Checked task, review, Super Agent and automatic review picker storage.
  The shared picker writes run defaults. Commit messages now save a separate
  key and reuse the shared menu and Review file header controls.
- 2026-12-16 — The owner asked for block selection and selected-only drafts.
  Checked Review's whole-file and hunk actions, direct discard, undo and message
  generation. Exercised mixed staging and stale selection with the checkout
  tests. Menu targeting and composer state also need interaction review.
