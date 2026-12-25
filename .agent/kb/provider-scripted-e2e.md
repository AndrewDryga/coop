---
name: provider-scripted-e2e
description: Drive the external co:op CLI through strict runtime/provider fixtures without ambient state
subsystem: testing
sources: [Makefile, internal/box/run.go, internal/box/run_test.go, internal/testutil/procharness/harness.go, internal/loop/loop.go, internal/loop/iteration.go, internal/tasks/audit.go, internal/cli/fork_cmd.go, internal/forkctl/meta.go, internal/forkctl/supervise.go, internal/forkctl/merge.go, internal/tasks/lease.go, internal/loop/streamjson.go, internal/loop/telemetry.go, internal/loop/review.go, internal/cli/scripted_process_e2e_test.go, internal/cli/direct_process_e2e_test.go, internal/cli/scripted_fork_process_e2e_test.go, internal/cli/scripted_detached_process_e2e_test.go, internal/cli/scripted_loop_process_e2e_test.go, internal/cli/scripted_loop_completion_process_e2e_test.go, internal/cli/scripted_loop_recovery_process_e2e_test.go, internal/cli/scripted_loop_interleave_process_e2e_test.go, internal/cli/scripted_loop_handoff_telemetry_process_e2e_test.go, internal/cli/scripted_consult_process_e2e_test.go, internal/cli/scripted_loop_review_process_e2e_test.go, internal/cli/scripted_delegate_process_e2e_test.go, internal/cli/scripted_preset_process_e2e_test.go, internal/cli/testdata/providerfixture/main.go, internal/cli/testdata/providerfixture/main_test.go, internal/cli/testdata/providerfixture/runtime_state.go, internal/cli/testdata/providerfixture/loop.go, internal/cli/testdata/providerfixture/delegate.go]
updated: 2026-12-24
---

`make provider-scripted-e2e` builds fresh co:op and fixture executables inside a disposable root,
then drives a direct process matrix for every registered provider. The child environment is built
from an empty allowlist, all mutable/config paths live below that root, and the harness owns the
outer process group and bounded output (`internal/testutil/procharness/harness.go`). The matrix
proves marked-default and explicit
account selection, configured and inline model/effort precedence, exact adapter argv/env, forwarded
arguments, credential stripping, output passthrough, fail-fast validation, nonzero exit propagation,
and ready-synchronized cancellation (`internal/cli/direct_process_e2e_test.go`).

Local loop tests use a disposable Docker identity. The fixture validates
the pinned client before accepting its cleanup commands. The guest path
remains the project path, while the provider process runs in the host
fixture’s private checkout. Use `lastLoopWorker` to check what an interrupted
attempt committed. The fixture simulates task lifecycle operations in the
project queue and runs worker Git commands in the private checkout.

The loop configuration, review parts and recovery preset writers call
`approveFixtureAccounts` after writing their named account selections. That helper
previews the disposable project's review through `coop approve --json`, refuses a
combined grant and passes the reviewed digest with `--use-accounts`. Keep the
generic scenario reset free of approvals so refusal cases remain testable.
The fixture also checks for one empty, writable, run-owned shell snapshot folder
per Codex home, including peer launches.

**An interactive launch runs on a terminal.** co:op refuses an agent's interactive session (`coop
<agent>`, a preset, `coop fork <name> <agent>`) when its input is not a terminal, so those runs use
`suite.session`, which sets `procharness.Command.Terminal`: a pseudo-terminal as stdin while output
stays captured. Their box therefore runs with `-it`, and `assertDirectRunContract` expects it. Loops,
`-p` runs and fork review/merge keep `suite.run`, with no terminal.

The same target also crosses the full consult boundary: external CLI dispatch, `box.Run`, exact
generated wrapper/persona mounts, scoped homes, native provider argv/output, continuation state,
fallback, and telemetry. It covers every provider arm and all 12 ordered distinct fallback pairs;
see [[provider-consult-e2e]] for the state and live-ring contracts.

A failed process test carries its own evidence (`describeGroup`): a leader that exits with group
members left lists them as `survivors (pid ppid pgid stat elapsed command)`, and a deadline lists
what was `still running at the deadline`, captured before the kill erases the stall (rows are cut
short: a provider's argv can carry its whole prompt). Survivors that are only exiting (a zombie, or
macOS's `E` flag, printed `?E`) are waited for up to 2 s before they count (`groupSurvivors`): a
cancelled run's leader can exit while the rest of its group is still leaving, and a loaded host
once caught two `docker` fixture processes that way. A survivor that is running or sleeping is
reported on the first reading. The consult stalls once filed as unexplained
(a fallback pair after its final grok resume exited 0; a `TestProviderScriptedConsultFailureMatrix` row
stuck 19 s in one capture; the 2026-10-10 recovery row whose deadline rows showed the wrapper in its
capture wait with one capture shell and its `cat` left) have the shape of a capture reader that
macOS left without its EOF; see [[provider-consult-e2e]]. Consult and delegate peers here run under
the fixture's `setsid`/`timeout` aliases, in their own session, so a deadline also lists the run's
descendants that left its group (`processTable.departed`). Separately, under heavy compile load the
overflow cases of `TestProviderScriptedConsultTimeoutAndOverflowMatrix` once outran a 20 s budget;
the run examined was a slow drain, not a hang — `bounded_capture` spawns about five processes per
64 KiB block.

**Load multiplies process starts, so the guards scale.** Nearly all of a scripted case's time is the
host's own process starts: about 70 git calls and ten runtime calls between two provider runs, and a
fixture binary start for each runtime, provider, peer and alias call. Each slows with load. A
six-attempt signoff run took 2.1-2.5 s quiet, 14-18 s at load 50, and passed 60 s under make check
with nothing hung. So every fixed guard sized from a quiet run fails the same way: the 10 s per
attempt run budget, 5 s readiness waits, and the 2 s consult and delegate bounds (a delegate's
codex peer killed while its nested consult ran). Now a scripted loop run's hang guard is
`wait.Deadline` per launched attempt (`loopReviewBudget`; `scriptedLoopBudget` counts the attempts
the current scenario scripts), every await helper waits `wait.Deadline` with no per-call timeout,
and the fixture's marker and release waits wait 60 s. The suite sets `COOP_CONSULT_TIMEOUT=60`; the
consult timeout case sets the 2 s it tests, and the fixture gives a delegate call scripted to exit
124 `COOP_DELEGATE_TIMEOUT=2` and every other call 60. Those two timeout cases hold on any host
because their peers never reply. The consult overflow subtests are the exception that does reply
inside a small bound: they set `COOP_CONSULT_TIMEOUT=10` (`scripted_consult_process_e2e_test.go`),
which a heavily loaded host has not been measured against. A shim that sleeps before each git call, or before each fixture
binary start, reproduces the load failures on demand: 150 ms per git call failed the old readiness
wait and signoff budget, and 500 ms per fixture start failed the old delegate consult.

**Every box launch has a lifeline, and it is the coop binary too** (`__box-lifeline`, see
[[box-supervisor-label-and-orphan-sweep]]). So a lookup of "the coop process" by executable name
must skip it (`awaitDescendantPID` does): a SIGINT sent to it silently kills the lifeline and the
loop never stops. A coop the suite kills or cancels leaves its lifeline removing that run's boxes
through the fixture runtime for a few seconds; `directProcessSuite.reset` waits until no orphaned
lifeline of the suite's binary remains, or those `ps`/`rm` calls land in the next scenario's trace
(seen as "process trace has 13 events, want 10").

Fork coverage uses disposable parent and fork repositories to cross the external CLI/runtime
boundary without a second emulator. It proves fresh, resume, and new sessions; all four native
launch shapes; provider, account, cwd, and explicit-ID isolation; remembered-provider behavior
across `--fresh`; task seeding; confirmation; merge; and parent queue reconciliation. Claude and
Grok use co:op-owned IDs scoped by provider and account. co:op records Codex's and Antigravity's
native post-run ID and later requires that exact account/cwd match; a missing hint starts fresh rather
than adopting the latest conversation for a cwd. Provider choice
and co:op-owned IDs must persist before launch. Codex's necessarily post-run write reports partial
success if its exact native ID cannot persist; it never silently promises resumability. All co:op-owned
interactive Codex producers for one profile/cwd take the same host-only ConfigDir lock, even across
parent repos; contention fails before provider launch because a TUI can remain open for hours.
External Codex processes cannot participate, so native-ID attribution remains best-effort if one
mutates the same profile/cwd during a fresh run. Merge assertions use only the newly landed commit
range so an older reused
task trailer cannot settle unrelated current work.

Detached coverage re-execs a representative real fork worker, rejects duplicate starts, and proves
`fork ls`, idempotent stop, confirmation-gated removal, and complete process/state cleanup. The
registry-derived preset row supplies the all-provider proof: it
rate-limits through all four providers before its terminal waiter, then exercises duplicate-start
refusal, listing, idempotent stop, and confirmation-gated forced removal. The crash row runs the
same fork name in two parent repositories, kills one worker, substitutes an unrelated reused PID,
removes its workspace, and requires cleanup to select only the repo-scoped runtime owner. The fixture's
test-only active-run records implement only exact label `ps` and force removal; stable kernel
identity and process-group checks prevent the fixture from signaling an unrelated process.

The registry-derived loop matrix runs the external `coop loop` binary once per provider against a
closed fixture worker. It validates the canonical provider/model/account target in native argv,
then requires one task-bound commit, final state/log, done move, host cleanup of task scratch, a
clean worktree, and one exact work-stage telemetry row. The fixture accepts no command, arbitrary
path, or shell fragment; its v6 attempts are only closed semantic lifecycle outcomes. Provider-native
event schemas stay in adapter decoder tests, while `script(1)` gives focused recovery rows the real
terminal boundary for streaming and two-stage Ctrl-C behavior. `script` makes coop the leader of its
own session on the pty, so the harness's group TERM/KILL at a deadline reaches only `script`: coop
gets the hangup, outlives it (reparented to pid 1) and tears its box down while it still holds the
checkout's loop lock. Signal coop itself (`awaitDescendantPID`), and expect a loop started right
after to wait for that teardown. The fixture's `runtime-teardown-hold` file holds the stopping
loop's task-channel `volume rm` so a test can catch it there (`holdLoopRuntime`).
Unbound-completion denials also prove host recovery never follows provider-created task metadata
links outside the repository. A finalization failure restores the task to in-progress, and the
state-link case reruns the loop to repair the commit binding, clean scratch, and finish normally.
`TestProviderScriptedLoopInterleavedQueueStaysMovable` replays the 2026-11-28 stuck queue in one
run: a review left by `--max-tasks 1`, an outside close of a two-commit task, a todo folder moved by
hand during a work box, a controller killed between commit and acceptance, then `--review-only`.
After each step `assertQueueMovable` requires every task in one state folder and runs `coop tasks
done` on each in-progress task, failing on any answer that mentions `--force`.

Completion-repair process rows distinguish unchanged inherited untracked/staged work from source
created by the worker after the first task baseline. Unchanged inheritance permits one repair and
preserves its bytes and index; a new uncommitted worker file denies repair, stays intact, and leaves
the task in progress without advancing HEAD or adding a binding. Both paths assert exact provider
attempt counts and process cleanup; the accepted repair also checks its stage telemetry. The closed
`uncommitted-dirty-complete` outcome uses the existing rooted, create-only fixture writer without
staging or committing. The successful repair
action still uses a bound empty fixture commit: these rows prove repair admission/preservation,
not explicit no-change MCP acceptance, which has separate controller and task-channel coverage.

The recovery matrix drives the real external controller through authentication, provider and output
limits, ordinary errors, exact diagnostic phrases in assistant prose, malformed/truncated streams,
account/model cooling, all 12 directed rotations, all-limited waiting/resume and process-group
cancellation, and interruption/resume. Claude's credit-limit rows cover both its structured
assistant error plus terminal error result and the non-streaming CLI's exact failed-stdout notices.
They prove both provider boundaries route to strict iteration diagnostics, rotate first across
accounts and then providers, and never spend the ordinary-failure counter. The plain-output path
rejects success, extra prose, quotes, and overflow rather than trusting a truncated stdout tail.
The fixture records exactly one expected provider/target/result per attempt and
never selects the successor. Exact wait arithmetic remains in injected-clock unit tests. Telemetry
asserts a closed outcome per attempt, and completion reconciliation returns both bound and unbound
crash-left work to the normal range-validated resume path after its lease is released. The
authoritative flock and active marker live in the host-only durable registry; provider-writable
`tmp` is never lease evidence. The representative interruption row probes that host lock from
outside the provider and validates its provider/target metadata while the attempt is live. The
controller stops heartbeat writes while retaining the flock, then validates and finalizes only its
assigned queue root and task ID. Unit tests own oversized stream and stderr bounds.

Review handoff telemetry is checked against actual provider starts/exits and nonzero fixture
usage in all three review stages. `runReview` observes only handoffs it will retry;
`runReviewVerdict` owns terminal emission, including the handoff cap. Observing that terminal
result in both layers duplicates its row and reported spend without launching another provider.
The process matrix also preserves recovered handoffs and exact per-attempt target/outcome/retries.

The delegate matrix crosses the corresponding write-capable boundary for all four provider arms
and all 12 ordered distinct fallback pairs. It verifies the exact generated wrapper and one invoked
role contract, scoped credential homes, native write-capable argv, depth, fallback, serialization,
process cleanup, and preserved repository evidence. Safety cases cover tracked, staged, ignored,
ref, commit, and commit-reset mutations, dirty baselines, timeout, recursion, unmounted targets, and
a delegate calling its configured read-only consult. The single-role scenario shape is intentional;
preset composition tests own interactions among multiple roles.

Preset composition uses four dense registry-derived runs: every lead gets one mounted
consult role on every provider, so the suite launches all 16 lead-provider x role-provider
relationships while starting only four boxes. It proves distinct same-provider lead/role models,
effective effort, personas, wrapper cardinality, credential scope, and repository immutability.
Focused rows cover explicit peers plus multiple roles on one provider, a native role mounted in
every provider's own agents directory, the refusal of a lead that cannot host a native role, and
terminal first-rung pinning. Missing role authentication remains owned by the consult matrix.
ACP's inner
child has a separate assembly test proving the supervisor-selected preset and concrete target
replace stale launch state; the ACP supervisor matrix remains the owner of migration and rate-limit
rotation.

Declared orchestration artifacts fail closed. A preset lead instruction, consult/delegate
wrapper, delegate contract, native-role directory, or nonempty consult persona that cannot be
created returns before the box or provider starts; partial temp artifacts are removed. `internal/box`
injects only these three filesystem operations in tests and leaves unrelated best-effort MCP,
ordinary instruction, git, and skill wiring unchanged.

The fixture is deliberately not a container emulator. It accepts only co:op's tested runtime verbs
and flags, validates every host bind/env-file/workdir before invoking its own explicit provider mode,
and writes a versioned 0600 JSONL trace. Unknown syntax, images, commands, symlinks, and root escapes
fail closed (`internal/cli/testdata/providerfixture/main.go`). Real runtime isolation belongs to
`coop doctor`: CI blocks on Docker (`.github/workflows/ci.yml`) and separately exercises
the review-write boundary; Apple's runtime still requires a local doctor
run because the hosted matrix cannot cover it.

Scenarios are a closed data contract: bounded plain output, exit status, or wait-for-signal. They
cannot contain commands, shell fragments, unknown fields, or control characters. To extend it, add
scenario data and semantic assertions to the process suite; never branch on a Go test name or
execute the provider tail received from runtime argv. A failure diagnostic includes the
bounded stdout/stderr and trace. Trace host paths are fixture-relative, environment values are
default-redacted, and free-form label/provider values use deterministic digests; the whole trace is
deleted with the test root (`internal/cli/testdata/providerfixture/main.go`,
`internal/cli/scripted_process_e2e_test.go`).

## Changelog

- 2026-12-24. Checked loop recovery and separated private bindings from host receipts.

- 2026-12-23 — checked per-launch Codex shell snapshots and explicit project account approval.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI, which names its own conversations: like Codex, its
  ID is recorded after the run (`antigravityAgent.PresetSessionID` is false).
- 2026-11-30 — interactive launches run on a pseudo-terminal (`suite.session`) since co:op refuses
  an agent session without one.
- 2026-11-28 — added the interleaved stuck-queue replay and its `assertQueueMovable` check (task
  2026-11-28-replay-the-stuck-queue-in-one-scripted-test).
- 2026-11-21 — box lifelines: `awaitDescendantPID` skips them, `reset` waits out orphaned ones, and
  the detached crash test proves a killed worker's box goes with no command run.
- 2026-11-17 — named the consult overflow subtests' 10 s bound, the one small bound whose peers reply (audit K4-5; checked internal/cli/scripted_consult_process_e2e_test.go).
- 2026-11-07 — the survivor check waits up to 2 s for survivors that are only exiting, after one
  gate run failed `TestProviderScriptedDirectMatrix/grok/cancellation` on two `docker` fixture
  processes caught in `?E`; a running survivor is still reported at once (task
  2026-11-07-stop-the-process-group-survivor-check-from-flagg).
- 2026-11-05 — a pty-bound loop stopped at its deadline keeps the loop lock through its teardown
  (script(1) puts coop in its own session); the next loop now waits for a stopping holder, proved
  by the recovery row with the new `runtime-teardown-hold` (task
  2026-11-05-release-the-loop-lock-when-a-pseudo-terminal-loo).
- 2026-11-05 — the scripted guards scale with load (task
  2026-11-05-investigate-scripted-loop-timeouts-under-concurr): per-attempt `wait.Deadline` run
  budgets, `wait.Deadline` in every await helper, 60 s fixture marker/release waits and suite
  consult bound, and a 40-minute bound on both shards; the consult and delegate timeout cases keep 2 s.
- 2026-11-04 — dropped the proof that a provider-only `.coop/session.<provider>` file is ignored:
  `forkctl.ForkSessionFile` always names the account and no code reads the old name.
- 2026-10-15 — the consult capture stalls are explained: macOS can lose a FIFO reader's EOF
  (reproduced shell-free; see [[provider-consult-e2e]]); `await_capture` now re-delivers it.
- 2026-10-07 — every loop-review hang guard comes from loopReviewBudget (attempts x 10 s, at least
  wait.Deadline).
- 2026-10-07 — a deadline also lists descendants that left the run's group; recorded the consult
  failure-matrix stall.
- 2026-10-07 — the two six-attempt loop-review subtests have 40 s, sized by launched attempts.
- 2026-09-22 — split completion recovery's stale clean-only expectation into unchanged inherited
  untracked/staged positives and a worker-created dirty denial, including cleanup on the denial path.
- 2026-09-19 — a deadline now names what was still running; recorded the unexplained grok-resume
  pair stall and the load-only overflow slowness.
- 2026-09-19 — the native-role degradation row became two: a native role mounts in every provider's
  own agents directory, and a lead that cannot host one is refused before the runtime.
- 2026-09-17 — Podman removed; CI's doctor matrix is Docker only.
- 2026-09-13 - reproduced and fixed duplicate terminal review handoff emission; process tests
  compare all three stages with exact provider lifecycle, usage totals and successful recovery.
- 2026-09-03 - fork provider and co:op-owned session IDs became required pre-launch writes; Codex's
  necessarily post-run native-ID write now reports partial success if exact resume cannot be saved
- 2026-08-25 - removed provider-only and latest-by-cwd fork-session adoption; process coverage proves
  both old paths are ignored while current per-account hints and post-run Codex attribution remain
- 2026-08-25 - moved loop lease proof out of the provider fixture and onto the real host authority;
  the fixture can no longer inspect or depend on provider-visible task-local lease files
- 2026-08-25 - retargeted the all-provider detached lifecycle from Fleet to one direct preset fork;
  duplicate-start, listing, stop, guarded removal, and process/state cleanup remain covered
- 2026-08-25 - removed the duplicate Fusion grammar from the composition matrix; the same dense
  all-provider proof now launches presets directly, while explicit-peer and role wiring remain.
- 2026-08-10 - sources repointed: `controller.go`/`tasklease.go` moved to `internal/tasks/audit.go`/
  `internal/tasks/lease.go` (the 2026-08 tasks/lease/completion-audit extraction; the two
  providere2e tests that reached their unexported symbols — `processLeaseAuthorityRoot` in
  `scripted_process_e2e_test.go` and the completion-window watchdog assertion in
  `scripted_loop_watchdog_process_e2e_test.go` — now use the exported forms). Facts unchanged.
- 2026-07-26 - added the exact non-streaming Claude credit-limit stdout rotation boundary
- 2026-07-25 - corrected Claude credit-limit coverage to the upstream structured assistant + result boundary
- 2026-07-25 - added Claude assistant-only credit-limit rotation and all-limited wait/resume coverage
- 2026-07-16 - added detached fork, fleet rotation, crash, reused-pid, and repo-scoped cleanup coverage
- 2026-07-16 - added fork session isolation and merge lifecycle process coverage
- 2026-07-16 - moved authoritative leases to host-only state and scoped finalization to the assigned task
- 2026-07-16 - added external recovery, rotation, PTY interruption/stream-bound, and telemetry outcome coverage
- 2026-07-16 - made unbound recovery metadata root-bounded and no-follow
- 2026-07-16 - added the complete four-provider loop claim, task, commit, cleanup, and telemetry lifecycle
- 2026-07-16 - added the 16-relationship composition matrix and fail-closed artifact contract
- 2026-07-15 - added the mounted-wrapper delegate matrix and write-safety contract
- 2026-07-15 - added the mounted-wrapper consult matrix and cross-linked its focused contract
- 2026-07-15 - expanded to direct target/account/model/effort, failure, exit, and cancel behavior
- 2026-07-15 - created with the strict all-provider direct-process harness
- 2026-08-10 — sources repointed for the loop-engine extraction. The scripted loop/consult e2e files
  STAY in `internal/cli` (they are welded to the shared `directProcessSuite` harness that also serves
  the fork/consult/delegate/preset families), so the loop now exports six names for them and nothing
  else: `StageRecord`, `PeerRecord`, `ReadPeerRecords`, `IterationCommand`, `LoopWorkPrompt`,
  `LoopInterruptedExitCode`. Treat that set as the process-e2e contract — if a test needs a seventh,
  the question is whether the test belongs in `internal/loop`, not whether to export one more.
