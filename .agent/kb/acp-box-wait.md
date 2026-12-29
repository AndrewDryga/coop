---
name: acp-box-wait
description: how an editor session stays connected while its project box cannot start, and why no turn runs meanwhile
subsystem: acp
sources: [internal/box/checkout_block.go, internal/box/derived_image.go, internal/box/session_checkout.go, internal/box/rebase_checkout.go, internal/box/filesystem_snapshot.go, internal/box/service_launch_wait.go, internal/box/service_start_locks.go, internal/box/filtered_services.go, internal/box/service_observation.go, internal/runtime/service_observation.go, internal/cli/acp_box_wait.go, internal/cli/acp_build_command.go, internal/cli/acp_cmd.go, internal/cli/fork_cmd.go, internal/cli/acp_box_wait_test.go, internal/cli/acp_refresh.go, internal/cli/fork_acp.go, internal/acpproxy/proxy.go, internal/acpproxy/first_answer.go, internal/acpproxy/restarter.go, internal/acpproxy/holding_handoff.go, internal/acpproxy/holding_handoff_test.go, internal/acpctl/start_notice.go, internal/box/project_preparation.go, internal/box/run.go, internal/box/network_admission.go, internal/box/filtered.go, internal/box/filtered_launch.go, internal/box/authority_mounts.go, internal/cli/acp_serve.go, internal/cli/acp_serve_watch.go, internal/acpctl/control.go, internal/box/editor_box_wait_live_test.go, internal/cli/cli.go, internal/forkspace/execution.go, internal/forkspace/launch_wait.go, internal/forkctl/status.go, internal/cli/net_approve.go, internal/box/network_approval.go, internal/box/services.go, internal/cli/services_cmd.go]
updated: 2026-12-28
---

A filtered `coop acp` no longer exits when its project box cannot start. Admission runs with
`box.DeferProjectBuild`, and the supervisor asks `box.EditorBoxReadiness` itself: a project file that
does not load (`*BrokenProjectFile`), a project build miss (`*ProjectBuildRequired`), services with no
rules (`*ServicesNeedRules`), files a granted service binds that the host lacks
(`*box.ServiceFilesMissing`), rules nobody approved (`*networkstate.PendingApproval`), or another box
holding the service launch lock (`*box.ServiceLaunchBusy`). Any other error is a failure to look, and
proves nothing.

Rules nobody approved come first, since no capture exists for them to run under. `HoldPending` admits
`holdingAdmission`: the person's flags, the host's MCP and the provider bundles, and nothing from the
project's file, approved or not (a service grant would start sidecars). `CapturedEgress.Pending` marks
it, `spawnBox` then holds prompts whatever the wait last heard, and only a real capture ends the wait:
`acpNetworkRefresh` adopts one when the generation moves, and `readmitHeld` tries on every wait check,
since taking a request back moves no generation. A withdrawal, a replaced folder and an offline mode
still refuse at connect, since the store refuses them or filtered would widen them. Fork ACP does not
ask for this: it has no refresh to end the wait, so it still refuses at connect. An approved open or
offline mode cannot be moved to (`errACPNetworkModeChanged`), so the thread says to reconnect.

A project file that does not load gets the same hold, at connect or later. `dispatch` checks no file for
`coop acp`: a real child refuses one in `resolveLaunchImage`, and `admitNetwork` reads it as one that asks
for nothing, so `CapturedEgress.BrokenFile` marks a capture with none of it, and its pending comparison,
made against that empty request, means nothing. A file that reads as rules up to the line that fails
gives none of them, and a tolerant parse would be the bug. Admitting again refuses (`HoldPending` is off)
until the file loads, then it is an ordinary admission, so `refuse` keeps what a person has to settle in
`heldBy` and `readmitHeld` hands that to the wait: the thread moves from the file to `coop approve`, or to
a reconnect. A file that loads while its admission still fails for another reason reads as
`ErrProjectNotAdmitted`, so the thread stops blaming the file. Open needs care: a holding child narrows
it, but `--egress open` never asked for the host's filtered setup, so with no setup on record it refuses
at connect, and once fixed it asks to reconnect. Nothing else in the supervisor reads the file until then:
`boxOpened` runs `readFixedProject`, which gives the serve router its ports and lists the services. The
router has to exist from the start: measured with no router, each box of the session published the stable
port itself, and the warm boxes lost that race with a Docker failure in the log.

A repaired file alone cannot produce the port recovery notice. The watcher first needs a
listening server in the box and a collision on its stable host port. The live editor test
holds that port until the watcher reports the collision, releases it, checks the response
from the temporary project, then prompts again. `Control.Notify` queues the notice until the
next session update. The test and its child must select the same runtime for this check.

The file's text reaches the thread only through `brokenFileReason`: `safeErrorText`, cut at 600
characters, in a `CodeBlock`. yaml quotes unknown keys as written, so an edit can put a fence, a link or
an escape sequence in the error, and the whole file can be a megabyte. The agent log gets the whole
reason through `safeErrorText`.

For a project build the Dockerfile names the client by tag. The old client can still exist by
ID after another setup moves the tag. Select a qualification for the current tag inside the setup
retry, then check the tag again immediately before building. A running session retains its pinned ID.

A build miss is one of three. Files a person approved before rebuild by themselves. Others wait for a review,
which a filtered thread offers as `/build` (`acp_build_command.go`). The third, `Refused`, is files co:op will
not build, such as a linked Dockerfile or ignore file, or an image that failed a proof. The reason is the one
`coop run` gives: `checkFilteredProjectReadiness` finds a linked ignore file itself, and reads the rest from what
`RememberRefusedProjectBuild` or `rememberRefusal` saved. A refusal can come from the thread's own `/build`, as
it saves the files for review: `offerBuild` hands the failure to `recordRefusal`, which is
`RememberRefusedProjectBuild` with the session's spec, as `coop build` calls it. It saves the refusal and returns
the reason, and `offerBuild` answers with it and asks the wait to look again at once. Any other failure keeps
"the reason is in the agent log". The thread shows the reason as one escaped line with the host build command
and offers no `/build`, which would refuse the same files again. `settle` lets go of any copy a review had
saved, and a `/build` typed meanwhile gets the same words. Fixing the files brings back the plain miss and its
offer.

Trap: a first approval takes `LockServiceLaunch` exclusively, and every box holds the shared side for
its lifetime, so a holding child would deadlock the approval it waits for. A holding child therefore
sees the project read-only, passes the mount guard as if anchored (`authorityProtection`), and drops
the window once validated. A real box in the project still makes a first approval wait, and says so.

While blocked, `spawnBox` starts a child with `COOP_ACP_HANDSHAKE_BOX=1`: `RunSpec.HandshakeOnly` runs
the locked client image and reads no project file, without serve ports, services, task tools or a writable project,
under rules of its own (`box.AdmitHoldingNetwork`, admitted for each such child: the fingerprint differs
from the session's, so `coop net runs` shows it, and the refresh's `holding` keeps it out of what the
live box is said to run). `Child.HoldPrompts` tells the proxy no prompt may reach it. Everything else does reach it:
`initialize`, `session/new`, `session/load` and settings need a real adapter, which is why this is a
real box and not a fake answer. Prompts go into `restartHeld`, the queue a provider switch uses, so
cancel, duplicate and size limits are the existing ones. They pass through `FromEditor` only at
release. A resend stays reserved: `ResumePrompt` is not fed to a holding child, and a reserved id does
not stop the move (`movableOffHoldingLocked`). A replacement that dies during replay leaves held and
reserved prompts for the next child; `failAllPending` answers them if the proxy gives up.

Trap: the move can take minutes. The real box may start the project's services: 2026-11-28 in emisar,
`coop approve` landed at 13:14:47 and the held prompt went out at 13:16:44, 1m32s of it
`compose up --wait` on keycloak. The old stop-first path also added holding shutdown before startup.
`MoveOffHolding` and `ForceOffHolding` now detach the holding child's output, keeping prompts in the
proxy queue, and use the normal factory before starting holding cleanup asynchronously. The synchronous
pump finishes before replay, so late holding output cannot run controller hooks beside the new generation.
One unfinished `holdingRetirement` is allowed; further holding moves wait for it, and every `RunWith`
exit starts and joins it, including a failed or cancelled factory. A child without `DetachOutput`
keeps synchronous retirement. Ordinary switches and natural exits keep their existing stop order. `started` queues `acpBoxReadyNotice` through `Notify`, which
rides the next session update, so it shows only once the box answers. So the `settle` that clears a wait
says `acpBoxStartingText`, later settles keep it while `moving`, and `confirmMove` clears it on the first
poll after the box answers (up to 2 s late, as `confirmStart` is for a failed start's text). A plain
respawn (`awaitAnswer` alone) does not start it, and `confirmMove` takes `checking` so a spawn's publish
cannot land after its clear. A failed start replaces it with its own text. Without it, a held thread kept
showing the approval request and read as if `coop approve` was ignored.

`acpBoxWait` polls every 2 s. Asking the real question reads the build context, about 1.1 s on a 5,600
entry project, so it asks only when `EditorBoxStamp` changes (the review record, which every finished
project build rewrites; project.yaml; the Dockerfile; the policy fingerprint) or every 30 s, which is
what catches an undone edit to a copied file. Approved files rebuild once in the background, with the
wait's own context, never a factory's. A failed rebuild is not retried until a check clears.

Trap: a held prompt makes `Restarter.Idle` false, and the network refresh waits for idle to adopt an
approval. The services wait is settled by `coop approve`, so refresh also counts `Holding` as idle: no
turn is running. The move itself is the wait's job, through `MoveOffHolding`, since `RestartIfIdle`
would never fire with a prompt held.

Trap: warm boxes. A fill while blocked would park a box that can serve no switch, so fills return
`errACPBoxWaiting`, and the warm-off check at startup skips a blocked session, or the pool stays off for
its whole life. The fan-out comes when the box moved onto has answered (`confirmMove`), not when the wait
clears: every box takes `LockServiceLaunch` exclusively to start services and then holds the shared side
for its life, so a warm box that got there first left the session's own box waiting on the lock with its
messages unsent, for as long as the warm box stayed parked. For the same reason a plain connect in a
project with a Compose file has no `leadAnswerGrace` timer (`acpFanOut.arm`): the lead answers first, however
long its services take, and a lead that never answers leaves the pool empty there.

Trap: a later box of a session must not start services at all. `up --no-start --force-recreate` runs in
preparation and again at launch on the session's own Compose project, with the exclusive lock dropped in
between. That gap explains `db` going away under a running box, seen once in 2026-11 and read from the code, not caught
live: a warm box can recreate the services stopped before the lead takes its shared side, then wait at launch,
leaving `db` created and not started. And with the lead holding the shared side, a warm box could never get the exclusive lock, so it
would never park and a switch to it would race the other warm boxes for the lock. So a box of a supervised
session whose services already run the same approved bytes and closure (`coop.service-definition`, checked
under the shared lock by `joinSessionServices`) joins them: no Compose, no exclusive lock, no bind source
opened, which is all that lock guards. Anything else takes the full path, and its wait. If only the session's
own parked boxes keep its own box out (a service stopped, say), the child says so on the launch-wait pipe
(`OnOwnBoxesHoldLaunch`) and the supervisor drains the pool, since those boxes never stop by themselves. A
parked box never asks this, or they would stop each other. After any cold box in a project with services the pool
stays shut until it answers (`awaitAnswer`), or the refill would race it for the lock just freed.

An open session joins too (`joinOpenSessionServices`). It has no approval, so it matches what it started: a
start under a supervisor labels every service with the file's bytes and service list (`markServiceDefinitionKey`,
never a loop's, where editing a comment would then recreate everything at the next `up`). Every service has to be
up and healthy with its published ports, or a declared one-shot that exited 0 (`declaredOneShots`), or the box takes
the full path. Exit 0 alone proves nothing: `redis SHUTDOWN` or a `docker stop` ends the same way. So a step counts only
when another service waits for it with `service_completed_successfully` or it says `restart: "no"`; an undeclared
standalone step waits behind the running box like any stopped service.
So after an edit to the file a refill cannot join and waits behind the running box, and nothing recreates a service
under it. A switch to that waiting box has no `OnOwnBoxesHoldLaunch`, since it was started parked, so `warmTaken` sees
it has not started (`Child.Launched`, an open Docker child's cidfile or the Apple launch marker) and drains its neighbours itself, and either way the
refill waits for the answer. Measured: 60 s parked behind the lead, then live 17 s after the switch, with the services
recreated only once the other boxes had stopped. A filtered session still takes only `heedLaunchWait` for this.

Trap: `docker inspect --format` runs over decoded JSON and fails on a missing key, and a container with no
healthcheck has neither `Config.Healthcheck` nor `State.Health`. `{{if .Config.Healthcheck}}` made
`ObserveServiceContainer` fail for any such service on Docker 29.8; `index` is what returns nothing instead.

Fork ACP shares the wait, but its hooks have no start notice, so a thread hears about it only when it
sends a message. See [[restricted-project-builds-are-explicit]].

Trap: the lock's other waiter is the session's own next box. A box that starts the project's services
takes the lock exclusively, so it waits for every other running box in the project, for as long as they
run, and it answers nothing meanwhile: with no thread open the editor shows only a spinner, and a
replacement would end the session once `replayStartupGrace` ran out. So readiness also reports
`*box.ServiceLaunchBusy`, when this box would wait now, and that holds in every network mode: an open or
offline session has this wait and no other (`EditorUnfilteredBoxReadiness`, `filtered` false). Every open
thread hears it at once (`announce`, `Restarter.TellOpen`), since it can begin with all of them idle. The
lock can also be taken just after the check, so a real child says it waits on the descriptor named by
`COOP_ACP_LAUNCH_WAIT_FD` (never stdout, the wire, or stderr, which carries what a box writes), and
`acpLaunchWaitReporter` writes to it by number, never through an `*os.File`: a file wrapping a descriptor
it does not own closes it from its finalizer, and in the test binary that closed other tests' files. Then
`heedLaunchWait` puts the session on a holding child (`Restarter.ReplaceUnstarted`). Every word is one
byte, so words never interleave. A parked box's word is
nobody's news until the session takes that box. Only a session's own parked boxes holding the lock is not
a wait to report: nobody can close them. `EditorBoxStamp` watches the lock, so the session moves when it
comes free. A holding child in any mode drops the mount window once validated, or it would hold the lock
it waits for. The terminal and loop side of this is `box.lockServiceLaunch`: try for two seconds, say what
it waits for, wait, say it ended. Every caller goes through it, and `forkspace.LockServiceLaunch` is only
for code nobody is waiting on.

Most of this wait is now the fallback's. A service start waits only for another start of its own
Compose project wherever kernel filesystem protection can run (`serviceStartsNeedBarrier`, see
[[compose-host-authority]]): there `editorServiceLaunchBusy` reports nothing, `serviceLaunchStamp` reads
"free", and a start that waits for another start says so once and fires no `OnServiceLaunchWait`, since
it ends by itself. A start there that falls back from kernel protection takes the barrier after all
(`serviceStartLocks.escalate`); readiness does not forecast it, and the box says it waits on the launch-wait
pipe as usual. A later box of a session that cannot join (an edited file, a stopped service) recreates
the session's stack at once, as `coop up` applies an edited file, so the session's running box sees its
services restart; the owner accepted this on 2026-11-27. Everything below about holders, parked boxes
and drains applies to a host that keeps the barrier. Host `coop up` takes `box.LockComposeStart` and waits the same way: the workarounds that
made it skip a running stack (`ServicesUpBehindBoxes`) or offer to restart editor sessions
(`RestartableLaunchHolders`) are gone.

Missing service files are asked only of a box that would start the services: one that joins the session's
running services opens no bind source (`editorServiceFilesReadiness`). `EditorBoxStamp` does not watch
those files, so a session waiting on them learns they exist at its next whole check (`acpBoxWaitRecheck`,
30 seconds).

A services refusal comes in parts (`box.ServicesNeedRules`), since a thread cannot show the terminal's text
whole: Zed does not wrap a code block. `acpBoxWaitText` shows the reason as text and only `coop approve` as a
block, and the terminal and the agent log keep `Error()`. `coop approve` has nothing to approve in that state, so
it asks the same check (`box.ProjectServicesRefusal`) and offers the rules (`offerServiceRules`). Yes writes first
and reviews after, so `ProjectNetworkApproval.BeyondOffer` checks every field the review's `After` saves
against its `Before` plus the rules shown, over the definitions pinned before the question: a box can edit
the project while the question waits, `box.secrets` and an approved `box.ssh` host included, and a deleted
marker would be re-anchored. Anything else is named in the refusal, and nothing is approved. A new `box.ssh`
host has no pinned keys, so `SSHPlan.Settled` leaves it out of both and the yes leaves it pending. A service
with no stated port is left out of `Offer()`; with none to offer it asks nothing and prints the paste text. Any one approved
service rule ends the refusal, so a service left out does not keep the box blocked.

Readiness asks about those five things only, on purpose, and about the file first: read as a file that
asks for nothing, it would send a person off to build what it does not ask for. Any other refusal (an
approved service whose definition changed, a serve port the policy grants TLS on) shows up as a real
child ending by itself. The proxy decides that in its run loop, not in `spawnBox`'s wait goroutine,
because it stops a child as soon as its stdout ends, so "exited before stop was called" races: not a
switch, a move, a reload or a shutdown, and it never answered initialize or lived under
`ChildStartWindow`. `RunOpts.ChildFailed` then reaches `acpBoxWait.childFailed` before the next spawn,
so that spawn holds prompts. Only `poll` starts a retry, when the stamp changes (which now includes the secret store's time and size) or after `retryDue`: 30 s after the first failure, doubled after each failure in a row up to `acpBoxWaitRetryMax` (8 min; `confirmStart` resets the count), so a spawn's
own question cannot make a tight loop; only a real box that answered and outlived the window ends it
(`confirmStart`), and until then the warm pool stays shut (`waitingNow`) and threads hear nothing new.
A parked box a switch took (`Child.Warm`) that ends by itself is not one of these: it started long
before, so its exit skips `ChildFailed` and the next spawn starts cold, with no notice and no holding
child. One the proxy stops for not answering is reported as usual ([[acp-warm-pool-identity]]).

With `ChildFailed` set, only children that hold prompts count toward the rapid-fail cap, and one that
never answered counts however long it took to die, or a slow refusal would respawn forever. Reaching
the cap is what a stopped Docker looks like: every open thread hears why, and the session ends. Open
and offline sessions wait only for the lock and keep the old rule for a box that fails. An `initialize` the first child never answered
gets the replacement's answer (`answerInitialize`, or held in `restartHeld` under the empty name if it
arrives mid-replacement), since an editor reads an error there as a dead server. `poll` replaces a
holding child that still owes the editor something after `acpBoxWaitMoveDeadline`, for a hung adapter or
an unfinished sign-in.

A box that hangs goes the same way. `watchFirstAnswer` (one per child, from `startChild`, only with
`ChildFailed` set) stops a child that does not answer the first thing it is asked, and the run loop then
treats it like one that exited: `ChildFailed` hears `ChildSilent` or `ChildNotReady`, the next child holds
prompts, and its answer becomes the editor's. A hung child wrote no reason anywhere, so these two texts say
what co:op saw. A replay that goes quiet after its first answer (`replayIdleTimeout`) counts as `ChildSilent`
too; open and offline sessions still end there, and their first box is still not watched.

The minute (`childAnswerWindow`) opens at `RunSpec.OnRuntimeLaunch`, the boundary the loop's provider
watchdog arms at, and never before the child is asked. An inner child reports it by creating a file its
supervisor named (`COOP_ACP_LAUNCHED`, `acpReportLaunch`, `Child.Launched`). Apple has no cidfile,
so it needs this marker even for open sessions. It never identifies a VM for cleanup. Without
the marker a silent adapter holds the editor for the full five-minute startup limit.
Everything before it is host work
a minute must not cut short: `LockServiceLaunch` has no limit of its own and a running box holds it for
life, `up --no-start` pulls missing images, and `up -d --wait` waits for health. Measured first answers: about
6 s in a plain project, 18 to 46 s after a move in a project with services, 48 to 76 s connecting in emisar.
Stopping one of those loses work the retry repeats, so they answer only to `replayStartupGrace`, which is
now `ChildNotReady` and a retry rather than the end of the session. Past the boundary only the adapter is
left: no box installs tools when it starts (they are built into the toolchain image). So a box waiting
before that point can be silent for 5 minutes: the editor gets no earlier answer, on purpose.

Trap: who holds the lock. flock cannot say, and a record proves nothing: `BeginExecution` publishes one before
any lock is taken, so a box that waits and a holding child both have one, in this session or another. Counting
records let two sessions wait on each other: A runs with a parked box, B needs the exclusive side and goes on hold,
A switches cold and is told to wait for B's holding child, and A's parked box never yields because `own` is false.
So a box that holds the lock says so (`noteLaunchHeld`, an empty file in `launch-holders/` beside the records, named
by the record), and `serviceLaunchHolders` counts only those. It is a file and not a field because the supervisor
rewrites the record from another process to change its role, and a running older build refuses a record it cannot
fully read. A box of an older build holds without saying so, so it reads as "another co:op command" until it stops.
A box that has to wait before it starts its services says so the same way in `launch-waiters/`
(`NoteServiceLaunchWaiting`, from `lockServiceLaunch`'s first wait until it returns); `Executions` reports it as
`WaitingForServices` on a running record, and `coop tasks watch` reads it as `waiting to start its services`.
A fork's box also says so for `coop fork ls` (`noteLaunchWait`): a note in `fork-launch-waits/` naming its fork, its
process and the boxes it waits for, since a filtered box waits while it prepares its services, before it has a
record. `forkspace.LaunchWaits` reads only notes of live processes, and the listing shows `launch-wait`.

Readiness asks what the launch will ask. A cold box that would join needs only the shared side, so
`editorServiceLaunchBusy` runs the join's own check (`openSessionServicesRunning`, `sessionServicesRunning`) when the
shared side is free now. It is a forecast: a box that turns out not to join says so on the launch-wait pipe. Only
a spawn's readiness asks; `heedLaunchWait` already knows its child did not join, so it uses `EditorServiceLaunchBusy`.

Two more rules keep a wait from lasting for good. A session on hold for the lock drains its parked boxes
(`settle`): a spawn would refuse them anyway, and two sessions that each kept theirs would hold each other out. A
wait re-reads the holders every `serviceLaunchWaitNotice` for as long as it lasts: parked boxes can stop and another
session's box get the lock first, and a verdict read once left that waiter with no message, no first-answer shield
and no second yield. `EditorBoxStamp` carries the holders and whether the exclusive side is held, so a session on
hold looks again within one poll, a thread hears who it waits for now, and a box that could join goes on once
whoever was starting services has finished.

Trap: a holding child takes the shared side of `LockServiceLaunch` to validate its mounts, so whoever holds the
exclusive side keeps it waiting too. A running box holds only the shared side, so it blocks a box with services and
not the holding child. An exclusive holder is what can delay the holding child's answer past the 5 minutes.

Trap: while a real box is tried, no child is live. Prompts and a reopened thread's `session/load` wait, but a
`session/new` gets "The agent is switching" (`switchPendingResponse`). A try that hangs lasts over a minute,
against 30 s on the holding child, so a second thread opened then often has to ask again.

Limits. A refusal a holding child meets too (an unreadable `.coopignore`, a preset that no longer loads,
`COOP_RUN_ARGS` with a path inside the project) ends at the cap with its reason in the log. A broken
project.yaml still ends `coop acp` at connect where nothing filtered can hold it: an offline mode, a
runtime with no gateway, `COOP_IMAGE`, an open mode on a host with no filtered setup, a withdrawal or a
replaced folder.

A project's own client hooks do run in a holding child at session/new. Measured with Claude's SessionStart:
the hook ran, the project was read-only, and it could reach only the provider. The owner chose on 2026-11-03
to keep this rather than start the adapter with hooks off. It reaches a project that asked for offline in
a file that no longer loads too, since nothing can read that request.

## Desktop status during a restart

The desktop replaces files under `.agent/tmp/app` between replies. A fresh editor checkout can observe
a different regular file at copy time or during the final protected-file check. In either case it
discards the unpublished copy and inventories everything again once. That attempt shares the same
budget as a concurrent commit. Saved sessions and combined failures stay on the ordinary error path.
A failed replacement can precede child creation. Its safe reason must reach open threads through
the proxy even when the editor is idle and no child can write a refusal.

## Changelog
- 2026-12-28 — a restart that fails at the private checkout says a fixed cause: `box.CheckoutBlockOf` reads
  the typed errors, `restartFailure` (internal/cli/acp_checkpoint.go) maps them to acpproxy's `Cause…`
  values, and only acpproxy can make one, so no path reaches a thread. The error's first line repeats it,
  which is what the app's "Not sent" shows. For an unknown cause the app shows the lines coop printed.
- 2026-12-27 — checked the project build against a retagged client and existing qualifications.
- 2026-12-25 — traced a status refresh through private checkout and the replacement factory.
- 2026-12-14 — Apple reports the runtime launch separately from the Docker cidfile.
- 2026-12-14 — checked the stable port and queued recovery notice on Apple Container and Docker.
- 2026-12-13 — a session waits on `*box.ServiceFilesMissing` and names each service and file; the wait
  ends at the periodic recheck, since no stamp covers a bind source.
- 2026-12-11 — `AddsOnly` became `BeyondOffer`: it compares every saved approval field, so a `box.secrets`,
  `box.ssh` or marker change during the offer is refused by name; `TestBeyondOfferNamesEveryFieldTheOfferDidNotShow`
  fails on a new `networkstate.Approval` field it does not compare.
- 2026-12-11 — a lent warm box that ends by itself before it serves skips `ChildFailed` (`Child.Warm`); covered by
  `TestAWarmChildThatDiesBeforeItServesIsNotAFailedStart`.
- 2026-11-30 — the `q` word is gone with box.ssh `approve: always`: the descriptor carries one-byte words only.
- 2026-11-30 — the wait descriptor also carries the `q` word for a waiting SSH question (`approve: always`).
- 2026-11-29 — holding moves detach stdout and start the normal replacement before asynchronous,
  joined cleanup; blocked-stop regressions cover replay, held prompts and interrupted factories.
  Host baseline measured 2.8 s holding shutdown before real spawn; candidate live timing remains a host check.
- 2026-11-28 — a thread with a held message hears `acpBoxStartingText` from the moment the wait
  clears until the box answers; before, the last wait reason stayed up for the whole move.
- 2026-11-27 — a start waits only for another start of its Compose project where kernel filesystem
  protection runs; removed `ServicesUpBehindBoxes` and the editor-session restart offer, which only
  existed for the box-lifetime wait.
- 2026-11-26 — at a terminal, `coop up` offers to restart the editor sessions it waits for (`RestartableLaunchHolders`).
- 2026-11-26 — `coop up` no longer waits behind open boxes for a stack that already runs (`ServicesUpBehindBoxes`).
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K1-5; checked with grep).
- 2026-11-06 — a `/build` co:op refuses while saving the files for review is remembered as a host build's refusal is, and
  its answer names the reason; a Dockerfile that is a link reads "is a symbolic link" there as in `coop build`.
  Covered by tests of the real saving and of the record, and of the thread's answer.
- 2026-11-06 — a build co:op refused says why in the thread and offers no `/build`; before, the thread said "needs a build" for it,
  and `/build` refused the same files. Covered by a test against the refusal a linked Dockerfile really gets.
- 2026-11-06 — a fork box that waits for the launch lock leaves a `fork-launch-waits/` note, so `coop fork ls` shows
  the fork as waiting, with what for, instead of a running loop.
- 2026-11-05 — a waiting box notes its wait in `launch-waiters/` for `coop tasks watch`; `EndExecution`
  removes both notes with the record.
- 2026-11-05 — the launch-wait reporter stopped wrapping its inherited descriptor in an `*os.File`; its
  finalizer closed a reused descriptor (EBADF in TestReapACPChildBoxesUsesExactExecutionAuthority under race).
- 2026-11-04 — `coop approve` offers the missing service rules, and the thread sends the person there instead of
  showing rules to paste. Verified with a real session moving on after the approval.
- 2026-11-04 — exit 0 no longer makes any service a finished step: the file has to declare it. A broken file's reason
  is one escaped line of text, since an editor does not wrap a code block.
- 2026-11-04 — two sessions in one project no longer wait on each other: readiness asks whether a box would join,
  only boxes that say they hold the lock count, a session on hold drains its parked boxes, and a wait re-reads who
  holds it. Verified with two real open `coop acp` sessions on fake API keys in a private config folder, no prompt:
  before, A's cold switch went on hold and neither moved for 120 s; now it runs in 2 s, and in 3 s when the compose
  file changed (its parked boxes stop and it restarts the services), and B moves on when A closes.
- 2026-11-04 — open sessions join their own services too, and a warm box a switch takes no longer waits behind its
  neighbours. Verified with a real open `coop acp` on fake API keys in a private config folder, no prompt: a warm
  switch was live in 0.1 s with every service container unchanged, the refill joined, and the same after an edit.
- 2026-11-04 — the session's own box starts first after a wait and at a plain connect, and later boxes join
  its services. Verified with driver runs (7 clean in a row, then one refused over a changed grok account) and a
  plain connect then a warm switch: `db` kept its container and stayed reachable from every box.
- 2026-11-04 — a box that waits for the service launch lock says so in a terminal, a loop and a thread, and
  open and offline sessions wait on a holding child too, as `run.go` takes the same lock for them. Verified
  on real Docker: open and filtered terminals and an open editor thread beside a running box.
- 2026-11-04 — a services refusal reads whole in a thread, and `coop approve` shows it when it has nothing to
  approve. Verified with a real `coop acp`, pasting the rule out of the thread's own block.
- 2026-11-04 — a box that hangs is stopped and held like one that exits, and says so. Verified on real
  Docker: an adapter that blocks at startup (answered at 68 s, retried, moved once fixed), a lock released at
  100 s (not cut short), and a lock never released (stopped at 5 min).
- 2026-11-04 — a broken project.yaml keeps the session connected too, on a capture with nothing of the
  file's.
- 2026-11-03 — recorded that a project's hooks run in a holding child, by the owner's choice.
- 2026-11-03 — a box that keeps refusing keeps the session connected, on a child with no project rules,
  no sidecars and no project file. Verified on real Docker against a serve port on TLS, a broken
  project.yaml and an approved service edited before the box was killed.
- 2026-11-03 — rules nobody approved wait too, on a holding capture. A real run on Docker hung `coop
  approve` on the lifetime lock, which the read-only mount and the dropped window fixed.
- 2026-11-03 — created with the wait.

## The box's own reason reaches the thread (2026-12-21)

An inner child that ends with an error writes co:op's error text for that run to the file named by
`COOP_ACP_REFUSED` (`acpReportRefusal`, wrapped around `cmdACP` and `forkACP`). It is bounded to 600
bytes, stripped of control characters, and never the agent's output; a child its supervisor stopped
writes nothing. The spawn's wait goroutine reads and removes the file before it closes `WaitDone`, and
`childFailed` waits up to 2 s on the live child's `WaitDone` to take it: the proxy sees the child's
output end before the exit is collected. The thread then hears the reason, each line made literal by
`MarkdownText`.
