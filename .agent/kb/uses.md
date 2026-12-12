---
name: uses
description: how uses: resolves another project's dev server on the host, where its per-machine state lives, and what coop approve records for it
subsystem: box/services
sources: [internal/project/uses.go, internal/box/uses.go, internal/box/known_projects.go, internal/cli/uses_cmd.go, internal/cli/uses_start.go, internal/cli/services_cmd.go, internal/cli/net_approve.go, internal/box/uses_env.go, internal/box/run.go, internal/box/services.go, internal/forkctl/ls.go]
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
producer's own uses), then runs `usesProducerCommand` = this binary's `up --serve` in the
producer's checkout (`cmd.Dir`; Coop works on the project of the folder it runs in),
`Setsid` so it outlives the consumer and its terminal, stdin `/dev/null`, output truncated into
`$XDG_STATE_HOME/coop/uses/logs/<hash>.log`. The child's own `cmdUp` starts its dependencies, so
starts are depth-first for free. The PID and its `processidentity.StartToken` go into `started`;
`coop down --with-deps` signals the session only while the token still matches, SIGKILLs after
`stopGrace` and removes a box the killed child left through its execution record, then runs
`coop down` there. `ReadyPorts()` falls back to every producer port when no variable names one,
so `Running()` never reports "up" for a producer that names no port.

Environment (`internal/box/uses_env.go`): `box.Run` resolves `ResolveUsesEnvironment(policyRepo)`
once, right after the project loads (never for a controller job or a handshake), so a fork uses the
main checkout's overrides and approval. A pending approval or a resolve error is a warning and an
empty environment: a run is never refused over uses. The variables reach the box as `-e`, and the
services through a context value (`WithUsesEnvironment`) that `startServicesFileOnce` turns into
one more Compose override; `coop up` sets the same value on `LockComposeStart`'s context. Values
are written with `$` doubled, since Compose interpolates override files. In an open box each
producer host port becomes a `COOP_FORWARD` entry `<port>:host.docker.internal:<port>` (merged
with the sidecar entries into one variable) plus `--add-host host.docker.internal:host-gateway`.
That reaches the host's loopback on Docker Desktop and OrbStack only; a filtered box can't reach
the host at all (protected range), so it only gets the variables and an instruction note.

Loops and sessions: `ResolveUsesEnvironment` takes the run's `ExecutionKind`; anything but "",
interactive and fork-interactive is a loop, review or editor session (`loopOrSession`). Box runs
never start producers, so `in_loops: shared` needs nothing more than the down note. `private` is
NOT implemented as a per-run stack: such a run drops that dependency's variables and its note says
so (decision recorded in the task's decision.md). `coop fork ls --json` puts the approved values
under `uses` on every workspace (forkctl `usesValues`), only when `services` is asked for, since it
runs git on each producer.

## Changelog
- 2026-12-12 — the producer's `coop up --serve` and `coop down` run in its checkout, without `COOP_REPO` (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-12 — created with the uses: config and resolution commits; verified against the sources.
- 2026-12-12 — start: auto, readiness, the cycle check and coop down --with-deps.
- 2026-12-12 — the environment in boxes and services, and the open-box forwarders.
- 2026-12-12 — loops, editor sessions, forks and the uses field of coop fork ls --json.
