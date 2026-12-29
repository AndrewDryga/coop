---
name: task-history-keeps-boxes-usable
description: archived notes leave room for live work when opening a box
scope: box
sources: [internal/box/task_workspace.go, internal/box/run.go, internal/box/sourcecopies.go, internal/box/sourcecopies_test.go, internal/box/run_test.go]
check: "go test ./internal/box -run 'TestArchivedTaskNotesKeepTheLiveCopyBudget|TestParallelArchiveChecksEveryTask|TestReviewTaskQueueSnapshotFitsTheBudgetWithoutBacklogAndArchiveBulk'"
updated: 2026-12-29
---

# Keep boxes usable as task history grows

Opening a session, starting a worker and reviewing a task must preserve the
archive's notes without spending the entry allowance for active work.
Keep the read-only snapshot and the limits on file contents, links and evidence.

**Why:** The owner reported that co:op could no longer start its own box.
Its 3,930 finished tasks alone needed 16,409 entries. Moving files out of
the live tasks could never have repaired that queue.

## Changelog

- 2026-12-29 — Reproduced the failure on the project queue. Checked the shared
  worker, editor and review copier, live-only refresh and non-queue copies.
  Verified the archive inside an actual ACP box.
