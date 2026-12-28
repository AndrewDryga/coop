---
name: acp-warm-pool-identity
description: coop acp parks one box per signed-in provider the session is not using, replaces a parked box that exits, and lends one to a switch only on an identical identity — plain target at the default model/effort, same account, box image and network policy; prove a hit from the trace, never from timing
subsystem: acp
sources: [internal/box/apple_admission.go, internal/applevm/init/main_linux.go, internal/box/editor_box_wait_live_test.go, internal/runtime/docker.go, internal/cli/acp_mount_check.go, internal/box/mounts.go, internal/box/run.go, internal/box/session_shares_test.go, internal/box/session_shares.go, internal/cli/desktop_budget.go, internal/cli/desktop_warm.go, internal/cli/desktop_pressure_darwin.go, internal/cli/desktop_pressure_linux.go, internal/acpctl/warm.go, internal/box/apple.go, internal/box/filtered_launch.go, internal/cli/acp_refresh.go, internal/cli/fork_cmd.go, internal/cli/fork_acp.go, internal/acpctl/resume.go, internal/acpctl/control.go, internal/cli/acp_cmd.go, internal/acpproxy/proxy.go, internal/runtime/runtime.go, internal/box/derived_image.go, tools/lifecyclebench/acp.go, internal/box/image.go, internal/acpctl/network.go, internal/cli/acp_box_wait.go, internal/acpproxy/scripted_e2e_test.go]
updated: 2026-12-27
---
Ordinary editor sessions under `coop acp` keep a parked box (`acpctl.WarmPool`) for each signed-in provider the session is not
using. Once warming starts, after each factory spawn
`WarmPool.Rebalance` warms the others (the provider just left among them) and stops any spare of the
provider now active, so the idle set stays one box per other provider.

The factory checks `WarmPool.HasCandidate` before paying for checkout proofs. An empty slot
goes directly to cold launch, with its own proofs. A hit still requires the full checkout
validation. Warm fills check the image in the background and skip an unknown image.

Before starting a warm provider or a prepared network replacement, the supervisor
pins checkout identity, effective shares of individual ignored files and private
folders. Only children eligible for private volumes include the folders. The
inner process checks the actual guard's share list and mounted folders before
launch. Both kinds of parked children go through the same comparison before
replay. A stale child stops and the ordinary spawn path takes over. A switch can
still take a child preparing its files. The digest excludes source contents,
mtimes and general ignore rules.

The supervisor also asks the inner host process once, before checking that digest.
The dedicated socket carries one byte each way. A mount-backed child compares the
current covers, spellings, ignore rules, approved sharing and policy snapshots with
its admission. An ordinary tracked edit leaves the spare usable. Before registration
the mandatory final launch check is still ahead. Kernel-backed children need no
extra walk. A closed or slow channel costs a cold launch. An active writable bind
still cannot cover an absent name first created after handoff.

Filtered desktop supervisors recover stale runs alongside the project or fork sweep before
checking readiness. Children inherit only the matching supervisor's best-effort recovery.
Each child still proves its own launch. A fork uses the workspace for cleanup and readiness
and keeps the same cancellation context through the first spawn.

Desktop conversations (`COOP_DESKTOP_ACP=1`) start the pool asynchronously on the first
`Hooks.PromptWritten`. A held prompt, failed write, initialization or grace timer cannot
start it. The user's `COOP_ACP_WARM=0` still disables the pool. Desktop sessions
use `FocusSpare` to keep one alternative per supervisor, favoring the most recently
used eligible provider in the last week. Check memory pressure and idle time off
the prompt path. Drop spares after ten minutes. Host file locks bound parked boxes
to two and speculative launches to one of five launch slots. Even while a spare starts,
four foreground launches fit. Only the selected child reports a wait. Report preparation
as soon as the host grants the lease, before filesystem recovery.
Release launch leases at the runtime callback or early exit. Release a parked lease
on checkout or stop. These leases confer no authority to share a provider across
projects.

On Apple Container each named volume is a disk. A second VM attaching it fails
with an invalid storage device, even when the first box works. Keep shared caches
and checkout-private folders in separate protected host directories. Verify
concurrent editor usage through a prompt and tool call, beyond session creation.

A switch takes the parked box only when it would start the same box cold:
- `acpctl.WarmSwitch`: a plain target (no preset) at the provider's default model and effort — what a
  parked box runs. The Provider selector always resolves an account (Auto → the provider's first
  signed-in one), so the account cannot be part of that test; before 2026-09-19 the pool required a
  bare `Target{Provider}` and therefore NEVER served an editor switch on a host with accounts.
- `WarmPool.Checkout(provider, account, image, policy)`: the parked child's `Account` must equal the
  target's, its recorded `Image` must equal the box image a cold start would use now (`Runtime.ImageID`
  of `box.ImageForRepo` for ordinary runs, `box.FilteredImageIdentity` for filtered runs), and its
  `Policy` must equal the network policy fingerprint a cold start would prove now ("" when open). A box
  from a replaced image or policy is stopped (a `coop build` mid-session, a newly approved policy); an
  unknown image ("") reuses nothing; a box on another account stays parked.
  When a filtered session adopts a new approval (`cli/acp_refresh.go`), `WarmPool.Drain` stops every
  parked box at once, a fill already in flight stops the box it brings back and spawns again, and
  `Rebalance` refills the rest under the new policy. A refused approval drains back the same way.
Why these and not more: the workspace, MCP config and roles are the supervisor's own and the same
for both spawns; the network policy is the one part a session can change, hence the key.
`spawnBox` strips ambient `COOP_EGRESS` and exports the resolved explicit config value to every
initial, replacement and warm child. Admission marks that value explicit; inner children skip
admission and must not lose a one-off or remembered offline decision. Filtered mode still needs
its independently authenticated capture and account bindings.
Credentials are live profile mounts the client refreshes itself; in a filtered session a checkout first
passes `acpFilteredLaunchProof` — the same re-proof (scope, admission, auth family, portability) a cold
launch runs after its reset wait — so reuse passes the same credential gate as a cold start. Grok
carries its model in the launch command, so a model mismatch could not be fixed after checkout —
hence exact matching. A filtered key names the capture's pinned client image or the exact explicitly
built project image. Changed build-context inputs, absent approval or a missing image prevent reuse;
a new cold launch still performs the full layer/client proofs.

A warm spawn never waits: on an account still waiting out a rate limit (`Control.Cooling`) it is refused
and the slot stays empty, because `Reap` — editor close, SIGHUP reload — waits for every spawn in flight
and for any eviction's stop. For external editors the pool warms the others once initialize has been ANSWERED — not
while the lead's own box is starting — and again after every later spawn; it is off when the image's
id cannot be read: no box could be proved current, so none would be lent. Parked boxes resolve their account like the selector's Auto
(`ResolveNetworkTarget`) in open and filtered sessions alike. Filling used to start beside the lead, and that cost the editor ~0.23 s (~40%) on its
`initialize` — not in coop's own startup work, which measured identical either way, but in the lead's
adapter booting while three more containers started. It is deferred behind `Hooks.Initialized` (with
a 3 s fallback, so a lead that never answers still leaves the others ready), measured back at
-0.268 s over 6 paired rounds with the warm hit rate intact (3/3). The lesson generalizes: anything
only a LATER request needs must not run beside the one an editor blocks on. See
[[lifecycle-latency-measurement]] for the paired method.

**A parked box that exits.** Each parked child's `WaitDone` is watched (`WarmPool.watch`). When one
exits while it still holds its slot, the pool clears the slot, stops it (process group, container,
cidfile) and refills the provider through `Refill`, under the rules of any fill: pool enabled, account
not cooling, the current image and policy. The eviction is counted in `fills`, so `Reap` waits for it.
Whoever takes a box out of its slot under the lock stops it, so a box lent, drained, evicted or reaped
first is not the watch's to stop. After `warmQuickExits` (3) boxes of one provider in a row exited within
`warmQuickExit` (5 min) of parking, the slot stays empty; the next `Rebalance` tries once more, and a
lend starts the count over. The window is the proxy's `replayStartupGrace`, not `ChildStartWindow`: a
parked box that starts the project's services takes 18 to 76 s, and one that died right after such a
start would otherwise be replaced forever. A box
whose `WaitDone` already closed when a switch asks (its watch has not run yet) is stopped by `Checkout`,
and nothing replaces it: the switch makes that provider the active one. A box `Checkout` lends is marked
`Child.Warm`. If it ends by itself before it serves, the proxy respawns it like an open session's child
and never calls `RunOpts.ChildFailed`, so a filtered session shows no "co:op could not start this
project's box", starts no child that holds prompts and waits no 30 s; the slot is empty, so the
factory's next spawn is cold. A lent box the proxy stops for not answering (`ChildSilent`,
`ChildNotReady`) is still reported: a hang is news, not a box that died while parked. A cold box that
exits as it starts still goes through the box wait ([[acp-box-wait]]). Before
2026-12-11 the pool never read `WaitDone`: a dead box kept its slot, nothing refilled it, a switch
took it, and the box wait made the switch take ~36 s (trace of 2026-12-11). A child without `WaitDone`
still cannot be watched: the replay after a checkout finds it dead, and a `Refill` that finds a box
that already exited in its slot stops it and fills the slot.

**After a respawn.** The factory's `Rebalance` runs when a replacement box is spawned, before it
serves. A fill that fails then, or in a watch while boxes cannot start, leaves its slot empty. So the
box wait's poll (`acpBoxWait.confirmServed`, every 2 s) runs `Rebalance` once more for each box the
session moves onto, once it serves (`Restarter.Serving`) and the session waits for nothing
(`waitingNow`). Once per box, so the `warmQuickExits` limit still holds between spawns. Seen in
`acp-trace-86409` (2026-12-11): the session started at 19:09 on a binary from before the watch, its
parked boxes ended unseen, and the respawn at 21:51 refilled nothing, since each dead box kept its slot.

**Evidence, not timing.** With `COOP_ACP_TRACE=1` the trace says `spawn: warm box for P@A` or
`spawn: cold box for P@A` for each spawn, `warm pool: P@A parked` when a box parks (started, not
proven up), `warm pool: P@A exited while parked; starting another` before a refill (`...; not replaced`
once the quick exits reach the limit, `...; not lent` at a checkout), and `replay: P@A is live on
<adapter> <version>` once a replayed session runs. `go run ./tools/lifecyclebench --cases
acp_switch_cold,acp_switch_warm` times a Provider switch to the replayed `config_option_update` and
counts a warm sample only on `spawn: warm box`; `TestScriptedACPProviderSwitchIsServedWarm` proves the
wiring on the fixture runtime, also when the first parked box exits as it starts (the fixture's
`"exit": true` step). The bench parses these lines, so change them together.

**Stop.** When the proxy begins shutting down it calls `RunOpts.Stopping` before stopping the active
child; the supervisor then cancels in-flight warm fills (a fill that has not launched launches nothing)
and reaps the pool, whose parked boxes stop concurrently — beside the active box, not after it. The
deferred reap waits for that same teardown. Measured on a filtered project with two parked boxes:
editor close → everything gone in ~1.4 s. Apple and filtered children get SIGTERM with up to
30 seconds to finish. Other children get SIGKILL immediately. A child whose run ends with only
that stop (`box.Interrupted`) exits quietly (`stoppedQuietly`). A cleanup failure still prints. A
`coop fork <name> acp` child ends the same way (`forkACPChildEnded` in fork_cmd.go), but only an
editor session's (`COOP_ACP_INNER`, no session run ID): a session daemon's child shares that path
and still reports the stop.

An Apple spare may be waiting for host admission while the host releases image tags.
The host signals cancellation on the private control share so the guest can exit and
unblock removal. A missing host still times out after three minutes. A frozen Docker
client confirms that the exact container ID is gone from the same daemon even when
automatic removal races cleanup. To identify the active box in an editor test use the
sole active ACP execution's box ID from `coop status --json`. The original project path
does not identify the private checkout.

The main window can prepare a selected project after a short pause. It waits
for live status and an approved, ready box. It skips this if another project
editor is live and never stops an existing editor to free a slot. This sends no
prompt. During a fresh desktop checkout, a filtered Docker supervisor can
prepare the shared guard controller using the qualified engine and an installed
helper. The child still acquires a lease and proves its own mount policy.

The first publication baseline checks the original copy against freshly
evaluated source rules under the hidden-files lock before saving them.
Carrying over the old flags here would hide an in-place policy withdrawal.
The mount guard still retains protected identities on revalidation.

## Changelog
- 2026-12-27 — Checked selection warming, controller preparation and the first baseline.

- 2026-12-26 — Shared desktop recovery ordering with fork chats and kept stop requests through setup.

- 2026-12-26. Covered cancelled VM startup, private checkout identification and confirmed Docker removal.

- 2026-12-24. Recheck fallback covers before a parked child serves a switch.

- 2026-12-24. Check file approvals on parked editor children at both launch and reuse.
- 2026-12-16 — Raised the desktop launch limit to five. Only one spare can start at a time.
- 2026-12-16 — Shared desktop warming with task and fork chats and reserved capacity for two interactive starts.
- 2026-12-15 — added desktop startup leases, pressure handling and recent-provider preference.
- 2026-12-15 — skip checkout proofs for empty slots and defer desktop warming until prompt delivery.

- 2026-12-14 — Checked Apple image identity and concurrent warm sessions on 1.7.1.
- 2026-12-12 — the pool refills once a respawned box serves, and a fill takes a slot whose box
  exited; verified by `TestWarmPoolRefillsParkedBoxesThatDiedAfterARespawn` and
  `TestBoxWaitRefillsThePoolOnceEachBoxServes` (each fails with its half of the change removed).
- 2026-12-11 — the pool replaces a parked box that exits (bounded for exits within 5 min), `Checkout`
  lends no dead box, and a lent box that ends by itself skips the box wait (`Child.Warm`); verified by
  the warm pool tests under the race detector, `TestAWarmChildThatDiesBeforeItServesIsNotAFailedStart`
  and the scripted warm switch with a first parked box that exits.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K1-5; checked with grep).
- 2026-11-03 — `coop fork <name> acp` children stopped by their editor session exit quietly too;
  session daemon children keep reporting (`TestForkACPEditorChildStoppedBySupervisorIsQuiet`).
- 2026-11-03 — a child its supervisor stopped exits quietly; verified with
  `TestEditorChildStoppedBySupervisorIsQuiet` and a scripted none-mode editor disconnect.
- 2026-10-16 — the bench that parses the trace lines is Go now (tools/lifecyclebench/acp.go); its
  patterns were checked against the three Trace calls cited above.
- 2026-10-15 — the checkout key gained the network policy fingerprint and the pool gained `Drain`
  (an overtaken in-flight fill spawns again), for a filtered session that adopts a newly approved
  policy; verified by the warm pool tests.
- 2026-09-22 — recorded the shared child-mode handoff, verified by actual spawned-process
  offline/open/conflicting-environment regressions, including standalone-probe controls.
- 2026-09-22 — filtered warming checks the actual explicitly built image and its current approved
  inputs; removed the unrelated ordinary-image prerequisite.
- 2026-09-20 — recorded the measured cost of filling on the editor handshake, with the
  measurement card that owns the evidence.
- 2026-09-19 — stop: Stopping hook, cancelled fills, concurrent reap
- 2026-09-19 — rewritten from acp-warm-pool-serves-only-bare-targets: identity-matched reuse, image
  check, rebalance; the measured miss it replaced is recorded in task 2026-09-18-measure-editor-warm-…
