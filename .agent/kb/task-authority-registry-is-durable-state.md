---
name: task-authority-registry-is-durable-state
description: host-global task ownership and completion trust live in ~/.local/state/coop/task-leases; records are read plainly; completion-window locks and daily gone queues' locks are unlinked under an inode re-check
subsystem: tasks
sources: [internal/tasks/lease.go, internal/tasks/lease_sweep.go, internal/tasks/loop_note.go, internal/tasks/completion.go, internal/tasks/audit.go, internal/tasks/candidate.go, internal/tasks/committed_block.go, internal/tasks/owner.go, internal/tasks/assignment_registry.go, internal/tasks/main_test.go, internal/tasks/pending_review.go, internal/tasks/pending_review_board.go, internal/cli/session_cmd.go, internal/testutil/teststate/teststate.go]
updated: 2026-12-28
---
Everything that decides whether a task is *really* finished lives OUTSIDE the repo, in one
host-global registry: the `<sha>.lock` files whose kernel flock makes one controller the single
writer for a task (and which carry the completion receipt in their bytes), `<sha>.json` lease
metadata, `<sha>.reopen.json` audit-reopen authority, `<sha>.departure.json` trusted-done
departures, `<sha>.committed-block.json` (the loop saw one attempt commit the task and then block
it; a person's answer to `coop tasks unblock` turns it into re-close authority), and `<sha>.windows.json`, the
completion-window journal crash recovery replays.
Filenames are `sha256(resolved-repo-queue-root + "\x00" + task-id)`, so the registry is
location-independent: moving the registry itself never renames a record.

**A close's completion window watches one task.** Loop, review and reopen windows fingerprint
every archived task at the start and again at the end, and journal that whole baseline. A close
(`completeTrustedTask`: `coop tasks done`, a box's `tasks_complete`, `--from-fork`) moves only its
own task, so its window carries `OnlyTask`: the baseline holds that task when it was already done,
the audit reads it alone (`doneTasks`, by its exact folder name), and the departure check looks it
up alone. Recovery still returns the task a crashed close moved to done without a receipt.
`classifyCompletionCandidate` calls every other task unchanged for such a window, because recovery
classifies each window's candidates against every leftover window, and a task outside the window's
baseline would otherwise count as a new arrival and leave done. Another task that reaches done or
changes there during a close is left to the windows that read the whole archive. With 2,334
archived tasks this took `coop tasks done` from 1.11 s to 0.14 s (median, load 7). A close refused
before it writes (before `clearLeaseCompletionReceipt`) closes its window; one that fails or stops
after that leaves it for recovery (`Abandon`), so such windows can outlive a command. `coop tasks
rm` deletes a removed task's dead one-task windows and must never clear `OnlyTask`: an empty one
turns the window into a whole-archive window with a one-task baseline. A co:op from before
`OnlyTask` would drop the field, read the window as one over the whole archive with an empty
baseline and take every archived task without a receipt out of done; so while the index holds a
window of one task it is written as version 2 (`completionWindowOneTaskVersion`), which those
builds refuse, and as version 1 again once none is left. Fork landing (`FinalizeForkCandidateTask`)
moves one task too and opens the same one-task window, closed when it is refused before its first
write (`syncProjectionTree`): its window went from 1.11 s to 12 ms with 2,300 archived tasks. A
close walks the trailer history once (`closeHistory`), for the binding count and the host's proof
of the binding (`hostCommit`) alike.

**A window's pass costs one lookup per archived file, and that is its floor.** A fingerprint holds
metadata only: inode, change time, size and mode of the task folder and of every path below it. The
pass opens no `task.md`; only a task it returns is parsed. Never skip a folder because an earlier
pass saw the same folder times: writing into an existing file changes that file's change time and
not its folder's, so the only proof that nothing below changed is the lookup of every file, which is
the fingerprint. Fingerprinting only folders that moved into done misses the same write. Loop boxes
mount the queue read-only, but a review with a writable repository can reach it through its project
services, and so can anyone on the host.

Typed v2 owner records and their generation reverse indexes now live in this same authority root.
A human claim and a fork assignment are two kinds of the same durable ownership boundary; an old
binary rejects v2 instead of treating a sandbox-owned task as free. Reverse indexes retain the
canonical root (including an explicit external `--tasks` queue), exact task instance, projection,
assignment, and generation even if the folder later moves or a configured queue disappears.

The same registry is the sole iteration-lease store. co:op does not mirror its flock or heartbeat
into a task's provider-writable `tmp/`; observation and recovery consult only the host records.
Two more records there are display evidence for `coop tasks watch`, never authority: a released
lease's `<sha>.holder.json` (who last held the task; `coop tasks rm` deletes it with the task's
other records), and each queue's `<sha(root + "\x00")>.loop.json`,
the note of the loop run working it (`NoteLoopRun`: a person stopped it, or it waits out a usage
limit until a time). A run's note replaces the last run's when it starts, and the board believes it
only for a task whose last holder is that run, so an old stop never explains a later crash.

**A board reads pending final reviews one task at a time, and never lists the registry.**
`PendingReviews` (`internal/tasks/pending_review_board.go`) reads them for `coop tasks` and
`coop tasks watch --json` by name, one plain read for each task the board already lists, which
costs what the owner record does (about 20 ms for 1,000 tasks). It walks no history, rewrites no
record and waits for no lock, and a record that does not read comes back as a problem instead of
failing the board (`coop tasks` then points at `coop tasks watch`). Listing the registry looks cheaper and is not: on 2026-11-28 the owner's held
93,848 files, 86,593 of them locks, and one listing took 230 ms warm and 840 ms cold, for every
queue of a project. A loop's start and `coop tasks done` pay that once; a board that refreshes
cannot. The price is that a record whose task folder is gone does not show; a loop's start names
it. `LoadPendingReviews` is the loop's read and must never be a board's, because it stamps a
reopened record on every load and walks git. Two more traps. Every task a *running* loop completes
has such a record until that loop's own review clears it, so `coop tasks` first asks the checkout's
run lock (`loopRunning`, a shared probe of `HoldLoopRun`'s lock that creates nothing and never
waits) and names only what a stopped loop left; the JSON lists them all and marks those with
`loop_running`. A task parked in `50_blocked/` is left out of the line too: no review runs on it
until a person answers, so `coop loop --review-only` could not finish it and "Answer blocked tasks"
already asks. And `Plan.CreatedAt`, when that loop started, is the only time in a record that a
later load does not rewrite.

`leaseAuthorityRoot` (`internal/tasks/lease.go`) resolves
`$HOME/.local/state/coop/task-leases/v1` on both Darwin and Linux, the same durable family as the
session store's `defaultSessionStateRoot` (`internal/cli/session_cmd.go`) and intentionally not
XDG-configurable. `OpenLeaseAuthorityRoot` creates that directory with owner-only permissions.

**No box reaches the registry, so it is read plainly.** Its records go through `readLeaseRecord`
(`config.ReadRecord`: read, decode; the caller checks version and meaning), not the bounded,
no-follow `ReadTaskMetadataFile` that task folders need. A same-user host process is not in the
threat model (owner decision 2026-10-15).

**A lock is exclusive only while nobody unlinks it.** flock binds a process to an INODE, never to a
name. co:op unlinks completion-window locks (`removeLeaseAuthorityLock`) once their id has left the
completion-window index, and, since 2026-12-14, a gone queue's locks from the daily pass. So
`lockLeaseAuthorityWith` re-checks after each flock that the name is still the file it holds
(`fstat(fd)` vs `lstat(name)`, `leaseLockStillLinked`) and locks the file there now if not. Opening
keeps an `O_EXCL` creator election: `os.Root`'s plain `O_CREATE` returns "no such file" to a racing
creator on darwin, and a collision whose reopen finds the file unlinked elects again. See
[[task-state-is-the-folder]] for the repo-local queue, which did NOT move.

**The daily pass removes a gone queue's lease records.** A key is a hash, so each lock a lease may
create (every one but a completion window's and a loop's run lock) gets `<key>.task.json` naming its resolved queue root
and task id (`writeLeaseIdentity`, under the held lock, once). `SweepGoneLeaseRecords`
(`internal/tasks/lease_sweep.go`, from `cli.reapTemp`, bounded per pass) reads those records, and
for a queue whose repository `forkspace.ProjectGone` calls gone (`<repo>/.agent/tasks` is judged by
`<repo>`; a missing parent folder keeps it) takes the lock `LOCK_EX|LOCK_NB`, re-checks its inode,
and removes `.json`, `.holder.json`, the lock (while held) and the identity record, last. Every other
record of the task stays, and so does any lock of a queue that exists, a removed task's included:
taking `LOCK_EX` there could make a completion scan's probe busy (below), and a task of that id can
come back. A lock from before identity records names nothing and stays until a lease takes it
again: on 2026-12-14 the owner's registry held 87,905 such locks, about 74k from September test
queues, which no record can tie to a queue.

**Nobody removes an unnamed lock, and run locks still make new ones.** `coop tasks rm --old-locks`
and the run lock's `<key>.run.json` mark that kept it out of that removal are gone (owner decision
2026-12-21). A `.run.json` file left from before is read by nothing. `lockLoopRun`
(`internal/tasks/audit.go`) keys a lock by a folder's device and inode, not by a queue and task,
so it writes no identity record. A loop takes one for its checkout (`HoldLoopRun`). A close of a task
that several commits are bound to takes one for the queue folder and for every folder above it, up to
`/` (`lockLoopRunsAbove`). Each is an empty file that stays, one per folder: a later loop or close
reuses it, and a folder made again gets a new one. On 2026-12-28 the owner's registry held 6,705
empty unnamed locks. Eight made in the same minute of 2026-12-27 were the run locks of this
checkout's `.agent/tasks` and the seven folders above it. They take no disk blocks.

**Tests never touch the real registry.** A test binary must set `COOP_TEST_LEASE_AUTHORITY_ROOT`
(its `TestMain` calls `teststate.Isolate`, which sets it with co:op's other state roots; see
[[test-state-isolation]]), and `leaseAuthorityRoot` returns an error when it doesn't. Before that
refusal, `internal/loop` had no `TestMain`, and each `make check` left
about 250 files in the developer's registry: on 2026-10-06 the owner's held 121,966 files (180 MB),
2,236 of its 2,248 pending-review records naming deleted `/var/folders` test workspaces.
`LoadPendingReviews` lists this host-wide folder, so its 4,096-record bound counts only the
selected queues' records; counting every queue's let leftovers elsewhere stop a final review.

Pending-review discovery takes a shared flock on the registry directory before opening the
descriptor it lists; pending-record writes and removals take it exclusively
(`openPendingReviewRegistry`). Direct btrfs measurements found unchanged records disappearing
from all three scans during atomic replacement. A miss can omit review work, skip the carry of
reopened authority after signing, or report no pending review. `loadPendingReviews` releases the
listing lock before reading records by name and doing lifecycle work: task locks precede the
registry lock, never the reverse. The other two scans hold it through their read-only decoding.
The board and owner readers still read by name without this lock. No new lock file or format is
introduced; older binaries do not take the directory lock and can still race.

**Cleaning the registry is not free space.** Of those 180 MB, 75,613 empty `.lock` files took
0 bytes; the space was one 4 KB block per small record (`.windows.json` alone 94 MB). A cleaner
that unlinks locks relies on the inode re-check above, and must not take `LOCK_EX` on a done task's
lock: `inspectTaskCompletionReceipt` probes it with `LOCK_SH|LOCK_NB`, and a busy probe makes the
completion-window scan treat that task as changed, which can move it out of done. The two design reviews of 2026-10-06 are in the archived task
2026-10-05-task-lease-authority-keeps-every-lock-file-it-ev.

## Changelog
- 2026-12-28 — run locks (`lockLoopRun`) still create empty unnamed locks; the card said nothing does.
  Traced by matching the registry's lock names to folder keys (task
  2026-12-28-kb-card-says-nothing-creates-empty-unnamed-locks).
- 2026-12-28 — a window's pass opens no archived task.md and walks each folder through one handle;
  recorded why an earlier fingerprint cannot be reused (task
  2026-12-28-every-attempt-fingerprints-the-whole-archive).
- 2026-12-21 — removed `coop tasks rm --old-locks` and the run-lock mark (that day the owner's
  registry held no empty unnamed lock among 29,538 files).
- 2026-12-14 — `coop tasks rm --old-locks`, the person-run removal of old locks no record names,
  under a shared non-blocking lock (same task).
- 2026-12-14 — lease identity records, the daily sweep of gone queues' lease records, and the
  post-flock inode re-check back in `lockLeaseAuthorityWith` (task
  2026-12-14-retire-task-lease-records-whose-task-and-queue-a).
- 2026-12-12 — fork landing opens a one-task window; a close walks the trailer history once (task 2026-12-12-speed-up-fork-landing-and-cut-the-git-calls-in-c). Checked candidate.go and audit.go.
- 2026-12-11 — a close's completion window watches only its task (`OnlyTask`); recovery leaves
  other tasks to the windows that read them, and an index holding such a window is version 2 (task
  2026-12-11-make-coop-tasks-done-fast-when-the-archive-holds).
- 2026-11-29 — measured all pending-review scans on btrfs and documented their directory lock
  and lock ordering; by-name owner discovery had no misses during record replacement.
- 2026-11-28 — recorded how a board reads pending final reviews (`PendingReviews`, `loopRunning`),
  why it must not call `LoadPendingReviews`, and what listing the registry measured (task
  2026-11-28-show-a-pending-final-review-on-the-coop-tasks-bo). Its review then took parked
  tasks out of the line, gave an unreadable record its own line and added `loop_running`.
- 2026-11-17 — `defaultSessionStateRoot` lives in internal/cli/session_cmd.go, not
  internal/sessionsvc/http.go (audit find T2-21).
- 2026-11-17 — `coop tasks rm` also deletes the task's `.holder.json` (audit find T2-18).
- 2026-11-06 — only an answer given to `coop tasks unblock` spends `<sha>.committed-block.json`
  (task 2026-11-06-grant-re-close-authority-only-for-the-worker-s-o).
- 2026-11-06 — added `<sha>.committed-block.json` (task
  2026-11-05-let-a-loop-worker-close-a-task-that-committed-bl).
- 2026-11-05 — named the two display records beside the leases, `.holder.json` and the per-queue
  `.loop.json` loop note (task 2026-11-05-record-deliberate-stops-usage-limit-waits-and-se).
- 2026-10-18 — records read plainly through `readLeaseRecord`; the post-flock inode re-check and
  the single-link checks went (task 2026-10-15-read-coop-s-host-only-records-with-one-plain-hel);
  recorded why the re-check is not needed today and when it must come back.
- 2026-10-16 — the per-package lease TestMains became the shared `teststate.Isolate`.
- 2026-10-06 — LoadPendingReviews bounds only the selected queues' records.
- 2026-10-06 — test binaries must name their own registry (internal/loop leaked ~250 files per
  make check); recorded where the registry's space goes and what a lock cleaner must not do.
- 2026-09-03 — removed the retired cache-root detector and migration procedure after inventory
  confirmed the current durable registry is authoritative; re-verified current-root creation,
  path-shape rejection, concurrent opening, and post-flock inode guards against the listed sources.
- 2026-08-28 — added typed human/fork owner v2 records and generation reverse indexes so isolated
  assignments survive process exit, external queue selection, and task folder moves.
- 2026-08-26 — v9 removed automatic cache-root adoption; current state is resolved first, and a
  populated or unreadable retired root now refuses without mutation until an operator migrates the
  whole directory with all older processes stopped
- 2026-08-25 — made the registry the sole iteration-lease authority and heartbeat store; removed
  the provider-visible task-local lock/metadata mirror and its completion-audit fallback
- 2026-08-10 — sources repointed again: `tasklease.go`/`completionwindow.go`/`controller.go` moved
  out of `internal/cli` into `internal/tasks` (`lease.go`/`completion.go`/`audit.go`) whole — the
  2026-08 tasks/lease/completion-audit extraction. The registry's on-disk format and every fact here
  are unchanged (another move-only extraction); see [[task-authority-model]] for the full
  four-authority map this registry backs.
- 2026-08-09 — sources repointed: the sessions service moved out of `internal/cli/session_*.go` into `internal/sessionsvc/`; the facts here are unchanged (a move-only extraction).
- 2026-08-09 — created: registry moved out of `os.UserCacheDir()` to the session store's state-root family, with one-shot locked adoption and a post-flock inode identity recheck at every authority lock site.
- 2026-12-20 — the run lock's own record (`<key>.run.json`) and its re-check after locking: the removal of old locks could unlink a run lock a close held shared, or one a loop was about to take.
