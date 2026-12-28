---
name: loop-range-rejects-outside-commits
description: any commit landing while an iteration runs joins its range; it only rejects that iteration's completion when its Coop-Task trailer names a task this iteration's authority could touch — an untouched one is tolerated and journaled instead. The per-worktree ref-authority lock closes the narrower race where HEAD moves between a validated headAfter and much-later authority consumption
subsystem: loop
sources: [internal/tasks/audit.go, internal/tasks/wait.go, internal/tasks/refauthority.go, internal/tasks/queue.go, internal/tasks/pending_review.go, internal/tasks/completion_record.go, internal/tasks/session_claim.go, internal/taskmcp/taskmcp.go, internal/taskmcp/tools.go, internal/loop/loop.go, internal/loop/completion.go, internal/loop/lock.go, internal/cli/sign.go, internal/forkctl/merge.go, internal/forkctl/land.go, internal/forkctl/isolated_land.go, internal/tasks/lease.go, internal/tasks/completion.go, internal/config/private.go, internal/cli/scripted_loop_host_completion_process_e2e_test.go]
updated: 2026-12-28
---
`coop loop` validates a completion over the commits between the iteration's starting HEAD and the
proposed HEAD. That range is a *time* window on one branch, not a set of commits the agent authored
— so **anything committed to the repo while an iteration is running joins it**, including work done
by a human or another agent on the host.

`unbindableTasks` rejects the whole completion when an in-range commit carries a `Coop-Task` trailer
for a task outside the finished set (the `!allowed[id] && inRange` guard) — but only when that foreign
id names a task this iteration's authority consumption could actually touch: the finished set itself,
the leased task id, the audit-reopen record's task, any task whose queue state this same completion
window observed change (`windows.AuditDoneCandidates`/`windows.Departures()`), or any task ALREADY
archived before the box ever ran (`windows.BaselineDoneIDs()`, the completion window's baseline
snapshot — captured at the very start of `runIterationWithMode`, so it is queue state the box could not have
influenced either). A new arrival with exact host-close proof is excluded by
`ConcurrentHostCompletions`, as described below. All of it is host-side knowledge the box cannot influence — never anything the box
itself could write, like a commit author or timestamp. That is deliberate: it stops an iteration from
smuggling in a binding it does not own — completing a second task, reopening an archived one while
leased for only one, or forging an EXTRA commit for a task that's already done and was never touched
at all. That last case is easy to miss: an archived task's history is meant to be *closed*, so it stays
protected even when its folder never moves during the iteration — corrupting a closed record needs no
folder move, only a trailer. A foreign binding that instead REWRITES a task's already-landed commit
(its old sha falls out of the reachable set between base and head) rejects too, unconditionally,
regardless of touched: that can only happen via a rebase or amend that reparents another task's
history, i.e. altering content it doesn't own without ever moving that task's queue folder. Anything
else — a binding for a task this iteration never leased, finished, reopened, moved, or that was ever
archived — is tolerated: `ReportToleratedForeignBindings` warns live (`ui.Warn`) and journals a note to
the named task's own `log.md` instead of rejecting, and that task's own reachable-binding count already
refuses to let its real next completion silently ride on a binding it did not itself just create.

Observed 2026-08-01: a host-side commit landed during a running iteration for a task that iteration
never touched, and the agent's finished, committed, 32-minute task was rejected with "the new commit
range and reachable HEAD each need exactly one commit with one parseable `Coop-Task: <id>` trailer per
task". The task's own commit was HEAD and its trailer parsed correctly — the rejection came entirely
from the foreign, untouched binding. That exact shape — a binding for a task this queue never tracked,
or a live task nobody leased or moved — is now tolerated instead of destroying the completion (fixed
2026-08-09; the regression is pinned by `TestUnbindableTasksTouchedSetNarrowsForeignBindings` in
`internal/tasks/audit_test.go`, which cannot pass against the pre-narrowing signature). An ALREADY-ARCHIVED
task's binding is a narrower exception that still rejects — proven end to end by
`TestProviderScriptedLoopReviewProcess/worker_cannot_forge_review_authority_for_an_archived_task`
(`scripted_loop_review_process_e2e_test.go`), which caught a first cut of this fix that forgot
`baselineDoneIDs` and tolerated a forged archived-task binding it should have rejected.

**Every attempt is checked, not only a completing one.** The same refusal runs at the end of every
ordinary work attempt (`tasks.AttemptBindingsRefused`, called in `internal/loop/loop.go` right after
the completion window audit), whether or not the attempt completed its task; the assigned task's own
trailers pass there, and their count stays the completion check's job. Without it a box could forge
or rewrite a binding in an attempt that then fails, and every later attempt's range would start
above that commit. A refused attempt stops the run with the same "Task completion rejected" text,
after returning the task to in progress (from done or blocked) with the rejection note.

**A wait cannot hide a late commit.** `tasks_wait` refuses a task with a binding, and the loop's
`WaitBase` hook records the commit the wait starts from before the task moves; the worker can still
commit after the tool returns. After the worker exits, `checkTaskWait` judges only what came after
that commit. One binding a task this attempt never touched is another session's and passes, as
everywhere in this card; anything else refuses the wait, and so does a binding for the waiting task
anywhere, a rewrite of the wait's base, or history co:op cannot read. Commits before the wait are the
ordinary binding check's, since people and other agents commit in this checkout while loops run.
That check runs first and its sentences join the refusal, so a forged binding is named. A task
handed back without the tool is checked from the attempt's start. All of this runs before retry
handling, failed attempts and background handoffs included. The box can write the queue, so a queue
co:op cannot read stops the run instead of reading as "no wait", and a failed completion scan takes
the wait back. `RestoreRejectedWait` returns the task to in progress, clears `waits_on`, keeps its
commits, `tmp/` and the worker's own resume step, and logs why.

**The refusal names what broke it.** `touched` maps each id to why it counts (`touchedTasks` in
`internal/loop/completion.go`: moved to done during this attempt, already done before it started,
under review rework, the attempt's own task), and `scanTaskBindings` walks the whole range, writing
one sentence per offending commit — its short id, the task ids it carries (escaped and cut, since a
box writes trailers) and the reason — capped at five plus a count. A count failure is explained by
`tasks.UnbindableTaskProblems` (no new commit, an older binding plus a new one, several new ones).
The failure box, the `RestoreQueuedCompletion` log note and the in-box `tasks_complete` refusal all
quote them, so the next attempt does not mistake another task's commit for its own mistake.

**Fold advice never rewrites a published commit.** A task bound before this attempt, with no binding
in it, is told to fold its rework into the bound commit: `git reset --soft <bound>`, then exactly
`git commit --amend --no-edit --only -- <changed paths>` (the in-box refusal, `boundReworkRecovery`,
and `countProblem` name the same form; a bare `--amend` sweeps unrelated staged files in), and to
block if another task's commit sits after it. Both first ask `tasks.BoundCommitPublished`: a commit
a remote-tracking ref reaches (in a fork's clone, `origin/*` is the parent's branches at creation or
the last merge) is shared history, so the advice is to block the task for a person instead; git
failing to answer counts as published. That check picks advice only. What the completion check
accepts is unchanged, and the box can delete its remote refs, which only earns it advice it could
ignore anyway.

**A concurrent host close needs proof beyond a receipt.** A loop box's `tasks_complete` on another,
unclaimed task runs `CompleteBoxTask` → `completeTrustedTask`, the same completion helper as
`coop tasks done`. Only the host entry (`!completionOptions.claimed`) sets the private lease's
`hostCommit`: the sole task binding from the raw commit graph. Both receipt writers preserve it,
including the prepared → receipt → active pending-review path. Old receipts and box closes leave
it empty. `ConcurrentHostCompletions` requires a new arrival, a valid receipt, an unambiguous ID,
and exactly that binding still reachable at the audited head. The raw walk cannot be truncated by
a planted shallow or graft file. Missing proof, an extra binding or a rewrite within the same
attempt grants no exception; baseline archives and the leased/reopened task remain protected.
The work and wait checks use the same filtered touched set. The loop names accepted host closes
once at the terminal and in its own task's log, leaving the other task's archive and review
fingerprint intact. A later host signing rewrite also fails this exact-commit comparison.

Observed 2026-11-28: an outside session committed and closed its task while a loop worker called
`tasks_wait`; the wait was rejected solely because that other task moved to done. The scripted
`TestProviderScriptedLoopAcceptsConcurrentHostCompletion` reproduces the outside close during work,
and wait tests cover both sides of the tool call. A receipt alone remains insufficient: otherwise
a box could plant a binding and close the other task itself. One commit with two
`Coop-Task` trailers (the 2026-11-05 incident's `d47340b0`) is refused before `touched` is consulted,
so no provenance rule would have saved that completion. The run's
recorded base (`loopStartHead`) also counts as a base for rewrites, so a binding dropped or rewritten
below the attempt's start, outside any checked attempt, still refuses a trailer that replaces it.
Audit rework (a lease holding host audit-reopen authority) gets the same check. Only a rewrite of
its task's commit, which an ordinary record allows, may replace the bindings of the commits after it
by replaying them, and semantic replay checks that (`TestAuditReworkRejectionNamesAForgedBinding`,
`TestAuditReworkAttemptBindingsAreChecked`). `TestProviderScriptedLoopPendingReviewRejectsAForgerThatFailsFirst`
proves it end to end: the forging attempt fails, and the loop stops there instead of retrying above
the forged commit.

Pending final review reads trailers under the same rule: it finds a subject's commit only between
the run base the host recorded and HEAD, and needs exactly one there, so a trailer in older history
never counts and a forged second one in range keeps the review from starting
([[signoff-scope-is-run-anchored]]). The one exception is a host-receipted completion, never box
work, whose task was committed before the run: it is anchored just before its single commit in the
whole branch. Any new enrollment needs the trailer on exactly one commit in the whole branch, like
the box completion check's reachable count: a commit a box planted for a task it does not hold is
tolerated here with a warning, and binding it would leave the human's own commit unreviewed. An
iteration that forges one and completes its own task is already rejected by the check above,
because the pending subject was archived before it ran.
`TestProviderScriptedLoopPendingReviewRejectsAForgedSubjectCommit` proves both halves end to end:
the forging iteration is rejected, and the next loop counts two commits and starts no reviewer.

**A host close accepts several bindings only when no review can lose by them.** A review reopen
needs exactly one reachable binding for its subject. It needs nothing of the tasks committed after
its subject: when one of them is bound several times, the exact replay (`CaptureAuditReopen`)
refuses and `captureReviewReopen` pins the subject's commit alone and sets every later commit aside.
So follow-up commits carrying the trailer harm nothing, and agents make them naturally
(2026-11-20: three pushed, deployed commits ended with "needs you to run --force").
`completeTrustedTask` (`coop tasks done`, and a box's `tasks_complete` on another task) asks
`extraBindingsRisk` and refuses with `ExtraBindingsError` (its `Why` names the case) only while:
a loop runs over the checkout holding the queue (`HoldLoopRun`, held by `loop.Control.Run` for the
whole run on its checkout folder, so every queue, subprojects and not-yet-created ones included, is
covered: the final review takes every task closed during the run as a subject via the done-folder
diff and `EnrollExistingPendingReviews` refuses two bindings, and per-iteration completion windows
leave gaps between iterations), a live final-review window exists (a loop from a build before the
lock), a stopped loop left a final review's window (the next start's
`ReconcileCompletionWindowsWithActivity` would enroll the close), or the task is a pending
final-review subject (matched by id, so a same-id task in another queue counts).

**A review waiting on an earlier task does not hold the close back** (2026-11-28; until then a
close was refused when one of the task's commits followed a pending subject's commit, first on any
line and from 2026-11-21 only with no merge between). That refusal protected nothing. The reopen
of the earlier task reads Git alone (`rawTaskBindings`), never the later task's folder, so the
commits decide what it can do and the close decides nothing. With the later task bound several
times the reopen pins the subject's commit and sets the later commits aside, and the rework is a
re-close without a commit or one unbound repair, never a rewrite
(`TestReviewReopensATaskWhoseRecordMoved`, `TestClosingALaterTaskLeavesAnEarlierReviewAsItWas`). A
subject reopened before those commits landed holds a record that no longer matches HEAD, closed or
not, and a person's unblock moves it past them. That includes a record that lists the later task's
first commit: the unblock then pins the subject's commit alone and sets every later commit aside
(`subjectAloneAuditReopen`, `TestUnblockSetsAsideALaterTaskBoundAgain`); until 2026-11-28 it
refused, and no command but a history rewrite moved the subject on. The closed task is in the done folder before the
next loop starts, so that loop's review never takes it. What the refusal cost: in emisar a finished,
released task sat in progress for 18 days, because the earlier task was parked at the review round
cap and a loop leaves a parked subject parked, so the refusal never cleared. The close now names
each such earlier task in log.md, at the terminal and in a box's `tasks_complete` answer
(`ExtraBindingsError.Earlier`, `earlierReviews`, the first result of `CompleteBoxTask`), worded for
where its review stands: still waiting, sent back for more work (the record's phase), or blocked for
a person (its folder in 50_blocked/). Any fix is a new commit on top or closing it again without a
new commit, never a rewrite. A forced close of a task that counts as a pending subject itself names
them too. Those close notes (`boundCloseNote`, `uncountedCloseNote`) are among co:op's own
(`coopLogNotes`), so a task reopened after one still needs its worker's entry before it closes
again. A box's close takes the same rule. `tasks.ExtraBindings`, the loop's startup report, names
a task that is not done yet and a done task a review names, and no longer a closed task whose
commits follow a subject's, which it would have named at every start. A refusal that sends a person
to settle a review names the command the review's own loop recorded
(`PendingReviewPlan.ReviewOnlyCommand`: its `Continue` plus `--review-only`, falling back to
`coop loop --review-only` only for a plan without one), since a bare `coop loop` needs a default
agent and reads only the default queues.

The run lock is keyed on a folder's device and inode, so a symlink or a
letter-case spelling on a case-insensitive volume meets the same lock. The close takes it shared
on the queue folder and on every folder above it (`lockLoopRunsAbove`), so it meets the loop of
whichever checkout holds the queue (a fork's queue closed from its parent meets the fork loop) and
nothing a box can write inside the checkout, such as a planted `.git`, picks the folder. A loop over
an enclosing checkout (a dotfiles repository in the home folder) refuses such closes too; that is
only a refusal. Which earlier tasks the close names comes from the parent links of the raw commit
walk (`rawTaskHistory.descendsFromAny`), never `git merge-base`: co:op's Git view links `shallow` to
the real Git dir, so a box could plant a shallow file that makes Git answer "not an ancestor" and
hide one, and a commit the walk did not read counts as a descendant. When the walk itself fails or
passes its bounds (100,000 commits, 200,000 parent edges, 128 MB, or an unreadable object; a box can cause
it), a box's close is refused with advice to block the task for a person, while a host close goes
through as before, since closing must not get stuck on a large or shallow repository, and log.md
says the commits were not counted (`uncountedCloseNote`). A live ordinary window without the run
lock is another close finishing (every close opens one): the close waits up to `windowBusyWait`,
then says "another completion is in progress; run the same command again", never "wait for the
loop". Anything else it cannot read refuses: the window index, the claim, a record of this queue
that does not decode, or one claiming this workspace that does not validate
(`pendingReviewSubjects`, a listing of the whole lease registry, about 0.2 s at 93,000 entries,
done only for a task with several commits; other queues' unreadable records are skipped, as a
loop's start skips them). A run lock co:op cannot probe is an error even `--force` does not pass.
The close holds the run locks shared until it is done, so a loop cannot start between check and
move; the loop tries for its lock for `loopRunWait`, then refuses instead of hanging. Not handled,
being a denial only: a box rotating parallel multi-bound closes could keep the shared side held and
stop a loop from starting within that wait. A box (`CompleteBoxTask`, `completionOptions.claimed`)
closes such a task only under its own session claim, and a loop box always meets its own loop's
lock. Accepted, log.md names the commits (`boundCloseNote`, or the forced note when --force waived
the checklist), and `ExtraBindings` leaves the archived task out of a later loop's report unless a
review names it; `--review-task` on it still fails, as it must. Blocking it clears the receipt, so
the next close is judged again. A person's `coop tasks done --force` waives every case but a
running loop (`errLoopRunning`). A fork loop holds the lock per pass, not across passes: each
pass's final review diffs against its own start, so a close between passes is in the next pass's
baseline, and the rebase pass has no queue. The loop's own completion (exactly one binding in the
attempt's range), fork landing and `--from-fork` are unchanged. `coop tasks claim` and
`coop tasks unblock` name an existing binding (`boundTaskNote`): closing it yourself takes further
commits with the trailer, while a loop binds one commit per task, so work a loop will finish names
the task in its body instead. A claim of a task a final review reopened says the review's rule in
place of that advice (`ReopenedClaimNote`, which a box's `tasks_claim` answer carries too): one
repair commit without the trailer, or a close with no commit, since a commit carrying the trailer
strands the task until it is rewritten. On the host, a record co:op cannot read adds nothing to the
claim. A box's claim refuses such a record already.


Outside sessions and a loop share the checkout. Each must claim its own task, preserve the other's
edits and stage only owned paths or hunks. A host close with the proof above can coexist with the
loop; a binding for a task the attempt leases, finishes or reopens still fails the same checks.
Stopping a loop mid-attempt can leave a commit without its folder move; see
[[loop-resume-never-rewrites-history]].

## The worst source of a foreign commit is a second loop

A human committing mid-iteration is the obvious case; the expensive one is **two `coop loop`
processes sharing a checkout**. Each works a *different* task, so the per-task lease
(`TryTaskLease`, `internal/tasks/lease.go`) never fires — it only stops two loops claiming the SAME task. Both commit,
each one's range then contains the other's `Coop-Task` binding, and **both** completions are
rejected. Observed 2026-08-03: `7769ead7` (10:21:41) and `33cb8a41` (10:27:05), two different
tasks, both rejected and reopened after they were finished.

`lockLoopCheckout` (`internal/loop/lock.go`) now makes this impossible: `loop.Control.Run` takes an
exclusive flock per checkout before touching any queue state, so the second loop fails fast and
names the holding pid. It is keyed on the **resolved worktree path**, never the repo name — each
direct fork hands its loop its own `ws`, so concurrent forks keep separate locks and stay parallel.
Serializing parallel forks would defeat them; isolate the state instead.

Recovery is cheap and does not need history surgery: the rejected task is restored to
`10_in_progress/` with its commit still in history, the loop's startup now warns that its commit is
already reachable (with the depth), and the next iteration resumes it — amending in place while that
commit is still HEAD.

## The parallel-controller contract: ref authority is a SEPARATE, short lock

`lockLoopCheckout` stops two loops from sharing a checkout at all, so it can't be the fix for a
narrower race one loop already has internally: `headAfter := gitOut(repo, "rev-parse", "HEAD")` is
read once an iteration's box exits, the completion is validated over `iterHead..headAfter`, and then
— several filesystem operations later — task authority is actually CONSUMED for it: the completion is
finalized, its receipt is written, and (for host-authorized rework) the single-use audit-reopen record
is removed. Nothing serialized the ref across that gap. An interactive `coop run`, a host-side signing
rewrite, `coop fork merge` landing onto the same parent, or a human commit can all move `HEAD` in that
window — none of them go through `lockLoopCheckout` (only another `coop loop` does) — so a reviewed
generation could be consumed while unvalidated history was already current. The invariant this closes:
**authority is consumed only over history that was validated; when that can't be proven, refuse.**

The fix is `LockRefAuthority` (`internal/tasks/refauthority.go`), keyed and located exactly like
`lockLoopCheckout` (the resolved worktree path, `$ConfigDir/.locks/ref-<sha>.lock`, never the repo
name — parallel forks stay parallel). It is held ONLY across the validate→finalize→consume window,
never the box run — holding it for a whole iteration would serialize parallel forks and defeat them,
exactly the property `lockLoopCheckout`'s own per-worktree keying protects. `EnterRefAuthorityWindow`
acquires it and, as the FIRST action inside, re-reads `HEAD` and compares it against the `headAfter` validation already
trusted: a mismatch (or an unreadable HEAD) fails closed before anything is consumed — no receipt, no
audit-reopen generation removed, the task restored to `10_in_progress/` with its commit intact, exactly
as this card's ordinary foreign-commit case resumes.

Because the box run itself is deliberately excluded, EVERY host-side path that mutates the SAME
worktree's ref outside a box has to take this same lock, or it could land inside another controller's
window and make it refuse work that was actually fine (coop tripping its own compare-and-swap):
`signUnpushed`'s `update-ref` (the loop's per-cycle signing sweep, `coop sign`, and a `coop run`
session's exit-time signing all funnel through it), `(*Control).FastForwardParent`'s `merge --ff-only` (`coop
fork merge` landing onto the parent — the fork's OWN rebase stays unlocked, since that happens in the
fork's isolated worktree, a different lock key entirely), the fork land's approved phase
(`internal/forkctl/land.go`) and the isolated land (`internal/forkctl/isolated_land.go`), and the host-authorized completion of
audit-reopened work reached via `coop tasks done` and fork-merge's queue reconciliation
(`CompleteTrustedTask`'s reopened branch has the identical read-`HEAD`-then-consume-later shape as the
loop's own completion, just driven by a human instead of a box). Like `lockLoopCheckout`, it is a
plain flock through `config.(*Config).TryLock` (`$ConfigDir/.locks/ref-<sha>.lock`): nothing unlinks
`.locks` files, so the inode the name answers is the one every controller contends for.

`internal/sessionsvc` (the ACP `coop run` session engine) was audited for the same shape but is
out of scope here: it lands work through its own isolated per-session forkspace workspace, never the
shared parent checkout this lock protects — the same reason a fork's own rebase doesn't need it. If a
future change gives it a land-onto-parent step, that step needs this same lock; it currently has none.

See [[task-authority-model]] for the four-authority map and workflow-specific lock ordering. The
loop holds its iteration lease before entering the short ref window; host completion takes ref
authority before attempting task-completion authority.

## Changelog
- 2026-12-28 — the helper that lists a queue's pending reviews is `pendingReviewSubjects`.
- 2026-11-28 — host-only exact-commit receipt proof lets work and waits accept another session's
  close; box receipts, archived tasks, extra bindings and rewrites retain refusal. The notice goes
  on the current task, preserving the host task's review fingerprint.
- 2026-11-28 — a claim outside a loop, host or box, now tells the agent how a task a final review
  reopened takes its fix; before, the bound-task advice invited the trailer commit that strands it,
  and so did AGENTS.md (task 2026-11-28-tell-an-agent-that-claims-a-reopened-task-to-com).
- 2026-11-28 — corrected "a person's unblock moves it past them": for a subject whose record lists
  the later task's one commit it refused, and the subject was stranded. The unblock now sets the
  later commits aside (task 2026-11-28-check-whether-a-reopened-task-can-be-stranded-by).
- 2026-11-28 — review fixes for the change below: the close notes count as co:op's own in log.md,
  a box's `tasks_complete` answer carries the earlier-review sentences, a forced close of a pending
  subject names the earlier tasks too, the sentences say whether the earlier task waits, was sent
  back or is blocked, and the review refusals name the stopped loop's own command (task
  2026-11-28-close-a-task-with-several-commits-while-a-final).
- 2026-11-28 — a close no longer refuses because a final review waits on an earlier task. The rule
  went because it protected nothing since 2026-11-06: that review's reopen reads Git alone and sets
  a later task's several commits aside, so only the commits matter, and the refusal kept a finished
  task open for 18 days behind a parked subject. The close names the earlier task instead, a box's
  close takes the same rule, and the loop's startup report dropped the closed task (task
  2026-11-28-close-a-task-with-several-commits-while-a-final).
- 2026-11-28 — the pending-review remedy names the command that only settles the review: "Run coop
  loop --review-only to settle that review" (task
  2026-11-28-add-coop-loop-review-only-to-settle-a-pending-fi).
- 2026-11-21 — corrected the pending-review remedy: a loop settles a resumed review before other
  work, so it now reads "settles that review before other work"; a review it cannot run goes to a
  person ([[signoff-scope-is-run-anchored]]; task
  2026-11-21-let-a-loop-finish-or-retire-a-final-review-whose).
- 2026-11-21 — a host close past a merge after a pending subject's commit goes through: that
  subject's reopen can only set the later commits aside, never replay them; a box's close stays
  strict, and the loop remedy says it works the ready tasks first (task
  2026-11-21-stop-a-final-review-abandoned-weeks-ago-refusing).
- 2026-11-20 — a host close accepts several bindings when no review can lose by them; refuses
  while a loop runs (new run-long `HoldLoopRun` lock: the old window check missed the gaps between
  iterations, also for --force; keyed on the checkout folder's identity, met by the close on the
  queue and every folder above it, tried with a timeout), a final review's
  window is live or left, or a pending subject is the task or precedes its commits (raw parent
  links, since a planted shallow file fools `merge-base`); another close's window is waited out;
  boxes need their own claim, and a box's close on a history co:op cannot walk is refused while a
  host close goes through noted (task 2026-11-20-close-a-task-that-several-commits-are-bound-to-w).
- 2026-11-20 — fold advice names one exact amend form and blocks for a person when the bound commit
  is published or co:op cannot tell (task 2026-11-20-make-the-fold-advice-for-a-task-s-bound-commit-s).
- 2026-11-17 — real names: (*Control).FastForwardParent, TryTaskLease in lease.go; the land and isolated land paths take the ref-authority lock too; sources gain the files the card names (audit K3-6, K3-7; checked every LockRefAuthority caller).
- 2026-11-06 — claim and unblock name a task's existing binding (task
  2026-11-06-catch-a-second-coop-task-binding-before-a-task-c).
- 2026-11-06 — audit-rework attempts get the attempt binding scan; a review reopen no longer needs
  one binding for every later task (task 2026-11-06-let-a-later-review-reopen-a-task-whose-record-mo).
- 2026-11-06 — documented the late-commit wait refusal: judged from the commit `tasks_wait`
  recorded, another session's bindings tolerated, forged bindings named, unreadable queues fail
  closed; pinned by `TestLoopRejectsCommitsAfterTaskWait`, `TestLoopKeepsAWaitPastAnotherSessionsCommit`
  and `TestCheckTaskWaitJudgesWhatWasCommittedAfterTheWait`. Corrected the old universal lock-order
  claim against `task-authority-model` and the loop caller.
- 2026-11-20 — decided NOT to pin a box's history at close (task
  2026-11-20-count-a-task-s-bound-commits-on-a-history-a-box, closed with no code change): a
  session box works in the person's own checkout and can move any ref or commit another trailer
  after the close, so the close-time count guards against honest mistakes, not a hostile box. What
  protects a review is unchanged: pending final review needs exactly one commit per subject and
  refuses to start otherwise. The worst a box gains is a refused review or a stopped loop, which
  planting a trailer already gives it. A box's close is refused when history cannot be walked.
- 2026-11-20 — leftover-window recovery returns `*BaselineMutationError` for archived tasks edited
  after an interrupted command; a person's forced close passes over an error made only of that
  report (`OnlyBaselineMutations`) and prints it as a note, any other recovery error still stops it
  (task 2026-11-20-never-let-leftover-window-recovery-stop-a-person).
- 2026-11-19 — a person's `coop tasks done --force` closes a task bound twice and logs the commits
  (task 2026-11-19-let-a-person-s-coop-tasks-done-force-close-a-tas).
- 2026-11-05 — host completion refuses a second binding and loop startup lists multi-bound tasks
  (task 2026-11-05-refuse-a-second-coop-task-binding-when-it-is-mad).
- 2026-11-05 — the refusal names each offending commit, task id and reason, and the retry command
  (task 2026-11-05-name-the-foreign-commit-when-a-loop-rejects-a-co). Kept rejecting host-closed
  tasks' bindings: a box's `tasks_complete` on another task writes the same receipt `coop tasks done`
  does (`CompleteBoxTask`), so no host-only evidence tells the two apart; recorded above.
- 2026-10-18 — the ref-authority lock dropped its post-flock inode re-check and shares
  `config.TryLock` with the loop and session locks (task 2026-10-15-read-coop-s-host-only-records-with-one-plain-hel).
- 2026-10-18 — the refusal runs at the end of every ordinary attempt, not only a completing one, and
  checks rewrites against the run's recorded base too; named the fail-first forger e2e.
- 2026-10-17 — the snapshot is taken in `runIterationWithMode`, which `runIteration` calls.
- 2026-10-17 — the 2026-08-10 entry names the exported `LockRefAuthority`/`EnterRefAuthorityWindow`
  the move produced (internal/tasks/refauthority.go).
- 2026-10-17 — a new pending-review enrollment needs the trailer on one commit in the whole branch,
  so a planted commit cannot stand in for the human's own (second review of the same task).
- 2026-10-17 — noted the host-receipted exception: a task committed before the run and completed by
  another session is anchored at its one commit in the branch (review fix for the same task).
- 2026-10-16 — pending final review now finds commits by trailer too, only in its host-recorded
  range; noted it beside the foreign-binding check, which is unchanged, and named the e2e that
  forges a pending subject's trailer.
- 2026-08-25 — replaced Fleet terminology in the current concurrency contract with direct parallel
  forks; the per-worktree lock scope and ordering are unchanged.
- 2026-08-01 — created: a host commit made during an iteration rejected that iteration's completed task; documents that the range is a time window and that single-writer covers commits.
- 2026-08-03 — two concurrent loops in one checkout were observed rejecting each other's completions (the per-task lease cannot catch it); added `lockLoopCheckout` and recorded why the lock is keyed per worktree so fork fleets stay parallel.
- 2026-08-09 — closed a separate race `lockLoopCheckout` doesn't cover: HEAD could move between an iteration's own validated `headAfter` and its much-later authority consumption. Added the per-worktree `lockRefAuthority` (short validate→finalize→consume window only) and made every host-side ref mutator — `signUnpushed`, fork-merge's parent fast-forward, and the audit-reopen completion path — take it too, documented the parallel-controller contract above.
- 2026-08-09 — narrowed the rejection itself: `unbindableTasks` used to reject on ANY foreign in-range binding; it now rejects only when that binding names a task this iteration's authority could touch (the finished/leased/reopened/queue-changed set, a rewritten binding, or an already-archived task via the new `completionWindowSet.baselineDoneIDs()`), and tolerates + journals the rest. Fixes the exact 2026-08-01 incident this card was created for — an untouched, never-archived foreign binding no longer costs a finished task — while the adversarial matrix (own task, a second completed/reopened task, an archived-but-untouched task, a rewritten binding, multi-value, invalid) still refuses exactly as before. First landed without `baselineDoneIDs`; `TestProviderScriptedLoopReviewProcess/worker_cannot_forge_review_authority_for_an_archived_task` caught the gap at the e2e level (a forged binding for an untouched archived task was wrongly tolerated) before this card's own unit matrix would have, since the unit tests pass `touched` directly and so never exercised how commands.go actually builds it. Rewrote the rejection-semantics paragraphs above to match; the parallel-controller contract section is unchanged.
- 2026-08-10 — sources repointed: `controller.go` moved whole to `internal/tasks/audit.go`,
  `tasks.go` to `internal/tasks/queue.go`, `completionwindow.go` to `internal/tasks/completion.go`,
  and the `lockRefAuthority`/`enterRefAuthorityWindow` slice out of `fork_loop.go` (which otherwise
  stays in `internal/cli`, `lockLoopCheckout` unmoved) into `internal/tasks/refauthority.go`
  (exported there as `LockRefAuthority`/`EnterRefAuthorityWindow`) — the
  2026-08 tasks/lease/completion-audit extraction. Facts unchanged; added the [[task-authority-model]]
  cross-reference for the newly-documented lock-ordering invariant.
- 2026-08-10 — sources repointed for the loop-engine extraction: `lockLoopCheckout` moved to
  `internal/loop/lock.go` and the range validation it guards to `internal/loop/loop.go`;
  `internal/cli/fork_loop.go` is retired. The lock is still keyed on the resolved worktree path and
  still taken before any queue state is touched — re-verified against the moved file.
