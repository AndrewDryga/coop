---
name: loop-resume-never-rewrites-history
description: a leaked box descendant un-completes committed work; resuming it later must never amend a non-HEAD commit, because that reparents the whole branch and cannot pass validation
subsystem: loop
sources: [internal/tasks/audit.go, internal/tasks/feedback.go, internal/tasks/committed_block.go, internal/taskmcp/tools.go, internal/tasks/completion_recovery.go, internal/tasks/completion_fingerprint.go, internal/loop/completion.go, internal/loop/iteration.go, internal/loop/prompts.go, internal/loop/ratelimit.go, internal/loop/loop.go, internal/box/supervisor/main.go, internal/box/run.go]
updated: 2026-12-18
---
A completed, committed task can land back in the queue with its work already in history. The chain,
observed twice in emisar on 2026-08-01:

1. The agent commits with its `Coop-Task` trailer and moves the folder to `99_done/`.
2. A descendant it started never exits — a leaked headless Chromium from a browser test is the real
   case. The box supervisor (`coop-supervise`, which `coop-entry` execs) waits
   `COOP_DESCENDANT_TIMEOUT` (default **900s**, `descendantTimeout` in `internal/box/supervisor/main.go`)
   and exits `DescendantsTimedOutExit` (191). It now announces that wait once with the process names
   holding the box open, and names them again on termination — before that it was silent for the
   whole window, which reads as a hung loop.
3. `classifyIteration` returns `background_timeout`, and `RestoreBackgroundHandoffCompletion`
   **moves the finished task back to `in_progress`** (internal/tasks/audit.go) — the commit
   stays, the completion does not.
4. A later run resumes it and `resumeLine` offers the case-(a) recipe: amend the bound commit with a
   `Coop-Recovery` trailer.

Step 4 is safe ONLY while that commit is still HEAD. Deeper it is a trap, which is why
`tasks.ResumePrefixFor` now gates the recipe on `boundTaskCommitIsHead`:

- Amending a commit N back reparents all N descendants. At N=286 that rewrote the entire branch.
- The rewrite can never pass anyway: every reparented descendant becomes "in range", and those carry
  OTHER tasks' `Coop-Task` trailers, so `unbindableTasks` hits its `!allowed[id] && inRange` guard and
  rejects the whole completion — which restores the task and re-jams the loop on the next iteration.

So when the binding is not HEAD, the resume line says STOP: never amend. The worker verifies the
commit's work and, when nothing is left to change, closes with outcome `already_satisfied`; when
something is, it blocks the task.

**A no-change outcome closes a bound task only over an older commit.** `boundNoChangeAllowed`
(completion_recovery.go) accepts the outcome when the task has exactly one binding, that commit was
in history before the attempt, it is not HEAD, the checkout is unchanged, and no final review holds
the task (no pending-review record, and the loop refuses the outcome under `lease.Reopen`). The
owner chose this on 2026-12-11: such a task had no way on but a person, and a worker that may close
an unbound task as already satisfied gains nothing by closing a bound one. Unlike other no-change
outcomes it owes the final review (`boundNoChange` in loop.go calls `MarkCompletedForReview`): the
commit may be one whose run died before its review, or one the worker itself buried under a later
commit in an earlier run. A binding at HEAD still takes crash recovery's amend, which puts the
commit in the attempt's range. A move to `99_done/` without the outcome and
without a commit still fails closed. The e2e
`verification-only audit re-close needs fresh host authority` guards exactly that, and relaxing the
range check breaks it. `Coop-Recovery` is never parsed by any code — it exists only to make an
in-range commit exist.

**Another task's rejected move does not undo a valid close.** `AuditDoneCandidates` restores
foreign unleased completions. A successful, uncancelled work attempt keeps its assigned completion
through the ordinary binding, checklist, receipt and review checks. `unrestoredCompletionDepartures`
discounts only the archive departures that this audit restored, after checking for ambiguous task
IDs across queues. Direct archive reopenings, restoration errors and invalid assigned bindings
still stop the attempt. No historical no-change authority is added: the valid close is accepted in
its original attempt, even with an accepted host commit after its own. Scripted process coverage
also restarts with review-only and verifies that the assigned commit remains unchanged.

**Reopened rework committed as a follow-up.** Without host audit authority (a fork's reopened
task, a resumed crash), a bound task whose new commits carry no binding passes neither way: a
normal completion needs a binding in the attempt's range, and an outcome is refused for a bound
task. Two emisar forks stopped for a person this way on 2026-11-05. `checkAssignedCompletion` now
answers that shape with `boundReworkRecovery` instead of suggesting `already_satisfied`: when
`git log <bound>..HEAD` shows only this task's rework, `git reset --soft <bound>` and
`git commit --amend --no-edit --only -- <paths>` fold it into the bound commit (a `Coop-Recovery`
amend when nothing changed); with another task's commit after it, block. Nothing but the task's own
rework is rewritten, so no descendant is reparented. Accepting the unbound follow-up instead would
hide its diff from reviews that find a task's commits by trailer. The bound commits are counted in
HEAD's history, not base's: an attempt refused for two bound commits ("make the follow-ups
unbound") whose next attempt amends the follow-up unbound has one left in HEAD but two in base,
and the fold is its way on too (N1 of the 2026-11-20 live pass; `countProblem` names it as well).
Neither message offers the fold for a bound commit a remote-tracking or parent branch already has,
or when co:op cannot tell (`tasks.BoundCommitPublished`): the advice is then to block for a person,
since the fold would rewrite shared history ([[loop-range-rejects-outside-commits]]).

**Committed, then blocked for a person.** A worker that commits and then blocks (a required gate
cannot run in the box) left a task no later worker could close once other commits landed: it is
bound, so it needs authority, and the case-(a) amend is the STOP case above. The loop now writes
`<key>.committed-block.json` (`RecordCommittedBlock`, `internal/tasks/committed_block.go`) when
one attempt both made the task's only binding (raw walk, and Git reads it in that attempt's range)
and left it blocked. The binding must also be in the range up to the HEAD `tasks_block` read before
it moved the task (taskmcp's `AssignedBlockHead`): another session sharing the checkout can commit
with the task's trailer after its worker blocks without committing, and that commit is not the
worker's. A block without the tool records no HEAD and gets no note. The note stores the binding's
content, not its id, because host signing rewrites the commit right after. Only an answer given to
`coop tasks unblock <id> "<answer>"` (or typed into `coop tasks decisions -i`) turns it into an
`Answered` audit-reopen record, moved past later commits so it authorizes no rewrite, and only when
the task's one binding still has that content; the command then names that commit (short id and
subject). A plain unblock, which may rest on a Resolution the box wrote, leaves the note unused, so
a later answer can still spend it. A person's `coop tasks reopen` writes a record with `Feedback` set instead; `ResumePrefixFor`
routes it to `feedbackResumeLine` (the same rules, worded for the feedback), and the loop puts
`FeedbackResumePrompt`, the newest open round from the host record, in front of the work prompt. The loop's pre-flight skips such a task with a warning, since a
box can write the Resolution it reads. A crash-recovery attempt that blocks made no binding, so it
gets no note.

The cheap mitigation for a repo whose tests leak browsers is a bounded drain:
`box: env: {COOP_DESCENDANT_TIMEOUT: "180"}` in `.agent/project.yaml` — coop itself never sets this
var. The real fix is not leaking the descendant. See [[box-entrypoint-descendant-handoff]] and
[[task-state-is-the-folder]].

## The other interrupted shape: no commit, work only in the tree

The chain above is the *committed* interruption. The opposite one is quieter and was costlier per
occurrence: a hard kill (OOM, a crashed container runtime, `docker kill`) stops the agent before it
commits AND before it checkpoints. Nothing lands in history, and `state.md` keeps whatever it last
said — **"not started" for a task that had run ~13 hours**, while four modified files and a new rule
card sat uncommitted in the shared checkout.

So `state.md` is a best-effort snapshot, never evidence: it is written by the very process that got
killed. The tree is the evidence. `tasks.ResumePrefixFor` now handles this case — no bound commit + a
resumed (`10_in_progress`) task + a dirty tree yields `uncommittedResumeLine`, which names the
changed paths and makes `git diff` the first step, explicitly telling the agent not to trust
state.md over the tree and to commit only its own paths (never `git add -A`, since a shared checkout
can hold another task's work at the same time).

It is gated on the resumed state on purpose: a FRESH claim in a dirty tree is somebody else's work,
and pointing a new task at it invites cross-task edits.

The shared work prompt adds the same ownership boundary to ordinary, fork and audit attempts:
inspect both working and cached diffs, preserve foreign/uncertain work, and never stage the ignored
task folders. Whole-path `commit --only` is safe only for wholly owned paths; overlapping hunks
need reviewed isolation. Mutation-test ownership checks and original-state capture come before
any restoration hook, so a dirty-source refusal cannot trigger a HEAD restore. These are agent
instructions, not a runtime guarantee that every generated shell command follows them.

## No-change outcomes and refused completion

A task may already be satisfied, or an investigation may conclude `could_not_reproduce` or
`wont_fix`. The assigned agent calls `tasks_complete` with that explicit outcome (`already_satisfied`
for existing implementation), concrete `reason` and `evidence` after required verification. It
does not fabricate an empty task commit. The host requires unchanged task-attempt history and
checkout/index state, and no binding for this task except one older commit (above). Unchanged pre-existing unrelated
work is allowed — UNCHANGED IN CONTENT, which `git status` cannot establish. Its lines carry a path
and a state, so an agent that inherits a dirty or staged file can rewrite those bytes, leave the line
reading exactly as before, and claim it changed nothing; both the pre-move and post-exit checks
compared those labels. The checkout fingerprint (`checkoutFingerprint`) binds raw NUL-delimited status and semantic index
entries, then hashes tracked and nonignored untracked bytes, modes and literal symlink targets
through held roots. It reads tracked paths even with assume-unchanged/skip-worktree flags. Git
supplies metadata only: content diffs can both hide flagged files and execute a submodule's own
drivers under a host inline-diff preference. Initialized children are fingerprinted with their own
trusted Git view; empty uninitialized gitlinks are supported, but populated children without Git
metadata fail closed. Ignored untracked output is excluded. A checked snapshot is not a filesystem
transaction, so the post-exit comparison remains necessary even after a successful MCP call.
The baseline belongs to the first leased attempt for that queue/task in this controller run.
Automatic failure, limit, account, background and completion retries retain it: earlier attempts'
edits are not inherited work. Each later task captures its own baseline; ordinary implementation
audits still use their per-attempt commit ranges. An explicit operator restart establishes a new
inspection boundary. Exact restoration to the original state can again qualify as no change.
Human decisions remain blocked; no-change outcomes never substitute for
unfinished work or a failed gate. Host-authorized audit rework retains its separate authority.

Assigned `tasks_complete` validates the binding before moving the folder so the same agent can
repair it. A successful exit after an ordinary no-commit refusal gets one fresh attempt only when
HEAD and the content fingerprint still match that task's original baseline, and raw history has
no binding to recover. This uses the same no-change proof, including hidden-index edits and
unchanged inherited work. A second unchanged refusal is parked with its evidence and an unanswered
decision; other tasks continue. Changed history or source stops instead: resetting the base could omit the
original diff from protected-gate review and signoff. The final report distinguishes blocked from
completed work. See [[loop-completion-refusals-keep-work-moving]].

## The worker's review base

Every work attempt's box gets `COOP_REVIEW_BASE`, the commit its task started from, so a project's
changed-files check still sees the task after the worker commits it. `taskReviewBase` picks it once
per task per controller run, beside the no-change baseline, and retries keep it. A task already
bound in history (committed and then interrupted, or reopened by a review) started from its oldest
bound commit's parent. Never use the audit reopen record's `BaselineHead` instead: it is HEAD at the
reopen and already holds the bound commit, so the verification-only re-close that answers "the gate
checked nothing" would again diff to nothing. For the same reason a history that cannot name that
parent (a root commit, an unreadable log) leaves the variable unset rather than falling back to HEAD.

## Changelog
- 2026-12-12 — the feedback resume line and prompt for a task a person reopened (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop). Checked against audit.go, feedback.go and loop.go.
- 2026-12-11 — names the fingerprint by its live function, `checkoutFingerprint`; the exported
  `CheckoutFingerprint` only tests called moved into its test file (task
  2026-10-15-add-a-dead-code-check-and-a-tagged-staticcheck-p).
- 2026-11-29 — foreign unleased completion recovery preserves the independently valid assigned close;
  checked the loop's audit, finalization and review path and retained historical recovery guards.
- 2026-12-11 — a no-change outcome may close a task over its one older commit; protectorate's
  September task was blocked again after every answer (task
  2026-12-11-let-a-person-s-answer-close-a-task-whose-commit).
- 2026-11-20 — the fold advice blocks for a person instead when the bound commit is published or
  co:op cannot tell (task 2026-11-20-make-the-fold-advice-for-a-task-s-bound-commit-s).
- 2026-11-20 — following "make the follow-up unbound" in the next attempt was refused with no way
  on; the bound-rework fold now also answers it (counted in HEAD), with a test that follows the
  printed advice (task 2026-11-20-fix-four-rough-edges-found-by-the-live-isolated).
- 2026-11-17 — the body names the exported tasks.ResumePrefixFor (audit K3-6; checked internal/tasks/audit.go).
- 2026-11-17 — the drain default now lives in the box supervisor's `descendantTimeout`, not
  image.go's shell; sources repointed.
- 2026-11-06 — only an answer given to `coop tasks unblock` spends the committed-block note, the
  unblock names the commit, and only a binding made before `tasks_block` read HEAD counts (task
  2026-11-06-grant-re-close-authority-only-for-the-worker-s-o).
- 2026-11-06 — a task its own attempt committed and blocked gets re-close authority from a person's
  unblock (task 2026-11-05-let-a-loop-worker-close-a-task-that-committed-bl).
- 2026-11-06 — added the worker's review base (task
  2026-11-05-give-loop-workers-their-task-s-base-commit-so-ch).
- 2026-11-05 — a bound task's unbound follow-up rework gets the fold recipe, and the outcome
  refusals name the normal completion (task 2026-11-05-say-how-to-re-close-a-reopened-task-in-tasks-com).
- 2026-10-17 — dropped the audit.go line number after `RestoreBackgroundHandoffCompletion`, which
  the sentence already names (re-verified in internal/tasks/audit.go).
- 2026-09-22 — retained first-task evidence across automatic retries and unified completion repair
  with the content proof. Controller regressions deny prior-attempt source/commit changes and
  post-MCP hidden edits; retain unchanged inheritance, exact restoration, normal implementation
  recovery and each later task's own baseline.
- 2026-09-22 — replaced the initial diff-based guard after regressions demonstrated hidden-index,
  whitespace-path and executable-mode bypasses plus submodule host execution. Rooted reads preserve
  unchanged dirty/deleted/link states; tests also deny edits after the successful completion call.
- 2026-09-22 — the no-change guard compares CONTENT, not status labels: a same-status rewrite of
  inherited dirty/staged/untracked work used to complete without review.
- 2026-09-22 — aligned stale refusal, recovery decision and state guidance with the existing
  explicit no-change API. Same-session MCP repair now proves refusal followed by evidence-backed
  no-change completion without advancing HEAD. Preserved unrelated staged work and denied changed
  history, new dirty work and existing task bindings. Implementation-repair fixtures use real edits.
- 2026-09-13 — repaired shared resume/staging guidance after ignored-task-folder Git failures;
  removed blanket discard and casual worktree advice. Prompt and hermetic Git recipe tests cover
  foreign index/content preservation and preflight refusal before restoration hooks.
- 2026-09-12 — rechecked normal completion versus audit authority; documented meaningful no-code
  decisions, pre-move tool feedback, and clean no-commit recovery. Committed interruption remains
  distinct and cannot use the no-change retry path to hide its original diff.
- 2026-09-03 — re-verified the interrupted-completion path after deleting the retired audit-history
  algorithm and refreshed the shifted `RestoreBackgroundHandoffCompletion` citation; behavior is
  unchanged.
- 2026-08-01 — created: traced the leaked-descendant → un-complete → deep-amend chain after it rewrote 283 and nearly 286 commits of emisar's main; gated the amend recipe on boundTaskCommitIsHead.
- 2026-08-03 — added the uncommitted-interruption case: a hard-killed task left ~13h of work in the tree with a state.md still reading "not started"; resumePrefixFor now points a resumed agent at the stranded diff instead of letting it start over.
- 2026-08-10 — sources repointed: `controller.go` moved to `internal/tasks/audit.go` whole (the
  2026-08 tasks/lease/completion-audit extraction, ~20.5k lines); `resumePrefixFor` and
  `restoreBackgroundHandoffCompletion` are now `tasks.ResumePrefixFor`/`tasks.RestoreBackgroundHandoffCompletion`. Facts unchanged.
- 2026-08-10 — sources repointed: the loop engine moved out of `internal/cli` into `internal/loop` (`commands.go`'s loop half → `loop.go`, `classifyIteration` → `ratelimit.go`);
  re-verified the chain — `resumeLine`/`boundTaskCommitIsHead` stayed in `internal/tasks/audit.go`, unchanged.
- 2026-09-05 — corrected the descendant timeout default to 900s (verified against `handoff_wait` in image.go).
