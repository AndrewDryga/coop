---
name: lifecycle-latency-measurement
description: how to measure a box/editor start or stop change without fooling yourself — pair the two builds and alternate them, never bisect a noisy metric single-shot, build the comparison binary where its version stamp is honest, and know why an old binary cannot run in an approved project
subsystem: testing
sources: [tools/lifecyclebench, tools/servicesbench, Makefile, internal/box/run.go, internal/cli/acp_cmd.go, internal/cli/cli.go, internal/runtime/docker_lifecycle.go, internal/runtime/apple_resources.go]
updated: 2026-12-18
---

`make lifecycle-bench` (`go run ./tools/lifecyclebench`) is the instrument for every start/stop
claim in this repo. It is deliberately OUT of `make check`: it launches real boxes, needs a runtime,
and its output is a measurement to compare against, not a threshold to fail on. Cases:
`repeat_start`, `filtered_start`, `acp_initialize`, `acp_switch_cold`, `acp_switch_warm`,
`normal_stop`, `filtered_stop`, `cancelled_stop`, `failed_start_preflight`,
`failed_start_after_create`. `WORKSPACE=` picks the workspace; a bare one-file git repo is the
control that separates what filtering costs from what the tree costs. The benches' own tests need
no runtime (a fake one and a stand-in coop shell script) and take seconds, so the gate's
`go test ./...` runs them too; `make bench-tools-test` runs just them, and `make lifecycle-bench`
and `make services-bench` run it first, stopping if it fails. What the stop boundary covers —
gateway containers AND volumes, both label families, listed by `internal/box`'s own label
constants — is pinned by `TestOwnedSpansBoxesGatewaysAndVolumes` and
`TestWaitUntilGoneCountsOnlyItsOwn`, because a stop number is only as honest as that question. A
runtime listing that fails is an error, never an empty answer: read as "nothing left", it would end
a stop's clock early. So is an inspect that fails for any reason but the runtime's "no such" answer.

Sampling-loop unit tests use deterministic environment metadata and do not need Docker. Production
metadata is best-effort: an absent or timed-out runtime info query leaves `runtime_daemon` unknown,
so metadata collection can still retain the samples. This does not relax the real cases' runtime
requirements; `TestEnvironmentMetadataIsBestEffort` covers the metadata failure paths separately.

**It removes only what its own launch made.** The bench refuses to start while another run's coop
containers or volumes exist (they would slow every sample, and they are not its to remove). Every
launch it makes carries a per-sample label (`coop-bench.sample`, added to `COOP_RUN_ARGS`, which an
editor session's per-provider coop processes inherit too), and every case cleans up through one
`ownership`: boxes with that label or naming the launched coop process in `coop.host`, plus the
gateway containers and volumes of a network run those boxes carry or the launch printed
(`coop net inspect <id>`, kept even when a timed-out sample's output is drained on the way out).
Waiting for a stop counts only those too, so every case hears what its launch printed before it
waits; anything else that appeared during the sample is reported and left alone. Every case stops
and cleans its launch in a deferred finish: one that outlives its case, or a bench interrupted
mid-launch (Ctrl-C ends the sample in flight; a second Ctrl-C ends the bench), is still stopped,
heard and cleaned. The bench's own runtime queries and removals run in a process group of their
own, so the terminal's Ctrl-C cannot kill a cleanup halfway. Until 2026-10-07 the cleanup force-removed every coop-labelled container and volume
that appeared during a sample, so a loop or editor session starting meanwhile would have lost its box
and its service volumes. `TestOwnershipClaimsOnlyWhatItsLaunchMade` pins the rules;
`TestEveryCaseCleansUpOnlyWhatItsLaunchMade` drives every case in the table with a stand-in coop
and another run's resources appearing mid-sample.
Those cases run in parallel, so the stand-in is written once per bench through `writeExecutable`,
under `syscall.ForkLock`'s read side, and the slow-start case passes `STAND_IN_DELAY` instead of
rewriting it: a sibling's fork that inherits the open write descriptor makes the exec fail with
"text file busy" on Linux (golang/go#22315), and macOS never shows it.

## A start with services: tools/servicesbench

`tools/servicesbench` times a warm start in a project with Compose services, the Orchestrator
page's Project services figure. `make services-bench WORKSPACE=<project>` builds `./coop`, tests
the bench, then measures that build. Same boundary as the start cases (launch to the box's command
running, seen as a marker file on the host), two cases taken in turns after one warm-up each:
`stopped` (`coop down` first, so the launch starts the services) and `running` (`coop up` first).
It removes nothing itself; between samples it runs `coop up`/`coop down` in its own project, so it
is safe beside other runs, and it stops rather than file samples under the wrong case when either
fails. Every call runs in that project with `COOP_AUTO_UP=1` (an explicit value beats
`box.auto_up`), so the `stopped` case always times the launch that starts the services; a launch
that hangs, or a Ctrl-C, is stopped (its whole session, a child that ignores TERM included) and the
services are still taken down. On 2026-10-07 (coop v10.1.2-107-g9bfb4478, a throwaway filtered project from `coop init` with
Postgres 18 and Redis 8, images pulled, load 3.8-6.7 at sample start), 7 samples each:
`stopped` p50 6.48 s (6.38-6.78), `running` p50 6.88 s (6.66-7.38). The page says 6.5 s, the
`stopped` case. A start after `coop up` is the slower one in a filtered project: the launch stops
the running services and recreates them on the filtered network. Samples are in the artifacts of
task 2026-10-07-measure-the-warm-start-with-services-for-the-ove.

## Pair the builds and alternate them; do not subtract a stored baseline

A retained baseline is a reference, not a subtrahend. Build the old revision's binary, measure BOTH
back to back with TODAY's `tools/lifecyclebench` as the instrument, and alternate which arm goes first
between rounds (A B / B A / …). Report the per-round difference, not two pooled medians: drift lands
on both arms in a round and cancels in the difference, and flipping the order keeps warm-up from
masquerading as the result.

This is not theoretical. On 2026-09-20 `acp_initialize` measured 0.598 s on the old build and
0.886 s on the new one — populations that did not overlap — and a naive reading would have blamed
whatever commit happened to be measured next. Six paired rounds (each arm value the median of 3)
confirmed it: +0.231 s, slower in 6 of 6 including the three rounds where the new arm went first
(sign test, two-sided p = 0.031). The same day the old binary reproduced a two-day-old
quiet-machine baseline within 8% on every other bare case, the loaded day slightly FASTER — so the
load on the machine was not what moved the numbers, but a day-to-day effect of that size exists and
is in the direction that flatters an "after" arm. You only know which of those worlds you are in by
pairing.

**Do not `git bisect run` a wall-clock metric with a threshold predicate.** One measurement per
revision cannot separate commit order from clock order, and on this metric they coincide. A real
bisect over `acp_initialize` blamed a commit that only adds a struct field to the session evidence
export, because consecutive revisions shared the value band the threshold sat inside. If you must
bisect, make the predicate itself paired against a fixed reference arm measured in the same round.

**Knob probes overlap.** Turning the warm pool off (`COOP_ACP_WARM=0`) recovered ~0.19 s of that
0.23 s; pointing `COOP_MCP_FILE` at another absent path, pool still on, recovered ~0.21 s (an absent
`COOP_MCP_FILE` is refused since 2026-11-06; `COOP_MCP_FILE=` turns MCP off). Those sum
to more than the whole, so they are not two causes — they are two ways of skipping one thing that
is not yet named. Commit 887b4d55 named it from the proxy's trace: the warm fills started in the same
millisecond as the lead's box, and the lead's adapter booted on a busy machine. The fan-out now waits
for the editor's initialize answer, or `leadAnswerGrace` (3 s), through `acpFanOut`
(`internal/cli/acp_cmd.go`). The probes showed what could be skipped; only the trace showed why.

## Build the comparison binary where its version stamp is honest

A plain `go build` of a tree checked out INSIDE this checkout (a worktree under a task's `tmp/`,
say) came out stamped `v0.0.0-<time>-ef86d383…` — the enclosing checkout's HEAD, not the revision
built. `resolveVersion` (`internal/cli/cli.go`) trusts that stamp when the Makefile's `git describe`
LDFLAGS are absent, so `coop --version` and the bench's `coop_version` name the wrong revision.
Build with `make build` in a worktree OUTSIDE the checkout, and prove which code a binary is by
strings the newer revision introduced (`strings coop | grep -F <new-only-string>`), not by
`--version`.

## An old binary cannot start in an approved project

Rebuilding a pre-batch revision and pointing it at this repo fails with `This box cannot start
because the project directory … was replaced since it was approved`. Approval records gained
reboot-survivability during the same batch, and the old binary does not recognise them. Re-approving
with the old binary would rewrite a record the user's live sessions depend on, so the before-arm in
an approved project is unobtainable at acceptable cost — use the bare control for the A/B and say so.

## Traps that cost more than the numbers

- **Cancellation must go through a real terminal.** co:op runs the client in its own foreground
  process group so the tty delivers `^C`; a script-delivered SIGINT hits coop, not the workload, and
  the case then reports that cancellation never happens. The bench opens that terminal with
  `golang.org/x/sys/unix` (`tools/lifecyclebench/pty_*.go`). On macOS it names the far side
  `/dev/ttys%03d` from the master's minor number, as the kernel's TIOCPTYGNAME does: x/sys/unix wraps
  no ioctl that fills a name buffer there, and the raw `SYS_IOCTL` syscall fails staticcheck (SA1019).
- **Ask whether the launch ended before looking for its marker.** The other order loses a launch
  that writes its marker and exits between the two looks. With the services bench's 5 ms wait, it
  lost every `stopped` sample of a fast stand-in coop. A launch always writes the marker before it
  exits, so a launch seen ended first always has its marker seen.
- **A box occasionally starts with no working directory** — `sh: 1: cannot create
  ./.coop-bench-ready: Directory nonexistent`, or in the pty case just "the box never announced
  itself". Seen only in the bare `/tmp` control during bench runs, on BOTH builds (5/64 and 3/64), and
  0/48 in the project under `$HOME`; but a standalone probe of 12 plain launches in each of a `/tmp`
  and a `$HOME` one-file repo saw 0/24, so it is not the path alone, and the two bench workspaces
  differ in more than their path. Predates this batch. Unexplained.
- **A healthy run WAS occasionally reported failed** — `Docker attachment ended without a confirmed
  workload outcome` — about 1 sample in 18 on a loaded host, with nothing left behind. Fixed
  2026-09-20 (task `2026-09-20-stop-calling-a-healthy-run-failed-when-one-inspe`):
  `internal/runtime/docker_lifecycle.go` no longer decides on one 2 s probe. `classifyTerminal`
  sorts an inspect into confirmed / transient (retry) / unrecoverable, and `confirmWorkloadExit`
  polls within a 5 s budget, so a slow inspect or a container caught mid-transition
  (running→exited) is retried; the message now names which condition persisted, and a genuine
  never-confirmed run still fails closed. (StartAttached containers are never `--rm` — teardown is
  explicit — so `!present` there is definitively "removed", not an auto-remove race.)
- **The first `filtered_start` sample in a fresh workspace is setup, not steady state** (22 s vs
  ~2.5 s). Warm with one throwaway sample before a measured run, and warm BOTH arms the same way.
- **A normal stop includes the final inventory.** The engines issue different queries. Subtract
  each row's `extra.after_process_returned_s` before computing the median for command exit.
  Keep the full time to confirmed cleanup alongside it.
- **Pair engines on one host.** Set `COOP_RUNTIME=docker` or `COOP_RUNTIME=container` explicitly.
  Use the same arm64 image digest, warm both paths and alternate engine order across rounds.
  Count every successful exit and marker, including service samples. Confirm the service answers
  and keeps the same instance across a stopped start and its subsequent running start.
  Engine-specific ownership checks apply to lifecycle probes. A service benchmark must use a
  disposable project because it calls `down` on the entire project.

## A comment is not a measurement

`internal/cli/acp_cmd.go` carried, in two places, the claim that the warm pool's fan-out left
"startup latency unchanged" — from the day the pool was written, never measured, and read as settled
until 2026-09-20's paired A/B put a number against it. That comment is gone with the eager fan-out;
don't write an unmeasured performance claim in its place.

## Changelog

- 2026-12-14 — Clarified engine-specific stop probes and paired service checks.
- 2026-12-12 — the bench runs every call in the project; it no longer pins `COOP_REPO`, which co:op retired (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-11-17 — the +0.23 s `acp_initialize` cause is no longer open: 887b4d55 traced it to the warm
  fan-out starting beside the lead and gated it on the editor's answer (`acpFanOut`,
  `leadAnswerGrace`). The comment section no longer points at comments that are gone.
- 2026-11-06 — an absent `COOP_MCP_FILE` now stops a launch, so the knob-probe note names
  `COOP_MCP_FILE=` as the way to turn MCP off; the measurements themselves were not rerun.
- 2026-10-17 — stand-ins are written under syscall.ForkLock and never rewritten, after CI failed on
  "text file busy" (task 2026-10-17-stop-lifecyclebench-s-timeout-cases-failing-on-t).
- 2026-10-16 — `make tools-test` is gone (the site tests moved to Go, in `make docs-check`), so the bench
  paragraph no longer names it; nothing else in the card was rechecked.
- 2026-10-16 — both benches are Go now (`tools/lifecyclebench`, `tools/servicesbench`; task
  2026-10-15-port-the-lifecycle-and-services-benchmarks-to-go): the same cases, samples.json and
  report, and the same own-launch-only cleanup, with the labels taken from `internal/box`. Their tests
  run in the gate again (seconds, no runtime). A failed runtime listing, or an inspect failing other
  than "no such", is now an error; the marker waits ask whether the launch ended first; Ctrl-C no
  longer reaches the bench's cleanup commands. Compared with the Python bench on one machine (2026-10-16): the same
  report sections and samples.json shape.
- 2026-10-15 — the bench tests moved out of `make tools-test` into `make bench-tools-test`, which
  `make lifecycle-bench` and the new `make services-bench` run first (task
  2026-10-15-run-the-benchmark-tool-tests-only-with-make-life).
- 2026-10-15 — the services figure's page is called by its current name, the Orchestrator page
  (checked in site/orchestrator.html); nothing else in the card was rechecked (task
  2026-10-15-delete-the-unused-release-notes-config-and-the-o).
- 2026-10-07 — services_bench's stop waits for the launch's whole session, not just the launch (task
  2026-10-07-stops-reach-a-launch-s-whole-group-and-two-proce).
- 2026-10-07 — services_bench pins its project and auto-up, spools launch output and always cleans
  up (task 2026-10-07-services-bench-right-project-services-forced-on).
- 2026-10-07 — failed-start launches are stopped and cleaned even when they outlive the case, and a
  cancelled sample hears its terminal before it waits (task
  2026-10-07-failed-start-and-cancelled-bench-samples-clean-u).
- 2026-10-07 — added tools/services_bench.py and its first numbers (task
  2026-10-07-measure-the-warm-start-with-services-for-the-ove).
- 2026-10-07 — every case (failed starts, cancellation, ACP included) cleans up through the sample's
  label and network runs, and a stop waits only for its own resources (task
  2026-10-07-every-lifecycle-bench-case-cleans-up-only-its-ow).
- 2026-10-07 — the bench refuses a busy runtime and removes only what its own launch made (task
  2026-10-07-lifecycle-bench-cleanup-removes-other-runs-boxes); it used to force-remove any coop resource
  that appeared during a sample.
- 2026-10-07 — traced missing-Docker sampling test errors to the unguarded daemon metadata query;
  documented isolated sampling fixtures and best-effort metadata failure handling.
- 2026-09-20 — the "healthy run reported failed" trap is fixed (classifyTerminal + confirmWorkloadExit
  poll the terminal state within a budget); restated as fixed, not open.
- 2026-09-20 — created while proving the agent-lifecycle batch
  (task 2026-09-15-prove-agent-lifecycle-speedups-preserve-existing). Recorded the paired method,
  the invalid bisect, the overlapping knob probes, the version-stamp trap, the approved-project
  refusal, and the four intermittent traps. Review corrections taken: the mechanism was withdrawn
  (the old revision fanned out concurrently too), the baseline agreement restated as within 8% with
  the loaded day faster, the inspect fault restated as three possible conditions, the cwd fault
  restated with its real counts and the standalone probe's 0/24.
