---
name: uses
description: how uses: resolves another project's dev server on the host, where its per-machine state lives, what coop approve records for it, how a project's other boxes reach its own serve box, and how a producer learns its consumers' URLs
subsystem: box/services
sources: [internal/cli/desktop_services.go, internal/box/desktop_services.go, internal/runtime/service_observation.go, gui/src/live.rs, internal/box/own_serve.go, internal/cli/acp_serve.go, internal/box/gone_checkouts.go, internal/box/filtered_cleanup.go, internal/project/uses.go, internal/box/uses.go, internal/box/known_projects.go, internal/cli/uses_cmd.go, internal/cli/uses_start.go, internal/cli/services_cmd.go, internal/cli/up_review_json.go, internal/cli/status.go, gui/src/views/boxes.rs, gui/src/start.rs, internal/cli/net_approve.go, internal/cli/net_approve_json.go, internal/cli/uses_start_test.go, internal/box/uses_env.go, internal/box/run.go, internal/box/services.go, internal/forkctl/ls.go, internal/box/uses_network.go, internal/networkgateway/uses_routes.go, internal/box/filtered.go, internal/box/filtered_launch.go, internal/box/filesystem_execution.go, internal/box/project_mcp.go, internal/box/fork_approvals.go, internal/box/uses_consumers.go]
updated: 2026-12-28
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
`started`, and `mcp` (the digest of the approved `mcp:` servers, `box/project_mcp.go`; see
[[mcp-authority-projection]]). It is outside the repository, so a box can't write it. Fork
creation (`box.SnapshotForkApprovals` → `snapshotForkUses`) copies the parent's record to the fork's
path once, minus `started` (those producers stay the parent's to stop); `ports_approved` stays, so
the fork's restart offer compares real approval times. A parent with no record removes any file at
the fork's path, and `RetireForkApprovals` removes the fork's on `coop fork rm`/merge cleanup. The `UseGrant` that
`coop approve` compares includes the name, repo, resolved location, start policy, in_loops
and both sets of sorted ports (host and producer). The health path can change within that grant.
`approveProject` asks about dependencies, MCP and host files before network access. It still runs
the network review if a dependency cannot be resolved. Programs can review the dependencies with
`coop approve --json` and save the reviewed grant with `coop approve --digest <digest> --yes`.
A plain noninteractive `coop approve` refuses while dependencies are pending.

Starting (`internal/cli/uses_start.go`): `cmdUp` calls `startUses` before either branch. It
refuses pending approval and a `start: auto` cycle (`box.StartCycle`, a DFS that re-resolves each
producer's own uses), then runs `usesProducerCommand` = this binary's `up --serve` in the
producer's checkout (`cmd.Dir`; co:op works on the project of the folder it runs in),
`Setsid` so it outlives the consumer and its terminal, stdin `/dev/null`, output truncated into
`$XDG_STATE_HOME/coop/uses/logs/<hash>.log`. The child's own `cmdUp` starts its dependencies, so
starts are depth-first for free. The PID and its `processidentity.StartToken` go into `started`;
`coop down --with-deps` signals the session only while the token still matches, SIGKILLs after
`stopGrace` and removes a box the killed child left through its execution record, then runs
`coop down` there. `coop down` in the producer (and so desktop Stop services, which runs it) stops
the same session from the other side: `stopServesStartedForUses` reads every consumer's `started`
via `box.StartedServes(producer)`, runs `stopProducer` on each and drops that consumer's record.
A session a person started has no record and stays. `ReadyPorts()` falls back to every producer port when no variable names one,
so `Running()` never reports "up" for a producer that names no port.

Waiting (`producerWait`): the ready timeout (`readyTimeout`: the consumer's `uses.<name>.ready_timeout`,
else the longest `ready_timeout` of `ReadyPorts()`, else `usesReadyTimeout` 2m) counts from the
producer's dev server start, not from `cmd.Start`. The child gets `COOP_USES_LAUNCHED=<log>.launched`;
`runInBoxMode` (no agent, not a login) calls `usesReportLaunch`, which chains `RunSpec.OnRuntimeLaunch`
to create that file, so box setup and the producer's own services never count. Past the timeout the
wait continues while the log file grows and ends after `usesQuietPeriod` (1m) without growth; the upper
bound is `usesReadyLimit` (15m) past the timeout, from `cmd.Start`, and applies before the launch too.
At a terminal (and no live sink) the latest log line (`lastLogLine`, last 4 KiB, last `\r` segment)
shows in a one-line `ui.Region`, including in the desktop terminal. Without a terminal or with
`TERM=dumb`, each new latest line prints once as `  uses.<name>: <line>`, deduplicated per poll.
Under a live sink nothing shows.

Restart offer (`offerRestart`): `UsesReview.Approve` stamps `usesState.PortsApproved[name]` when a
dependency's grant is new or its `Ports`/`ServePorts` changed (other grant changes keep the stamp).
For a running dependency, `startUses` offers a restart only when `started` holds its path, the PID
still has its start token (`startedByUp`) and `StartedProducer.StartedAt` predates the stamp: a
`ui.Confirm` at a terminal, otherwise one line naming `coop down --with-deps && coop up`. A yes runs
`stopProducer` (shared with `coop down --with-deps`) and `startProducer`. A producer a person started
has no record, so it is never offered.

Environment (`internal/box/uses_env.go`): `box.Run` resolves `ResolveUsesEnvironment(policyRepo)`
once, right after the project loads (never for a controller job or a handshake). An ordinary fork
run is its own policy repo, so it reads the fork's record, which starts as the creation-time copy
of the main checkout's; `path:` resolves against the fork's folder. A pending approval or a resolve error is a warning and an
empty environment: a run is never refused over uses. The variables reach the box as `-e`, and the
services through a context value (`WithUsesEnvironment`) that `startServicesFileOnce` turns into
one more Compose override; `coop up` sets the same value on `LockComposeStart`'s context. Values
are written with `$` doubled, since Compose interpolates override files. A filtered box gets them
through `filteredExecution.usesEnv` (before 2026-12-12 it got none: the open path's args were
appended after the filtered branch returned).

Reach (`internal/box/uses_network.go`, owner decision 2026-12-12): never through the host. One
network per (consumer, producer) pair, `coop-uses-<16 hex of sha256(consumer NUL producer)>`,
internal and `gateway_mode_ipv4=isolated` (Docker 28+), labelled with sha256 of each path. Made
by whichever side needs it first: a throwaway probe network learns a free subnet, then the real
one declares it with `--ip-range` = the lower half, so the producer's fixed address, the last
usable one (`usesNetwork.producer()`), is never handed out dynamically and survives restarts.
`readUsesNetwork` refuses a same-named network that differs. The consumer key is
`UsesEnvironment.Consumer` (policyRepo); the producer key is the serving box's `spec.Repo`.
`planUsesLinks`: a consumer joins a network per `Reach` entry (the producer's ports); a box that
publishes serve ports on their stable host ports itself (`stableServePorts`: not an editor
session's private binds) reads every approval in `$XDG_STATE_HOME/coop/uses/*.json`
(`usesConsumersOf`) naming its checkout and joins at the fixed address for the ports that approval
maps: a served port counts only when the grant holds both its host port and the port itself
(`UseGrant.ServePorts`), since two ports can share a crc32 host port. A network it can't plan is a
warning. `COOP_FORWARD` gets `<host port>:<producer address>:<container port>` for exactly the
ports `routes()` grants (no 53, at most `egress.MaxConstraints` per producer); co:op dials the
address, since a filtered box resolves names only through its gateway (the `coop-producer` alias is
for people). Who joins: the filtered controller after `waitReady` (rules first), the native open
owner after it starts, the kernel-filesystem box between create and start, and a plain `docker
run` box by a `--name`/label `attachWhenRunning` poll, which warns after `usesStartWait`. A failed
open join is a warning; a filtered one ends the launch (fail closed), and so does
`verifyJoined` finding the controller off the planned subnet: the gateway's uses: accepts sit
ahead of the protected drop, so an unjoined address would leave by the default route. Filtered
routes go to the gateway as `UsesProducers`/`UsesConsumers` (network-gateway card).
Locks (`usesLock`, `$XDG_STATE_HOME/coop/uses/networks/<name>.lock`, flock): a launch holds each
planned network's lock shared until its box ends (`usesLinks.release`, from the filtered cleanup or
the open run's defer); `coop down` (`RemoveUsesNetworks`) takes it exclusive without waiting and
skips a held one, so it never removes a network a launch planned but has not joined yet.
`probe.lock` serializes probes; whoever holds it first removes leftover `coop.uses.probe` networks.
A producer already running when the consumer was approved is not on the network; the consumer
warns to restart it. Withdrawal works the same way: a running producer keeps its networks and
accepts until it restarts. The producer joins every approved consumer's network, running or not.

Own dev server (`internal/box/own_serve.go`, task 2026-12-14-let-a-project-s-other-boxes-reach-its-own-runnin):
the box holding any of the checkout's stable serve ports is an implicit producer for the same
checkout's other boxes, with no `uses:` entry or approval. `ownServeFor(spec.Repo, spec.servePorts,
plan, filtered, spec.Serve)` gives a box that holds none of them `reach` = every declared serve port
at `project.HostPort(spec.Repo, port)` (the workspace, not policyRepo, so a fork reaches its own
serve box, as the publish side hashes). "Holds" includes an editor session's box whose private bind
the session forwards the stable port to (Published, Bind != 0, !HostTaken): it reaches nothing and
is on STANDBY (task 2026-12-14-let-an-editor-session-s-dev-server-be-reached-fr). A session's warm
boxes all publish private ports at once and the session moves its link between them, so none joins
at the fixed address at launch: `own.standby` (its bound ports) + `own.session` (spec.SupervisorID)
make `planUsesLinks` plan the own-serve networks as a serve box would (`usesServedLink.standby`:
gateway consumer routes included) but `attach` joins them at a Docker-picked address, warns on
failure instead of returning it, and `verifyJoined` skips them, so a filtered warm box never fails
closed on them (its gateway only admits connections in from that range and established replies;
the mutation check is TestFilteredStandbyJoinNeverStopsTheBox). The supervisor's `acpServeRouter`
names the holder: `nameHolder` writes the live box's pid (`acpproxy.Child.ServePID`, the inner coop
process = the box.Run process) to `$XDG_STATE_HOME/coop/uses/serve-holders/<superID>`
(`SetOwnServeHolder`) while it holds any stable listener, and 0 (file removed) when it holds none,
on `follow`, and on Close/reload. So holder ⊆ stable-port holder: a `coop up --serve` box that got
the stable port finds the address free. Each standby box's `ownServeHold` (started by `join` /
the filtered launch after verify, ended first in `release`) polls the file every 2s and, when named,
`docker network disconnect` + `connect --ip <fixed>` (Docker cannot change an address in place);
when unnamed, back to a dynamic address. It never moves on a network it is not on (a failed join),
and never takes an address another member holds. Consumers dial the fixed address per connection,
so they follow on their next request; a consumer that started while nothing held still gets the
"not running … no restart" note. When the host port answers with no serve box on the network (a
serve box an older co:op started, or a session box not yet moved), `answering` (`ownServeAnswers`, a
host dial) makes the note say "answers on the host … can't reach it" and the launch warn with the
restart.
The note lists `ownForwarded()` (route-granted ports, no 53), not every declared port. It rides `planUsesLinks` as a nameless
`usesConsumerLink` (planned first, so `MaxUsesRoutes` counts it), so routes, forwards, joins and
`verifyJoined` are the uses: ones; `usesJoin.serve`, not an empty dependency, marks the serving
join. The network's consumer key is `ownServeConsumer(repo, filtered)` = repo + NUL +
`serve-open`/`serve-filtered`: no path, so no approval names it, and `coop down` still finds it by
the producer label. Every project with serve ports makes these networks and Docker's default pools
hold about 31, so `usesLinks.release` (with the plan's Docker, before it is closed: the filtered
cleanup calls it just before `f.docker.Close`) removes the box's own-serve networks with
`removeEmptyUsesNetwork` (exclusive non-blocking lock, no members), and `ReapGoneCheckouts` runs
`removeUsesNetworks` for each checkout missing 30 days, found by path from its records (labels are
digests, so a checkout that never had a labelled volume, image or record is not found). A serve box
on Docker < 28 warns nothing either, and one failed mode network does not stop the other. `running`
= the fixed address is a member at plan time; the note (`usesLinks.ownNote`) is static, and a later serve box joins at the fixed address so the URL answers
without a box restart. `COOP_SERVE_URL_<port>` is added only for `!spec.Serve` boxes (a serve plan
already sets it). A gate or review box (`ActivityKind` gate/review, the project's checks) gets no
`servePorts` at all in `Run`: it publishes nothing, gets no URL and joins no own-serve network. A plan failure warns nothing on the consumer side (Docker < 28 would warn at every
launch); the note says it can't reach. `localhost:<box port>` is deliberately NOT forwarded: it
would take the port from a test server the agent starts and needs a second "does this box serve it"
rule. Abuse case considered: a filtered agent edits code that an OPEN serve box (`coop up --serve
--egress open`) runs and calls it, so its own code runs with no network limits. Hence one network
per mode: a filtered box joins only `serve-filtered`, which only a filtered serve box joins
(`ownServeModes`); a filtered serve box also joins `serve-open`. Other cases: another project's box
is never on the network (keyed by this checkout's path), only the declared serve ports are routed
(the filtered gateway's `validUsesRoutes` still bounds both lists), and no `-p` or host address is
added.

Consumer URLs (`internal/box/uses_consumers.go`, task 2026-12-14-give-a-producer-s-box-the-urls-of-the-projects-t):
`ResolveUsesEnvironment` also adds, for a project with `serve.ports`, `COOP_CONSUMER_URLS` (comma
list, set and empty with no consumer) and `COOP_CONSUMER_<NAME>_<PORT>_URL`. `Consumers(repo)` reads
the same `usesConsumersOf` approvals the network join reads (grants with ports whose `Location` is
the repo: policyRepo in `box.Run`, so a loop worktree gets its main checkout's consumers), dedupes
by consumer path, sorts by path, and loads each consumer's own `project.yaml` for its serve ports at
`project.HostPort(consumerPath, port)`; a consumer whose file does not load has no URLs. `<NAME>` is
the folder's base name, upper case, other characters `_`; a variable name two consumers share goes
to the path that sorts first (`ConsumerEnvironment`). Read once at launch, like the network join, so
a newly approved consumer appears after the producer restarts; the consumer's existing "started
before this project's uses: were approved" warning covers it. The restart offer does not, since a
consumer can't have started the producer before its first approval. A change to a consumer's own
serve ports changes no grant, so nothing warns. `coop uses` in a serving project prints a "Used by"
block (`listConsumers`).

Loops and sessions: `ResolveUsesEnvironment` takes the run's `ExecutionKind`; anything but "",
interactive and fork-interactive is a loop, review or editor session (`loopOrSession`). Box runs
never start producers, so `in_loops: shared` needs nothing more than the down note. `private` is
NOT implemented as a per-run stack: such a run drops that dependency's variables and its note says
so (decision recorded in the task's decision.md). `coop fork ls --json` puts the approved values
under `uses` on every workspace (forkctl `usesValues`), only when `services` is asked for, since it
runs git on each producer.

Desktop Boxes reads `dev_server`, `serve_ports`, `auto_services` and `auto_service_projects`
from `coop status --json`. The status read resolves local checkouts without probing their ports.
The bottom terminal runs `coop up --serve` for a configured dev server and `coop up` for
services alone. A dependency can already be ready while the consumer's own server is stopped.
Boxes matches published addresses on a filtered controller to the owning server's configured
ports by execution ID and host address. Unpublished ports stay hidden.

Desktop service launches pass a lifetime socket and a spare terminal master to
`__desktop-services`. The app holds the only writer for its lifetime. The helper
receives process identities through a separate pipe inherited only by newly started
producers. Compose starts report new instances from inside the start lock. On EOF
from the app, cleanup checks consumers before stopping each launch, consumer first.
The spare master lets a shared foreground server outlive the window without a hangup.
The explicit `down --with-deps` command has broader scope and is never used for quit.

## Changelog
- 2026-12-28 — a box beside the dev server (`servePublication.Beside`) publishes on private ports and still
  gets `reach`: `ownServeFor` counts it as holding nothing.

- 2026-12-23 — clarified producer port approval, readiness and the JSON review.
- 2026-12-18 — checks boxes (gate, review) take no serve ports: no publication, no warnings
  (task 2026-12-18-checks-box-do-not-publish-or-warn-about-the-dev).
- 2026-12-15 — desktop quit releases unshared service launches by process and container identity.
- 2026-12-15 — desktop starts the selected dev server in the terminal and groups ports with their owner.
- 2026-12-15 — `coop down` in a producer stops the `coop up --serve` a consumer's `coop up` started.
- 2026-12-15 — desktop service discovery and reviewed starts for consumers without Compose.
- 2026-12-14 — editor-session boxes wait on the own-serve networks on standby; the session names the
  live serving box in a holder file and that box moves to the fixed address (ownServeHold).
- 2026-12-14 — a serving project's boxes get COOP_CONSUMER_URLS and COOP_CONSUMER_<NAME>_<PORT>_URL
  from the approved consumers (uses_consumers.go); coop uses lists them.
- 2026-12-14 — review fixes: own-serve networks removed at release and by the gone-checkout pass;
  editor-session boxes hold, not reach; an "answers but can't reach" note; the note lists forwarded ports.
- 2026-12-14 — a project's other boxes reach its own serve box over a per-checkout, per-mode network
  (own_serve.go); the abuse case and why localhost:<box port> stays local.
- 2026-12-14 — a new fork copies the parent's uses state record (overrides, grants,
  ports_approved, mcp digest; not started) at creation; fork removal deletes it
  (2026-12-14-give-a-new-fork-the-parent-s-uses-and-mcp-approv).
- 2026-12-14 — the state file also records the approved `mcp:` digest; `coop approve` asks about
  mcp: after uses:, and `approveWithoutTerminal` refuses while either is pending.
- 2026-12-14 — ready_timeout, the wait counted from the dev server's launch and extended by output,
  and the restart offer after an approval changed the ports (task 2026-12-14-wait-for-a-uses-producer-by-its-progress-not-a-f).
- 2026-12-12 — the producer's `coop up --serve` and `coop down` run in its checkout, without `COOP_REPO` (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-12 — created with the uses: config and resolution commits; verified against the sources.
- 2026-12-12 — start: auto, readiness, the cycle check and coop down --with-deps.
- 2026-12-12 — the environment in boxes and services, and the open-box forwarders.
- 2026-12-12 — loops, editor sessions, forks and the uses field of coop fork ls --json.
- 2026-12-12 — private-network reach: pair networks replace host.docker.internal; filtered boxes
  get the variables and reach the producer through the gateway's uses: routes.
- 2026-12-12 — review fixes: filtered joins fail closed and are verified, network locks against
  `coop down`, IPv6-off bridge networks, forwards match routes, grants carry the serve ports.
