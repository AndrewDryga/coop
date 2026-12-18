---
name: signoff-scope-is-run-anchored
description: the signoff reviews a run-anchored folder-diff subject list — re-anchor the baseline ONLY on a receipt-consistent round, or reworked reopens silently escape the next review
subsystem: loop
sources: [internal/loop/loop.go, internal/cli/loop_cmd.go, internal/loop/signoff.go, internal/loop/pending_review.go, internal/tasks/pending_review.go, internal/tasks/pending_review_end.go, internal/tasks/completion.go, internal/cli/sign.go, internal/cli/cli.go, internal/loop/changes.go, internal/tasks/cmd.go, internal/tasks/review_dispute.go]
updated: 2026-12-18
---

The signoff pass does NOT review all of `99_done/` (that dir holds every prior run's history until a
human prunes it). Its subjects are a folder diff: `newlyFinished(reviewBaseline, doneTaskDirs(hosts))`,
with `reviewBaseline` anchored at run start. Empty diff ⇒ the pass is skipped outright — a fresh
`coop loop` on an already-drained queue runs no review box.

The trap is WHERE the baseline re-anchors. It moves forward only after a round whose structured
PASS/FAIL receipt names the exact sorted done-to-actionable task-id delta, and it is computed,
never rescanned: `reviewBaselineAfterVerdict` (internal/loop/signoff.go) takes the previous baseline
plus the round's subjects, minus the reopened ids (they have left `99_done/`, so when their rework
re-enters it they show up in the next round's diff) and minus concurrent completions. Three wrong
placements that fail silently:

- Re-anchoring on the lost-verdict path: the untrusted round's whole subject set must be reviewed
  again; a moved baseline would diff it away and the re-run would review nothing.
- Re-anchoring from the PRE-review done set (the queue as it stood before the review box ran):
  reopened tasks are still in it, so their rework diffs to nothing and ships unreviewed.
- Re-anchoring over a CONCURRENT host completion: a parallel session may `coop tasks done` an
  unrelated task while the review box runs. The review's completion window tolerates it (the
  window records the review's exact subject ids; a host-receipted non-subject completion is
  concurrent activity, not the review's mutation — everything else still fails closed), and
  `FinishReview` returns those ids so `reviewBaselineAfterVerdict` excludes them too. Absorbing
  them into the baseline would ship a human-completed task with no review round ever seeing it.
  Final verify returns to signoff when it observes one. If the controller crashes first, startup
  replay returns the journal's concurrent ids and excludes them from the new run baseline.
  A non-subject that newly reached done WITHOUT a receipt (a folder moved by hand) is never
  accepted either, but under `writes: tasks` it does not fail the review: that box mounts the whole
  repository read-only, so a process outside the loop moved it. Under `writes: repo` the box's
  project services bind the real workspace, so the audit stays strict there (`QueueSealed`). `FinishReview` restores it to in progress with its notes
  and a log note saying so, and names it in `MovedOutside`; the verdict on the subjects stands.
  Before 2026-11-28 the review failed, its tasks stayed pending, and the note blamed the provider.
  A work box can move folders, so the same move there is still rejected as the box's. A changed
  non-subject archive and any move under a subject-free window (pre-flight, rebase) stay strict.

The live review audit names an edited archive separately from a new unleased completion. Besides
its subjects, it recognizes a task whose matching queue's baseline held a valid completion receipt.
Even appending to that task's log invalidates the snapshot. `auditReview` uses this baseline only
for the restore note and error: the loop still fails closed, clears stale completion evidence and
returns the task to in progress. Verify it is finished, close it again on the host with
`coop tasks done <id>` while no loop runs, then run `coop loop`. A new unleased move keeps its own
diagnostic. Crash-window replay below retains its separate recovery policy.

Accepted tasks now remain review debt across a graceful pause, hard process death, task limit, or
interrupted signoff/verification. The host writes a versioned pending record under task authority
before publishing the completion receipt. The record names its subject by queue, task id and archive
generation with its receipt, and keeps the workspace, branch, host-recorded run base, review
ladder/prompts/write policy, round and verification phase. Subject commits are found by trailer; `EndHead` records the run's upper
boundary when a completion is enrolled. Startup validates this bounded cohort before unrelated
work, resumes only those subjects, then continues the current
queue under a fresh cohort after the older debt settles. It never scans historical `99_done/`
entries to guess what needs review.

When several active cohorts remain, loading selects the oldest stored `CreatedAt` (cohort ID breaks
ties), leaving other contracts in `Deferred` without running their recovery or changing their
pending records. Records claiming the same cohort ID must still agree on the whole plan, which is
why `coop loop --reread-prompts` (a person at a terminal) swaps a stored prompt that does not fit a
box for the one in `.agent/loop.yaml` in memory, for one run, and never rewrites the records
(review-prompt-fits-one-argument.md).
`LoadPendingReviewCohort` pins every in-run reload to the selected contract, including after its
last subject clears. Both loop modes stop after that cohort and name the deferred tasks and the
next stored review-only command. Other-plan blocked records remain in `Parked`; they also stop
continuation into unrelated queue work and get separate decision guidance, without making the
selected review's verdict blocked. With no active plan selected, review-only still reports all
parked debt as waiting for a decision, while normal mode can work the queue. An ordinary run keeps
the full queue verdict even after its new review plan makes older parked debt belong to another
cohort; only a resumed review can use that distinction to narrow the verdict. Deferred rework stays
outside work selection, concurrent-completion subjects and the selected review's verdict.
Authority carries still include it: older rework or signing may update its audit authority to
preserve the same task through a shared history rewrite.

A review finds each subject's commit by its `Coop-Task` trailer, only in base..HEAD as git reads it:
the commits reachable from HEAD and not from the host-recorded run base. A box writes commit
messages, so a trailer the base already had never counts. The base need not stay an ancestor: the
recovery recipe for a commit that lost its folder move amends the run's start commit, and a signing
pass may re-sign it (requiring ancestry broke both in the scripted loop suite). Loading, enrolling,
starting a round and clearing a subject each require exactly one such commit. A dropped or
duplicated commit, a wrong branch, a changed queue or task generation, an archive mutation or a
malformed record keeps the debt and starts no reviewer. A missing or duplicated commit is a
`PendingReviewCommitsError`, which the CLI draws as a failure block naming the repair (restore one
commit, or drop the extra one or squash them, since it may be forged) and the command to run next;
for several it lists each one's short ID and author (control, direction, line-separator and invisible
characters shown as `?`), because only the person can tell a planted commit from their own.
After a rebase onto pulled work, those commits fall in the range too. Signing rewrites commit IDs
but keeps every trailer, so no signing pass has to report what it replaced.

One exception widens the search, and never for box work: a host-receipted completion whose trailer
is not in base..HEAD because the task was committed before the run, such as another session's
`coop tasks done` during a review or between boxes, or one the startup window replay finds.
Enrollment then takes the task's one commit in the whole branch and stores that commit's parent as
the subject's own `Base`, anchored the way `--review-task` anchors an import; zero or several such
commits refuse it. A box's own completion already passed the range check, so its commit is always in
range. Refusing this case failed the human's command and stopped the run, and after a controller
death the window replay failed at every start
(`TestProviderScriptedLoopPendingReviewTakesAHostCompletionFromBeforeTheRun`). Every new enrollment
needs its trailer on exactly one commit in the whole branch, as the box completion check already
demands: a box may plant a commit naming a task it does not hold (tolerated with a warning), and
binding that one would leave the human's own commit unreviewed
(`TestPendingReviewRefusesAHostCompletionBesideAPlantedCommit`). The signoff and verification change
block and diff add each anchored commit (`withEarlierReviewCommits`), so the reviewer sees what its
verdict accepts and a run that changed nothing else still verifies it instead of skipping a no-op.

A signoff verdict covers the content it reviewed, not just the trailer. Each round start stores as
`Reviewed` a count and SHA-256 digest of the identities (change tree, author, message; signing keeps
all three) of every commit in the subject's review range up to its resolved endpoint, the window a reviewer of the
run saw: audit rework adds its repair as a commit with no trailer, and an attempt that exits before
any range check can rewrite an untrailered commit on either side of the subject's own. Loading
sends a subject awaiting verification back to signoff when any of those commits changed,
disappeared or moved, and clearing does the same for any subject, instead of refusing; commits
added after the round are not covered. The loop's `requeueChangedReviews` then drops the task from
the review baseline so the next round reviews it again
(`TestPendingReviewVerdictCoversTheCommitsAfterTheTasksOwn`, `...TheRunBeforeTheTasksCommit`), and
that round keeps counting toward the round cap (`nextRoundAfterPending`): only a completion another
session landed restarts the count, or a rework that keeps changing an accepted task's window would
ping-pong forever. Each change is a diff against its parent, so the digest starts with the tree the
window's first commit applies to; without it, `git rebase --onto base~1 base` dropped the run's
start commit, changed HEAD's tree and still matched (`...TheTreeTheRunStartsFrom`). Every field is
length-prefixed: NUL separators once let two different histories share a fingerprint, since git
stores NUL in an author line (`TestPendingReviewDigestKeepsFieldsApart`); with the prefixes, unusual
author lines read like any other. The window must be linear, as audit authority already requires.
A window holding a merge commit can never be reviewed, and used to stop every later loop at
"record final-review round" (2026-11-21: a review left on 2026-11-05 met merge 0c6400a3). Before
each round, `tasks.HandOverUnreadableReviews` reopens such subjects into 50_blocked/ the way a
disputed review does (review audit record, `DisputedReceipt`, decision.md, log note) and retires
their records; the loop names them and reviews the rest. A task commit that is itself a merge
(no audit record can be captured) is blocked without authority and its record retired as a departed
one, so a capture failure cannot wedge the loop again.

New records bound their content window at `EndHead`, so a later merge does not enter the review.
The loop opens the active cohort's range before each worker, captures the observed end even after a
failed attempt, and pins it again after signing. All same-cohort subjects advance together, including
ones awaiting verification; clearing a later subject therefore cannot shrink the earlier ones' scope.
A writable reviewer opens the range too. If it changes HEAD, its fixes enter later verification;
if it changes nothing, the prior endpoints are restored, including an inherited open range.
A controller killed during work leaves the range open, never falsely frozen before unfinished work.

Legacy records without an end, or an endpoint no longer reachable after an external history rewrite,
keep the conservative current-HEAD window. They never review detached old content. Such a rewrite may
therefore make a later merge require a person again. Decision text identifies a merge inside a
recorded run only when endpoint resolution proves a common reachable recorded end; a fallback to
HEAD is unknown even if another subject recorded that same hash. Unblocking reworks the task; it does not grant an
exception for a merge inside the window. Signoff and verification change context use the same upper
boundary as the content digest. Live task bindings still reject dropped or duplicate commits.

A round captures one live HEAD for subject validation and endpoint resolution.
`BeginPendingReviewRound` returns that live HEAD; it refuses a subject outside the bounded window,
and the review refuses to start from a different checkout HEAD. Another session's box that moved HEAD between those reads
could otherwise get a verdict whose digest covers commits nobody reviewed
(`TestPendingReviewRoundReadsOneHead`, `TestReviewVerdictRefusesAHeadOtherThanTheRounds`). Loading
and clearing read their two histories from one commit too.
Without this, a later attempt that amended an accepted commit and exited nonzero (so no range check
ran), a rewrite across a Ctrl-C, or a host completion during a review let verification clear code
no reviewer saw (`TestPendingReviewRejectsArchiveAndHistoryMutation/history`, and end to end
`TestProviderScriptedLoopPendingReviewReviewsAChangedAcceptedCommitAgain`).
Version 1 records also pinned commit IDs. They are refused by name and left as they are (co:op
v12.1.0 read one without them and stored version 2). So is a task completion fingerprint with no
`tree_format`, from before the device left the tree digest.
Clearing only removes the record: a crash before that reviews the subject again, and
`coop loop --review-task <id>` on an already reviewed task asks for another review. Pre-ledger
archives remain unknown unless the operator names an exact receipt-valid task with `--review-task`.
Older builds also left `*.pending-review-reviewed.json`, `*.pending-review-signing.json` and
`*.pending-review-workspace` files in the registry; nothing reads them now.

A batch review may reopen several tasks whose commits depend on one another. Pending debt names
tasks, so one task's rework cannot invalidate a sibling's. Audit-reopen authority does record commit
IDs: accepted rework of one reopened task replays every commit after its own, and a signing pass
replaces unsigned ones. `CarryReopenedReviews` moves a sibling's authority to current history only
when it held at the old head and the sibling's commits, found again by trailer, still mean exactly
what was reviewed, the reworked task's own entry being the one allowed change. The loop calls it
after accepted rework, and every host signing pass calls `CarryReopenedReviewsAfterSigning` after
its compare-and-swap. Nothing is journaled: a stop between a signing swap and its carry leaves the
authority stale, and the next lease parks that task with recovery guidance. After a review or
verification phase transition, the loop reloads the cohort before more work.

If the controller stops after a reopened task's rework rewrote its commit but before completion, the
next load accepts that rework the way completion would (exact changed subject, complete descendant
replay, same raw parent) and moves the authority to it without spending the generation. It then
carries the other reopened tasks across that rework in the same load, because afterwards nothing
shows the rework any more.

When the review round cap parks a task, its `decision.md` describes that current cap and how many
other tasks were still actionable (a resumed review parks with unrelated work waiting, so it never
says the queue drained). A resolved decision from an earlier block is replaced rather than shown as
the action for a different block; prior reasoning belongs in the task log.

A round whose prompt does not fit one box argument runs in parts, one reviewer after another
(`reviewParts`, review-prompt-fits-one-argument.md). The round's subject list is fixed when the
round starts; a completion during the round is reviewed after it. Before each part,
`BeginPendingReviewRound` marks EVERY subject the round has not reviewed yet as started in this
round, not only the part's, and returns the HEAD that part reviews; the parts are split again from
those subjects at that HEAD, which a writable reviewer may have moved. Each part is a round on fewer
subjects: its receipt is validated against the part's IDs alone, so a reviewer reopens only its own
tasks, and it runs the reopen, clear or verify, cohort reload, audit drop and
`reviewBaselineAfterVerdict` steps for its own subjects. The round's outcome and its count toward
the cap are decided once, after the last part, over every task any part reopened: the reopen
summary prints once, the cap parks them all, and the work loop never runs between parts. A soft
stop is honored after a part's verdict is applied; a failed part stops the run with the earlier
parts' verdicts applied and the rest still pending.

On the next start, `pendingSignoffStartRound` also reports whether a `signoff_pending` subject was
started at the start round. Then the work loop is skipped until that round's remaining parts ran
(`finishStartedRound`), and the round's reopened set starts with the cohort's `reopened` subjects of
that round (`pendingReopenedInRound`). Reworked first, those tasks would be reviewed again within
the same round (rework keeps their `Round` with `RoundStarted` false) and get a round the cap never
counts; without the stored reopens, a resumed last part that reopens nothing reads as accepted and
the earlier reopens are never worked. The resumed run cannot tell how many parts the stopped run
had, so its banners say `Remaining part 1 of 2` and its prompts say the round started in an earlier
run. Final verification splits the same way, reading its change set again before each part. A
failed part leaves it and the later parts `verify_pending`, and the round's outcome is still
decided over what the parts that ran reopened: decided only on success, a completion another
session landed meanwhile sent the loop back to round 1 with those reopens, a round the cap never
counted. Only a stage whose every part was accepted clears `verificationFailed`. A task whose
accepted commit changed while a part ran goes back to its signoff before the later parts run. End
to end in `internal/cli/scripted_loop_review_parts_process_e2e_test.go`; the resume decision in
`TestPendingSignoffResumeFinishesARoundStoppedBetweenItsParts`.

A subject whose task sits in `50_blocked/` (parked by the cap, or blocked by its worker during
rework) keeps its pending record, but `LoadPendingReviews` returns it in `Parked`, outside the
cohort: no review can run on it until a person unblocks it. Counting it as an unsettled subject once
wedged every `coop loop` start ("Final review left N tasks to finish", no work done) until a human
answered the decision, and a parked record from an older plan would also have clashed with the next
run's cohort ("different stored review plans"). A resumed review whose remaining subjects are all
parked therefore continues with the queue under a fresh cohort; unblocking returns the task as a
reopened subject of its own plan. Authority carries (`PendingReviewCohort.IDs`) still include parked
subjects, so their audit authority follows rewrites while they wait
(`TestProviderScriptedLoopPendingReviewParkedAtTheCapLeavesTheQueueRunning`).

`coop loop --review-only` (`RunSpec.ReviewOnly`) is that resumed review without the queue after it.
The work loop already takes only reopened subjects while a review is resumed, and the one place
that ends resume mode is the block that restores the run's own settings once no subject is left, so
a review-only run skips that block and nothing else: the review path is the same code. A run that
gets past the nothing-pending exit always resumes a review, because an import or a recovered
completion is enrolled, or fails the run, before the work loop starts. Pre-flight is off for it,
since it only makes more work ready. That matters where no stored review is resumed (nothing
pending, only parked debt, or a `--review-task` import), which are the starts that would run it.
Its verdict (`printReviewOnlyVerdict`) cannot use the queue's counts, where an untouched todo task
reads as "left to finish" and exits 1. It counts only the review's tasks: the ones the run reviewed
or reworked (`completedThisRun`, which a review-only run never resets) and the ones a record still
names, parked ones included. With no subject at the start it needs no image, but parked debt still
exits 3 with the decision named, because `coop tasks done` keeps refusing over a parked subject and
"no review is pending" would send the reader back to the same refusal
(`TestReviewOnlySettlesThePendingReviewAndLeavesTheQueue`,
`TestReviewOnlyStopsForADecisionOnATaskItsReviewParked`,
`TestProviderScriptedLoopPendingReviewOnlySettlesAndStops`). `cmdLoop` gives that answer itself,
before the runtime check and the managed-base build, when `tasks.FinalReviewMayBePending` finds no
pending-review record for the workspace (parked ones count) and no completion window whose owner is
gone: such a window is the other way a start gets subjects (`recoveredReviewCompletions`), so "no
record" alone is not "nothing to review". A window its owner still holds is skipped, as the start
skips it, and any error reading leaves the answer to `Run`
(`TestLoopReviewOnlyWithNothingPendingStopsBeforeTheRuntime`).

When a normal run completes work and only foreign reservations remain, `reviewingReservedQueue`
keeps its final review on this same path: signoff can request worker checks and rework, then final
verification runs as configured. Only reopened subjects remain eligible for work, even if another
agent releases its reservation meanwhile. The closing review verdict excludes the named reserved
tasks; it never claims the whole queue passed. An empty run, a custom work command, or an unavailable
scoped reopen still exits unfinished. A reached task limit keeps its explicit pause; an unreached
limit does not suppress this review.

A subject that left the archive with NO active review authority can never resume: the completion
fingerprint binds ctime, so even a host note appended to its archived log.md breaks the match, and
the review audit restores such a subject to in_progress ("the archive changed during the review",
naming the folder). That restore grants review authority itself when the host's records prove the
commit it accepted is still HEAD ([[canonical-fork-task-authority]], `changedArchiveCompletionReopen`),
and such a subject keeps its review as reopened. Mid-run loads (`LoadPendingReviews`) still refuse it. The loop start uses
`RecoverPendingReviews` instead: under the task's lease authority it drops that record, returns an
unclaimed in-progress task to todo with a log line (a claimed, todo or blocked task keeps its place)
and lists it in `Dropped`, which the loop prints as one "Final review could not resume" notice
before resuming the rest of the cohort. A fork's candidate review keeps the strict load
(`TestProviderScriptedLoopPendingReviewDropsASubjectThatLeftTheArchive`). An unblock that stopped
partway (a pending, non-authorizing audit record) is not "no authority": its debt stays and the
refusal names `coop tasks unblock <id>`, the host command that finishes it.

Completed between audits add a second, separate run-scoped handoff: `auditEvidenceStore` keeps only
receipt-consistent per-task summaries, caps their prompt size, and drops them when signoff reopens a
task. The receipt verdict is host-bound; gate and finding text is reviewer-reported context only, so
signoff still independently inspects the task and the worker-reported gate results; it runs no
checks itself and reopens a task to request one.

Work windows use a related but deliberately distinct rule. They journal the exact assigned task id.
When another baseline archive leaves `99_done/`, it is tolerated only if its host-only departure
record contains the exact nonce from that window's baseline completion receipt. `coop tasks claim`
creates that record under the task authority flock before clearing the receipt; raw folder moves,
stale or forged nonce records, missing receipts, duplicate assigned ids, and the assigned subject
itself all fail closed. The same journal fields drive crash replay, so an interrupted work stage gets
the live-stage verdict rather than a broader recovery exception.

Human deletion is the explicit exception to the missing-folder fail-closed rule. Completion-window
creation holds the index lock across its DONE snapshot and journal registration; every confirmed
CLI task deletion takes that same index lock first, then the task's persistent authority flock.
While both remain held, deletion removes the id from every completion-window policy field, clears
the receipt plus auxiliary records, and removes the folder. A live authority flock refuses deletion
without partially purging the journal. A free flock from a killed controller permits cleanup, but
its inode remains so later claimants cannot bypass the lock through a new file. Box-side or manual
folder deletion still has no such authority and remains a hard audit failure. A subject-scoped
review keeps that scope in a separate journal bit when deletion removes its final subject id; this
distinguishes it from an intentionally subject-free preflight/verify window, so later host-valid
completions still replay as concurrent activity.

Startup recovery must also distinguish a task newly entering `99_done/` from metadata changes to a
task already present in the durable window baseline. It locks every changed task's host completion
authority, then classifies all overlapping windows from the locked receipt generation. An
unreceipted arrival was never an accepted archive and is restored even if a later window observed
more provider-written metadata. A host-receipted arrival does not hide a later same-generation
baseline mutation: that archive remains done and its stale authority is cleared. A fresh receipt
can supersede a crash-persisted marker or an uncertain busy baseline unless another baseline
already carries the same generation and proves a later mutation. Recovery re-fingerprints locked
tasks before classification and retries if provider-written metadata changed during lock handoff.

Before changing lifecycle state, recovery persists per-window mutation markers and the ids of
baseline tasks it will restore. Those records are the crash boundary: a cleared nonce cannot be
reinterpreted as a new completion, and a reboot between overlapping-window retirements cannot
misreport recovery's own done-to-actionable move. Task authority stays locked through receipt
clearing, lifecycle repair, and journal retirement. Deterministic stale windows are consumed, one
actionable integrity error names mutated archives, and the next startup is clean.

Related: [[task-state-is-the-folder]].

## Changelog
- 2026-12-14 — a subject restored for a changed archive can carry review authority and keep its
  review (task 2026-12-14-give-the-second-review-restore-path-the-interrup).
- 2026-12-12 — a pending review's stored prompt that does not fit is swapped for loop.yaml's in
  memory for one run, at a person's `--reread-prompts`; records are never rewritten (task
  2026-12-11-give-a-pending-final-review-whose-instructions-a).
- 2026-12-11 — a round that does not fit one prompt runs in parts: every unreviewed subject marked
  started before each part, a receipt per part, one outcome per round, and a resumed run finishes a
  started round before working its reopens; verification decides the round even after a failed
  part (task 2026-11-27-review-a-cohort-too-large-for-one-prompt-in-seve).
- 2026-11-29 — reserved-only queues no longer bypass a completed batch's signoff; scoped rework
  and the review verdict preserve foreign reservations and review failure status.
- 2026-11-29 — audit rework preserves endpoint provenance in merge decisions; mixed legacy and
  unreachable endpoints cannot borrow a sibling's current-HEAD hash as proof of a recorded run.
- 2026-11-29 — record the run end, checkpoint worker and writable-review attempts, and bound signoff
  and verification context; later merges no longer block a saved straight run. Legacy and rewritten
  endpoints retain the conservative open window.
- 2026-11-29 — broad-gate rework: preserved the ordinary queue verdict beside older parked review
  debt; the scripted parked-at-cap restart regression catches fresh-plan misclassification.
- 2026-11-29 — host audit rework: other-plan parked debt participates in cohort stopping and reporting,
  but not the selected verdict; preserved all-parked startup semantics and pending-record identity.
- 2026-11-29 — oldest-cohort recovery, pinned reloads and deferred records; verified both loop modes,
  independent subsequent review, reopened/prepared deferral, timestamp ties and conflicting plans.
- 2026-11-29 — live review diagnostics distinguish receipted baseline archive edits outside the
  subject set from new unleased moves; checked auditReview and focused restoration regressions.
- 2026-11-28 — a task moved to done by hand while a review with subjects runs goes back to in
  progress with a note naming an outside process, and the review keeps its result (task
  2026-11-28-name-an-outside-process-not-the-review-when-a-ta).
- 2026-11-28 — `coop loop --review-only` with nothing pending answers in `cmdLoop`, before the
  runtime and the image (task 2026-11-28-let-coop-loop-review-only-stop-before-the-runtim).
- 2026-11-28 — `coop loop --review-only` settles the resumed review and stops; its verdict counts
  the review's tasks alone (task 2026-11-28-add-coop-loop-review-only-to-settle-a-pending-fi).
- 2026-11-21 — a review window holding a merge hands its subjects to a person and retires the
  review instead of failing every later loop (task
  2026-11-21-let-a-loop-finish-or-retire-a-final-review-whose).
- 2026-11-05 — a subject that left the archive without review authority no longer stops every loop
  start: the start drops its record and returns it to the queue; the review audit names a changed
  archive folder instead of calling it an unleased move (task
  2026-11-05-keep-the-loop-running-when-a-review-subject-left).
- 2026-11-05 — blocked subjects are parked outside the cohort; a resumed review that parked its
  last subjects goes on with the queue; the cap decision counts the other actionable tasks (task
  2026-11-05-keep-working-the-queue-after-a-resumed-final-rev).
- 2026-11-04 — version 1 pending reviews and format-0 completion fingerprints are refused by name
  instead of converted (task 2026-11-04-drop-the-old-fork-and-task-record-readers).
- 2026-10-18 — a round reads its subjects, window and change set from one commit and the review
  must start there (task 2026-10-17-read-a-pending-review-s-subjects-and-window-from).
- 2026-10-17 — the baseline is no longer a POST-review rescan: `reviewBaselineAfterVerdict` computes
  it from the prior baseline and the round's subjects, minus reopened and concurrent ids; the gone
  `soSnap` local (a0946fa2) is now described rather than named, and "two wrong placements" counts
  the three listed. Verified against internal/loop/signoff.go and internal/loop/loop.go.
- 2026-10-17 — the several-commit listing shows every character `safetext.Hidden` names as `?`
  (direction overrides, line separators and invisible characters too, not only controls).
- 2026-10-17 — fourth review: the digest starts with the tree the window starts from, a requeued
  task keeps counting toward the round cap, and the control-character refusal is gone (length
  prefixes suffice; the refusal's listing still escapes authors).
- 2026-10-17 — third review: the verdict window starts at the subject's review base (the whole run,
  not just from its commit), its digest length-prefixes every field and refuses control characters
  in author lines, and a several-commit refusal lists each commit's short ID and author.
- 2026-10-17 — second review: a verdict covers every commit from the subject's to HEAD at round
  start (untrailered audit repairs included); new enrollment needs the trailer on one commit in the
  whole branch; version 1 records from before their run base are anchored on load; anchored commits
  join the review's change block and diff.
- 2026-10-17 — review fixes: a host-receipted completion committed before the run is anchored at
  its one commit in the branch (the human's `coop tasks done` and window replay no longer fail),
  and a round stores the reviewed content identity so verification never clears a commit that
  changed after signoff; the found-N refusal is a drawn failure block. Verified against
  pending_review.go, loop.go, cli.go and their unit and scripted tests.
- 2026-10-16 — pending records hold no commit IDs (version 2, version 1 still read): a review finds
  each subject's commit by trailer between the host-recorded base and HEAD and needs exactly one.
  Deleted the signing journal, workspace marker, reviewed-generation tombstones and pending-binding
  rebinds; a reopened sibling's audit authority is carried after accepted rework, after rework a
  stopped controller left, and after every signing pass (task
  2026-10-15-find-a-task-s-commits-by-its-coop-task-trailer-i). Verified against pending_review.go,
  loop.go, sign.go and their tests.
- 2026-10-15 — signoff never runs the gate itself: it inspects worker-reported results and reopens a
  task to request a check (corrected while making loop.yaml request `make check` once per run).
- 2026-09-14 — documented cohort-wide pending and audit-authority rebinding across an older task
  repair and the following host signing rewrite, plus mandatory reload after review phase changes;
  added the audit-authorized crash boundary after live Emisar rework exposed it. Verified against
  the loop call sites and focused sibling, signing, two-phase startup recovery, and current review
  cap decision tests.
- 2026-09-13 — replaced the process-local crash tradeoff with exact host-private pending cohorts,
  signing-rewrite recovery, reviewed-generation tombstones and explicit bounded legacy import.
- 2026-08-10 — sources repointed: `completionwindow.go`/`taskcmd.go` moved to
  `internal/tasks/completion.go`/`internal/tasks/cmd.go` (the 2026-08 tasks/lease/completion-audit
  extraction); `finishReview` is now exported `tasks.FinishReview`. Facts unchanged.
- 2026-07-26 — documented authority-locked startup classification, overlapping-window precedence,
  and durable mutation/recovered-departure markers for crash-safe recovery.
- 2026-07-26 — documented CLI-authoritative task deletion and live-lease refusal; verified against
  `internal/cli/taskcmd.go` and the completion-window restart fixture.
- 2026-07-26 — documented nonce-bound concurrent host reopens in work completion windows; verified
  against `internal/cli/completionwindow.go`, `internal/cli/controller.go`, and the scripted loop
  process fixture.
- 2026-07-25 — review completion windows became subject-scoped (parallel human `coop tasks done`
  no longer kills the run); documented the concurrent-completion baseline exclusion.
- 2026-07-14 — documented the bounded audit-evidence handoff and rechecked its replacement/drop
  semantics against `internal/cli/commands.go` and `internal/cli/loopchanges.go`.
- 2026-07-14 — updated the receipt contract from a count to an exact verdict + task-id delta and
  re-verified the baseline placement against `internal/cli/commands.go`.
- 2026-07-13 — created with the run-scoped signoff change (verified against loop()'s round logic in internal/cli/commands.go).
- 2026-08-10 — sources repointed for the loop-engine extraction: the round logic is now
  `internal/loop/loop.go` and the baseline/subject bookkeeping (`newlyFinished`, `doneTaskDirs`,
  `reviewBaselineAfterVerdict`) is `internal/loop/signoff.go`; `loopchanges.go` → `changes.go`.
  Re-verified the baseline placement — it still re-anchors only on a receipt-consistent round.
