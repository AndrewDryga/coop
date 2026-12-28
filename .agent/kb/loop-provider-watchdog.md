---
name: loop-provider-watchdog
description: built-in attempts always stream; the watchdog is ARMED by default (10m/30m/2h) and trusts only decoder events, and the box's own process group makes redirected loops handle stop signals themselves
subsystem: loop
sources: [internal/loop/watchdog.go, internal/loop/watchdog_test.go, internal/box/supervisor/main.go, internal/loop/streamjson.go, internal/loop/streamjson_providers.go, internal/loop/streamjson_antigravity.go, internal/loop/loop.go, internal/loop/iteration.go, internal/loop/ratelimit.go, internal/agent/agent.go, internal/agent/grok.go, internal/box/run.go, internal/runtime/runtime.go, internal/cli/testdata/providerfixture/loop.go, internal/cli/scripted_loop_watchdog_process_e2e_test.go]
updated: 2026-12-28
---

Every built-in loop/review/preflight attempt requests the provider's structured stream —
TTY or redirected — because the stream feeds the provider-attempt watchdog
(`internal/loop/watchdog.go`). Only valid adapter-recognized events reset it (the
`streamActivity` sink in streamjson.go): assistant/reasoning progress, tool start/end by
provider ID, terminal events. Raw bytes, malformed events, unknown types, redraws, `/proc`,
CPU, and lease heartbeats are deliberately NOT activity. All three deadlines are ARMED BY
DEFAULT — start 10m (to the first model action; bootstrap doesn't count), idle 30m
(post-progress silence, suspended while a foreground tool is open), tool 2h (an absolute cap on
the OLDEST open tool) — and every adapter's stream reports its tools by id, which is what lets an
open tool suspend idle (trap below). Above them runs the
non-resettable attempt ceiling (48h at these values). Timeouts classify as
`provider_{start,idle,tool,attempt}_timeout`, retry under their own consecutive cap of 3, and
rotate without cooling the abandoned rung; the warning names the deadline AND the silence
observed (`providerWatchdog.timeoutDiagnostic`, carried to the retry sites in
`iterationClassification.detail` — telemetry still records the bare outcome).
`COOP_PROVIDER_TIMEOUTS` ("start=2s,idle=3s,tool=6s") is the internal test-only override, which
only the host sets.

The zeroes those constants held between 73d2634 (2026-08-02) and 2026-08-09 were a real
correction, not an accident: a clock cannot tell a long attempt from a wedged one, and killing a
working provider loses its answer and re-pays for the whole task. They are armed again because the
opposite failure is unbounded — every retry budget in the loop counts outcomes that already
HAPPENED, so an attempt that never finishes is bounded by nothing, and one wedged provider CLI
holds an overnight drain, its task lease, and its credential until a human notices. What makes
arming safe is the three tasks that landed first: arming at the runtime-launch boundary, semantic
activity with bounded state and the non-resettable ceiling, and streams that report every tool by
id. The values are silence budgets no honest attempt reaches, NOT
service-level targets — tighten one and the false-kill cost above comes straight back.

**The stream is the box's stdout, which makes this a trust boundary, not a protocol.** The bytes
come from the box that holds the credential and runs the agent — and any descendant in it that
reaches that descriptor can write provider-shaped NDJSON (the watchdog e2e proves it by having a
non-provider child flood the inherited stdout). So the events are treated as an untrusted input
with three layers, in this order:

1. **Semantic validity** — recognition alone is not enough; an event must carry the fields that
   make it mean something, or it produces no activity at all. Claude: an assistant turn needs a
   block with text/thinking/redacted-`data`/tool name, and a `tool_use` needs BOTH id and name to
   open a tool; a `tool_result` creates end activity only when its `tool_use_id` matches that
   decoder's bounded accepted start. Unknown, unnamed-start, and duplicate results may still show
   a real failure but cannot move a deadline. Codex: a recognized item kind AND a
   nonempty item id (that id is what every lifecycle event is keyed on). Antigravity: nonempty
   `text_delta` for an `agent_response` step, and a `step_index` to open (ACTIVE) or close a tool
   step; the echoed `user_input` step is no progress. Grok: nonempty
   `data` for text and thought. Empty-but-schema-valid envelopes were free deadline resets before
   2026-08-09.
2. **Bounded state** — everything the attempt retains per provider-supplied id is capped:
   `maxOpenTools` (64) in the watchdog, `maxStreamTrackedIDs` (256) for decoder labels and
   show-once markers, plus the shared 24 MiB event / 64 KiB narration / 64 KiB tail bounds. An event is
   that large because the one that closes a tool carries its output or a base64 image, which Claude
   repeats; malformed or over-envelope bytes never become activity.
   Overflow is DROPPED, never evicted — evicting the oldest open tool would re-anchor the absolute
   tool cap to a younger one and sell an endless extension for one forged start per interval.
3. **The attempt ceiling** — the honest admission that 1 and 2 cannot make a stream truthful. A
   forged content-bearing event is indistinguishable from a real one, so a stream that only wants
   to stay alive can reset any phase deadline forever. The ceiling is armed once at the launch
   boundary and fires under generation 0, which no re-arm can retire.

Traps the code doesn't obviously carry:

- **The start deadline is armed by box.Run, not by its caller.** box.Run does substantial host
  work before it launches anything — filesystem projection, sibling services, network inspect,
  argument assembly — so the watchdog is built UNARMED and armed from `RunSpec.OnRuntimeLaunch`,
  box.Run's one callback at the runtime-launch boundary: after all host setup, immediately before
  the container starts, exactly once (`internal/box/run.go`). Arming any earlier both mislabels
  coop's own slow setup as `provider_start_timeout` AND cannot act on it in time. Canceling the box
  context now aborts pre-launch setup too, but only at the NEXT step boundary: `ctxStep` checks
  between each of the four named phases above, never inside one — a wedged `compose up` or
  `network inspect` runs via plain `exec.Command` with no context of its own, so the cancellation
  lands once that ONE call returns, not before. A run canceled before the boundary — at entry or
  mid-setup — never arms the watchdog and never launches the container; a run that fails before the
  boundary for any other reason never arms either, so it reports its real error instead of a
  timeout.
- **The box runs in its own process group for every built-in attempt** (non-nil Ctx →
  `RunInterruptible`, runtime.go). A signal delivered to coop's group no longer reaches the
  box. The loop therefore watches its stop signals even without a TTY (`internal/loop/loop.go`):
  a first SIGINT is soft there too (the attempt finishes, no new task starts), and SIGTERM, SIGHUP
  or a second SIGINT cancels the box context. A scripted test that needs a hard stop of a
  redirected loop sends SIGTERM. Killing coop with `-9` orphans the box — matching a real container
  outliving its client — and the crash e2e tests reap that orphan explicitly.
- **Raw stdout lines in a streaming attempt are terminal diagnostics**, not narration — a
  plain `error: rate limited` line WILL rotate targets. Only text inside decoded assistant
  events is quarantined narration. Fixtures simulating ambiguous prose must emit it as
  streamed narration.
- **The attempt ceiling is DERIVED (24 × the longest armed phase), never configured.** No event
  can lengthen it; it follows the phases the host's internal override sets, and with every phase
  off there is no ceiling either. At the shipped values that is 48h. It is the one bound
  deliberately NOT `transport-bounds-do-not-abort-valid-work` material: it bounds a hostile stream's
  wall clock at a multiple no legitimate iteration reaches, not the volume of valid work.
- **The idle deadline and the box's descendant drain are one coupled pair.** A draining box emits
  no stream events, so `COOP_DESCENDANT_TIMEOUT` (900s, `descendantTimeout` in `internal/box/supervisor/main.go`) and the 30m idle
  deadline run from the same instant; if the drain could reach the deadline, a box held open by a
  leaked descendant would die as a wedged provider and the drain's own exit codes would never be
  observed. `TestShippedProviderDeadlinesAreArmed` reads the drain default out of the supervisor's source
  and fails if idle drops below 2× it — check the test, not the prose, before moving either.
- **`COOP_PROVIDER_TIMEOUTS` is obeyed as given, and announced.** Only the host sets it (the coop
  process's environment or the person's own coop.conf; no box writes either), so the phases it
  names take any positive duration. A phase it never names keeps its default, a malformed field
  keeps every default, and the deadlines in force are named on stderr once per process — that
  announcement is also how the e2e proves the UNNAMED phases still carry the shipped defaults,
  which is the only way to see a 10m deadline in a test that finishes in seconds.
  `resolveWatchdogDeadlines` takes its defaults as an argument so it is tested against fixed
  values, not whatever the shipped constants currently are.
- **Every adapter's stream reports its tools by id** (`agents.StreamSpec`), which is what lets an
  open tool suspend idle and carry the tool cap. Grok's v0.2.101 streaming-json did not (only
  thought/text/end); the 1.0.25 client (probed 2026-09-18; the pin is now 1.0.77) opens each tool with `tool_call` under a
  `toolCallId` and ends it at ACP's completed/failed/cancelled, on a `tool_call_update` or on the
  `tool_call` itself (a failing shell completes with a non-zero `rawOutput.exit_code`). A new
  adapter whose stream has no tool ids would have a long gate killed at the idle deadline, so probe
  it first. The process e2e scripts grok TOOL scenarios like the others (`tool-gated-complete`,
  `tool-wait`). These fixtures emit text progress before Grok's tool call: unlike Claude's
  assistant tool-use envelope, a Grok tool call does not report progress separately. Without
  that text event, removing the tool-start deadline switch leaves the 20s start deadline
  running, so the 6s tool hold falsely passes instead of testing suspension of the 4s idle deadline.
- Parent cancellation always wins over a watchdog fire (`ctx.Err()` guard in runIterationWithMode):
  an interrupted run stays `interrupted`, never a provider timeout.

## Changelog
- 2026-12-28 — One 24 MiB event bound for every provider: a Codex result over 1 MiB was dropped and its
  tool stayed open until the tool cap.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI; recorded the antigravity decoder's validity rules
  (`antigravityStreamDecoder.step`).
- 2026-11-29 — Grok watchdog fixtures arm idle before opening a tool; pinned the false-positive trap against the decoder and process test.
- 2026-11-17 — dated the client-version observations as captures and named the current pins (audit K3-5; checked the pins in internal/agent/codex.go, grok.go, claude.go).
- 2026-11-17 — the 900s drain default lives in the box supervisor (`descendantTimeout`), which the
  deadline test reads; the cancellation guard is in runIterationWithMode. Sources updated.
- 2026-11-05 — a redirected loop's first SIGINT is now the same soft stop as Ctrl-C, so a supervisor
  can let the current attempt finish; SIGTERM/SIGHUP stay hard. The interrupted-resume recovery
  e2e now stops with SIGTERM.
- 2026-10-18 — removed the no-tool-lifecycle fallback (every adapter that streams reports tools by
  id, and the watchdog exists only for a stream) and the override's clamp (only the host sets it)
  (task 2026-10-15-delete-branches-that-cannot-run-in-the-loop-acp).
- 2026-09-19 — the drain default is read from `box.BaseDockerfile("arm64")` (the base is rendered per platform now).
- 2026-09-18 — grok declares `ToolLifecycleIDs`: re-probed the pinned 1.0.25 client, whose
  streaming-json carries ACP tool events; its decoder opens and closes tools by `toolCallId`, and
  its process e2e cases moved from the no-lifecycle fallback to tool suspension and the tool cap.
- 2026-09-13 — Claude result activity now requires an exact bounded accepted-start match;
  corrected the documented event bound for native duplicated image results.
- 2026-08-09 — pre-launch setup is now itself step-boundary cancelable (`ctxStep` in
  `internal/box/run.go`, one check between each of the four named phases, plus one at entry).
  Corrected the arming trap above, which had claimed canceling the box context does nothing until
  `RunInterruptible` — true when it was written, and the gap this same trap flagged; a canceled
  setup now aborts promptly at the next boundary and still never arms the watchdog.
- 2026-08-09 — the deadlines are ARMED by default again (10m/30m/2h, ceiling 48h): rewrote the
  opening paragraph, the ceiling and override traps, and added the idle-vs-descendant-drain
  coupling trap plus the observed-silence diagnostic. The e2e proof of default-on is an override
  naming ONE phase and asserting the announcement's UNNAMED phases.
- 2026-08-09 — supervision is now selected from the adapter's declared stream capability
  (`internal/agent/agent.go` + `grok.go` added to sources); the admitted contradiction — "a grok
  foreground gate longer than the idle deadline gets killed" while the docs promised long gates
  survive — is resolved by the derived no-tool-lifecycle fallback, not by documentation.
- 2026-08-09 — the stream is documented as a TRUST BOUNDARY: semantic validity per provider,
  bounded per-attempt state, and the new non-resettable `provider_attempt_timeout` ceiling; plus
  the override's clamp policy. Verified against watchdog.go, streamjson.go, streamjson_providers.go.
- 2026-08-09 — arming moved to box.Run's `OnRuntimeLaunch` boundary (new trap, `internal/box/run.go`
  added to sources); also corrected the deadline paragraph, which still claimed the 10m/30m/2h
  values 73d2634 had already zeroed.
- 2026-08-02 — reverified while making decoded live presentation width-aware; display fitting is
  downstream of the unchanged trusted activity callbacks and stream byte bounds.
- 2026-07-26 — created with the watchdog implementation (verified against the sources above).
- 2026-08-10 — sources repointed: the whole engine moved out of `internal/cli` into `internal/loop`
  (`watchdog.go`/`streamjson*.go`/`ratelimit.go` whole, `commands.go`'s engine half into `loop.go` +
  `iteration.go`). Re-verified every claim against the new files — the move was mechanical and the
  deadlines, activity sinks, and process-group behavior are unchanged.
