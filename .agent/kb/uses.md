---
name: uses
description: how uses: resolves another project's dev server on the host, where its per-machine state lives, and what coop approve records for it
subsystem: box/services
sources: [internal/project/uses.go, internal/box/uses.go, internal/box/known_projects.go, internal/cli/uses_cmd.go, internal/cli/uses_start.go, internal/cli/services_cmd.go, internal/cli/net_approve.go]
updated: 2026-12-12
---
`uses:` (consumer) and named `serve.ports` / `provides:` (producer) are parsed in
`internal/project/uses.go`. `Serve` has a hand-written `UnmarshalYAML` because a port is an int or a
mapping; a custom decoder loses `KnownFields`, so it refuses unknown and repeated keys itself and
words them so `yamltext.Plain` turns them into "unknown setting". `Serve.Ports` stays the `[]int`
every existing caller reads; `Serve.Named` carries names, and `Entries()` covers a `Serve` built in
code with `Ports` only.

Resolution is host-side, in `internal/box/uses.go` (box, not cli, so the launch path can use it):
a `coop uses set` override first, then `path:` when one of its remotes (`git config --get-regexp`
through `forkspace.GitCommand`, normalized by `RepoIdentity` to host/owner/name) is `repo:`, then
`KnownProjectPaths()`. The known-projects list moved from cli to `internal/box/known_projects.go`
for this. Values never need the producer to run: a port's URL is
`project.HostPort(producerCheckout, port)`, the same stable port its own boxes publish.

Per-machine state is one JSON file per consumer checkout at
`$XDG_STATE_HOME/coop/uses/<sha256(path)>.json`: `overrides`, `approved` (nil = never reviewed),
and `started`. It is outside the repository, so a box can't write it. `UseGrant` is what
`coop approve` compares: name, repo, resolved location, start, in_loops and sorted host ports.
`approveProject` asks about uses first, then runs the network review; an unresolvable dependency
is returned after the network review so it never blocks that one. `coop approve --json` /
`--digest --yes` do not cover uses; `approveWithoutTerminal` refuses while uses are pending.

Starting (`internal/cli/uses_start.go`): `cmdUp` calls `startUses` before either branch. It
refuses pending approval and a `start: auto` cycle (`box.StartCycle`, a DFS that re-resolves each
producer's own uses), then runs `usesProducerCommand` = this binary's `up --serve` with
`COOP_REPO=<producer>` (an inherited COOP_REPO would otherwise point the child at the consumer),
`Setsid` so it outlives the consumer and its terminal, stdin `/dev/null`, output truncated into
`$XDG_STATE_HOME/coop/uses/logs/<hash>.log`. The child's own `cmdUp` starts its dependencies, so
starts are depth-first for free. The PID and its `processidentity.StartToken` go into `started`;
`coop down --with-deps` signals the session only while the token still matches, SIGKILLs after
`stopGrace` and removes a box the killed child left through its execution record, then runs
`coop down` there. `ReadyPorts()` falls back to every producer port when no variable names one,
so `Running()` never reports "up" for a producer that names no port.

## Changelog
- 2026-12-12 — created with the uses: config and resolution commits; verified against the sources.
- 2026-12-12 — start: auto, readiness, the cycle check and coop down --with-deps.
