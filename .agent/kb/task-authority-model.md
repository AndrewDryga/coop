---
name: task-authority-model
description: four separate authorities decide who may act on a task/checkout — durable owner, iteration lease, checkout lock, and ref window — never merge them
subsystem: tasks
sources: [internal/tasks/lease_cmd.go, internal/tasks/discard.go, internal/forkctl/rm.go, internal/tasks/claimactor.go, internal/tasks/lease.go, internal/tasks/refauthority.go, internal/tasks/audit.go, internal/tasks/cmd.go, internal/tasks/owner.go, internal/tasks/identity.go, internal/tasks/assignment.go, internal/tasks/candidate.go, internal/tasks/queue.go, internal/forkctl/land.go, internal/loop/lock.go, internal/loop/loop.go, internal/tasks/completion.go, internal/tasks/session_claim.go, internal/tasks/ended_claim.go, internal/cli/commands.go, internal/config/private.go, internal/cli/session_tasks.go, internal/acpctl/bindings.go]
updated: 2026-12-29
---
co:op has FOUR separate authorities over a task and its checkout. Each answers a different question,
each is held a different length of time, and each fails differently — conflating any two of them is
the bug this card exists to prevent re-deriving. This is also `internal/tasks`'s package doc — its
own top-of-file comment (`audit.go`) points back here rather than repeating it.

| # | Authority | Mechanism | Where | Held for | Kind |
|---|-----------|-----------|-------|----------|------|
| 1 | **Owner** | typed durable record, `<key>.owner.json` | `internal/tasks/owner.go`; human claim (bound to the claiming process — pid + start token, `internal/tasks/claimactor.go` — when made without a terminal) or exact fork assignment | until human release, exact land, journaled discard, or a queue read or `coop loop --preflight` finding the bound process gone (`ReleaseEndedClaims`, `internal/tasks/ended_claim.go`; `ReleaseGoneOwners`, `internal/tasks/audit.go`) | record |
| 2 | **Lease** | kernel flock, `<key>.lock` | `internal/tasks/lease.go` (`lockLeaseAuthority`, `TryTaskLease`); an outside agent holds the same lock through `coop tasks lease` (`internal/tasks/lease_cmd.go`) | one loop iteration, or one outside holder's command/process | process lock |
| 3 | **Checkout** | kernel flock, `.locks/loop-<sha>.lock` | `lockLoopCheckout`, `internal/loop/lock.go` | one whole `coop loop` run | process lock |
| 4 | **Ref** | kernel flock, `.locks/ref-<sha>.lock` | `LockRefAuthority`/`EnterRefAuthorityWindow`, `internal/tasks/refauthority.go` | validate→finalize→consume only (short) | process lock |

The invariant all four protect: **exactly one writer acts on a task, and on the checkout, at a
time — and when that can't be proven, refuse rather than act on unvalidated state.** Two more
narrower locks exist beside these (the interactive session lock, `lockInteractiveSession` /
`lockSessionProducer` in `internal/cli/commands.go`, which serializes only a session-discovering
adapter like codex; and the completion-window index lock, `internal/tasks/completion.go`, an internal
integrity journal) — real, but scoped to one adapter or one bookkeeping structure rather than "who may
act on this task," which is why they aren't in the headline four.

Authorities 1, 2, and 4 live together in `internal/tasks`. Authority 3 (checkout) lives in
`internal/loop/lock.go`; the two narrower locks stay beside their owners.

## The two KINDS of authority — this is the whole design

Authorities 2-4 are **process locks**: a kernel flock, bound to an open file description, that dies
with the process holding it. An unheld flock is definitionally unleased — `observeTaskLease`
(`internal/tasks/lease.go`) states this outright: "An unlocked or missing lock is unleased even
if a crashed controller left stale metadata behind; only a HELD lock means another controller owns
the work." PID, run-id, and heartbeat are recovery evidence and UI only, never authority
(the `TaskLeaseOwner` comment in `internal/tasks/lease.go`). That evidence is what `coop tasks ls`
reads on a done row: lease metadata left with nothing holding the lock and no completion receipt
means a loop moved the task and stopped before co:op accepted it, so the row says "Its loop stopped
before co:op accepted it · finish it: coop loop" until the next loop's start settles it
(`unacceptedCompletion` in `internal/tasks/cmd.go`, `RecoverInterruptedCompletions`). No record
keeps that loop's own command before the acceptance, so the row names plain `coop loop`.

A loop lease keeps both its queue and its task open while the worker runs. The
handles follow an ordinary state change. If someone replaces either folder,
the same name cannot inherit that assignment. CheckAssignment checks the
pinned queue and the current path independently. After the worker retires,
the loop checks before cleanup and compares the completion receipt to the
held folder. This check lasts one attempt. The durable records still govern
restart and fork ownership.

Authority 1 (owner) is deliberately NOT a process lock, because `coop tasks claim` exits
immediately — there is no process left to hold anything. A human's ownership has to outlive the
command that asserted it, and a sandbox assignment must likewise survive stop/crash. It is a
**durable typed record**: written once, read by every future
scan, and cleared only by an explicit act. This is why a claim can NEVER be inferred stale by mtime,
PID liveness, or heartbeat age (unlike a lease, which a heartbeat CAN mark `leaseStalled` for display,
though even a stalled lease still blocks nobody but its own kernel lock) — a timeout can't distinguish
"went quiet for a good reason" from "abandoned," and guessing wrong is the 2026-07-25 dogfood incident
this authority exists to fix: the loop adopted a task a founder had claimed, because claim held no
lease and left no record, so `AssignLoopTaskExcept` (`internal/tasks/audit.go`) saw a free flock
and took it.

## How claim and lease interact — claim wins unconditionally

An outside holder follows the claim, too: `coop tasks lease` binds to the agent above it, and when that ancestry is already gone (a backgrounded holder from a short-lived tool shell) it binds to the live process on the task's owner record, so the claim and the lease name the same agent and `done`/`block` by that agent can stop the holder (`stopOwnLeaseHolder`). A claim bound to a process another operating system recorded (a state folder shared with a Linux container) counts as live, because this kernel cannot check that pid (`processidentity.Foreign`): pre-flight keeps it, `coop tasks ls` shows "PID 4242 on Linux", and a holder never binds to it, since it could never see that process exit.

A forced takeover (`coop tasks claim --force` over a live claim) ends the displaced process's work on both authorities. On the owner record it writes `taken_from_pid`/`taken_from_start`, the displaced process's identity (`claimTaskOwnerRecord`). `done`, `block`, `release`, `lease` and a plain re-claim on the host, and every box task tool through `boxClaimRefusal`, refuse exactly that process with one message naming the new holder (`takenOver`), whoever forced the claim, while that claim stands: its process runs, or a person holds it. A person's claim binds to no process, so a liveness rule alone could never protect it: an agent's plain claim over it is refused by name (`personClaimRefusal`), on the host as in a box, and only `--force` takes it; a person re-takes their own unbound claim freely. A forced claim over a person's says whose it took ("Took over from alice."), in its output and in `log.md`, but marks nobody as displaced (`claimTakeover.note`). On the lease, the takeover stops that process's `coop tasks lease` holder the way `done` stops your own (`stopLeaseHolderBoundTo`, verified controller identity, never a loop iteration), so `coop tasks ls` shows one holder. Ending the lease alone is not enough: `done` by the displaced process used to stop its own holder and complete the task it no longer owned. The mark survives later claims until the displaced process takes the task back with `--force`; a forcer whose own process stopped protects nothing, as any stopped claim.

`skipOwnedCandidate` (`internal/tasks/audit.go`) checks the claim record BEFORE `TryTaskLease`
even runs, for every in-progress AND todo candidate: an owned task is skipped like a busy lease, never
leased, regardless of whether its lease actually is free. This ordering matters for the race between a
human claiming a todo task and the loop scanning the same instant: `tasksFolderMoveWith`'s claim path
(`internal/tasks/cmd.go`) writes the owner record BEFORE it moves the folder, and rolls the record
back if the move then loses the race — so the record is visible to any concurrent scan from the
instant a claim begins, not from whenever its folder move happens to land. The record is cleared by
`done` (`CompleteTrustedTask` for interactive completion; `FinalizeForkCandidateTask` for an exact
reviewed fork candidate), `block` (`tasksFolderBlock`), `unblock`
(`moveBlockedAuditUnblock`), the explicit `coop tasks release <id>` (`ReleaseTrustedTask`),
`coop loop --preflight` finding the bound process gone and no saved work left (`ReleaseGoneOwners`), and `coop tasks rm`
removing the task with its records (`removeTaskFolderAndRecords`). Release is not a bare record deletion: it takes the SAME authority flock + owner lock
`BlockTrustedTask` takes, re-resolves the exact instance, refuses a fork-owned task / a foreign live
lease / a claim another live process holds, returns the folder to `00_todo/` while the claim is
still held, and only then clears it — so an interrupted release leaves the task claimed in todo,
which an identical retry finishes. `coop tasks ls` tags an owned in-progress row "claimed by
`<user>` (PID n)" (`inProgressMarker`); an unclaimed, unreserved row carries no marker, because
"unleased" was a word for a non-event.

## An editor session's claim follows its thread

A claim made through an editor session's task tools names the `coop acp` supervisor that serves the
session (`sessionTaskClaimant`, `internal/cli/session_tasks.go`). It cannot name the thread: one
task-tools server serves every thread of a box, and nothing in a tool call says which thread made
it. The thread's binding carries the link instead. Every binding a supervisor saves names that
supervisor (`supervisor_pid` and `supervisor_start`, set by `ThreadBindings.ServedBy` in
`internal/acpctl/bindings.go`). When an editor's `session/load` or `session/resume` binds a thread
whose binding names another supervisor, the new one waits in the background until the old one is
provably gone, then moves the old one's in-progress claims to itself (`threadClaims`;
`AdoptSessionClaims` in `internal/tasks/session_claim.go`). Only the process on the record changes,
under the task's lease lock and owner lock, taken in that order, where the record and its process
are read again. Each adopted task's `log.md` gets one note naming the claimant and both PIDs, as
pre-flight notes a claim it releases; a note that cannot be written does not undo the adoption. The
agent comes back to tasks that are still its own: `tasks_complete`, `tasks_block` and
`tasks_release` need no new claim, the queue shows a live claim, another agent's plain claim is
refused and pre-flight keeps it.

**The scope is the supervisor, not the thread.** The new supervisor takes every in-progress claim
the old one held, including the claims of threads the person did not reopen. They stay claimed
while the new editor session lives, exactly as they did before the restart, and read as stopped
again when it ends. This is deliberate: a tool call cannot name its thread, so a claim cannot be
tied to one. It also means that if two threads of one old supervisor reopen under two new
supervisors, the first load takes all the claims and the other thread's agent finds its tasks held
by a live process.

The wait has no end of its own. One waiter per old supervisor, however many of its threads reopen,
checks each second for the first minute and each half minute after that, until the old supervisor
is gone or the new one stops. So a second editor window keeps its claims for as long as it runs,
and they follow whenever it exits. A load never waits on any of this or fails by it.

A task somebody holds a lease on is left while the lease is held, as `tasks_claim` would be
refused there, but it is not given up. The lease is often one tied to the old supervisor: a
`coop tasks lease` holder bound to its claim ends up to two seconds after it (`leaseHoldPoll`), so
it is usually still held when the claims move. `AdoptSessionClaims` lists such a task apart
(`LeasedClaim`), and the same waiter tries it again (`RetryLeasedClaims`, which reads only that
task) on the same schedule, each second for a minute from the first pass and each half minute
after, until its claim moves, it no longer names the old supervisor (or cannot be read), or the
new one stops. Nothing is ever adopted through a held lease, and no other skip is tried again.

What it leaves alone: a supervisor that still runs or that this kernel cannot check (a live claim
still moves only by a person's `--force`), a thread `session/new` just made, a fork assignment, a
person's claim, a claim that changed hands, a claim under the old PID with another start token, a
claim left on a todo task, and a task a forced claim took from the adopting supervisor. It reads
the queues as the box's task tools do (`ReadTaskTreeBelow`), so a queue reached through a link is
refused, not followed.

Known gaps. A `SIGHUP` reload of the new supervisor during the wait, or while a leased task waits,
loses the adoption: the re-exec ends the waiter, and the thread's binding already names that
process, so the old supervisor is reported again only if another of its threads is reopened.

Owner decision (2026-11-29): no hold once the editor's process is gone, so a loop or another agent
may take the task and continue from its notes; a reopened thread gets its claim back only if the
task is still free.

A queue read frees such a claim (`ReleaseEndedClaims`, called by `coop tasks` and `coop status`).
The record stays, marked `Released`, and every reader says that the task has no owner. Only
`AdoptSessionClaims` and a saved completion request of that same session still read it. A new claim
replaces it, and a lease or a pre-flight deletes it. A task that a stopped session's checkout
still holds work for keeps its claim (`box.SavedWorks`).

## Why checkout and ref are separate short-lived locks, not one big one

`lockLoopCheckout` stops two `coop loop` processes from sharing a worktree at all — held for the
WHOLE run. `LockRefAuthority` is a narrower, MUCH shorter lock inside a single loop's own iteration,
covering only the gap between reading a validated `headAfter` and actually consuming task authority
for it (finalizing, writing the receipt, clearing an audit-reopen record) — see
[[loop-range-rejects-outside-commits]] for the full incident and mechanism. Widening either lock to
cover the other's job would either serialize parallel forks that must stay parallel (checkout is
keyed per resolved WORKTREE path, never the repo name, exactly for this reason — see
[[isolate-state-dont-serialize]]) or hold a lock for an entire box run when only a few filesystem
operations actually need it exclusive.

## Lock nesting follows the owning workflow

- Host `tasks done` takes ref authority before attempting short task-completion authority;
  that task acquisition is nonblocking (`queue.go`, `CompleteTrustedTask`).
- A loop holds checkout and iteration lease before entering its short ref validation/consume
  window (`loop.go`). It does not acquire a second iteration lease inside that window.
- Fork landing holds its lifecycle lock and takes ref authority for the parent fast-forward and
  durable landed-journal write. It releases ref authority before finalizing each exact assigned
  task under task authority (`advanceTaskLand`, `FinalizeForkCandidateTask`).

There is no universal ref-before-lease order. Review blocking acquisitions and release boundaries
against the owning caller; do not merge locks with different lifetimes or resurrect trailer-only
queue reconciliation in place of the durable candidate-land journal.

## Where the durable ones live

Claim's record sits beside the lease authority's OWN durable siblings — `<key>.json` (lease
metadata), `<key>.reopen.json` (audit-reopen), `<key>.departure.json` (trusted-done departure) — all
in the same host-only, non-cache registry described by [[task-authority-registry-is-durable-state]].
Same `LeaseAuthorityKey` derivation (`sha256(resolved-queue-root + NUL + task-id)`, the queue root
being the `.agent/tasks` folder), same `AtomicWriteTaskFile`, same strict "reject a body whose
TaskID doesn't match" validation. `coop tasks rm` removes it alongside every other per-task record
(`removeTaskFolderAndRecords`, `internal/tasks/cmd.go`) so a deleted task's claim can't outlive the
task itself. See [[task-state-is-the-folder]] for the repo-local queue these authorities sit beside
but never replace — the folder is still the only source of a task's lifecycle STATE; these four
decide who may act on it.

A folder or a whole queue deleted by hand leaves its record. When the ID is added again, the strict
read (`ReadTaskOwnerRecord`) refuses the record as a claim on an earlier folder (`staleClaimError`,
from `ownerRecordOfInstance`): an identity file is absent from a folder that is there, or the
identity files name another instance. The new folder therefore never inherits a fork assignment or
a lease. A folder that is still missing stays a plain error, because it may be moving. Every caller
that judges or shows a claim reads through `ReadTaskClaim` or `taskOwnerLock.readClaim`, which
return a person's or process's record as the claim on the task: claim, release, block, unblock,
done, rm, pre-flight, the loop, the fork loop and the board judge it by the usual rules, and claim
notes the replacement in `log.md`. The record is never written back on the new folder
(`writeTaskOwnerRecord` refuses a record that names another instance), so session adoption skips it
and an unblock rollback leaves it cleared. A fork's record stays refused, because its projection
names that folder, and the host task commands name the one way out (`earlierForkRefusal`,
`cmd.go`): `coop fork rm <fork> --force`. Another fork's assignment scan
(`forkAssignmentCandidates`) skips that task as held, as the plain loop's `skipOwnedCandidate` does;
it once failed the whole scan, so no fork took any task. The fork's state still counts the
assignment and its proposals (`ReadForkTaskStateSummary`, through `deletedFolderAssignment`),
naming it in `DeletedTasks` so `coop fork rm` offers no `--loop` for it and does not promise to
return it. A task whose folder is gone and not added again counts the same way, from the
unvalidated record, also when that record is gone or another assignment's. The journaled discard ends either (`discardReplacedForkAssignment`, or the
missing-task branch of `discardForkAssignment`, both through `endForkAssignment`): the record goes
only while it is still that exact assignment (`isForkAssignment`), any folder there now stays as it
is, and the index goes. Whether the folder was replaced is judged by `assignedFolderReplaced`: a
folder without its identity file counts as replaced, even with the assigned folder's inode, because
Linux (ext4 on CI) gives a folder made again the inode of the one just deleted; the inode alone never
proves the folder is the fork's, so the discard leaves it as it is. A whole queue deleted and not added again ends
the same way: the record's key (`LeaseAuthorityKey`, through `evalSymlinksOfGone`) keeps the names
of a path that no longer exist under the real path of the rest, so it is the key the record was
written under, and the discard reads a gone queue as holding no task (`currentTaskOrGoneQueue`). The fork's own loop stops on such an assignment instead of skipping it, in
`recoverForkAssignmentIndexes` or `forkAssignmentCandidates`, with `ownEarlierFolderRefusal`: it
names the task and `coop fork rm <fork> --force`. A box's task tools refuse it in words that name no
host command.

## Changelog

- 2026-12-29 — pre-flight keeps an ended session's claim while co:op can still publish or close its saved work.
- 2026-12-28 — a queue read frees the claim of an ended session (`ReleaseEndedClaims`).
- 2026-12-28 — the read-only lease probe is `observeTaskLease`.
- 2026-12-25 — Verified the assignment and interrupted completion entry points after private checkout migration.
- 2026-12-23 — Kept loop assignments bound to their acquired folders through terminal validation and receipt publication.
- 2026-12-12 — a task folder without its identity file counts as replaced in a fork discard (`assignedFolderReplaced`): the inode-only fallback failed on Linux, which reuses a deleted folder's inode
- 2026-12-12 — `coop fork rm --force` ends an assignment into a whole queue deleted and not added again (`evalSymlinksOfGone`, `currentTaskOrGoneQueue`) (task 2026-12-12-let-coop-fork-rm-finish-when-the-fork-s-whole-ta). Checked lease.go and discard.go.
- 2026-12-12 — the owning fork's loop stop on an assignment of a deleted or replaced folder names the task and `coop fork rm <fork> --force` (`ownEarlierFolderRefusal`) (task 2026-12-12-name-the-next-command-when-a-fork-s-own-leftover). Checked assignment.go.
- 2026-12-11 — other forks skip a task with a fork's assignment on an earlier folder instead of failing their whole scan; `coop fork rm --force` also ends an assignment whose task folder is gone and not added again; `ReplacedTasks` is now `DeletedTasks` (task 2026-12-11-keep-one-fork-s-leftover-record-from-stopping-ta). Checked assignment.go, discard.go, owner.go, lease.go and forkctl/rm.go.
- 2026-12-11 — a fork's assignment on an earlier folder of its task now ends when the fork is deleted (`discardReplacedForkAssignment`); the host task commands name `coop fork rm <fork> --force` and a box still only reads the refusal (task 2026-12-11-let-a-command-clear-a-fork-assignment-whose-task). Checked cmd.go, discard.go, owner.go, session_claim.go and forkctl/rm.go.
- 2026-12-11 — a claim on an earlier folder of its task (folder or queue deleted by hand and added again) is refused in words by the strict read and judged as the task's claim through `ReadTaskClaim` and `taskOwnerLock.readClaim`; a fork's stays refused (task 2026-12-11-a-claim-left-by-a-deleted-task-folder-blocks-cla). Checked owner.go, identity.go, cmd.go, audit.go, assignment.go, queue.go and session_claim.go.
- 2026-11-29 — recorded the owner's accepted no-hold policy; checked `ReleaseGoneOwners` and `adoptSessionClaim` against the existing behavior.
- 2026-11-28 — `coop tasks ls` marks a done task whose loop stopped before co:op accepted it, from the lease metadata left behind and the missing receipt (task 2026-11-28-clear-a-killed-loop-s-execution-record-and-its-d). Checked cmd.go, lease.go and audit.go.
- 2026-11-28 — a claim the adoption leaves because somebody holds a lease on its task is tried again by the same waiter, on its schedule, until it moves or stops being the old supervisor's (`LeasedClaim`, `RetryLeasedClaims`); the "skipped once" gap is gone (task 2026-11-28-retry-an-adopted-claim-that-a-lease-held-back).
- 2026-11-28 — follow-up to the adoption after two reviews: it notes each adopted task's `log.md`, leaves a leased task, reads queues through real folders only, and waits with one waiter per old supervisor for as long as the new one lives (the two-minute end is gone). The card now says the scope is the supervisor, not the thread, and that a `SIGHUP` reload during the wait loses the adoption.
- 2026-11-28 — a supervisor that reloads an editor thread adopts the claims of the gone supervisor that last served it (`AdoptSessionClaims`); the thread binding names its supervisor. Three tasks of a Codex thread had read as stopped for hours after an editor restart, and a sweep took one (task 2026-11-28-a-restarted-editor-session-takes-its-tasks-claim).
- 2026-11-17 — an agent's plain host claim over a person's claim is refused and names the person; `--force` takes it over (task 2026-11-17-decide-whether-an-agent-s-claim-may-replace-a-pe).
- 2026-11-17 — named tasksFolderMoveWith, listed every owner-record clearer (ReleaseGoneOwners, removeTaskFolderAndRecords) instead of "nothing else", and added the files the card names to sources (audit K6-4, K6-5, K6-9; checked internal/tasks/cmd.go, audit.go, internal/loop/loop.go).
- 2026-11-04 — the paragraph on where the authorities live keeps only which package holds which. The
  account of the 2026-08 extraction, and of an `internal/authority`+`internal/taskq` split that was
  never built, is gone (the 2026-08-10 entry below records the move). Verified `LockRefAuthority`
  and `lockLoopCheckout` against internal/tasks/refauthority.go and internal/loop/lock.go.
- 2026-10-17 — replaced the line-number citations with the functions they meant (adding
  `lockInteractiveSession` and the `TaskLeaseOwner` comment) and corrected two renamed identifiers:
  `leaseAuthorityKey` is now the exported `LeaseAuthorityKey` (same sha256 of root + NUL + id) and
  `lockRefAuthority` is `LockRefAuthority`; verified against internal/tasks/lease.go,
  refauthority.go, queue.go and internal/cli/commands.go. The key hashes the task-QUEUE root
  (`.agent/tasks`, as `observeHeldTaskLease` derives it), not the repository root.
- 2026-10-17 — a claim whose start token is the other platform's shape is no longer judged gone:
  `ownerProcessLive` counts it live, its label names the system, and `bindLeaseToClaimant` skips it.
  Verified against claimactor.go, owner.go and lease_cmd.go (task
  2026-10-17-stop-judging-a-fork-pidfile-s-process-dead-becau).
- 2026-09-27 — deleted the uncalled trailer-based reconciliation path. Rechecked host completion,
  loop iteration and journaled fork landing; replaced the obsolete universal lock-order claim with
  their actual acquisition and release boundaries. Runtime locking is unchanged.
- 2026-09-11 — `coop tasks release` became a guarded todo transition (`ReleaseTrustedTask`), not a
  record deletion: same locks as `block`, refuses fork-owned / foreign-lease / foreign-live-claim,
  moves before it unclaims so a retry finishes an interrupted one. The list's "unleased" marker is
  gone. Authority semantics are otherwise unchanged.
- 2026-09-03 — re-verified the authority model after deleting the retired audit-history algorithm;
  refreshed shifted `internal/tasks/audit.go` line citations. Authority semantics are unchanged.
- 2026-08-28 — generalized durable claim authority into typed human-or-fork ownership. A fork
  assignment survives process exit and clears only through exact candidate land or journaled discard;
  the short iteration lease, checkout lock, and ref window keep their existing scopes.
- 2026-08-25 — removed the duplicate task-local lease flock and metadata; authority 2 is now exactly
  one host-only, inode-rechecked flock, while unleased in-progress task adoption remains unchanged
- 2026-08-25 — replaced Fleet terminology with direct parallel forks and removed the stale claim
  that checkout authority remained in `internal/cli`; it has lived in `internal/loop/lock.go` since
  the loop-engine extraction already recorded below.
- 2026-08-10 — **the 2026-08 authority-package extraction**: authorities 1 (claim), 2 (lease), and 4
  (ref) — plus the folder-task model and the trusted completion audit — moved out of `internal/cli`
  (`tasklease.go`, `taskcmd.go`, `tasks.go`, `taskwatch.go`, `backlog.go`, `completionwindow.go`,
  `controller.go`, and the `fork_loop.go` ref-authority slice) into `internal/tasks` as ONE package
  (~20.5k lines, the largest of the 2026-08 extractions). Every path and file:line citation in this
  card updated to match. Authority 3 (checkout) and the two narrower locks (interactive session,
  completion-window index) stay in `internal/cli`, unmoved — `lockLoopCheckout` has no mover-file
  caller, unlike `lockRefAuthority`, whose caller inside the new package (`tasks.go`'s `done` verb)
  is what forced authority 4 to move now rather than later. Added the "lock ordering" section above
  (ref acquired before lease, never the reverse) as a documented invariant for the first time — it
  was already true of the code, just never written down; no mechanized `check:` yet, queued as a
  follow-up. This card is now also `internal/tasks`'s package doc (its own file header points here).
- 2026-08-09 — created, closing the two open rows in this map's original sketch (spec.md of task
  2026-07-25-design-durable-ownership-for-human-claims-and-lo): claim (this task, the 2026-07-25
  dogfood incident) and ref (landed same day as b91b51a, `2026-07-26-serialize-live-head-authority`).
  Lease and checkout were already real; interactive-session and completion-window locks noted as
  real but out of the headline four (narrower scope: one adapter / one bookkeeping journal, not
  "who may act on this task").
- 2026-08-10 — line citations refreshed for the loop-engine extraction: `lockLoopCheckout` moved to
  `internal/loop/lock.go` and `lockSessionProducer` landed beside its one wrapper in
  `internal/cli/commands.go` (`internal/cli/fork_loop.go` is retired). Both bodies are unchanged,
  and the four-authority model is untouched.
- 2026-09-06 — an agent's claim is bound to its process identity and released by pre-flight once that process is gone; a person's claim (made at a terminal) stays unbound. The lease stays the only live-work authority.
- 2026-09-06 — `coop tasks lease` lets an outside agent hold the iteration lock; the loop treats it like another iteration (skip, then resume once released).
- 2026-09-06 — a `coop tasks lease` holder that finds no agent above itself (its tool-call shell exited right after the fork, so it was reparented to init before it looked) follows the task's live claimant instead (`bindLeaseToClaimant`, `internal/tasks/lease_cmd.go`); only a person's claim or a gone claimant leaves it unbound. Found when `done` refused a holder started with `nohup … &`.
- 2026-11-06 — a forced claim marks the displaced process on the owner record (`taken_from_pid`/`taken_from_start`) and stops its `coop tasks lease` holder; `done`, `lease` and a plain re-claim by that process are refused (`takenOverRefusal`). Found by QA: the old holder kept its lease beside the new claim, and its `done` stopped its own holder and completed the task (task 2026-11-06-make-a-forced-task-claim-end-the-old-lease-and-f).
- 2026-11-06 — `block` and `release`, on the host and through the box task tools, refuse the displaced process too, with the same message (`takenOver`, `boxClaimRefusal`); the refusal holds only while the forced claim stands (task 2026-11-06-stop-a-displaced-process-from-blocking-or-releas).
- 2026-11-06 — a claim by an agent over a person's names the person, forced or not (`claimTakeover.note`); QA found `--force` over a terminal claim named nobody. The mark an earlier forced claim left stays as it was (task 2026-11-06-fix-four-task-command-slips-found-in-the-re-test).
