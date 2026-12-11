---
name: status-watch-read-cost
description: what one coop status read costs, what the watch stamps, and where the project record lives
subsystem: cli
sources: [internal/cli/status.go, internal/cli/known_projects.go, internal/tasks/dtos.go]
updated: 2026-12-10
---

One `coop status --json` read of a large project takes about 2 seconds of CPU, and more than half
of that is the `network` part (`box.ProjectNetworkAccess`). A watch therefore reads a project only
when a stamp moved (`statusStamp`), and otherwise every 30 seconds while a box runs there and every
five minutes when none does. Anything the document shows that moves no stamped file is late by that
much, so a new field needs a stamp or a reason to wait: an approval and a sign-in are the known
ones without a stamp.

The stamps are file times only. A tick starts no process: the Git folder is resolved once per read
and passed back in. With `--all-projects` each project is read in its own goroutine, four at a
time, so a project whose Git does not answer holds back no other project's line.

`--all-projects` reads the project record: one file per project in
`<state>/coop/projects/<sha256 of path>.json`, written by `rememberProject` from `dispatch` for the
commands in `projectCommands`, at most once a minute per project. A record is listed only under
the name its own path hashes to, when the path is still the top of a repository that
`box.ResolveBoxRepo` resolves to itself, and never for a fork's folder. `COOP_TASKS` is cleared
for `--all-projects`, because it names queues of the project it was set in.

The watch reads the list again before it reads a project whose stamp moved. Without that, a
removed folder moves its stamps and gets one broken line before it leaves.

## Changelog
- 2026-12-10 - created with the project record and `coop status --json --all-projects`
