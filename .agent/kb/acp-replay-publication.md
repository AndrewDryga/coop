---
name: acp-replay-publication
description: ACP replacement sessions become authoritative as one generation before held editor work is released
subsystem: acp
sources: [internal/acpproxy/proxy.go, internal/acpproxy/proxy_test.go, internal/acpproxy/new_during_switch_test.go, internal/acpproxy/restart_queue_test.go, internal/acpproxy/bindings.go, internal/acpproxy/restarter.go, internal/acpproxy/cancel.go, internal/acpproxy/cancel_test.go, internal/acpproxy/factory.go, internal/acpproxy/child_input.go, internal/acpproxy/factory_test.go, internal/acpctl/cancel.go, internal/acpctl/cancel_test.go, internal/acpctl/control.go, internal/acpctl/switch_setting_test.go, internal/cli/acp_cmd.go]
updated: 2026-12-28
---

Across SIGHUP, the proxy serializes exactly one initialize request plus explicit editor, adapter,
and provider identity for every session. A legacy setup tape or a session missing either native
identity is consumed as an invalid handoff and starts fresh; restore never guesses. Replay sends
`session/load` only when the replacement child names the same provider. A different or unnamed
provider gets `session/new`, so a foreign native id is never probed.

The reload is an exec of the same binary in the same process (`execACPReload`). A caught signal
goes back to its default across exec, and for SIGHUP that is to kill, so the supervisor ignores
SIGHUP just before the exec and the new process listens first thing in `cmdACPSupervise`. A
SIGHUP in between is dropped: it asked for the reload already under way. Listening comes before
the previous generation's sweep because a child started while SIGHUP is ignored inherits that.

The editor session id is durable; each provider-owned native id is generation-scoped. Replay sorts
the durable sessions, negotiates all load/new results off to the side, rejects duplicate native
bindings, then swaps the complete binding set atomically (`replayAt`, `duplicateReplayBinding`, and
`swapChildAt` in `internal/acpproxy/proxy.go`). A provider switch therefore
uses direct `session/new`, never probes a foreign id, and only successful bindings publish.
When initial resume replay fails and starts fresh, discard both restored sessions and their
native-to-editor remaps. A fresh child may reuse an abandoned native ID; its updates must retain
the new session identity. `setChild` separately clears retired, unavailable and reactivating state.

Prompts arriving after a switch acknowledgement wait behind `restarting` until settings, recreation
hooks, and config updates are complete; the final release revalidates each session
(`releaseRestartHeld` in `internal/acpproxy/proxy.go`). Close/delete during either candidate replay
or the post-swap tail retires local state and sends a generation-checked lifecycle cleanup, so a late
native update cannot resurrect the editor thread (`forwardClientControlled` and
`writeLifecycleCleanup` in `internal/acpproxy/proxy.go`).

A selector acknowledgement confirms selection, not replacement readiness. Editor `session/new`
requests wait behind `restarting`, including the published child's replay tail, before controller
admission and shared-tool projection. Initialize requests arriving without a child wait too. Both
share the held prompts' count and byte caps; `restartHeldKey` separates their method and raw JSON
request ID from arbitrary session IDs. The drain puts initialize first, admits new threads without
a prior session, and re-enters normal forwarding so the replacement's tools are used. Reload and
terminal replacement failure answer held setup requests through the same drains as held prompts.

Other unhandled requests still receive switching/wait/retry guidance while no child is available.
This includes `session/load|resume` unless the cold-binding path holds it. The existing native
binding remains intact; retrying after replacement config publication uses that same binding.

A model or effort picked in that window goes to `Hooks.SwitchSetting` instead of the retry error,
because Zed does not show that error: its dropdown just snaps back. The controller keeps a value the
session's cached toolbar offered for the provider coming up as the plain target, answers the editor
at once, and the replacement's `SessionReady` applies it. A preset, another provider's toolbar, an
unoffered value or any other option keeps the retry error (`switchSetting` in `internal/acpctl/control.go`).

Cancellation shares the admission/publication control mutex. A prompt held for replay or target
settings is locally completed as cancelled; a prompt admitted to the current child remains the
adapter's responsibility. Reserved replay IDs are not wire-active prompts. The controller clears
quota resend intent while retaining session/model caches and visible conversation history. Removing
a held prompt must not remove its target-setting gate, and releasing a force queue must not race
cancellation. `scripted_cancel_e2e_test.go` also covers cancel during quota wait followed by switching.

`Hooks.PromptHeld` publishes status only after a new prompt is accepted into the replacement
queue, outside the proxy state mutex but under the admission mutex. It does not run controller
prompt admission or change retry/history ownership. A quota notice uses the selected account's
reset, not the nearest other account's reset. A selector acknowledgement can disclose a cooldown
before a prompt exists, but must not promise an automatic send until a prompt is actually held.

A replacement factory may be waiting for quota with no child to stop. Each factory attempt owns a
context cancelled by a newer selection, reload, or disconnect. A successful child's context remains
alive until its retirement; cancelling it immediately on factory return would kill live resources.
Natural EOF retires those resources before entering the replacement factory, not after its possible
quota wait. The launcher checks cancellation after quota waits and before launching a replacement process.

Every answer that can end a session/load or session/resume goes through `writeControllerResponse`,
including those the proxy makes itself (`failAllPending`, `swapChildAt`, `beginReload`, held and
lifecycle failures, reload refusals). The controller only learns a reopen failed from its answer, and
it then gives back the problems and notices the opening message took. These need controlMu, so
`beginReload` stops the children before it answers, and `snapshot` waits for those answers so none is
lost to the re-exec.

Nothing waits for a child to read its input while holding controlMu: `startChild` wraps `In` in an
`inputQueue` (`internal/acpproxy/child_input.go`) that writes from its own goroutine. An adapter that
writes stdout synchronously stops reading until its output is taken, and forwarding that output needs
controlMu. Instead, without controlMu, the editor is held back once a child is 64 MiB behind (it is still
read ahead by as much, so its end shows: `readEditor`), and the box once it left 64 MiB of answers to
its own requests unread (`answerChild`).
An editor that sent more than both limits may have left unseen, so a child that then reads nothing for a
minute is stopped like a box that exited (`stopUnread`).

## Changelog
- 2026-12-28 - a child that reads nothing while the editor is past both limits is stopped
- 2026-12-28 - child input is queued, so a write no longer blocks under controlMu; a large prompt
  during another thread's output used to stop the whole session
- 2026-11-28 - new threads wait through replacement replay with typed queue keys, shared limits,
  fresh tools and explicit terminal/reload errors; initialize holds are also counted and preserved.
- 2026-11-27 - a second SIGHUP between the reload's exec and the new process listening killed the session; SIGHUP is now ignored across the exec
- 2026-11-26 - model/effort picks during a switch are kept and applied by the replacement, not refused
- 2026-11-04 - proxy-owned failures reach the controller; reload stops children first and the snapshot waits
- 2026-10-28 - cleared restored remaps on failed initial resume; the timeout recovery regression now
  reuses the old native ID and verifies its new response/update identity under the race detector.
- 2026-10-10 - reverified child retirement and binding publication; documented transient setup refusal, with failed-before/after regression and actual same-session selector recovery.
- 2026-09-12 - documented presentation-only held-prompt notification; verified two-account quota, manual selection, cancellation, and provider-switch process regression
- 2026-09-12 - documented cancellation ownership and interruptible factory waits; verified held/active cancellation, quota-switch scripts, and replacement-context barriers
- 2026-09-03 - collapsed SIGHUP setup state to one initialize frame, made restored adapter/provider
  identity mandatory, removed providerless loading, and reverified replay plus process-control tests
- 2026-07-15 - created from the replay-publication and lifecycle portions of acp-scripted-e2e
