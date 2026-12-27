---
name: task-state-is-the-folder
description: a task's state IS its directory; a bare `mv` to a missing state dir silently corrupts the queue
subsystem: tasks
sources: [internal/tasks/dir.go, internal/tasks/snapshot.go, internal/tasks/watch.go, internal/tasks/cmd.go, internal/tasks/queue.go, internal/tasks/projection.go, internal/cli/context.go, internal/cli/session_tasks.go, internal/tasks/wait.go, internal/tasks/audit.go, internal/tasks/session_claim.go, internal/tasks/completion_checklist.go, internal/loop/report.go, internal/loop/banners.go, internal/cli/fork_loop_report.go, .agent/skills/sweep/queue-guard.sh, internal/tasks/reopen.go, internal/tasks/blocked_periods.go]
updated: 2026-12-26
---
A task is a folder, and its STATE is which directory it sits in: `00_todo/` `10_in_progress/`
`50_blocked/` `99_done/` (the numeric prefix only sorts `ls` in lifecycle order). Moving the folder
IS the state change — there is no status field.

`MoveTaskDir` (`internal/tasks/cmd.go`) is the one move every path takes, so it also notes each move
into or out of `50_blocked/` in the task's log.md with its UTC time (`noteBlockedMove` in
`internal/tasks/blocked_periods.go`): `Blocked at <time> on question <n>`, naming the first open
question of decision.md or 1, and `Unblocked at <time>`. The project snapshot pairs them into each
task's `blocked_periods`, and a blocked task's standing counts from its open period. A move in while
a period is open, and a move out with none open, note nothing, so a rollback that restored log.md
leaves no stray line. A move that skips `MoveTaskDir` notes nothing: a hand `mv`, or
`moveProjectedTask` on a fork's copy, which the project notes when it accepts the copy.

The tree reader walks lifecycle folders in order and consumes each folder's sorted entries in
order, even when reading the archive in parallel. The terminal board alone computes claim order,
wait notes and today's completions. JSON standings use the same classification. A desktop preview
sends completed IDs, including duplicates, so the GUI can resolve waits before the full cards arrive.

Inside a box `coop` isn't installed. A loop work box and an interactive agent box in a plain
checkout change state through the box's `coop-tasks` tools instead ([[in-box-task-channel]]); a
box without them (a fork session) moves folders itself. The trap there: a bare
`mv 00_todo/x 10_in_progress/` when `10_in_progress/` does NOT exist does not error; POSIX `mv`
silently RENAMES the task folder to a file called `10_in_progress`, corrupting the queue.
`ScaffoldStateDirs` (`internal/tasks/dir.go`) pre-creates all four state dirs precisely so a queue
or one-task fork projection is safe to move within. On the HOST use `coop tasks` (never a manual
`mv`); a producer that hands an agent a queue must scaffold the four state dirs first. Split slices
and whole-queue fork copies are retired because a second lifecycle tree is a second authority.

A todo task is not always ready, and that is not a state either. Two optional lines in its task.md
frontmatter are waits: `waits_on: <id>` (another task must be done first) and
`not_before: <RFC 3339 time>` (a time must come first). The folder stays in `00_todo/`. One
predicate reads both, `queueIndex.wait` in `internal/tasks/wait.go`, and everything that picks or
lists todo work goes through it: the loop's pick, fork assignment, `coop tasks ls`, the board, and
`coop tasks queues --waiting`, which the sweep Stop hook reads. A new consumer calls the predicate,
never the two fields. The waits differ in how they end. A wait for a task can break (the named task
is missing or blocked), and the loop then blocks the waiting task for a person. A wait for a time
ends by itself: nothing removes or notes the line afterwards, and a value that is not an RFC 3339
time holds nothing back, because a typo must not hide a task for good (`coop tasks lint` names it).
Only the two claims look at `not_before` on their own (`claimRefusal`, `ClaimSessionTask`): they
refuse a todo task before its time, with no flag past it, and they do not look at `waits_on`. The
listing and the board mark the time on a todo task only. When every task left is one that waits and
at least one waits only for its time, `AssignLoopTaskExcept` reports a drained queue, not
foreign-held work, so the run still gets its final review. A todo task only its time holds back
(`queueIndex.notYetDue`, listed by `TasksNotYetDue`) is not work left over: the loop's closing
verdict and exit status leave it out, so a run that leaves only such tasks passes with status 0
and says when the next can start, and a queue of nothing else exits early as an empty one does. A
task that waits on an unfinished task stays work left, whatever its time. A text that counts waiting
tasks names each kind: `TaskLeaseSummary.Waiting` counts both, and its `NotYet` part only the tasks
their time alone holds back, so `waitingTasksLine` says "wait for another task to finish" for the
rest. A fork's no-work note says when such a task can start (`loop.CannotStartYetLine`), and a
resumed final review does not say it continues with the queue when only such tasks are left. The
one reader outside Go is the Stop hook's fallback where coop cannot print the list (a box has
none): it reads the `not_before` line itself and counts every `waits_on`. Tests replace the
package's `clock` instead of sleeping.

Removal syntax has one pure parser, shared by the command preflight, aggregate dispatcher and
single-queue handler. It accepts one ID or `--all-done`, never both, before repository/project/queue
discovery or archive counting. An empty archive or `--yes` does not excuse malformed arguments;
valid removals still use the shared confirmation gate and existing lease/authority cleanup.

ID-addressed commands, including `release`, share one ranking (`matchRank`): the exact ID, then the
ID or its slug (the ID without its date) in any case, then a part of an ID in any case. The best rank
any task has wins, in one queue and across queues alike, so `idea` names `2026-11-06-idea` beside
`2026-11-06-idea2`; duplicate matches at that rank refuse with queue-selection guidance, and a miss
that names a backlog idea says so with its `coop backlog promote` command. A whole ID is looked up
in that task's own folders first (`exactTask` in `internal/tasks/cmd.go`, `exactTaskAcrossQueues`
in `queue.go`): `CurrentTask`, then the state folder must list the name as typed, because macOS
opens a folder by any letter case of its name and the item would carry the typed case as its ID.
A box's task tools use the same check (`FindTaskByID`) and refuse another case outright, and
`coop loop` journals a tolerated `Coop-Task` trailer only into the folder named exactly
(`ReportToleratedForeignBindings`, skipping an `inexactTaskNameError`).
Anything else falls back to the whole read: a slug, a part of an ID, another case, the ID in two
states or two queues, and any read error. So a broken folder of another task no longer stops a
command on this one, while `coop tasks ls`, `lint` and the loop's scans still refuse it. `coop
context --task` over several queues keeps the whole read (`FindTaskAcrossQueues`; its test refuses a
linked task.md of another task), and `coop tasks done` reads no archived task: its completion window
watches only the task it closes (`OnlyTask`, see [[task-authority-registry-is-durable-state]]).
Task commands work only queues inside a project: outside a Git repository (and without an
override co:op's own code set) they refuse even an existing queue, and an absolute `--tasks` outside the repository is refused; only a fork loop takes
one outside it. Release then uses the
ordinary single-queue handler: it returns an in-progress task to todo and clears the caller's
claim, preserving progress and handoff notes. It cannot clear a sandbox assignment or another live
process's claim. Update `state.md` before handing work back, as the CLI help instructs.
A blocked task whose decision waits for an answer leaves 50_blocked/ only through a person:
`coop tasks unblock` with the answer, `coop tasks done --force`, or `coop tasks done --from-fork`
for a fork's task whose commit already landed. Claim, a plain `coop tasks done` and the box's
`tasks_complete` all refuse it.
A done task leaves 99_done/ on the host through a final review's verdict or a person's
`coop tasks reopen <id> "<feedback>"`, which returns it to todo (`ReopenTask`); no box can do either.
The host's plain `coop tasks done` closes a task nobody ever wrote (`neverWritten` in
`internal/tasks/completion_checklist.go`): every checklist item is a template `<…>` placeholder,
state.md is missing or still has template fields, and no commit carries its trailer. The command
sets `completionOptions.unwritten`, and `completeTrustedTask` judges the task again under the
authority lock, waives only the checklist, and appends `neverWrittenNote` to log.md. It keeps what a
forced close keeps: an open decision, a lease, and a running final review still refuse. The zero
`completionOptions` every agent path uses (`CompleteTrustedTask`, `CompleteBoxTask`, the loop's
finalizer) never sets it, so a box or the loop cannot close such a task. `coop tasks lint` skips the
template state.md of a done task whose log holds that note (`closedUnwritten`).
Explicit `--tasks` overrides configured queues and project-derived discovery.
`coop context --task` retains the selected Item from that same resolver instead of flattening
queues, which would let MatchTask choose the first duplicate exact ID. It validates original
argument boundaries before extracting queue flags, then resolves task metadata before optional
Git status; task paths still append last so route reasons and scope ordering stay stable.

## Changelog

- 2026-12-26 — Traced archive order and preview dependencies through the board and JSON readers.
- 2026-12-25 — Checked time-based queue selection through AssignLoopTaskExcept.
- 2026-12-12 — `MoveTaskDir` notes each move into or out of blocked with its time, read back as
  `blocked_periods` (task 2026-12-12-record-when-a-task-was-blocked-and-when-it-was-a). Checked
  against cmd.go, blocked_periods.go, snapshot.go and watch.go.
- 2026-12-12 — `COOP_REPO` retired; only an override co:op's own code sets reaches a queue outside Git (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-12 — a tolerated trailer is journaled only into the folder named exactly (task
  2026-12-12-resolve-a-commit-trailer-s-task-id-only-by-its-e).
- 2026-12-11 — `coop tasks done` reads no archived task: a close's completion window watches only its
  task (task 2026-12-11-make-coop-tasks-done-fast-when-the-archive-holds).
- 2026-12-11 — a box's task tools refuse a task ID in another letter case (`FindTaskByID` calls
  `exactTask`; task 2026-12-11-check-that-a-box-s-task-lookup-on-macos-cannot-r).
- 2026-12-12 — done → todo by a person through `coop tasks reopen` (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop). Checked against reopen.go.
- 2026-12-11 — a whole ID is looked up in its task's own folders before any whole read, with the
  letter case checked against the state folder's listing (task
  2026-12-11-make-one-task-commands-fast-when-the-archive-hol). Checked cmd.go, queue.go, dir.go,
  lease.go and completion.go.
- 2026-12-11 — the host's plain `coop tasks done` closes a task nobody ever wrote and notes it in
  log.md; boxes and the loop stay strict (task
  2026-12-11-decide-whether-an-unfilled-template-checklist-it). Checked against
  internal/tasks/cmd.go, internal/tasks/audit.go and internal/tasks/session_claim.go.
- 2026-11-28 — the loop's stop line, a fork's no-work note and the resumed-review line counted a
  task that waits for another task as one that cannot start yet, or said the run continued when it
  could start nothing (task 2026-11-28-make-the-loop-s-waiting-texts-name-a-time-wait). Checked
  against internal/loop/banners.go, internal/loop/loop.go and internal/cli/fork_loop_report.go.
- 2026-11-28 — a review of the first not_before commit found the loop called a task that only waits
  for its time work left (exit 1, a Continue line), the listing marked a time on tasks it does not
  hold back, and a sweep in a box could not stop. Added `notYetDue`, the closing rule, the todo-only
  marker and the hook's fallback to the waits paragraph. Checked against internal/tasks/wait.go,
  internal/loop/report.go, internal/loop/loop.go and the guard.
- 2026-11-28 — added the waits paragraph with `not_before:`, a wait for a time read by the same
  predicate as `waits_on:` (task 2026-11-28-let-a-task-say-not-before-so-nothing-starts-it-e).
  Checked against internal/tasks/wait.go, `claimRefusal`, `ClaimSessionTask`, `waitingTaskFolders`
  and `AssignLoopTaskOnly`.
- 2026-11-21 — a plain `coop tasks done` refuses a blocked task whose decision waits for an
  answer, as claim and `tasks_complete` already did; `--force` and `--from-fork` (both person-only)
  still close it (task 2026-11-21-decide-what-coop-tasks-done-does-with-a-blocked).
- 2026-11-06 — an exact slug beats a longer ID, lookups ignore case, a parked idea's miss names its
  promote command, and task commands refuse every queue outside a project (task
  2026-11-06-keep-new-task-queues-out-of-git-settle-outside-q).
- 2026-11-03 — interactive agent boxes (`coop acp`, `coop <agent>`) now get the task tools too, so a
  hand move is only the fallback of a box without them (task
  2026-11-03-let-coop-acp-and-coop-run-agents-change-task-sta).
- 2026-09-22 — corrected release's lifecycle description against `tasksFolderRelease`: it returns
  active work to todo, preserves handoff notes, and refuses competing live claims and sandbox owners.
- 2026-09-05 — shared context task identity resolution and repeatable selectors; regressed
  duplicate/exact precedence, malformed syntax/metadata before Git and unchanged scope reasons.
- 2026-09-05 — wired release through aggregate identity resolution; verified derived/configured/
  explicit selection, unchanged task trees, ambiguity/usage denials and retained sandbox authority.
- 2026-09-05 — shared strict removal grammar now runs before discovery in single and aggregate
  paths. Regressed syntax refusals with retained completion-window authority, empty/populated
  archives and confirmation flags, plus valid aggregate and substring behavior.
- 2026-08-28 — replaced copied/split queues with a host-built one-task projection; the four-state
  move invariant is unchanged, but only the canonical folder decides project lifecycle.
- 2026-07-14 — reverified folder-state ordering, state-dir scaffolding, and atomic move semantics against `taskdir.go` + `taskcmd.go`.
- 2026-07-12 — created: task state = its folder; a bare `mv` to a missing state dir silently renames the task to a file (`scaffoldStateDirs` pre-creates all four).
- 2026-08-10 — sources repointed: `taskdir.go`/`taskcmd.go` moved to `internal/tasks/dir.go`/
  `internal/tasks/cmd.go` (the 2026-08 tasks/lease/completion-audit extraction); `scaffoldStateDirs`
  is now exported `tasks.ScaffoldStateDirs`. Facts unchanged.
