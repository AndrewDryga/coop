---
name: acp-preset-owns-toolbar
description: Active ACP presets own the whole lead target and refuse stale Provider/Account editor replays; the box's own wire messages are the only truth the controller may cache
subsystem: acp
sources: [internal/agent/agent.go, internal/acpctl/control.go, internal/acpproxy/proxy.go, internal/acpproxy/scripted_e2e_test.go, internal/acpproxy/e2e_test.go, internal/cli/help.go, internal/acpctl/visible_selects.go, internal/agent/antigravity.go, internal/box/project_accounts.go, internal/cli/project_accounts_approve.go]
updated: 2026-12-23
---

ACP selection is tagged: `Preset != ""` means Provider and Account are empty. A preset's ladder
owns provider, model, effort, and account fan-out, including cross-provider rungs; no plain
Provider/Account override is applied in `presetRotation` or `spawnTarget`.

The host checks project-selected accounts when loading a preset, including a toolbar switch,
retry or resume. A rotating ladder drops absent, unapproved accounts before expansion. Keep
an empty named rung out of the result because an empty account list would mean Auto. Only
the first account matters to a single terminal run. Stored review rotation members already
include explicit command-line choices and Auto. Preserve their origin on resume.

The stale editor replay trap has two orders. If an editor replays Provider=codex and then
Preset=frontier, entering the preset clears the plain state and the first frontier rung wins. If
it replays Preset=frontier and then hidden Provider or Account, those writes are acknowledged as
no-ops and do not restart. Selecting Preset=None keeps the current effective `c.lead` as the plain
Provider, clears Account to Auto, and never restores hidden pre-preset values.
Manual Provider or Account selection therefore starts by selecting Preset=None.
On plain Auto, selecting the account already resolved in `autoAccount` records an explicit pin
without restarting the box or arming prompt resends. Compare before clearing `autoAccount`, and
only for the same effective provider: the account name alone cannot identify the running target.
The pin lives in `Selection.Account`, so later spawns use it and rate-limit recovery waits on that
account instead of rotating. A different account still restarts; refused account writes stay no-ops.
A no-op Auto replay keeps its resolved account, so a following pin still recognizes the running box.
Only `session/set_config_option` can dispatch a co:op selector; matching `configId`/`value` fields
on another method are not a setting change and must pass through without restart or acknowledgement.

Editor-facing select options with one already-selected value are omitted, including a sole
Preset=None. This is output projection only (`visibleConfigOptions`): native and rebuilt caches
retain every value for target validation, model acknowledgements, and replay. Booleans, unknown
shapes, empty selects, and a sole value different from the current value are preserved.

The active target is not toolbar metadata. `Control` retains provider, model, and effort, and
each agent declares the ordered ACP session settings that realize it after `session/new`,
`session/load`, and replay. Codex uses `model` followed by `reasoning_effort`; Claude uses `mode`,
`model`, then `effort`; Antigravity uses `session/set_model`; Grok carries the target on its launch
command. The proxy acknowledgement-gates those settings and holds prompts behind the chain because
JSON-RPC write order alone does not prove application order (and a Codex model change resets effort).
A rejected setting produces a visible thread notice and blocks the prompt rather than silently
running a different target.

Replay installs every restored session's target gate in the same critical section that publishes the
new child, so a live editor prompt cannot slip through between swap and configuration. Each setting
has a 30-second response bound; timeout or input-write failure follows the same visible failure path.
Reload closes request admission and fails already-pending requests before stopping the child, which
keeps requests out of the snapshot-to-exec gap. Plain native and synthesized model/effort changes are
remembered only after the adapter accepts them; a rejected selector value cannot poison the next
recreate.

**The box's own wire is the one source of truth (the general invariant behind all of the above).**
`session/new`'s `configOptions`/`models`, `config_option_update`, and `usage_update` are the only
truth for provider/model/toolbar state. `Control`'s caches (`c.cached`, `c.nativeCache`,
`c.plainTargets`, `c.leadUsesSetModel`, and the opportunistic on-disk model cache) are a REWRITE of
that truth, never an independent write. `git log --follow internal/acpctl/control.go` carries at
least 15 fix-shaped commits clustered on one bug shape: a new trigger (a `config_option_update`, a
mid-turn switch, an auto-rotated account, a translated `set_model`) wrote or assumed a cache value
at its own call site instead of routing through the small, closed set of existing resync entry
points, all `Control` methods in internal/acpctl/control.go — `rewriteToEditor`,
`rewriteUpdateConfigOptions`, `configOptionUpdate`, `rewriteConfigOptions`, `sessionReady`. A new
provider or message type is safe only when it is plumbed through one of those — never when it pokes
`c.cached[...]` (or any of the other caches above) from a new call site. This is a semantic property a `check:` can't verify reliably (whether a new call site
"routed through" the resync path is a design read, not a grep), so review is what catches a violation.

### Preset account checks

A terminal launch checks peer syntax and the first account before asking
for project approval. Its preset must still belong to this checkout or the
configured global folder. A loop or editor checks the full rotation. When
approval refuses a ladder, normal rotation diagnostics can explain why no
account is usable. Discard those diagnostic targets. Only the approved
ladder reaches the supervisor. The selector keeps typed sign-in and review
errors so it can offer the appropriate command.

## Changelog
- 2026-12-23 — Keep account and peer diagnostics ahead of approval without selecting a refused account.
- 2026-12-23 — Documented the account check shared with loop stages and terminal launches.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI, which also takes its model by `session/set_model`
  (`antigravityAgent.ACPSessionSettings`).
- 2026-11-28 — verified Auto-to-current-account pinning against selector, spawn and recovery paths;
  regression covers no restart/resend, later pinned recovery, real switches and refused writes.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K1-5; checked with grep).
- 2026-11-04 — `git log --follow` names `internal/acpctl/control.go`; `internal/cli/acpcontrol.go`
  is gone.
- 2026-10-28 — required the setting method before selector dispatch; unrelated-method regression
  failed before the guard and passes alongside normal selector behavior under the race detector.
- 2026-10-17 — named the five resync entry points by method instead of control.go line numbers
  (re-verified all five still exist on `Control` in internal/acpctl/control.go).
- 2026-09-12 — reverified toolbar projection and documented output-only singleton hiding without losing native model truth.
- 2026-08-10 — extended with the box-wire-is-the-one-truth invariant and the closed set of resync
  entry points (the repeat-fix theme named by the acpctl extraction's seam map, ~15 fix-shaped commits
  on the pre-extraction file); sources/prose updated for the internal/cli → internal/acpctl move
  (acpcontrol.go → control.go, mechanical rename only).
- 2026-07-14 — documented target realization, response-gated ordering, and failure behavior; verified
  with the scripted process harness and a real Codex rollout at `gpt-5.6-sol/xhigh`.
- 2026-07-14 — created; verified against controller transitions, mixed-state restore, the Zed-order
  regression, and the live ACP toolbar contract.
