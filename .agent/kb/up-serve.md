---
name: up-serve
description: how coop up --serve and --watch reuse coop run and coop up, why filtered projects skip coop up, and how the watch child is stopped
subsystem: box/services
sources: [internal/cli/up_serve.go, internal/cli/up_serve_watch.go, internal/cli/commands.go, internal/cli/services_cmd.go, internal/project/project.go, internal/box/staleness.go, internal/box/filtered_services.go, internal/box/services_note.go, internal/contextc/contextc.go]
updated: 2026-12-28
---
`coop up --serve` has no launcher of its own. `upServe` splits `serve.command` with
`config.ShellSplit` (the `gate:` splitter, no shell) and hands it to `a.runInBox(argv, "", nil)`,
which is exactly `coop run -- <argv>`: serve ports, `COOP_SERVE_URL_*`, network admission and the
URL block all come from there. Only an OPEN project runs `upServices` (the old `cmdUp` body) first:
a filtered box force-recreates the services on its own private network (`resolveServiceBindings`),
which turns off the host URLs `coop up` prints, and an offline box starts none. A project without
a Compose file is no refusal for `--serve` (`upServices(..., serving=true)` returns 0). When a
consumer's `coop up` started this one for `uses:`, `COOP_USES_LAUNCHED` names a file that
`runInBoxMode` creates at the box's launch (`usesReportLaunch` on `OnRuntimeLaunch`): the consumer's
ready timeout starts there (uses card). The box holding the stable serve ports also joins this
checkout's own serve network(s), so the project's other boxes reach it at the host URL; nothing in
`up_serve.go` does that, it comes from `planUsesLinks` in every launch (uses card, own dev server).

The dev server owns the stable host ports. In a project with a `serve.command`, any other terminal box
(`RunSpec.besideDevServer`) gets private `ServeBinds` from the kernel, takes no publish claim and reaches
the dev server like a box that publishes nothing (`servePublication.Beside`). A box is the dev server by
its label (`DevServerLabel`) or by running the same command. A watch's `coop run` child gets the label
through `COOP_SERVE_RUN`, since `serve.command` may change while the watch runs. `coop status --json`'s
`serve_ports[].published` says whether a running box publishes the stable port; it is left out when the containers could not be read.

`--watch` supervises child processes of the same binary, as `cmdACPSupervise` does for `coop acp`:
`coop run -- <argv>` and, in an open project after a build-input change, `coop build --egress
open`. Each child gets `Setpgid` and stdin `/dev/null`, so the box has no TTY and a terminal Ctrl-C
reaches only the supervisor, which forwards that signal to the child's group and exits 128+sig
without restarting. A restart sends SIGTERM to the group, waits `stopGrace`, then SIGKILLs and removes
the stale execution record's containers through `stopBox`, as `coop stop` does.

What it polls (`readServeInputs`, every `serveWatchInterval`, spaced out to 10x a slow poll):
`box.BuildInputsDigest` (inputsHash plus the build-context digest a filtered build review uses), the
Compose file's sha256, and `watchedFiles` (size/mode/mtime of regular files the `serve.watch` globs
match via `contextc.MatchGlob`, no symlinks followed, `.git` skipped, capped at
`serveWatchFileLimit`). A filtered build-input change only restarts: the launch refuses an
unapproved build and names `coop build --egress filtered`, and the crash backoff retries.

Exit statuses: 0 and 129/130/143 (`stoppedStatus`, what `coop run` returns for a signal) wait for
the next change; anything else is a crash, restarted after 1 s doubling to 30 s, reset by a run of
`serveStableRun`. A gateway liveness end exits 1, so it is restarted like a crash.

## Changelog
- 2026-12-28 — `published` is left out when the container read failed.
- 2026-12-28 — the dev server owns the stable ports; other boxes publish on private ones.
- 2026-12-14 — the serve box serves the project's other boxes over its own serve network(s).
- 2026-12-14 — the launch file a uses: consumer's ready timeout starts from.
- 2026-12-12 — created with the coop up --serve and --watch commits; verified against the sources.
