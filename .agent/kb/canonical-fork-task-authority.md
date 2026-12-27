---
name: canonical-fork-task-authority
description: the project owns one Markdown task; a fork owns only an exact-generation execution projection and reviewed candidate
subsystem: tasks
sources: [gui/src/views/tasks/forks.rs, gui/src/ui.rs, internal/tasks/identity.go, internal/tasks/landed_fork.go, internal/tasks/owner.go, internal/tasks/assignment.go, internal/tasks/assignment_registry.go, internal/tasks/registry_file.go, internal/tasks/proposal_registry.go, internal/tasks/projection.go, internal/tasks/candidate.go, internal/tasks/snapshot.go, internal/tasks/channel.go, internal/tasks/cmd.go, internal/tasks/queue.go, internal/tasks/watch.go, internal/tasks/discard.go, internal/tasks/proposal.go, internal/tasks/audit.go, internal/tasks/lease.go, internal/forkspace/generation.go, internal/forkspace/execution.go, internal/forkctl/land.go, internal/forkctl/merge.go, internal/cli/fork_cmd.go, internal/loop/prompts.go, internal/tasks/fork_feedback.go, internal/tasks/interrupted_completion.go, internal/tasks/task_text.go]
updated: 2026-12-27
---

The canonical queue is the task database. Fork work never creates a second authority: the host
claims one exact `TaskInstance` (random queue ID + task ID, with the folder inode as an additional
replacement signal and the reboot-renumbered device diagnostic) for one immutable,
hardlink-anchored `forkspace.Identity`, moves the canonical folder to in-progress, and materializes only that task
under `.coop/task-executions/<generation>/<assignment>/tasks`. Existing loop prompts, receipts,
between-review, and signoff run against this projection; the canonical queue is never mounted into
the box. A fork takes its canonical queues in the order coop loop claims from them
(`forkCanonicalQueues`, internal/cli/fork_cmd.go; `forkAssignmentCandidates`): every `--tasks`
queue as given, else COOP_TASKS's, else project.yaml's, then work in progress first and todo tasks
by priority, queue order breaking ties before folder order. It skips a todo task that waits for
another, and any task with an audit reopen record (`ReadAuditReopenRecord`; a final review reopened
it, in progress or back in todo), or one it cannot read: that rework is held to the history the
review saw in the project, and a projection carries no reopen record. A task a person reopened with
`coop tasks reopen` has that record when a commit binds it, and with none it still has open feedback
in the project's host record (`UnansweredFeedback`), which the prompt quotes; a fork skips both. `forkCreate` resolves COOP_TASKS as
`tasks.TaskQueues` does for coop loop and makes the existing queues the loop's own `--tasks`, so a
detached worker and every Continue line carry them.

`coop fork rework` on a fork with no task makes the task and assigns it in one step
(`AssignNewForkTask`, internal/tasks/fork_feedback.go): it takes the new ID's lease authority lock
before the folder exists and hands that held lock to `AssignForkTask` (`ForkAssignmentRequest.held`,
`tryTaskLeaseLocked`), so a plain loop or another fork scanning in between finds the lock held with no
lease metadata and skips the task as gone. A refusal removes the new folder while the lock is held.
The feedback's host record is kept for the fork's projection, which its loop leases.

Candidate scans do not hold another fork's lifecycle lock. Its owner can be published and its
folder moved after a scan saves the todo path. `ownerRecordOfInstance` (internal/tasks/owner.go)
looks up the canonical task again only after a missing-path error, and retries once only at a
different path. The original owner must still match the queue ID, task ID and folder inode;
missing metadata, a missing task, a copy or a duplicate is not treated as unowned. Assignment
still rechecks the candidate state under its lease and the owner under its owner lock.

Projection state is evidence, not authority. The host opens it with rooted no-follow operations,
rejects extra tasks/symlinks/hardlinks/oversized trees, snapshots it immutably, then syncs only the
allowed Markdown/artifact surface while holding exact task authority. The box can swap the
assignment folder, or one above it, for a link while it runs, so the in-box task tools walk to the
projection from the fork workspace without following a link and refuse it when a link is on the way,
and write proposals through the outbox that walk opened. For the projection the walk is a check, not
a handle: task mutations still reach it by name and can race a swap ([[in-box-task-channel]]).
Blocked work updates the canonical blocked folder, and the fork scheduler (`runForkLoop`,
internal/cli/fork_cmd.go) then assigns its next task: a pass that exits 3 is accepted as it is,
never through `PrepareForkProjectionForRun`, because a resumed (`paused`) assignment's restore would
unblock the projection again and lose the new decision. The worker reads its answer from the
projection, never the canonical folder, and acceptance copies the projection's decision.md back over
the canonical one, but never an answer in it: the box can write that copy, and the canonical
Resolution line is the person's, so unless the copy is the canonical decision.md byte for byte, its
every Resolution line, indented or not, arrives as the unanswered placeholder, and each canonical
answer is written back in to the copy's question at the same place, only while the copy asks the
canonical questions first, in order, each once (`withAnswerOf`); a copy that asks other questions,
fewer, reordered or one twice, or a decision without a `# Decision:` heading, waits for new answers
(`syncProjectionDecision`, internal/tasks/projection.go, which landing goes through too). So
`resolveAndUnblock` (internal/tasks/cmd.go) copies the canonical decision.md
into the validated projection (`syncForkDecision`) under the canonical lease, before the task returns
to todo, and refuses, leaving the task blocked, when it cannot. The unblock also notes itself in the
projection's log.md as the canonical log does (`unblockedNote`), because acceptance copies that log
over the canonical one: once, and also when it changes no decision.md (the answer was already in
both copies, or there is none). Acceptance then keeps, after the projection's lines, the notes
co:op wrote only into the canonical log.md (`syncProjectionLog`, which landing goes through too): a
one-line note written while the fork held the task, such as an answer changed in
`coop tasks decisions -i`. Nothing records which side changed a line, so only a line that opens as
one of co:op's notes (`coopLogNote`, internal/tasks/completion_record.go) is kept: any other line the
projection lacks may be one the fork's agent reworded, and keeping those brought every rewritten
entry back. A host note with a new opening must join that list or a hand-back drops it. One note
brings more than its line. A state.md without each of its four fields once and in order is rewritten
whole (`normalizeTaskStateRoot`, internal/tasks/cmd.go), and the old lines the new file does not
keep are quoted under a note in log.md, each behind `stateQuote`. Acceptance and landing both copy
the projection's state.md and rewrite it, so the note lands in the canonical log alone and the next
hand-back meets it. Every such note opens with the same sentence, so the hand-back tells the
canonical log's own by what it quotes: `projectOnlyLogNotes` keeps the note with each quoted line
the projection's log does not quote under a note of its own (`stateLinesQuotedIn`), also when that
log holds such a note. A rewrite in turn quotes only lines the log does not quote yet, and the same
lines whatever Status and Next action its caller sets, so the old text is quoted once. Any other
note of co:op's over several lines keeps only its first line at a hand-back. A hand edit
to the canonical log.md of a task a fork holds is replaced like the task's other files, a co:op note
the fork's agent removed comes back, and a canonical log.md stays when the projection has none.
task.md is the one file a person's edit survives in: the owner record's `TaskTextDigest` is the
digest (`taskTextDigest`, internal/tasks/task_text.go; without the `needs_host` and `rank` lines,
which co:op rewrites on one copy alone) of the text both copies last held, set when the projection is
made, at each hand-back that copies the fork's file, and at a resume. A resume
(`resumeProjectedTaskFile`) copies text only the project changed into the projection, keeping the
projection's own `needs_host` line, and refuses with `TaskCopiesDifferError` when both changed
differently. A hand-back whose project text changed keeps the project's file
and takes only the fork's `needs_host` line (`syncProjectionHostWait`), so the next resume copies
or refuses; when the two files cannot both stand it also returns their paths
(`ProjectionResult.TaskCopiesDiffer`), named after the blocked move so the project's path is the
folder the task now sits in. Every caller of acceptance prints it
(`forkctl.PrintForkTaskCopiesDiffer`): `coop fork` for its own hand-backs and for the ones
`AssignForkTask` finishes first (`ForkAssignment.TaskCopiesDiffer`: blocking recovery and a
replayed rework, set with an error too, because a hand-back is made once), `coop fork stop` for a
parked copy (`PauseForkAssignments`), and a rework (`ReworkForkCandidate`,
`RequestForkCandidateChanges`). A feedback round sent to a stopped fork
(`AddFeedbackToForkTask`) is co:op's own write into both files, so it moves `TaskTextDigest` with
it (`taskTextBaseAfterCoopWrite`: the copy that held the base text holds it with the round) and
`ProjectionDigest` when the copy was as its hand-back left it. Without that the resume read the
round as a person's edit and stopped whenever the agent had changed its copy before
`coop fork stop`, which pauses a task at work with no hand-back; it also kept a `needs_host` line
the person had removed. A ready fork's rework writes the round into the projection alone and its
hand-back copies it. Any other hand-back writes the fork's file with the project's `rank` line
(`syncProjectionTaskFile`): rank is the project's field, set by `coop tasks edit` and renumbered
there alone. A finished task is checked against the projection's ticked checklist
(`snapshotForkProjection`), never the canonical file, and the projection cannot change after its
review. So the land (`landKeepsProjectTaskText`, base-free and therefore the same on replay) takes
the fork's file when the texts match, keeps a canonical edit whose checklist equals the
projection's (`sameChecklist`), and otherwise refuses with `TaskChecklistDiffersError`:
`CheckForkCandidateTaskFiles` before the land intent is written (internal/forkctl/merge.go,
isolated_land.go), and `FinalizeForkCandidateTask` again before its first write, for an edit made
in between. A finished hand-back that kept canonical text leaves `TaskTextDigest` as it was, and
the canonical checklist unticked until a person ticks it. See [[task-host-handoff]]. The
resumed restore repeats the
unblock's copy for an unblock that stopped
before it, but only over a copy that lacks the answer to its own question: a worker that died after
parking a new question, before acceptance carried it here, keeps that question. `coop fork stop`
holds the lifecycle lock that acceptance waits on, so `PauseForkAssignments`
(internal/tasks/assignment.go) accepts a copy the stopped worker had parked instead of pausing it
(`forkCopyParked`). A resumed assignment stays `paused` while it works, and its copy stays blocked
with the answer until the pass restores it, so a paused one counts as parked only once its pass took
the canonical task back into progress, and only when it asks another question than the canonical
decision.md. Answered and waiting in todo, it is no new question, and acceptance refuses a blocked
copy of a todo task before any of the copy's files reach the canonical folder: copied first, the
copy's decision.md had replaced the person's answer. Otherwise only decision.md moves; the
projection's other notes, artifacts and scratch stay its own. When the task's decision.md holds an
answer, the loop prompt starts with it (`decisionResumePrompt`, internal/loop/prompts.go), and a
decision.md that cannot be read stops the launch. The prompt calls the answer the human's only when
the host's answer record holds it; `syncForkDecision` copies that record to the projection's queue
(`copyDecisionAnswers`, internal/tasks/decision_answers.go), see [[in-box-task-channel]].
A projected done task becomes `reviewing`; after all signoff and signing,
one generation candidate atomically binds HEAD/tree plus every assignment and projection digest.
The loop reviews and publishes it only once the scheduler drains, so a fork whose queue has more
work is never mergeable mid-run: the next task is assigned right after acceptance, before the
pass's summary prints. `--stop-after-review` (`ForkAssignmentRequest.StopAfterReview`) makes the
scheduler take no new task once the generation holds a `reviewing` or `ready` assignment, while it
still resumes one it holds, so the loop goes on to the candidate review and stops ready to merge.
Canonical tasks remain in-progress until merge lands that exact candidate. The one other done path
is a person's `coop tasks done <id> --from-fork` (internal/tasks/landed_fork.go): with the fork
stopped, no live candidate and exactly one reachable `Coop-Task` commit on the project's HEAD, it
imports the fork's proposals, completes the task, then removes proposal records, the index and the
owner record in that order, so a rerun finishes an interrupted one. A commit already in the
assignment's baseline (the loop's, say, before its completion was refused) also needs the project's
HEAD to reach every commit the fork's HEAD reaches beyond that baseline, trailer or not: any of them
may be the fork's work for the task. The baseline is the fork's HEAD when it took the task, which
the project lacks while the fork has unmerged work, so its history then comes from the workspace the
fork's generation names (`forkReachable`). Every one of these reads is the audit's raw walk, which
checks each object ID and parses parents itself, so a shallow file, graft or commit-graph a box
writes cannot change the answer, and a history it cannot read refuses. A crash between the index and
owner removal followed by `coop fork rm` leaves an owner record nothing clears; rerun --from-fork
before removing the fork.

The project's views of a fork's decision name the fork from the canonical owner record
(`taskForkName`, internal/tasks/cmd.go): `coop tasks decisions` and `-i` after the task id, the
board's Needs you in the detail line's `<agent> in fork <name>` part. The lookup only labels: a
record it cannot read leaves no label, and the commands that act on the task read the record
themselves. After an answer, unblock says the fork picks the task up on its next pass and that a
stopped loop resumes with `coop fork <name> --loop -d`, the board's restart command. A fork that
stops for its decisions names each task and what it still needs (`forkDecisionStep`,
internal/cli/fork_cmd.go): an answer in the project's decision.md waits only for unblock, and one
in the projection is named but never read as the answer. Resume never unblocks by itself: an
answer typed into the project's decision.md still waits for the person's unblock, which alone sends
the task back. Without `--tasks` or `COOP_TASKS`, unblock also searches the queues the assignment
index names (`forkQueuesBeyond`, internal/tasks/queue.go), so a fork's `--tasks` queue needs no
flag. Run in a fork's own checkout, unblock works on the project the host's generation record binds
that checkout to (`forkspace.ResolveProjectBinding`), never on a queue in the checkout, which the
box can write; the restart its note names starts with `cd <project> &&` wherever the person is
outside the project (`forkResumeNote`).

Merge writes a replayable land intent before the parent fast-forward. Recovery can therefore finish
canonical task completion, receipts, proposal import, assignment removal, and workspace teardown
exactly once after a crash. Stop merely pauses assignments. Removal/fresh/session discard either
refuse unresolved ownership or write and replay an exact-generation discard. The discard unticks
every subtask the canonical task.md has ticked, after a log.md note that names them
(`untickDiscardedWork`, internal/tasks/discard.go): acceptance copied the fork's ticks there for work
that goes with the fork, and a returned task with its checklist done let `coop tasks done` close it
with nothing committed. A task returned to todo also gets a fresh state.md (`resetTaskState`,
internal/tasks/cmd.go) whose Done so far says the work went with the fork; only a unique Traps value
carries over. Trailers are human
labels and consistency checks only.

`ReadProjectSnapshot` is the shared read model: it joins canonical queues (including external
assignment roots), typed owners, reverse indexes, generations, candidates, land intents, detached
workers, sandbox executions, and remote-session reservations. Corrupt or unverifiable evidence is
rendered as a problem and blocks mutation; copied queue folders are never state-ranked into truth.
Execution records live beside fork state. `~/.local/state/coop/executions/v1/` holds only the
service-launch locks (`service-locks/`); no execution record is read from it. What a scan meets in
the live registry and skips as not corruption: the `.<id>.new` file a new record is written into before it takes its
name, the `.<id>.role-<pid>-<nanos>` file a role update writes before renaming it over its record,
and a record its box removed after the directory was read ([[fork-lifecycle-state-file]] says how a
record is published).
`WorkspaceReservations` treats its own temp files and released reservations the same way.

The task registries beside fork state follow the same rules. A fork changes its assignment
indexes, proposal records, candidate manifest and rounds, rebase request and discard intent under
its lifecycle lock; `ReadProjectSnapshot` (coop fork ls, coop tasks watch) and the
`ReadForkTaskStateSummary` that coop fork rm and --fresh take before they ask read them without it.
So all of them are read through `readForkRegistryFile` (internal/tasks/registry_file.go), which is
`forkspace.ReadRecordIn`: a record replaced or removed during the read is looked up again, never
refused for the link count of 0 that macOS answers then. A new record gets its name only once it is
whole (`publishRegistryRecord`, `renameToFreeName`): written under a temporary name and renamed
while the name is free under the fork lock, never created empty under its own name and never
hard-linked, which gave it two names for a moment. The index scan skips its `.new-` temporary files,
and the index and proposal scans skip a record removed after the directory was read.

Task files are looked up again the same way with their own checks (`ReadTaskMetadataFile`,
internal/tasks/cmd.go, on `forkspace.ReadSettled`): `AtomicWriteTaskFile` renames over task.md,
state.md and decision.md while coop tasks, coop tasks watch and every loop read the queue without a
lock. Four more places in internal/tasks look again on `ReadSettled` with their own checks:
- `readForkProposalFile` (proposal.go), the outbox a box writes. It returns the status of the file
  it read, which the import compares before it removes the proposal. `ReadForkTaskStateSummary`
  leaves out a proposal removed after it listed the outbox.
- `projectionRootRegular` (projection.go), a task file about to be hashed or copied for a fork. The
  open and same-file check after it still refuse a file that changes later, and the copy still
  refuses a tree whose hash changed under it.
- `appendTaskLogChunkIn` (audit.go), the log.md append: the line goes to the file the name has now.
- `auditReopenRecordExists` (lease.go), a loop start's first look for a reopen record, taken before
  the task's lock. A name that never settles counts as a record, and the locked read decides.

Not read this way: `boundedRegular`, which only reads the snapshot folder its own process made in
co:op's private state.

Accepted, not fixed (owner, 2026-11-28): the writers of a task's log.md share no lock, so a note
appended between a replacer's read and its rename is lost with no error. Eight places replace the
file. Two run on every fork hand-back and landing (`syncProjectionLog`), with a window of
microseconds. Six are rollbacks that restore a snapshot only after a step fails
(`restoreTaskMetadata`: `MoveTrustedTasksFromDoneWith`, `ParkStaleAuditReopen`,
`CompleteTaskWithClosure`, `ParkUncommittedCompletion`, `WaitForTask`, `parkBrokenWait`), with a
window of a few file operations. The notes that can land there take no lock when they append: the
unblock note and its answer, the decision browser's "Answer changed", and the block notes
(internal/tasks/cmd.go). What is lost is one history line; the answer itself is in decision.md. A
lock was turned down: it would be a fifth one beside the lease, owner, completion and fork locks,
the rollbacks append inside their own span, and a box's task tools and an agent's editor rewrite
log.md where a host lock does not reach. If log.md must never lose a co:op note, the design is that
co:op only ever adds to it (a hand-back appends what the fork added, a rollback takes out its own
notes), which needs a spec. Do not make the append re-read until its note is there.

`prepareForkProjection` takes a done projection back to in progress when the run ended before the
final review gave a verdict. That move alone leaves the task's commit at HEAD with nothing able to
close over it: a new binding needs a new commit, an outcome is refused for a commit at HEAD, and the
next loop start drops the review as one that left the archive. So the move grants the review-reopen
authority a verification-only re-close uses (`restoreInterruptedProjection`,
internal/tasks/interrupted_completion.go, `AuditReopenRecord.Interrupted`), and only from host
records: the completion receipt is the one the pending-review record names for this task instance,
that review is neither reopened nor half-published, no other reopen record exists, the workspace's
HEAD is the record's `EndHead`, that commit is the task's one binding, and it is the commit the
completion was accepted at (`PendingReviewRecord.Accepted`, written once by `MarkCompletedForReview`:
the task's change, author and message, and the checkout's tree, all of which signing keeps).
`EndHead` alone is not that proof: a writable review pins it to wherever the reviewer left HEAD, also
when the host then refuses that history (`runReviewVerdict`, internal/loop/review.go). Anything else
restores with no authority, as before. `EndHead` is empty while a work attempt or a writable reviewer runs
(`CheckpointPendingReviewEnd`, `OpenPendingReviewRange`), so a kill in that span grants nothing.
The folder moves before the record is written, under the projection task's authority lock taken
without waiting; a stop in between is the old state.

The loop's own restore of an archive that changed during a review (`restoreChangedReviewArchive`,
reached only from `FinishReview` of a live review, never from crash replay) grants the same
authority on the same conditions (`changedArchiveCompletionReopen`). The audit removes the receipt
before that restore (`invalidateStaleCandidateReceipts`), so the receipt itself cannot be read: the
audit hands on the nonce it read on the authority file for that folder and removed, and the restore,
which takes the task's lock again, requires the authority file to be still empty. The workspace is
the one in the review window's own plan, so a window without a plan (preflight, rebase, a review
with no pending cohort) grants nothing, and neither does a receipt removed by anything else. A
writable review's range is open (`EndHead` empty) while its audit runs, so only a review that
could not write the repository can earn the grant. The granted task's note and the review's error
send the reader to the loop, not to `coop tasks done`, which a fork-owned task refuses. Without the
grant the note still names `coop tasks done`.

A task stuck before that grant existed has a pending-review record with no `Accepted`, so neither
restore grants it anything. Host `coop tasks unblock` on a fork's in-progress task is the person's
way on (`unblockForkHead`, internal/tasks/cmd.go; `acceptForkHeadCommit`,
interrupted_completion.go): it refuses without a terminal (`stdinIsTerminal`, the check `done
--force` and `--from-fork` make) and takes no answer. Under the fork's lifecycle lock it needs the
fork stopped with nothing pending (`landedForkAssignment`), then under the task's authority lock on
the fork's queue, taken without waiting (a lease refuses): the fork's copy in progress, no reopen
record in either queue, no `Accepted` record (the loop closes over that one itself), and HEAD the
task's one binding (raw walk and `captureReviewReopen`) and not reachable from the assignment's
`BaselineHead`. It writes the same `AuditReopenRecord` with `Interrupted` the restore writes, so the
lease, the close and the final review take their existing path. A box cannot reach it: it has no
`coop`, its shell has no terminal, and its `tasks_unblock` (`unblockOrdinaryTask`) refuses a
fork's task and any task not blocked.

Desktop Forks plans live in the window's drafts, keyed by project path, fork
name and ordered queue-qualified task keys. A drop reserves nothing. The host
offers a task_generation only on an idle or failed checkout with a verified
workspace and no candidate record. A review in transition can have candidate
false and still freeze assignments. When starting a plan the desktop passes
--_task-generation=new with a target or the listed generation without a target.
Under the lifecycle lock the CLI checks the name is unused or validates the
existing workspace and review state before recovery or creation. Only the host
assigns tasks. The existing loop may resume paused work first.

## Changelog
- 2026-12-27 — Traced the Forks board and Timeline through the detached launch.
  Bound desktop plans to the observed checkout and rechecked new names at Start.
- 2026-12-27 — Automatic merge binds the new foreground loop to the selected task
  instances and parent branch. Only its published review receipt can trigger
  a checked landing. A saved continuation carries no permission to land.

- 2026-12-27 — Checked desktop plans, launch flags and host assignment boundaries.
- 2026-12-23 — an unblock copies the host's record of the answer to the fork's projection queue, so
  the fork's loop words the answer as the person's. Verified against projection.go and prompts.go.
- 2026-12-20 — the execution folder under `executions/v1/` holds only the service-launch locks;
  nothing reports or reads records there. Verified against internal/forkspace/execution.go.
- 2026-12-14 — host `coop tasks unblock` at a terminal accepts the commit at a stopped fork's HEAD
  for its in-progress task stuck before the interrupted-completion grant, writing the same
  `Interrupted` reopen record (task 2026-12-14-let-a-person-release-a-fork-task-stuck-on-its-ow).
  Verified against interrupted_completion.go, cmd.go, landed_fork.go and session_claim.go.
- 2026-12-14 — `coop fork stop`, a rework and blocking recovery print both task.md paths; a
  blocked hand-back names the project's file in its blocked folder; a feedback round to a stopped
  fork moves the owner record's digests (task 2026-12-14-print-both-task-md-paths-from-fork-stop-rework-a).
  Verified against projection.go, assignment.go, candidate_rework.go, fork_feedback.go,
  task_text.go, forkctl/supervise.go and fork_cmd.go.
- 2026-12-14 — a hand-back keeps the project's `rank` line and names both task.md files when both
  changed; a finished task and the land keep a canonical edit with the fork's checklist and refuse
  any other (task 2026-12-14-keep-a-person-s-task-md-edits-and-queue-order-wh). Verified against
  projection.go, task_text.go, candidate.go, merge.go and fork_cmd.go.
- 2026-12-14 — the review audit's restore of a changed archive grants the same re-close authority
  from the receipt it removed; it had granted nothing, so a fork's worker could only rewrite the
  accepted commit (task 2026-12-14-give-the-second-review-restore-path-the-interrup). Checked
  completion.go, audit.go and interrupted_completion.go: `FinishReview` is the path's one caller.
- 2026-12-13 — a person's edit to the project's task.md of a fork-held task is copied into the
  projection at the next resume, or stops it when both copies changed; recorded as `TaskTextDigest`
  (task 2026-12-13-preserve-host-edits-and-name-both-task-copies-wh).
- 2026-12-13 — a restored done projection whose accepted commit is HEAD gets single-use re-close
  authority from the receipt and pending-review record; symlink refusals name the way on (task
  2026-12-13-recover-task-completion-after-a-rejected-project).
- 2026-12-12 — the fork restart note starts with `cd <project> &&` instead of `COOP_REPO=<project>` (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-12 — `coop fork rework` makes and assigns a fork's new task under one held lock (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop).
- 2026-12-12 — forks also skip a task with open feedback from `coop tasks reopen` (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop). Checked against assignment.go.
- 2026-12-11 — `forkAssignmentCandidates` skips a task with an audit reopen record, or an unreadable
  one: a fork took a reopened task whose loop had stopped, worked it without the record, and its fix
  (a second trailer commit) could not complete it (task
  2026-12-11-check-whether-a-fork-can-take-a-task-a-final-rev). Checked assignment.go, lease.go,
  audit.go and landed_fork.go.
- 2026-12-11 — a decision.md can ask several questions; the fork copy takes back each canonical
  answer by its question (`withAnswerOf`), and a resumed fork compares every question. After
  review: answers carry by place, only when the copy's questions equal or extend the canonical ones
  and neither file asks one question twice.
- 2026-11-29 — reproduced concurrent assignments failing on a stale todo folder path; owner
  validation now re-resolves a moved path against the original identity. Deterministic move and
  denial regressions accompany the unchanged concurrent assignment test.
- 2026-11-28 — a hand-back went by the first line of a rewritten state.md's note, the same in every
  such note, and dropped the canonical log's note whenever the projection's log held one. It goes by
  the quoted lines now. A rewrite quotes only lines no earlier note quotes, so repeated rewrites no
  longer add the same text again, and a state.md with its fields out of order is rewritten too
  (review of d3501c17, same task).
- 2026-11-28 — a state.md co:op rewrites now has its old text quoted in log.md. A hand-back would
  keep only that note's first line and the next rewrite would add the note again, so the quoted
  lines go with the note and a rewrite skips a note the log holds (task
  2026-11-28-keep-the-agent-s-text-when-coop-repairs-a-state).
- 2026-11-28 — surveyed every replacer of log.md and the notes that can land in its window; the
  owner chose to leave the short windows and write them down (task
  2026-11-27-a-note-appended-to-a-task-s-log-md-can-be-lost-w, table in its log.md).
- 2026-11-27 — acceptance and landing copied the fork's log.md over the project's, so a note written
  to the project's log while the fork held the task was dropped, and a project log.md the copy
  lacked was removed. They now keep co:op's own notes from the project's log after the fork's lines.
  The first rule kept every project line the fork lacked, which brought back each entry a fork's
  agent had reworded; review narrowed it to co:op's notes. No digest covers the project's folder, so
  nothing else changed (task 2026-11-27-a-note-appended-to-a-task-s-log-md-can-be-lost-w).
- 2026-11-27 — the proposal outbox reader, the projection file check, the log.md append and the
  reopen record look had the same link-count refusal, and the last read it as "no record". They
  look again now (task 2026-11-27-give-the-remaining-task-file-link-count-checks-t).
- 2026-11-27 — the task registry and task file readers refused a file replaced or removed during
  the read as "not a single-link regular file", and an index, a candidate round and a discard
  intent were created empty under their own name; coop fork ls, coop tasks watch and a loop reading
  its queue showed or hit that. They look again now, and a new record is renamed into place whole
  (task 2026-11-27-task-registry-readers-report-a-file-replaced-or).
- 2026-11-27 — a scan also skips `.<id>.new`, the file a new execution record is written into
  before it is published (task 2026-11-23-publish-project-execution-records-atomically).
- 2026-11-19 — a returned task's state.md still described the discarded commit as done; the discard
  now rewrites it (task 2026-11-19-tidy-three-leftovers-from-the-fork-and-prompt-fi).
- 2026-11-19 — a fork discard (`rm --force`, `--fresh`, session discard) returned its task with the
  fork's ticked subtasks, so `coop tasks done` closed it with no commit; the discard now unticks them
  and notes which in log.md (task 2026-11-19-return-a-task-honestly-when-its-fork-is-removed).
- 2026-11-16 — the execution scan (`executionsInRegistry`) reported a role update's temp file and a
  record ended mid-scan as problems, so fork, service and ACP commands that overlapped a turn failed
  with "sandbox activity registry is unreadable", and a role update killed before its rename kept
  the registry unreadable. The scan now skips both (2026-11-10 audit, find FS-1).
- 2026-11-06 — restoring a done projection (`prepareForkProjection`, which both the resume and the
  failed-pass restore use) first settles the projection's completion windows with
  `ReconcileCompletionWindowsWithActivity`, as a loop's own start does, after it has proved the
  owner and before the move. A worker killed in its final review leaves a window that archives the
  folder, and the resume's own move out of done then read as an unexplained departure
  ("completion ownership changed before recovery") and failed the first resume; the second worked
  only because that error consumed the window. The queue the task came from was never a cause: the
  windows are keyed by the projection. A window someone holds, and a change the journal cannot
  explain, are left as they were (task 2026-11-06-survive-a-killed-fork-worker-and-a-slow-docker-a).
- 2026-11-06 — a changed copy that still asks the person's question keeps their answer: any byte the
  fork changed, such as one line it added, had reset the canonical answer to the placeholder and
  lost it; an old answer still never carries onto a new question (task
  2026-11-06-keep-the-person-s-answer-when-a-fork-s-decision).
- 2026-11-06 — unblock run in a fork's own checkout answers the task in the project; it had read
  the checkout's queue, which a fork's clone lacks and its box can write, and the restart it named
  only worked in the project (task 2026-11-06-find-a-fork-s-task-when-coop-tasks-unblock-runs).
- 2026-11-06 — added `--stop-after-review`: a looping fork could not be merged until its whole queue
  drained, and a stop right after a review passed was already too late (task
  2026-11-05-let-a-fork-merge-its-last-reviewed-work-after-it). The merge refusal names the
  unreviewed tasks and the flag. Verified against assignment.go, fork_cmd.go and merge.go.
- 2026-11-06 — acceptance and landing copy the fork's decision.md without its answer unless the
  copy is the project's byte for byte: a Resolution the box wrote had reached the project's file,
  where unblock without an answer and coop loop's pre-flight took it for the person's (task
  2026-11-06-keep-a-fork-s-box-written-answer-out-of-the-proj). Verified against projection.go and
  candidate.go, the two callers of `syncProjectionTree`.
- 2026-11-06 — a stopped fork names each blocked task and what it needs, a blocked task's next
  action names the unblock command, and unblock finds a fork's `--tasks` queue through the
  assignment index; resume still never unblocks, since a box-written answer reaches the project's
  copy at acceptance (task 2026-11-05-unblock-a-fork-s-task-when-its-decision-is-answe).
- 2026-11-06 — `--from-fork` accepts a binding from the assignment's baseline once the project has
  every commit the fork made since; the loop's earlier commit had left a fork-held task with no exit
  but `coop fork rm --force` (task 2026-11-06-let-a-fork-held-task-close-when-its-only-commit).
  A review found that counting only the fork's trailer-carrying commits missed unbound rework and
  that a fork-side read failure counted as "brought over later"; both now refuse. The baseline check
  had asked only the project's repository, which lacks a fork's unmerged commits, and `merge-base`
  in a box-written repository follows its shallow file. Verified against landed_fork.go.
- 2026-11-06 — a fork loop without `--tasks` takes COOP_TASKS's queues, as coop loop does, and its
  Continue lines repeat them (task 2026-11-06-make-a-fork-loop-honor-coop-tasks-like-coop-loop).
- 2026-11-06 — a fork takes its queues in their configured order, not by folder name, and every
  `--tasks` it is given (task 2026-11-06-make-coop-fork-loops-honor-configured-queue-orde).
- 2026-11-06 — the unblock notes itself in the projection's log too, so the canonical "Unblocked:"
  line survives the fork's next acceptance, and `coop fork stop` accepts a copy its worker had just
  parked: paused, the question stayed in the fork and the next pass restored the copy as answered.
  Found the resumed-but-`paused` phase while fixing the stop. A review found the stop accepting a
  paused copy of a task answered and waiting in todo, which copied the box's decision.md over the
  answer before refusing todo: a paused copy now counts only once its task is in progress again, and
  acceptance checks the canonical state before copying (task
  2026-11-06-close-the-last-gaps-in-carrying-fork-decisions-a).
- 2026-11-06 — the project's decision views name the fork, and unblock says how the fork goes on
  (task 2026-11-05-let-a-person-answer-a-fork-s-blocked-decision-fr).
- 2026-11-06 — `coop tasks unblock` copies the answer into the fork's projection, the resumed restore
  repeats it, and the loop prompt carries it; the fork's worker had resumed from a copy with no
  answer (task 2026-11-05-carry-a-coop-tasks-unblock-answer-into-the-fork). Acceptance still copies
  the projection's log.md over the canonical one, so the canonical "Unblocked:" line does not survive
  the fork's next acceptance.
- 2026-11-06 — added the person-only `--from-fork` completion of a fork's task whose commit
  already landed (task 2026-11-05-let-the-owner-complete-a-fork-held-task-whose-co).
- 2026-11-05 — a fork loop goes on with its other tasks after one blocks, and a re-blocked resumed
  task stays blocked (task 2026-11-05-keep-a-fork-loop-working-its-other-tasks-when-on).
- 2026-11-04 — dropped the "fall back" sentence: the fallback registry reader is retired (task
  2026-11-04-drop-the-old-fork-and-task-record-readers). A copied queue in a fork is no longer
  refused: the snapshot never read one, and the fork loop takes its tasks from the canonical queue.
- 2026-10-17 — the in-box task tools check the projection, and open the outbox, from the fork
  workspace: a box that swapped its assignment folder or a folder above it for a link to another
  project's .agent had them list, read and change that project's tasks. Verified against
  channel.go, dir.go and taskmcp; the check-then-use race is recorded in [[in-box-task-channel]].
- 2026-09-23 — corrected the allocator assumption: tasks remain authorized by random queue/task
  identity plus locks, semantic records and live pins; durable fork generations now use a private
  hardlink anchor. No task record migration was introduced.
- 2026-09-18 — the fork workspace generation now binds the inode too, and the three places that
  compared whole task instances with `!=` (proposal.go, candidate.go, projection.go) go through
  `sameTaskInstance`. See [[identity-fences-compare-the-inode]].
- 2026-09-18 — the instance fence compares the inode, not the device (6d92825a for ownership; the
  completion receipts, windows and pending reviews followed). Verified against identity.go,
  completion.go and lease.go; the fork workspace generation still compares the device (queued).
- 2026-08-28 — created with canonical scheduling, one-task projections, generation candidates,
  replayable landing/discard, and the unified project activity snapshot.
