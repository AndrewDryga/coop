---
name: task-host-handoff
description: host-required tasks keep their lifecycle and evidence while box scheduling leaves them for a host session
subsystem: tasks
sources: [internal/cli/fork_cmd.go, internal/tasks/host_resume.go, internal/tasks/task_text.go, internal/loop/report.go, internal/cli/fork_loop_report.go, internal/cli/fork_loop_report_test.go, internal/tasks/wait.go, internal/tasks/audit.go, internal/tasks/channel.go, internal/tasks/assignment.go, internal/tasks/projection.go, internal/tasks/watch.go, internal/taskmcp/tools.go, internal/loop/loop.go, internal/loop/banners.go, internal/tasks/needs_host_test.go, internal/taskmcp/needs_host_test.go, internal/loop/needs_host_test.go]
updated: 2026-12-18
---

`needs_host: <reason>` in task.md keeps Todo and InProgress tasks out of box assignment.
It is scheduling metadata, not a state or completion. `tasks_update_state` publishes the marker
after saving the snapshot and log under the existing lease. Required checks stay open, and
candidate artifacts and the checklist stay intact. The host can claim the task; box sessions cannot.
Remove the marker on the host when box work can resume: `coop tasks resume <id>`
(`ResumeHostTask`, internal/tasks/host_resume.go). It holds the task's lease and owner locks, so it
refuses a task a box leases and one a live process other than the caller claimed, and it changes
only the needs_host line. For a fork's task it checks the copy the way the fork's resume does,
before either file changes, then clears the project's file and the copy through the copy's opened
folder. No box tool clears the marker: `MarkTaskNeedsHost` refuses a blank reason.

A task with `needs_host` is set aside before the queue scan checks its `waits_on` and `not_before`,
so the host can clear the marker between that scan and the lease. After leasing, the picker
therefore checks the task's own wait again (`internal/tasks/audit.go`, commit 3e548a05): a task
whose marker was just cleared but whose wait still holds goes back unclaimed and counts as waiting,
not as ready (`TestHostWaitClearedBeforeLeaseStillHonorsItsWait`).

The plain picker checks claims and leases before counting an idle host wait. Otherwise a host
session actively checking a marked task could be mistaken for a drained queue. A host handoff
also releases the task-limit selection and skips terminal-action correction, but still goes
through the attempt's history and completion-window audits. Completed work still gets final
review; host work remains unfinished.

A fresh fork can reach `forkNoWork` without any assignment because host tasks were excluded
before selection. Its report must read canonical host markers, preserve their reasons in the
output and the host-wait headline in the saved loop note, and exit 1. Subtract host tasks before
explaining other waits. `TasksNotYetDue` already excludes tasks with a host marker.

A fork retains its paused assignment and candidate, so its task has two task.md files. `coop fork`
prints both paths (`printForkHostWait`, internal/cli/fork_cmd.go, from `tasks.ForkTaskFiles`, which
names the copy only after the resume's own validation): when the scheduler finds the wait, and
after a pass whose agent just asked for the host. The loop inside the fork names no file, because
it knows only the copy (`queueTaskLines` leaves `taskFile` empty when `forkOwner` is set); a plain
loop names the one task.md. The person writes results in either file and clears the marker in both, which is what
`coop tasks resume` does; the rules below are for a marker cleared by hand in one file.
Clearing only the canonical marker clears the projected copy only when it matches the last accepted
digest; a newer unaccepted handoff survives. Text the person changed only in the canonical task.md
is copied into the projection at the resume (`resumeProjectedTaskFile`, internal/tasks/projection.go),
which keeps the projection's own marker; before that fix the copy never got it and the next
hand-back replaced the canonical file. Text changed differently in both stops the resume with
`TaskCopiesDifferError`, both files untouched; the hand-back that found them so already printed the
same two paths (`forkctl.PrintForkTaskCopiesDiffer`, from `ProjectionResult.TaskCopiesDiffer`), whichever command made
that hand-back: `coop fork`, `coop fork stop` or `coop fork rework`. A feedback round sent while the
task waits is no such change: `AddFeedbackToForkTask` moves the recorded digests with the round, so
the resume still clears an accepted marker and copies a project-only edit. An assignment paused before co:op recorded
`TaskTextDigest` takes the accepted copy's text as the base. Those writes use the already-open
projection/task handles, never the path returned by validation.

## Changelog
- 2026-12-14 — every command that hands a task back prints the two paths, and a feedback round does
  not read as an edit at the resume (task 2026-12-14-print-both-task-md-paths-from-fork-stop-rework-a).
  Verified against projection.go, fork_feedback.go and forkctl/meta.go.
- 2026-12-14 — a hand-back with both task.md files changed prints both paths (task
  2026-12-14-keep-a-person-s-task-md-edits-and-queue-order-wh). Verified against projection.go and
  fork_cmd.go.
- 2026-12-14 — `coop tasks resume <id>` clears the marker in the project's file and a fork's copy
  under the task's locks; the loop's and fork's host-wait rows name it (task
  2026-12-13-file-a-full-setup-task-for-a-project-coop-has-no). Verified against host_resume.go,
  banners.go, fork_cmd.go and fork_loop_report.go.
- 2026-12-13 — the wait names both task.md files; a resume copies project-only task text into the
  fork's copy or stops when both changed (task
  2026-12-13-preserve-host-edits-and-name-both-task-copies-wh). Verified against projection.go,
  task_text.go, fork_cmd.go and banners.go.
- 2026-11-30 — after leasing, a task whose needs_host was just cleared has its waits_on and
  not_before checked again (3e548a05).
- 2026-11-29 — fresh-fork no-work reporting now includes unassigned host waits and preserves
  mixed future/dependency/foreign-owner explanations without changing assignment authority.
- 2026-11-29 — introduced host handoff; regressions reproduce ownership bypass, newer-marker
  loss, and terminal correction wrongly retrying a host handoff.
