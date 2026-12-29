---
name: status-watch-read-cost
description: what one coop status read costs, what the watch stamps, and where the project record lives
subsystem: cli
sources: [internal/loop/retention.go, internal/tasks/retention.go, internal/tasks/archive_cache.go, internal/cli/status.go, internal/cli/status_containers.go, internal/cli/status_git.go, internal/runtime/container_use.go, internal/runtime/docker.go, internal/forkctl/status.go, internal/loop/telemetry.go, internal/box/known_projects.go, internal/tasks/dtos.go, internal/tasks/snapshot.go, internal/tasks/watch.go, internal/tasks/dir.go]
updated: 2026-12-29
---

`statusDocument` reads its parts side by side: the task snapshot on the calling goroutine, and
forks, branch and worktree, the closing-commit log, network access and containers each in a
goroutine of its own (`statusInBackground`). The parts join in the order the document lists them,
so `problems` keeps that order (`TestStatusProblemsKeepTheDocumentOrder`). The runtime is found
before any part starts, because the fork control plane reads `a.rt`. A part that needs the task
snapshot (closing commits, a run's containers) does that step after the join.

On the coop checkout (2,300 archived tasks, four forks, twenty containers, about 5,500 network
run records on the host) one read is about 0.8 seconds on a loaded machine. The parts are each
0.3 to 0.7 seconds and none is ahead by much: the task snapshot (a few file calls per task), the
network part (the old-record barrier in `networkstate` reads the head of every run record on the
host for each project), the forks (a few Git calls per fork, read side by side), and the
containers.
A snapshot reads a task's log through the same open folder as its identity when possible.
The two readers that collect screenshots also pick up any periods still needed, including
logs on a warm archive read. The archive stamps do not cover log.md. Keep those periods
fresh. JSON needs standings only for open tasks, but fork blocking and target selection
still consult the entire queue. The terminal board needs completed rows for today's counts.

A watch keeps what it read of each done task (`tasks.KeepArchivedTasks`, `archive_cache.go`):
the parsed task.md and the identity from `.coop-task.json`. On a miss or expiry, the watch goes directly
to the full read. A kept reading is used only while
the task folder, task.md, decision.md and the identity file stamp the same (device, inode, mode,
size, both times) from the state folder's open handle, and for five minutes at most. A full read
goes through one handle of the task folder, stamps through that handle before and after, and
keeps nothing for a file changed in the last two seconds: two writes in one step of a coarse
clock look the same. Only the watch asks for it, nothing is kept for an open task, and `exactTask`,
`CurrentTask` and `ReadTaskInstance` never use it. The owner records and pending reviews find
the queue's real path once per read (`taskOwnerRecordsOf`). On a copy of this checkout's archive
(3,020 done tasks) one warm read in a watch process went from about 0.54 to 0.25 CPU seconds;
what is left is the stamps (about 60 ms), the document's JSON and the other parts. A done task
edited in place shows at the next read of its project, which the stamps do not trigger: the
timed reread does.

Container CPU and memory come from Docker's local socket, two one-shot stats samples 0.2 seconds
apart, eight requests open at most, with docker stats' formulas (`cpuPercent`, `memoryUsed`).
`docker stats --no-stream` waits for two of the daemon's one-second samples and took about 1.8
seconds; it is still the path when the CLI's endpoint is not a local `unix://` socket, when the
socket reading does not finish within its own two-second deadline (`socketUseTimeout`, so the
fallback keeps the rest of the caller's time), and when the socket's daemon knows none of the
listed containers. The endpoint is the docker CLI's: a set `DOCKER_HOST` as is, otherwise the
context `DOCKER_CONTEXT` names or `docker context show` prints, read with `docker context inspect`
at every reading. So a test that fakes the docker CLI sets `DOCKER_HOST` and `DOCKER_CONTEXT` empty
(`fakeRuntimeScript`), or serves the socket with `dockersock.ServeHandler`.

The daily cleanup keeps each known project's newest 400 run ledgers by
modification time, plus the last day and task references across known projects.
The timeline takes the last 400 after sorting by time and path. Match that
selection on ties and leave future files outside the count.
It removes a validated stage ledger and its matching peer file only under an
idle loop lock. The first candidate triggers one shared scan of task references. A failed scan keeps all candidates. Known project paths
exclude fork workspaces.

A fork's reported cost (`loop.WorkspaceCost`) sums every `.agent/runs/*.jsonl` the fork ever
wrote; nothing deletes them. Each file's spend by model is kept in `.agent/runs/cost-cache.json`
under the file's size and modification time, so a read parses only the files that changed and
rewrites the cache only when one did. Past 4,096 files the cost is not counted and the fork gets
the problem `cost: more than 4096 files in .agent/runs, not counted`.

The closing-commit log is read ahead, beside the task read, and read again at HEAD after the task
states, so a task committed and marked done during one read still lists its commit; an unchanged
HEAD makes the second read one `git rev-parse`. A linear extension reads only
the commits it adds (`readClosingLog`). Merges need Git's traversal order again.
The search limits matches, so a first
read takes over a second at 300,000 commits.

The closing-commit line counts read `git log --numstat` in up to eight calls side by side
(`readNumstats`): git diffs each commit for them, a few milliseconds apiece.

A watch reads a project only when a stamp moved (`statusStamp`), and otherwise every 30 seconds
while a box runs there or its Git folder is still unknown, otherwise every five minutes. Anything the document shows that
moves no stamped file is late by that much, so a new field needs a stamp or a reason to wait: an
approval and a sign-in are the known ones without a stamp.

`branch.head` is the checked-out commit. A watch prints a line only when the document changed, and
a commit on a branch with no upstream can change nothing else in it. The desktop app compares a
repository's worktrees with main again when that field, or the ahead and behind counts, move
(`follow_moves` in gui/src/live.rs).

The tick reuses the queue paths and Dockerfile name while the project configuration has
the same device, inode, size, mode, modification and change times and the root queue
presence matches. It checks the Dockerfile and build record on every tick. A new, invalid
or nonregular configuration file forces a fresh lookup.

The tick uses the last known Git folder, even if the lookup
failed. A reader resolves that folder and takes the stamp before reading the document, so a
change during the read triggers the next tick. With `--all-projects` up to four readers run at
once. Keeping the first Git lookup inside that limit lets other projects report while one stalls.

`--all-projects` reads the project record: one file per project in
`<state>/coop/projects/<sha256 of path>.json`, written by `box.RememberProject` from `dispatch` for the
commands in `projectCommands`, at most once a minute per project. A record is listed only under
the name its own path hashes to, when the path is still the top of a repository that
`box.ResolveBoxRepo` resolves to itself, and never for a fork's folder. `COOP_TASKS` is cleared
for `--all-projects`, because it names queues of the project it was set in.

The watch reads the list again before it reads a project whose stamp moved. Without that, a
removed folder moves its stamps and gets one broken line before it leaves.

## Changelog

- 2026-12-29 — Skip the task archive when there are no old checkout or run candidates.

- 2026-12-29 — Checked equal and future ledger timestamps against the timeline and the idle loop sweep.

- 2026-12-29 — Distinguished project history retention from lifetime fork spend.

- 2026-12-29 — Keep Git's order across skewed clocks and merges in the saved closing log.

- 2026-12-29 - `branch.head`, which the desktop app follows (task 2026-12-29-a-worktree-s-unmerged-count-stays-old-after-main)
- 2026-12-28 — the project record is written by `box.RememberProject`.
- 2026-12-28 - a new HEAD continues the closing-commit log already read
- 2026-12-28 — Reused the configured Dockerfile path across idle ticks and skipped
  redundant archive checks on misses. Tested configuration replacements that preserve mtime.
- 2026-12-26 - Documented log freshness, screenshot reads and the two consumers of standings.
- 2026-12-20 - a watch keeps its reading of done tasks by file stamps; one queue path lookup per read for owner records and pending reviews (task 2026-12-20-cli-make-one-status-read-of-a-project-with-a-lar)
- 2026-12-14 - a fork's cost is kept per run file in `.agent/runs/cost-cache.json`; past the file cap it is a stated problem (task 2026-12-14-stop-coop-fork-ls-re-reading-every-fork-s-whole)
- 2026-12-12 - the task snapshot reads the log.md of each task with a decision.md for `blocked_periods` (task 2026-12-12-record-when-a-task-was-blocked-and-when-it-was-a)
- 2026-12-12 - moved the initial Git lookup off the watch dispatcher and removed the duplicate lookup
- 2026-12-11 - the socket endpoint follows the docker CLI's order: a set `DOCKER_HOST` wins over `DOCKER_CONTEXT`
- 2026-12-11 - parts read side by side, container use from the Docker socket (bounded, own deadline, docker stats fallbacks), numstat in parallel, closing log reread after the task states, measured costs
- 2026-12-10 - created with the project record and `coop status --json --all-projects`
- 2026-12-12 — the known-projects list moved to internal/box/known_projects.go (box.KnownProjects, box.RememberProject) so uses: resolution can read it.
