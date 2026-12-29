---
name: fork-lifecycle-state-file
description: one generation-bound owner-v2 file names a fork's detached worker by pid+start token; the parent writes it under the lock its child must take first; unreadable bytes stay held and only pid+start-token — never file age — may decide that worker is gone
subsystem: fork
sources: [internal/forkspace/state_root.go, internal/forkspace/request.go, internal/cli/fork_rework.go, internal/forkspace/loop_background.go, internal/forkspace/log_attempts.go, internal/forkctl/task_log.go, internal/cli/loop_background.go, internal/forkspace/reservation.go, internal/box/authority_mounts.go, internal/forkspace/forkspace.go, internal/forkspace/create.go, internal/forkspace/creating.go, internal/forkspace/merge_records.go, internal/forkspace/state.go, internal/forkspace/generation.go, internal/forkspace/execution.go, internal/forkspace/gitcommand.go, internal/forkspace/gitview.go, internal/forkctl/supervise.go, internal/box/network_recover.go, internal/forkctl/meta.go, internal/forkctl/ls.go, internal/forkctl/merge.go, internal/forkctl/status.go, internal/tasks/snapshot.go, internal/tasks/watch.go, internal/cli/cli.go, internal/cli/fork_cmd.go, internal/cli/fork_loop_report.go, internal/sessionsvc/workspace.go, internal/processidentity/identity.go, internal/forkctl/rm.go, internal/forkctl/worktree_clean.go, internal/forkspace/discard_stage.go, internal/forkspace/linked_worktree.go, internal/ui/confirm.go, internal/forkspace/gone_records.go, internal/forkspace/lock_sweep.go, internal/forkctl/gone_records.go, internal/forkspace/record_read.go, internal/tasks/pending_review.go, internal/tasks/pending_review_registry_test.go, internal/tasks/owner.go, internal/tasks/assignment_registry.go, internal/tasks/projection.go, internal/tasks/candidate.go]
updated: 2026-12-28
---
A fork's detached loop is recorded in ONE small file, `<name>.pid` in the project's fork records
folder (`forkspace.StateDir`, `~/.local/state/coop/forks/<key>/`), read and
written only through `forkspace.WorkerState` (`internal/forkspace/state.go`). It has one shape:
`owner-v2\ngeneration=<id>\n<pid>\n<token>\n` — the worker's pid, its kernel start token (a pid
reused after a crash or a reboot belongs to another process) and the fork generation it serves.
Any other `owner-` version is refused as `ErrUnsupportedWorkerStateVersion`: stop and start print
the guarded recovery below, and the file is never changed. The file exists only
while a worker runs or after one died; there is no start or cleanup state, because the per-fork
flock already covers both windows.

## Reading it

Every read of its bytes goes through `ReadWorkerState`, forkctl's included; `ClearPidIfMine`
compares the same bounded bytes, and `NeedsStop` only asks whether the name exists. A records
folder a box could reach (another project's, through a nested repository or a non-git parent
folder) would let the box put anything at the name. The private folder is not box-writable, but
`OpenStateFile` still opens it with
`O_NOFOLLOW|O_NONBLOCK`: a
link fails with ELOOP, a socket with ENXIO (Linux) or EOPNOTSUPP (macOS), and fstat must say
regular. The record read then stops past 4 KiB (a real record is about 150 bytes). Each refusal
matches `ErrNotAStateFile` and names what co:op found ("… is a named pipe", "… is 1048576 bytes,
larger than any record"); it is deliberately not an `*os.PathError`. The fork stays held
(`RunningPid` is 0, `StateOwner` and `NeedsStop` hold it), and commands print the guarded recovery
below with `ls -ld` as the inspection: `sed` would wait on a FIFO, and `ls -l` lists a folder's
contents. Its remove step is `rmdir` for a folder, `rm` otherwise. An I/O failure stays an
`*os.PathError`, which is how `CheckWorkerStateFormat`, `requireNoWorkerLocked` and `ForkStop` tell
it from a record co:op cannot own.

## Start: the parent writes, the child confirms

`DetachForkLoop` (`internal/forkctl/supervise.go`) holds the flock from its check until the child's
record exists. `requireNoWorkerLocked` refuses while any record is present: a live worker "already
has a loop running"; any other record (a dead worker's, or one co:op cannot verify) goes through
`coop fork stop` first. Then it
starts `coop fork <name> <who> --loop --_detached`, writes the child's pid, token and generation
(`forkspace.WritePid`) and only then unlocks; a failed write kills and reaps the child. The child's
first act (`forkspace.ConfirmWorker`, called from `forkCreate`) is to take the same flock and go on
only if the record names its own pid and start token. A parent that died before writing, or a stop
that removed the record first, leaves nothing to confirm, so the child exits before it touches
metadata, the queue, the workspace or the runtime; `cli.Main` also skips update and temp
housekeeping for this re-exec. A confirmed child defers `ClearPidIfMine`, which removes only its
byte-exact record and gives up, rather than wait, while stop holds the flock.

## Stop

`ForkStop` holds the flock throughout. It signals only a verified live worker (TERM, then KILL, to
its session group, re-checking the token before each signal) and refuses an unverifiable identity
with the manual `ps`/`kill` recovery. A record another operating system wrote (a coop in a Linux
container sharing the folder with macOS, or the reverse) is refused before the runtime is touched,
naming the system whose coop can check that pid (`forkForeignWorker`); a detached start refuses it
the same way. Then it reaps the boxes labelled with the fork's exact owner, generation and worker
flag, retires provably dead `fork-loop` sandbox records of that generation after their own exact
runtime reap, settles the fork's filtered runs (`settleForkRuns`: the gateway pair, volumes and
filesystem helper a killed worker leaves under the run's own labels), and removes the file last. A
settle that cannot finish warns and never fails the stop. Any other failure leaves the record as it was: a dead worker's
record is the retry handle, so a new start refuses it and the next stop finishes. Live, unknown,
other-system, foreign-generation and foreground/editor records stay held. With no file, stop still
reaps provably dead execution records of the exact generation. Nothing else clears a dead worker's
record: it may still own an orphaned box.

`coop fork ls` (`gatherForkStatus`, `internal/forkctl/status.go`) lists a fork whose record another
system wrote as `elsewhere`, "background loop started on Linux", ahead of `unknown` and `cleanup`:
the loop's own sandbox record reads as unverifiable here too, and stop cleans nothing while the
record stands. Its `--json` names the system in `detached_system` (present only then); the record
itself never makes `cleanup_pending` true, though a dead local sandbox of the same fork still does,
and the listing shows `elsewhere` until the record goes. The task snapshot (`ReadProjectSnapshot`,
`internal/tasks/snapshot.go`) asks the same `forkspace.WorkerElsewhere` and agrees: the fork gets
`DetachedSystem` (`detached_system`), never `CleanupPending`, so `coop tasks watch` shows the
fork's task as "running on Linux" (a fork with no task row as "background loop started on Linux")
and its `--json` matches fork ls. Neither counts that loop as
running, so it does not hold a drained board open.

Beside the record, the start notes the command that continues the loop as the person started it,
every `--tasks` queue and network flag included, in `<name>.continue` (`forkspace.WriteWorkerContinue`):
host-private like the record, because a person pastes it, and nothing in the workspace, where the
agent writes, may supply it. The start writes it under the lock right after the record, replacing
the last start's note or, when it cannot, removing it, so a stop never repeats another run's
command. Stop reads it before its cleanup removes the record, removes it, and prints it as the
Continue line (with `-d`: only a background loop has a record to stop); a worker with no note
(one that could not be written) gets `coop fork <name> --loop -d`, which runs the fork's saved
target (see below), never the bare agent. `ReadWorkerContinue` returns only one plain line that begins
`coop fork <name> `. A worker that ends by itself leaves its note for the next start or stop to
replace or remove: only a stop that finds the record prints it.
`coop fork rework` reads the note to start the loop again for a person's feedback (dropping
`--stop-after-review` and any `--task` list), and writes `<name>.request.json`
(`forkspace.WriteChangeRequest`, version 1: generation, asked and answered times, kind, tasks, the
reworked round): ls shows it while its generation is current, the loop stamps it answered when it
publishes a reviewed round, and a removal takes it with the fork's other leftover records.

What a fork runs when a launch names no target is its saved target, `<workspace>/.coop/target`
(`forkctl.SaveForkTarget`, `ReadForkTarget`): the whole `provider[:model][/effort][@account]` it was
made with or last switched to, beside the `.coop/agent` note that keeps the provider alone. Only a
launch that names a target (or `--fresh`, which makes a new folder) writes it; a resume reads it,
refuses it by name when its account is gone (`savedForkErr`) and never rewrites it, so no
resume swaps the model or account for a default. A target that names another agent than the agent
note is a leftover of a switch and is ignored. The loop no longer notes its resolved target there;
`coop tasks watch` shows the saved one for a fork that holds no lease. Like the agent note, it is a
hint in a folder the agent can write: what it names must parse and sign in on this host, or the
launch stops.

A fork's log `<name>.log` keeps every run's output: `forkspace.OpenLog` appends, and a run that
starts in a log with output begins with a `── Fork <name> started again at <time> ──` line
(`LogRunStart`; `lastLoggedError` stops reading at it). A new fork removes the log first
(`RemoveLog` at creation), so a fork of the same name never shows an earlier fork's output.
Next to a fork's log and `@loop.log`, `<name>.attempts` records where each part of a run's output
begins, one JSON line `{"log":"<dev>:<inode>","offset":N,"task":"id"}` per part
(`forkspace.AttemptMarker`, through `loop.RunSpec.MarkLog`): the loop marks a task's id before its
attempt banner and `""` before the reviews, the pending-review and handed-over-review notes and the
run's closing notes. N is the log's size, read from the open file the output goes to while
`ui.HoldStderr` keeps ui lines out, so a mark is written before its part's first byte. `coop loop
logs --task` and `coop fork logs <name> --task` (`forkctl.StreamTaskLog`) read the log's size, then
the marks of that log file (a mark of another device and inode, such as a log since made new at the
path, is skipped), then the bytes up to that size, and print each part marked with the id; the log
itself is never changed, so an agent's output cannot forge a mark. `RemoveLog` and the leftover scan
remove the marks with the log.

A terminal fork-loop result has a separate `<workspace>/.coop/loop-error` hint. `NoteForkLoopExit`
tags the bounded reason with the current generation and records it under a nonblocking lifecycle
lock before the worker releases its liveness record; `gatherForkStatus` reads it only for that same
generation. Once the record is gone, `coop fork ls` reports `failed` and includes the optional
`loop_error` JSON field and a human reason. A live worker, cleanup, unknown/unverifiable state, or
another system's worker still outranks the old failure, as does a host-owned ready candidate. A
confirmed new worker or foreground controller clears the old hint before running, so a stop cannot
leave an earlier approval refusal behind. Queue outcomes (work remaining or blocked) and intentional
interruptions are not failures. This file is a display diagnostic only: it does not create lifecycle
or network-approval authority. The project snapshot reads it too (`forkLoopFailure` in
`internal/tasks/snapshot.go`, which cannot import forkctl, so it repeats the `<generation>\n<reason>`
format) into `ProjectForkSnapshot.LoopError` (`loop_error` in `coop tasks watch --json`), one
bounded `ui.SafeInline` line, and only while nothing runs the fork's loop. `coop tasks watch` takes a
stopped fork task's state from it, else from the last `✗` line in the tail of the fork's log, and a
known reason maps to its complete fix commands.

A loop that ended with nothing to take (an empty queue, or tasks only other agents hold) is no
failure, and leaves a sibling hint, `<workspace>/.coop/loop-end`, in the same `<generation>\n<reason>`
shape (`NoteForkLoopEnd`, written by `forkNoWork` in `internal/cli/fork_loop_report.go`). `coop fork
ls` shows it as `Last loop:` for an idle fork of that generation only. `ClearForkLoopError` clears both
hints when a loop or an agent starts, but `NoteForkLoopExit`'s clean exit clears only the failure, or
the worker would erase the note it wrote a moment before. The same worker prints the reason in its
log, which was empty. A kept merged fork takes no loop at all: `refuseClosedFork` stops it up front.

`coop fork ls`'s `Changes:` is `git diff --shortstat origin/HEAD` run in the fork, so it counts from
the fork's `origin/HEAD`. A clone leaves that at the parent's tip of the day the fork was made, and a
merge moves it (`forkspace.SetWorkspaceBase`): to the parent commit the fork was rebased onto, then to
the landed commit once the parent has the work. Left alone, a kept fork counted the parent's own later
commits and the merged work as its changes.

## Unsupported state never becomes an identity

`ParseWorkerState` accepts only `owner-v2` records naming a pid above 1 and a start
token of a known shape (`processidentity.Stable`; another system's token passes and is judged
Foreign). Headerless or malformed bytes fail for a missing supported owner header, a bad pid or a
missing or unknown token, and `Marshal` refuses the same, so no writer publishes what the readers
refuse. A pid without its token cannot say which kernel it was read on, so a record like that is
malformed rather than a worker stop could prove gone. An unknown `owner-*` header keeps a distinct
unsupported-version error. Neither becomes a `WorkerState`.
`forkctl.CheckWorkerStateFormat` refuses before start, recreate, merge, removal or stop probes the
runtime or changes workspace metadata, and the locked start and stop parse again. `RunningPid`
returns 0 for such bytes while `NeedsStop` and `StateOwner` stay held; co:op never infers or signals
a pid from invalid bytes. Start reservations and cleanup markers (`start-claim`, `start-launched`,
`reap-pending`), shapes nothing writes, read as malformed, and there is no reader for them. A
`reap-pending` record can name a worker that still runs, so the
refusal (`workerStateFormatError`) prints the guarded recovery in order: list the fork's loops
with `pgrep -fl -- '[f]ork <name> .*--_detached'` (the bracket keeps pgrep's own shell out), stop
only one whose working directory is this repository (the command line names no repository),
escalating TERM to KILL, `rm --` the file, then `coop fork stop <name>`, whose no-file path
reaps the box through the dead worker's activity record. Skipping the check stays guarded: that path refuses while the activity record is live, and
`BeginExecution` refuses a second loop controller for the fork.

## The one liveness rule

`forkspace.OwnerProvablyDead` is the single definition, over a `forkspace.ProcessIdentity`:
**Gone** (the kernel says the pid is dead) or **Mismatch** (the pid now belongs to another process).
A live Match, an unreadable identity (Unknown: no stable token, or `/proc` and sysctl unreadable)
and a token of the other platform's shape (Foreign, decided before any pid is probed: a Linux pid
means nothing to macOS's kernel, nor the reverse; `processidentity.Native`) are all unproven and
fail closed. A Linux token names the PID namespace its pid was read in (`linux-proc-v2:<inode>:`),
and one from another namespace, a container's sharing the folder with the host or the reverse, is
Foreign too, refused as "started on another container or host". A v1 token (`linux-proc-v1:`) an
earlier coop wrote names no namespace and has no known shape: Unknown, never a match
(`processidentity.Same` is false for it, even beside itself). `ProcessIdentityOf` is `processidentity.Inspect` asked through this package's
`SignalPID` and `ReadProcStartToken` (`processidentity.Kernel`), so fork tests can stub liveness
and the fork lifecycle, claims, leases, network records and the box sweep share one answer: a pid
of 1 or below, or a token of no known shape, is Unknown before any pid is asked, never Gone. There
is no mtime, age or "it's been a while" anywhere in this
subsystem, and adding one is a rule violation, not an optimization: file age cannot tell a wedged
host from a busy one. `forkspace.StateOwner` wraps it for "may I touch this fork?": only a missing
record or a provably dead worker answers "not held". `recoverInterruptedRebase`
(`internal/forkctl/merge.go`) aborts a crashed land's leftover rebase only then, because the abort
resets that worktree, and only while the branch is still where that rebase started: once a person moved
it, only the leftover state goes (`clearLeftoverRebase`); `mergeOne` already refuses any fork with a record, so this guard is defense
in depth — keep it.

## Who owns which half

The FILE is `internal/forkspace`'s: paths, the flock (`LockState`, `LockStateContext`,
`TryLockState`), the log open (`OpenLog`), the wire format (`WorkerState`, `ParseWorkerState`,
`Marshal`, `Read/WriteWorkerState`, `RemoveWorkerState`, `WritePid`, `ConfirmWorker`,
`ClearPidIfMine`) and the identity doctrine
(`ProcessIdentityOf`, `OwnerProvablyDead`, `StateOwner`, `RunningPid`, `NeedsStop`,
`WorkerElsewhere`). It is a leaf —
no runtime, no `ui` — so fork commands and the sessions service (which checks `NeedsStop` and takes
the lock through `LockState` and `LockStateContext`) read one contract. SUPERVISION is
`internal/forkctl`'s: `requireNoWorkerLocked`, `DetachForkLoop`, `recordStartedFork`, `ForkStop`
and `ForkContainerOwner`. If it decides what to do
to a process or a container, or prints, it is supervision.

## Around the file

- Fork records live in co:op's private folder, `~/.local/state/coop/forks/<key>/` (`StateDir`;
  `<key>` is the SHA-256 of the project's real path in the spelling the disk stores,
  `fsidentity.StoredPath`, so `~/projects/APP` and `~/Projects/app` on a Mac share one folder),
  which no box can mount. `<repo>-forks` holds
  only workspaces and `.discarding`, and a box may mount it. The records folder is a real `0700`
  directory. New lifecycle, generation, execution, reservation, assignment, candidate, proposal,
  land, discard, lock and log records are `0600`; opening an existing lock or log also tightens its
  mode. A fork's anchor is a hard link, so a fork needs the forks folder and the private folder on
  one disk (`requireOneDisk` refuses otherwise, naming both).
- No record stores the project's path, so a project deleted without `coop fork rm` keeps its
  records folder forever. Builds before 2026-11-20 made `executions/` for every execution (a
  workspace reservation `reservations/`, a launch note `launch-holders/`/`launch-waiters/`, a
  waiting fork box `fork-launch-waits/`) and removed only their own file, so most leftovers are
  folders with no file at all. Now each end (`EndExecution`, `forgetExecutionNote`,
  `RemoveWorkspaceReservationIfMatchesLocked`, `NoteLaunchWait`'s done and `LaunchWaits` removing a
  dead note) runs
  `pruneEmptyStateFolders`: rmdir of its subfolder, then of the project's records folder, each only
  when empty, so a lock file (any fork's lifecycle lock) keeps the records folder. No single lock
  covers these folders (each fork's records use its own lifecycle lock, a plain loop's none), so the
  writers retry instead: making a file in a removed folder fails with ENOENT on Linux and macOS
  (checked 2026-11-20), and `createInStateFolder`, `createStateFile` and `OpenStateRoot(create)`
  open or make the folder again, up to three times, also when it was made again at its name between
  the descriptor open and the by-name open (`errStatePathChanged`); after that the writer gets a
  plain "run the command again" (`stateFolderGoneError`). Writers in the records folder itself
  (`replaceStateFile`, `mkdirStateTemp`, the candidate writers) rely on the fork's lifecycle lock
  file, which they hold, keeping it non-empty. Measured before that:
  on 2026-11-19 this Mac held 3665 folders (3.0 MB), 3554 of them without a single file, 49 provably
  of deleted /private/tmp projects (1.2 MB) and 58 whose project no record names (mostly lock files
  only). `coop fork rm --gone` (`forkspace.GoneForkRecords`/`RemoveGoneForkRecords`,
  internal/forkspace/gone_records.go) is the person's command for them: it counts a folder that holds
  no file and has not changed for a day, or one where a record names a path whose SHA-256 is the
  folder's name (or that path's `-forks` folder, from a fork's workspace) when neither the path nor
  its forks folder exists while its parent folder does, holds other entries and is on the same
  device as the folder above it (`ProjectGone`; no list of mount places: a missing parent may be an
  unconnected disk, an empty one a bare mount point, another device a mount root). That keeps 48 of
  the 49 measured /private/tmp folders, whose whole scratch parent was deleted. It needs a terminal
  even with `--yes` (`goneStdinIsTerminal`), lists, asks, and re-checks each folder at removal: an
  empty folder goes deepest first by plain rmdir, so a file made meanwhile stops it; a gone
  project's folder is kept if any of its `.lock` files is held (a non-blocking flock, released at
  once) before `os.Root.RemoveAll`. Lock files are never read. A folder of lock files alone counts as
  empty (a lock file can outlive its fork): `removeEmptyFolder` locks each without
  waiting, keeps the folder if any is held or its path no longer names the file locked, and unlinks
  them all while it holds them. Only top-level fork lifecycle locks count (`forkLockFile`): a folder
  holding any other lock, such as the sessions service's `companion-snapshot-*` ones
  (`CompanionSnapshotLockPrefix`), whose long-running owner may predate the re-check below, is kept.
- A lock file is unlinked only while its remover holds it: `RemoveLockLocked` at the end of
  `coop fork rm`, the orphaned-state removal, merge's delete and a sessions-service discard
  (`finishSessionWorkspaceDiscardLocked`; `forkspace.Destroy` keeps the lock for its caller, and
  before 2026-12-14 the discard left one `remote-<hex>.lock` per session: 34,418 that day), `--gone`
  above, and the daily pass (`SweepForkRecords`, from `cli.reapTemp`, bounded per pass). That pass
  removes `--gone`'s Empty folders and, elsewhere, each unheld fork lock a day old whose fork has no
  other `<name>.*` or `.<name>.*` file and no reservation; it never removes a record. Unlinking a
  lock file another process waits on would split the lock, so `LockStateContext` and `TryLockState`
  (`lockStateFile`) check after the flock that the path still names the file they hold, and lock the
  one there now if not, as `LockServiceLaunch` does for its sweep. A landed or discarded fork's
  candidate manifest and `candidate-history/` stay after its removal on purpose
  (fork-candidate-review-rounds; `TestForkMergeAllReplaysZeroAheadLandBookkeeping` pins it); they
  name the project's path, so `--gone` can still prove a deleted project's folder.
- The records are not in `<repo>-forks/`, which a box could write. Nothing reads
  `<repo>-forks/.coop`, and the job-source prune counts a `.coop` there as holding no fork.
- `<repo>-forks` still matters: fork commands work in it by name. A writable mount that contains a
  project's own forks folder is refused (`checkAuthoritySource`, `forkHomes`), as it was while
  `.coop` lived there, and `Destroy` removes a fork through the folder's no-follow handle.
- `openStateDir` (behind `EnsureStateDir`) opens the private root, `forks` and the project's folder
  without following a link, and the lock, the log and the worker record are created, renamed and
  removed only relative to that handle (`openStateFile`, the readers' open with a folder handle). A
  lock or log name that holds a link, pipe, folder, socket or device is refused as
  `ErrNotAStateFile` before any mode change; start and stop then say to remove it.
- The host-owned `<name>.generation.json` binds name and generation to a private two-link anchor
  ([[identity-fences-compare-the-inode]]). Workers, runtime labels, executions, assignments,
  candidates and cleanup all carry that exact identity, so `--fresh` cannot rebind a stale
  namesake. Version 3 remains an ordinary fork. Versions 4 and 5 both identify isolated
  forks. Version 5 binds a separate provider home to the generation. The private anchor
  filename and the marker distinguish both formats during recovery. Version 4 keeps the
  existing shared history. Generation publication is crash-replayable: a session-create retry adopts a published
  record with its anchor and workspace. Reservation rollback retires the generation before deleting the workspace.
- Workspace creation is all-or-nothing before generation authority exists: `SetupContext` keeps the
  clone only once `HEAD` is on the requested branch, Git identity and signing settings have
  propagated, and `.coop/` plus the root identity marker are excluded. Discovery treats a missing
  workspace or state root as empty and returns any other directory error; only prompt decoration
  and shell completion hide it.
- Merge holds the flock across its final check, fetch, rebase, gate, land and reconciliation, then
  takes it again for post-land removal. Removal re-checks the land's approval, worktree status
  (untracked files and every populated submodule included, since a child's ignore settings can hide
  nested changes) and parent ancestry under the lock, before and after stopping writable sidecars;
  index flags that hide changes prevent automatic cleanup. Bulk land-and-remove uses the same
  default-No `DestroyGate`, and `--yes` does not override changed work.
- A missing fork log is an ordinary not-yet-produced state. Multi-fork reads keep every readable
  stream and fail for any unreadable one; a follower's failure prints at once while the others run.
  `streamLog` opens a log through the same `OpenStateFile` but caps no size: it holds at most
  64 KiB of a line (`logChunkLimit`), so a longer line prints in pieces, and in the prefixed
  multi-fork view each piece ends with a newline so another fork never lands mid-line. A log that is
  not a regular file gets "remove it", not the permissions advice: a log only holds output.

**Folders in the forks tree open without waiting.** `forkspace.OpenFolder` opens a folder with
`O_DIRECTORY|O_NONBLOCK|O_NOFOLLOW`, so a FIFO or link where the
records folder, the forks folder or the staged-discard folder belongs fails at once; the listings
(`Names`, `LifecycleNames`, `StagedDiscards`) use it.

**Removal rechecks the fork once its services stop.** `DestroyFork(rt, repo, name, force)` is rm's
and `--fresh`'s removal, under the fork's lifecycle lock. A service with a writable bind can write
to the fork until it stops, after the earlier cleanliness check, so unless `force` it keeps the fork
when `stopForkServices` returned a failure, and runs `ForkWorktreeClean` (recursive through
populated submodules) once more before `forkspace.Destroy`. Merge's `destroyLandedFork` keeps its
own after-teardown `validateRemoval` and treats teardown as best effort.

**Removal moves the workspace off its name first, and an empty shell counts as gone.**
`forkspace.Destroy(repo, name, pinned)` renames the pinned workspace into `.discarding`
(`StageWorkspaceDiscardLocked`, which refuses a workspace replaced since the pin) before it deletes
anything, the parent's `review/<name>` branch included; rm, `--fresh` and merge pass the
`forkspace.Pin` info they checked, and sessionsvc, which stages first itself, passes nil. The review
branch stays when its commit is a person's: neither in the fork's object store nor in the parent's
HEAD (`ReviewBranchHasOwnCommits`, asked before the stage). The fork's box writes that store, so a
linked object file, or one whose contents do not hash to the commit's ID, does not count as the
commit. `gitFetchInto` refuses to move such a
branch, and creation refuses when one exists, because the clone would copy its commits. A `.git`
that is a file holds no primary-snapshot receipt. On NFS,
SMB and exFAT the no-replace rename answers EINVAL, ENOTSUP or ENOSYS, and staging falls back to a
plain rename to the random staged name (`renameIntoStaging`; `renameNoReplace` is the test seam).
`clearWorkspaceName` then handles what was made at the name after the move: a link is unlinked
through the forks folder's handle, a shell is removed, and anything else is kept and reported with
`coop fork rm <name> --force`. `RemoveRemainsLocked` purges the staged tree, removes an empty forks
folder, the fork's git view (keyed by the resolved forks folder path, so it is found with the
workspace gone) and the fork's records; the caller removes the generation record and the lock last.
A name with no generation record is a fork to rm only when `HasRemains` finds a shell, a staged
tree, its `.pid` or `.lock`, or a record that `RemoveLeftoverRecordsLocked` removes; both read the
one `leftoverRecordSuffixes` list (log, attempt marks, continue note, last check run), so a new
per-fork record added there is both removed and found. Things write into a fork's `.git` without its
lifecycle lock: a box's bind mount can make a removed path again, and a `coop status` or `coop
fork ls` read could create `index.lock` until co:op's reads through the git view stopped refreshing
the index ([[trusted-git-view]]). A delete in place that such a writer stopped partway left a
folder at the name (an owner's case: one empty `.git`) with every record kept, which no command
could finish. `WorkspaceShell` is a bounded no-follow walk that accepts folders only;
`WorkspaceGone` (missing or a shell) sends `coop fork rm` to `removeForkRemains`, and `coop fork
<name>` treats it as no fork (`existed`, the recovery under the lock, `forkBoundaryMode`). `Names`
leaves a shell out, so completion, `coop prompt`, `coop fork logs` with no name and `merge --all`
skip it. `coop fork ls` and `coop status` list a gone fork only for a record that names it: its pid
file (`LifecycleNames`), or a generation, assignment, execution or reservation record (the project
snapshot); never as an older fork (`forkStatus.Legacy` asks `WorkspaceGone`). Only a gone fork
with a generation record is `forkspace.PartlyRemoved`: `partly-removed` with `coop fork rm <name>`
(`forkStatus.PartlyRemoved`, ranked below the running, box and landing states), offered by rm's
completion (`PartlyRemovedNames`), and its unmatched generation binding is no problem in the
status or the project snapshot. A gone fork that only another record names gets no rm advice,
since `coop fork rm` may find nothing of it to remove. `forkctl.ForkWorkspace` is the one lookup of
the commands that act on one fork by name (bare `coop fork <name>`, `acp`, `logs`, `merge` and its
rechecks under the lock, `review`, `open`, `path`, the detached start): it refuses a gone fork
before any Git command, with rm's partly-removed block for a `PartlyRemoved` one and `NoSuchFork`
otherwise. It also refuses a fork whose creation did not finish: `makeForkLocked` holds
`<name>.creating.json` (`forkspace.BeginCreation`) from before the clone until the workspace is
whole, `CreationUnfinished` reads it, `ls` reports it as a problem, and rm clears it. Nothing repairs
or deletes such a folder by itself. A merge without a reviewed candidate holds `<name>.rebase.json`
(`forkspace.WriteUncheckedRebase`) from before its rebase until `refuseLostMergeWork` passed, so the
next merge can check a killed one's rebase (`checkInterruptedRebase`, which finds the result in the
branch's reflog by `mergeRebaseAction`, so a person's own rebase onto the same commit is never taken for it; a record without `named` is from an
older co:op, whose rebase looks the same, so the refusal then moves nothing and comes once). `<name>.checkout.json` (`WriteMergeCheckout`) covers the parent's fast-forward: when
the parent is still at `from` and has files of `to`, `interruptedCheckoutRefusal` names the reset that
finishes it instead of "commit or stash". `stop` and `rm` keep their own checks, as both act on a fork's records without its
folder. `WorkspaceFolders` keeps shells for status container matching, since a box can still have
one mounted. `RecoverOrphanedGenerationLocked` accepts a shell and purges the name's staged trees
before `RequireForkNameAvailable`, which refuses them and names `coop fork rm`; a shell no
generation claims it removes unless a box is on record for it. rm's early check is
`RequireNoNameReservation` only, and under the lock it purges the name's staged trees before
`RequireForkNameAvailable`, so it finishes an earlier discard. A shell is removed by `rmdir` only,
so a file that appears in it fails the removal instead of going. `refuseForkBoxes` refuses rm
before its question while any execution names the fork (any generation) or its folder, and names
`coop stop <id>` for each, with the unique prefix `forkspace.ShortExecutionID` that coop stop's own
rows use; with `--force` on a fork that needs a stop it leaves the loop's own `fork-loop` records to
`StopBeforeDestroy`. A land journal of a gone fork cannot be replayed by merge (it rebases, fetches
and reads the tasks' final projections in the folder), so `removeForkRemains` ends it under the lock
first (`endGoneForkLandLocked`): it notes whether the parent holds the rebased commit, and deletes a
`review/<name>` at that commit; the tasks then go back to the queue only through the usual `--force`
discard, since their final files are gone. An unlanded review branch still refuses the recovery.

**Every fork record is written through the records folder's own handle.**
`forkspace.OpenStateRoot(repo, sub, create)` opens the records folder, or a folder below it (several
components), by descriptor without
following a link at any step (made owner-only when `create`), then opens
it as an `os.Root` and requires the two to be the same folder, so every open, rename and removal
through the root stays there even if a box swaps the name afterwards. `CreateTempIn`,
`MkdirTempIn` and `PublishNoReplace` (hard link, then unlink: never replaces) work through that
root. A record's file is synced before its rename; no folder is: directory fsyncs and their
"visible but not yet synced" retries guarded only against power loss, which coop's threat model
leaves out (owner decision, 2026-10-15). `folderChecked` is the tests' scheduling point where a
box could swap a folder co:op just checked. Generation records, the reservation and execution registries, forkctl's land
journal, isolated records and candidate folders, and tasks' assignment, proposal and candidate
registries, discard intent and projection snapshots all use it (tasks' `openStateRoot` takes a
path under `StateDir`). `.discarding`, in the forks folder, is opened the same way from that
folder's handle (`openStagedDiscardDir`), and `StageWorkspaceDiscardLocked` moves the workspace with a
no-replace `renameat` between the two folders' descriptors.

An execution record is published another way (`publishExecutionRecord`). Anyone lists that
registry at any moment (`Executions`), and one record that does not decode makes the whole
registry unreadable to them, so the record is written and synced under `.<id>.new`, created
exclusively, and renamed to `<id>.json` only while that name is free. The reader skips exactly
`.<id>.new` and a role update's `.<id>.role-…`. Not `PublishNoReplace`: the reader (`ReadRecordIn`)
refuses a file with two names, which a hard link gives the record until its first name is
unlinked. Not the kernel's no-replace rename: not every filesystem has it, and every box start
publishes a record.

A workspace reservation and a fork's generation record are published the same way since
2026-11-27 (`publishWorkspaceReservation`, `writeGenerationAtomic`): written whole under a
temporary name and renamed. `coop fork ls` lists every generation without any fork's lock, as a session being
created lists every reservation, so the hard link's two names failed both. These names are not
random, so what keeps the rename from replacing another record is the fork lock the caller holds
(`ReserveWorkspaceLocked`, `EnsureGenerationLocked`), plus a last check that the name is free.

`ReadRecord` looks a record up again (`recordLookups` lookups in all, no sleep) when its name
changed under the read. On macOS an `lstat` that races a removal or a rename over the name often
answers with the file the name had before, with a link count of 0: measured on APFS, 16768 of 2.2
million lookups during rename-only replacement, and never `ENOENT`. So a link count of 0 is not
"gone". Only the next lookup tells a removed record (absent) from a replaced one (the new file),
and a role update replaces a live box's record at every editor turn. The same second look covers
a record replaced between the lookup and the open. Every attempt runs all the checks on the file
it reads. The loop is `ReadSettled`, exported with `ErrRecordChanged` and `NoLinkLeft` for the
places in internal/tasks that keep their own checks (task files, the proposal outbox, a fork's copy
of a task, the log.md append, the reopen record look); the task registries read through
`ReadRecordIn` itself ([[canonical-fork-task-authority]]).

Looking again is not enough on btrfs (measured 2026-11-28 in OrbStack's Linux VM, btrfs under
overlay and on a plain volume; tmpfs never did it). A directory read that began before a rename
over a name skips that name, because btrfs gives the new entry a new directory index: 208 of about
95,000 listings of the execution registry came back with no entries at all during role updates.
And a record being removed answers for milliseconds with a file that has no link left, longer than
eight instant looks: so after them `ReadSettled` keeps looking with a doubling pause from 1 ms
(`recordWaits`, about a quarter second in all), which settles every reader that looks a record up
by name (reservations, generation records, the task registries). The execution registry's scan
(`executionsInRegistry`) holds a shared `flock` on the registry folder's own descriptor while it
lists and reads, and opens the folder it reads only after it holds it, while
`publishExecutionRecord`, `replaceExecutionRole` and `EndExecution` hold it exclusively for their
rename or removal (`lockExecutionRegistry`). Nothing waits on anything slow: a writer holds it
for one rename. A binary from before the lock still races.

Measured the task readers on direct btrfs on 2026-11-29. `workspacePendingReviews`,
`pendingReviewSubjects` and `loadPendingReviews` missed unchanged pending-review records during
replacement (72/57,853, 54/37,619 and 2/316 scans). They now share a directory lock with pending
record writes/removals; a load releases it before task lifecycle work, which may write records.
See [[task-authority-registry-is-durable-state]]. Owner discovery already reads records by name:
zero misses in 31,518 scans. Assignment indexes miss under artificial replacement, but their
production publisher refuses replacement of an existing index; no lock was added there.

Both production callers of `syncProjectionTree` consume `snapshotForkProjection`'s private copy,
which a fork cannot write while the host lists it. Syncing a live mutable source instead lost a
file in 1/1,203 probe runs; that is not the production path. Source replacement caused 10/1,204
`copyOpenedProjectionTree` attempts and 4/247 snapshot captures to refuse inconsistent bytes;
none of the successful copies or snapshot syncs lost a file. These bounded probes do not prove
every interleaving safe: repeated omission across source hashes and copy was not observed.
Keep the snapshot and digest checks; concurrent changes can require retrying the capture.

## The project's own background loop is not this file

`coop loop -d` (`internal/cli/loop_background.go`) has no `.pid` file and no lifecycle lock. Its
worker's first act is an execution record (`local-loop`, `detached-worker`, workspace = the
checkout), which is its pid+start token for `coop loop stop`, its row in `coop status --json`
`runs`, and what refuses a second background start before the worker holds the checkout lock
(`forkspace.BackgroundLoops`). Its log and the note of how it ended (`@loop.log`,
`@loop.exit.json`) sit in the same records folder; `@` keeps them out of every fork-name scan.
The checkout lock (`loop.CheckCheckoutFree`, `lockLoopCheckout`) stays the authority.

## Changelog
- 2026-12-28 — a co:op killed while it made a fork left a clone that opened as the finished fork; the
  creation record names it now.
- 2026-12-28 — review and merge forced `review/<name>` over commits a person had made there, and
  removal deleted them with the branch's reflog. Both now keep a commit that did not come from the fork.

- 2026-12-28 — the refusal of a saved target is `savedForkErr`.
- 2026-12-23 — bound the provider home choice to both halves of an isolated fork identity.
- 2026-12-20 — body text describes the records folder threat, the worker without a note, the
  unread start reservations and lock files that outlive their fork without naming older builds.
  Verified against internal/forkspace/state.go, gone_records.go and lock_sweep.go.
- 2026-12-20 — removed the readers and by-name refusals of older fork state: `owner-v1` now reads
  as an unsupported version, `RequireNoOldForkRecords`, the old execution folder and the
  linked-worktree removal are gone, generation and reservation records of another version get one
  plain refusal, and the `legacy` fork state and `legacy_generation` field are gone (task
  2026-12-20-legacy-forkspace-and-forkctl-old-fork-formats).
- 2026-12-14 — rm deletes an older linked-worktree fork and its git worktree entry; a `.git` file
  reads as no snapshot receipt (task 2026-12-14-let-fork-rm-delete-an-older-format-fork-whose-fo).
- 2026-12-14 — a sessions-service discard unlinks its fork's lock; the daily pass removes empty
  records folders and unheld locks of forks with no record (task
  2026-12-14-remove-a-discarded-session-fork-s-lock-and-sweep).
- 2026-12-12 — `<name>.request.json`, a person's request for changes, for coop fork ls (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop).
- 2026-12-12 — rm ends a gone fork's land journal (`endGoneForkLandLocked`; task
  2026-12-12-let-a-fork-whose-folder-is-gone-finish-an-interr).
- 2026-12-12 — one-name fork commands look the fork up through `forkctl.ForkWorkspace`, which
  refuses a gone fork before Git (task 2026-12-11-refuse-one-name-fork-commands-on-an-empty-folder).
- 2026-12-11 — `Names` leaves a shell out (`WorkspaceFolders` keeps it for container matching), and
  a gone fork with a generation record is `partly-removed` (`PartlyRemoved`), which rm's
  completion offers; assignment, execution and reservation records also list a gone fork (task
  2026-12-11-keep-the-remaining-fork-git-reads-and-listings-f).
- 2026-12-11 — `HasRemains` counts `<name>.checks.json`; it and the leftover removal share
  `leftoverRecordSuffixes` (task 2026-12-11-count-a-fork-s-leftover-checks-record-as-remains).
- 2026-12-11 — `coop fork ls` and `coop status` no longer list a shell as an older fork
  (`LifecycleNames`; task 2026-12-11-show-a-fork-folder-that-holds-only-empty-folders).
- 2026-12-11 — a status or fork ls read no longer creates `index.lock` in a fork (task
  2026-12-11-keep-coop-s-read-only-git-reads-of-a-fork-from-w).
- 2026-12-11 — added the `.attempts` marks next to each loop log, read by `logs --task`.
- 2026-12-11 — `coop fork rm` left an empty `.git` folder and every record after a deletion that
  stopped partway. `Destroy` now renames the workspace off its name first, a folder of empty folders
  counts as gone, and rm refuses while a box of the fork is on record (task
  2026-12-11-make-coop-fork-rm-remove-a-fork-completely-no-le). Review fixes: `Destroy` takes the
  caller's pin and drops the review branch only after the stage, staging falls back to a plain
  rename where no-replace is unsupported, a link at the name goes without its target and files made
  there are kept, `coop fork <name>` treats a shell as no fork, and rm finishes the name's staged
  trees.
- 2026-12-11 — added the background-loop section (`coop loop -d`): execution record, not a pid file.
- 2026-11-29 — measured task registry and projection readers on direct btrfs; locked the three
  pending-review scans and their writers, recorded by-name owners, immutable assignment indexes,
  private-snapshot sync and the limits of the copy measurements (task
  2026-11-28-measure-the-btrfs-listing-gap-in-the-registries).
- 2026-11-28 — `ReadSettled` waits with a doubling pause after its instant looks, so a record
  being removed on btrfs no longer reads as "kept changing" (the workspace-reservation test failed
  in a loop box's gate; task 2026-11-28-check-the-other-registries-coop-lists-while-it-r).
- 2026-11-28 — btrfs skips a renamed-over name in a directory read begun earlier, and shows a
  removed record with no link for milliseconds; the execution registry's scans and writers now
  share a folder lock (task 2026-11-28-keep-execution-registry-scans-complete-on-btrfs).
- 2026-11-27 — four more places in internal/tasks use `ReadSettled` with their own checks (task
  2026-11-27-give-the-remaining-task-file-link-count-checks-t).
- 2026-11-27 — the task registry and task file readers had the same refusal. The registries read
  through `ReadRecordIn` now, and the look-again loop is exported as `ReadSettled` for the task file
  reader (task 2026-11-27-task-registry-readers-report-a-file-replaced-or).
- 2026-11-27 — a generation record was published by hard link too, so `coop fork ls` could report
  a fork being created as a hard link; it is renamed into place, and a failed publication always
  retires its anchor (task 2026-11-27-a-fork-generation-record-is-reported-as-a-hard-l).
- 2026-11-27 — a reservation was published by hard link, so a scan between the link and the unlink
  refused it for its second name; it is renamed into place now (task
  2026-11-27-listing-workspace-reservations-while-one-is-publ).
- 2026-11-27 — a record removed or replaced while `ReadRecord` looked it up (link count 0 on macOS)
  was refused as a hard link. d3360297 read it as gone, which hid a live box whose role was being
  updated; the reader now looks again (tasks 2026-11-27-a-record-deleted-mid-read-is-reported-as-a-hard
  and 2026-11-27-the-record-reader-treats-a-record-replaced-mid-r).
- 2026-11-27 — `BeginExecution` created `<id>.json` and then wrote it, so a reader in between got
  `<id>.json: EOF` (one failed ACP provider switch in a gate run). It now publishes a whole record
  by rename from `.<id>.new`; see the paragraph on `publishExecutionRecord` (task
  2026-11-23-publish-project-execution-records-atomically).
- 2026-11-21 — a removed fork left its `<name>.lock`, so a folder of lock files alone never looked
  unused to `--gone`. Removal now unlinks the lock it holds; lockers re-check the path after the
  flock; `--gone` counts and removes folders of unheld lock files alone. Candidate history stays (by
  design). `coop fork ls` reads the saved target and the agent
  note's time (rewritten when a session ends) and the log's (`forkUpdated`).
- 2026-11-20 — `coop fork rm` (and merge's delete) left `<name>.continue` behind; it now goes with the
  log in `RemoveLeftoverRecordsLocked`. The `.lock` stays (a held lock file is never removed), and
  a fork that never took a task writes no record naming its repository, so `--gone` cannot attribute
  such a folder; its help and docs/forks.md now say so (task
  2026-11-20-fix-four-rough-edges-found-by-the-live-isolated).
- 2026-11-20 — an ended execution, launch note or reservation now removes its empty folder and an
  empty project records folder (rmdir only; writers make a removed folder again on ENOENT), so new
  runs leave no empty folders; `rm --gone` still sweeps the old ones (task
  2026-11-20-stop-every-fork-execution-and-reservation-leavin).
- 2026-11-19 — records of deleted projects were kept forever; measured, and `coop fork rm --gone`
  added as the person's command that lists and removes them (task
  2026-11-19-clean-up-fork-records-whose-repository-is-gone).
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K2-6; checked with grep).
- 2026-11-06 — stop settles the fork's filtered runs after its label reap (`settleForkRuns` →
  `box.RecoverWorkspaceRuns`), once the worker is proved gone: a killed worker's guard, controller,
  volumes and filesystem helper carry the run's labels, not the fork's. A run it cannot settle warns
  and names `coop net recover`; the stop still ends (task
  2026-11-06-survive-a-killed-fork-worker-and-a-slow-docker-a).
- 2026-11-06 — a loop that takes no task leaves a `.coop/loop-end` hint beside `loop-error` and says
  why in its own output; a merge moves the fork's `origin/HEAD` so `coop fork ls` counts changes
  from the fork's real base; a loop on a kept merged fork is refused up front (task
  2026-11-06-show-true-fork-changes-after-a-merge-and-say-why).
- 2026-11-06 — a fork keeps its whole target across reopen, resume and a stopped loop's restart
  (`.coop/target`, written only by a launch that names a target); the stop's fallback Continue line is
  `coop fork <name> --loop -d` and a background loop's own Continue lines carry `-d`; the fork log is
  no longer emptied at each start, and a restart's output follows a "started again" line (task
  2026-11-06-keep-a-fork-s-model-and-account-on-reopen-and-re).
- 2026-11-06 — a detached start notes how to continue its loop in `<name>.continue` beside the
  record, and stop prints it: its Continue line named only the fork's remembered agent, without the
  run's `--tasks` queues or network flags (task 2026-11-06-make-coop-fork-loops-honor-configured-queue-orde).
- 2026-11-05 — the project snapshot carries the loop-error hint as `ProjectForkSnapshot.LoopError`
  (`loop_error` in `coop tasks watch --json`) while the fork's loop is not running; the board reads
  it from there instead of opening the file itself. `coop fork ls` keeps its own reader and JSON.
- 2026-11-05 — `coop tasks watch` reads the loop-error hint (then the fork log's last error) to say
  why a fork's task stopped and which commands restart it; another system's loop reads "running on
  <system>" on its task row.
- 2026-11-05 — terminal loop failures survive liveness-record cleanup as a generation-bound display
  hint; live, cleanup and unknown status still take precedence, and the hint grants no authority.
- 2026-11-04 — Linux start token v1 reads as unverifiable, and Linux writes no token when it cannot
  read its PID namespace (task 2026-11-04-drop-the-old-host-state-readers).
- 2026-11-04 — retired the `owner-v1` parse (now `ErrOldWorkerState`, a guarded-recovery refusal in
  stop and start) and the move of `<repo>-forks/.coop` (now `RequireNoOldForkRecords`); the stop
  label is always the generation-scoped `v2` owner. Task 2026-11-04-drop-the-old-fork-and-task-record-readers.
- 2026-11-04 — dropped the clauses naming `confirmForkHomeEntry`, `syncIsolatedPath` and the folder
  syncs: they went with the directory fsyncs on 2026-10-18 (462c87be). Verified against
  `OpenFolder` and its callers in internal/forkspace/forkspace.go.
- 2026-10-19 — a planted link at the forks folder or at the old `.coop` is nothing to move, so box
  launches no longer fail on one (task 2026-10-19-keep-box-launches-working-when-a-project-s-forks).
- 2026-10-19 — the records key uses the disk's own spelling (fsidentity.StoredPath, remembered per
  process for an existing folder) (task 2026-10-18-key-coop-s-per-project-host-records-by-the-folde).
- 2026-10-19 — fork records moved from `<repo>-forks/.coop` into `~/.local/state/coop/forks/<key>/`,
  copied once by the first open or box launch, following no link; forks need one disk (task
  2026-10-15-fence-other-projects-fork-records-inside-a-box-m). Review fixes: copy instead of rename
  (held handles), no-follow opens, an empty folder when nothing moves, a writable mount holding the
  forks folder refused, `Destroy` through a handle. Dropped the trap about by-path `.coop` writers.
- 2026-10-18 — directory fsyncs and their retries removed; the race tests swap at `folderChecked`
  (task 2026-10-15-drop-directory-fsyncs-and-sync-retry-ladders).
- 2026-10-18 — staging a discard goes through the forks folder's and .discarding's descriptors (task
  2026-10-18-stage-a-fork-discard-through-the-forks-folder-s).
- 2026-10-18 — the remaining `.coop` writers go through `OpenStateRoot` (task
  2026-10-17-route-the-remaining-coop-writers-through-the-no).
- 2026-10-18 — rm and --fresh keep a fork whose teardown failed or that gained work while its
  services stopped (task 2026-10-17-recheck-a-fork-s-submodule-work-after-its-servic).
- 2026-10-18 — folder opens in the forks tree no longer wait on a planted FIFO or follow a link
  (task 2026-10-16-open-the-forks-tree-s-folders-without-waiting-on).
- 2026-10-18 — Linux start tokens name their PID namespace (v2), and a token from another namespace
  is Foreign (task 2026-10-17-treat-a-linux-fork-record-written-in-another-pid).
- 2026-10-17 — the task snapshot reads another system's record through the same check as
  `coop fork ls`, now `forkspace.WorkerElsewhere` (it was forkctl's `workerElsewhere`): the fork
  gets `DetachedSystem` and `CleanupPending` stays false, in the generation-bound and name-only
  branches alike, so `coop tasks watch` shows "background loop started on <system>" where it showed
  cleanup-pending, and `gatherForkStatus` no longer sets the snapshot's flag aside. Retired the
  trap. Re-verified against state.go, status.go, snapshot.go and watch.go
  (task 2026-10-17-stop-coop-tasks-watch-from-reporting-a-fork-loop).
- 2026-10-17 — one identity check: `ProcessIdentityOf` delegates to `processidentity.Inspect`
  through `processidentity.Kernel`, and `ProcessIdentity` is an alias of `processidentity.State`
  under the old names. The copies differed for a pid of 1 or below and for a missing pid with no
  token or one of no known shape: forkspace said Gone, so `coop fork stop` reaped the fork's boxes
  and deleted such a record. Both are now Unknown, and `ParseWorkerState`/`Marshal` refuse a record
  without a stable token, so stop prints the guarded malformed-record recovery instead of a
  "verify, then retry stop" that could never pass. No coop writes such a record (`WritePid` has
  refused one since 2026-07-16). Re-verified against state.go, execution.go, supervise.go and
  identity.go (task 2026-10-17-read-a-process-start-token-through-one-check-not).
- 2026-10-17 — `coop fork ls` lists a fork whose record another system wrote as `elsewhere`,
  naming that system in its words and in `--json`'s `detached_system`, never as cleanup or
  running; it ranks above unknown and cleanup. Before, it read "cleanup needed", or "status
  unavailable" beside the loop's own sandbox record, with `cleanup_pending` true. Recorded the task
  snapshot's `CleanupPending`, which `coop tasks watch` still reports, as a trap. Re-verified against
  status.go, ls.go and snapshot.go (task 2026-10-17-show-a-fork-whose-loop-record-another-os-wrote-a).
- 2026-10-17 — a record whose start token is the other platform's shape is
  `ProcessIdentityForeign`, decided before any pid is probed, and never provably dead: `ForkStop`
  and a detached start refuse it by name and keep it, and `killGroup`/`waitForExit` proceed only on
  a Match. Before, a Linux record read on macOS (or the reverse) looked gone or reused, so stop
  reaped the fork's boxes and deleted the record of a loop that could still run. Re-verified against
  state.go and supervise.go (task 2026-10-17-stop-judging-a-fork-pidfile-s-process-dead-becau).
- 2026-10-17 — the lock, the log and the worker record are written only through a handle each call opens on
  `.coop`, opened with the forks folder without following a link: lock and log opens refuse
  anything but a regular file before their fchmod, the record is renamed and removed with
  renameat/unlinkat, and `.coop`'s own chmod goes through its descriptor. forkctl's `OpenForkLog`
  became `forkspace.OpenLog`, stop clears the record with `forkspace.RemoveWorkerState`, and start
  and stop say to remove whatever stands at a refused lock. Recorded the remaining by-path `.coop`
  writers as a trap. Re-verified against state.go,
  supervise.go and fork_cmd.go (task 2026-10-16-create-fork-lock-files-without-following-a-plant).
- 2026-10-17 — the record and the fork log open through `forkspace.OpenStateFile` (no link
  followed, no FIFO waited on, a regular file only), and the record read stops past 4 KiB; anything
  else is `ErrNotAStateFile`, named by what co:op found. forkctl stopped reading the record's bytes
  itself, so "read only through `WorkerState`" holds. The refusal's inspection is `ls -ld`, never
  `sed`. Re-verified against state.go and supervise.go
  (task 2026-10-16-read-a-fork-s-worker-pidfile-without-waiting-on).
- 2026-10-15 — replaced the four lifecycle states (worker, reap-pending, start reservation,
  launched reservation) with the worker record alone (audit EDGE-11, owner decision 3.5). The flock
  already spanned claim, start and record, so the reservations only guarded a parent dying in that
  window; now the child confirms its own record under the same flock and exits when it is missing.
  Stop writes no marker: a dead worker's record is the retry handle. Kept start tokens, the
  malformed/unsupported refusals and token re-checks before each signal. Retired forms read as
  malformed, and the refusal prints the guarded recovery. Fork logs open with `O_APPEND`, so a
  refused child of a start that died before its record cannot overwrite a newer start's output.
  Removed `PublishReservedWorker`, `ClaimStateFor`, the claim/clear helpers, the
  `--_detached=<reservation>` payload and the task snapshot's `starting` flag. Re-verified against
  state.go, supervise.go, fork_cmd.go, cli.go and sessionsvc's `NeedsStop`, `LockState` and
  `LockStateContext` uses.
- 2026-10-10 — actual detached-loop stop left a dead sandbox record after its box was gone. Reverified stop/registry ownership and added exact child cleanup before success; live, unknown, foreign-generation and foreground/editor retention regressed.
- 2026-09-23 — generation v3 replaced allocator metadata with a private hardlink anchor. Stopped
  v1/v2 records migrate only after branch/origin verification and absence of executions,
  reservations and land intent; active or ambiguous state fails closed. Publication and session
  rollback preserve an exact retry point across post-rename sync and cleanup interruptions, and
  migration refuses redirected common Git metadata.
- 2026-09-18 — the generation binds the workspace inode only (generation.go ValidateGenerationWorkspace,
  OpenGenerationWorkspaceRoot): comparing the device had stopped every fork from opening after a reboot.
- 2026-09-05 — post-land deletion retains the successful land's open inode, generation and commit
  approval through confirmation, and rechecks clean state after sidecar teardown. Regressed legacy,
  task-candidate and journal-replay success, late work, identity replacement and inspection errors.
  Added nested-submodule proofs for ignore/untracked settings, hidden index bits, inactive modules
  and missing/redirected Git roots; status alone does not establish safe removal.
- 2026-09-03 — removed the headerless pre-v8 classification and migration procedure after a live
  inventory found 32 fork-state directories and zero worker PID files. Headerless records now use
  the generic malformed fail-closed path; owner-v1/v2 and future-version handling remain.
- 2026-09-03 — removed the unused generation-less `ClaimState` wrapper and re-verified that every
  reservation creator uses `ClaimStateFor` with the fork's immutable generation
- 2026-09-03 — documented honest missing/error fork-log states and independent follow failure
  reporting
- 2026-09-03 — documented and re-verified all-or-nothing workspace setup and fail-closed fork
  discovery; prompt/completion remain the explicit best-effort display exceptions
- 2026-09-03 — documented and re-verified owner-only fork control roots and records across
  forkspace, forkctl, and canonical task-authority writers
- 2026-08-28 — current workers moved to owner-v2 and carry the immutable workspace generation;
  added exact-generation execution publication and clarified owner-v1 as stop-only migration state.
- 2026-08-26 — made the launched-reservation handoff byte-exact and atomic. The re-exec child now
  publishes before every host mutation and only while the inherited reservation still owns the
  lifecycle file; stop-winning cleanup is terminal, while parent publication is idempotent.
- 2026-08-26 — removed the pre-v8 parsed state model and its supervision branches. Only
  `owner-v1` is decoded; headerless and unknown-version records remain byte-exact, held, and
  side-effect-free behind the command preflight and merge lifecycle lock. Corrected the wire table
  to include its header.
- 2026-08-25 — removed Fleet from the current contract inventory and corrected the supervision
  owner to `internal/forkctl`; direct fork commands and sessions still share the same leaf state.
- 2026-08-10 — supervision and the land moved OUT of `internal/cli` into the new
  `internal/forkctl` control plane (`fork_loop.go` → `supervise.go`, `fork_merge.go` → `merge.go`);
  the contract itself is unchanged and still lives in `internal/forkspace`. The one cli residue that
  matters here: `lockLoopCheckout`/`lockSessionProducer` stayed in `internal/cli/fork_loop.go` — they
  are LOOP locks, not fork lifecycle state, and the loop-engine extraction owns them next.
- 2026-08-09 — the state file moved to the new `internal/forkspace` leaf (with the workspace paths,
  the name rule, and clone/destroy) so the sessions service can import the contract instead of
  taking a 12-method interface; supervision stayed in cli. Identifiers re-verified against
  `internal/forkspace/state.go`; the wire format is byte-identical (`TestForkWorkerStateWireFormat`
  moved with it, to `internal/forkspace/state_test.go`).
- 2026-08-09 — created while adding the two crash-window recoveries (reclaimable reservations, leftover-rebase abort); verified against fork_loop.go's state parser/claim path and fork_merge.go's rebase path.
- 2026-08-10 — the loop-engine extraction finished that residue: `lockLoopCheckout` is now
  `internal/loop/lock.go`, `lockSessionProducer` moved beside its wrapper in
  `internal/cli/commands.go`, `runForkLoop` folded into `internal/cli/fork_cmd.go`, and
  `internal/cli/fork_loop.go` is retired. The state-file contract in `internal/forkspace` is
  unchanged; re-verified.
