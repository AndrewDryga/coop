---
name: loop-rotation-advance-triggers
description: the loop rotation advances on rate limits (time-keyed, self-healing) and auth failures (sticky for the run); known-invalid credentials never become rungs
subsystem: loop
sources: [internal/ladder/ladder.go, internal/ladder/limit.go, internal/ladder/acp.go, internal/cli/rotation.go, internal/loop/rotation.go, internal/loop/ratelimit.go, internal/loop/loop.go, internal/loop/streamjson_providers.go, internal/acpctl/control.go, internal/agent/agent.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/grok.go, internal/agent/ratelimit.go, internal/agent/role_health.go, internal/agent/testdata/login-failures/README.md, internal/box/auth.go, internal/box/profiles.go, docs/agents.md, docs/loop.md]
updated: 2026-12-18
---
A loop's rotation starts from credential presence and then applies
`box.ProfileCredentialReady`. A canonical record that its adapter's `NativeCredentials().Inspect`
does not call ready is omitted before the provider launches, and so is an account
whose grant the provider refused at an earlier renewal (its recorded refusal); ready or refreshable
records remain eligible. Env-backed credentials retain presence behavior because co:op cannot
safely prove them dead. `coop credentials` uses the same
predicate, so a credential it flags `Sign in again` cannot simultaneously become a rotation rung,
and an empty ladder's repair advice classifies its accounts with the same `box.ProfileSignIn`.
See [[credential-presence-is-adapter-declared]] and [[sign-in-again-is-actionable]].

Two triggers advance the rotation, and their lifetimes differ — don't reach for one map to hold
both:
- **rate limit** → `limited map[string]time.Time`, time-keyed and self-healing. `ClearExpired`
  drops the mark once the reset passes, so a cooled rung comes straight back around.
- **auth failure** → `authFailed map[string]bool`, **sticky for the whole run**. Nothing revives a
  logged-out account but a human re-login, and the box mounts credentials at *launch*, so a
  re-login mid-run is not picked up until the loop restarts. Stickiness is also what bounds the
  policy: at most one rotation per rung, so it cannot spin.

`selectTarget` and `AdvanceOnTimeout` both filter through `free`/`live`, so a rate-limit or timeout
rotation can never wander back onto an auth-dead rung. When every rung has failed auth the loop
stops and names all of them — restoring only the last one tried would hit the same wall on the next.
A single-rung run still fails fast, exactly as before.

**The trap:** an auth failure only reaches this path if the provider adapter's `AuthSignals` match
the CLI's actual wording. `agent.AuthenticationFailure` anchors each signal at line start (exact, or
`signal:`/`signal.`, or inside an `error:`/`fatal:`/JSON line) — deliberately, so ordinary prose
mentioning a signal isn't a terminal failure. The loop and ACP notice gate share that classifier;
ACP terminal recovery separately requires its structured error shape. The cost is that a provider
rewords its message and the loop failure silently downgrades to a generic `process_failure`, which
burns the whole retry budget on a rung no retry can fix. That is exactly how an expired claude token
("Failed to authenticate: OAuth session expired and could not be refreshed", matched by none of the
then-current signals) killed a 133-task overnight run while a signed-in second account sat idle in
the same rotation. When a provider's auth wording changes, the signal list is the thing to update —
from evidence: `internal/agent/testdata/login-failures/` holds each pinned client's real refusal (no
login, a rejected key) in the structured mode co:op runs it, and `TestPinnedClientsRefusedLoginsAreAuthenticationFailures`
replays them through the real decoders. On 2026-09-19 three of four clients' refusals fell through
(for example claude "Not logged in · Please run /login" and codex "unexpected status 401
Unauthorized: …"). Antigravity's rejected key is `antigravity-rejected-key` in the same testdata. The role wrappers read the same signals (see
[[provider-consult-e2e]]), so one list serves the loop and both wrappers.
Codex (captured on 0.159.2) also refuses native workspace discovery with
`workspace routing discovery unauthorized (401)`. Match that exact terminal phrase; quoted
assistant narration still is not a refusal. Role wrappers regexp-escape literal signals,
including parentheses, while preserving their error-line anchors and shell-quoting restrictions.

**Limit evidence is per surface, so a provider's structured limit must reach each one.** ACP
sessions (the editor control and the sessions API) rotate on `ladder.ACPErrorLimitHint`: shared
prose on the error's top-level message, plus the lead adapter's own `ACPRateLimitSignals` matched
on any key/value leaf, numbers included. A failed loop attempt rotates only on the anchored lines
`DetectIterationLimit` accepts, and a stream decoder passes errors through as escaped JSON — so a
decoder that sees a structured limit says so as one `rate limit exceeded` diagnostic line (Claude's
terminal limit, Grok's 402). Role wrappers grep `wrapperLimitMarkers` through
`ShellRateLimitDetector`, whose `LC_ALL=C grep -E` is rendered from the same pattern strings
`WrapperRateLimited` compiles (POSIX ERE that Go also accepts, quote-escaped for the shell); a
hand-kept shell copy once dropped the `'`, so a role read `{'status': 429}` as an ordinary failure.
Grok, captured on 1.0.25 by replaying each status at it (the pin is now 1.0.77): a 402
("run out of credits") is a structured `http_status: 402` on every surface, the one marker Grok
declares; a 429 is ACP error -32003 whose message `Rate limited` the shared prose check reads, but
headless it is only the server's own text — it rotates while that text says "too many requests", and
nothing structured backs it. A 401 carries `http_status: 401` and is an auth failure, never a limit:
Grok's prose `AuthSignals` never match its "Auth recovery succeeded but … rejected (401)" payload, so
the loop decoder says `authentication required`, the ACP auth check reads a structured
`http_status` 401, and both role wrappers read it from the client's stdout event through
`grok_errors`.

## Changelog
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI; the refusal example names the antigravity capture
  in internal/agent/testdata/login-failures.
- 2026-11-17 — dated the client-version observations as captures and named the current pins (audit K3-5; checked the pins in internal/agent/codex.go, grok.go, claude.go).
- 2026-11-17 — readiness is the canonical record's `NativeCredentials().Inspect`; the removed
  `StoredCredentialStatus` classes no longer exist (audit AG-5).
- 2026-11-03 — a provider-refused grant is recorded and leaves the rotation before launch; the
  empty-ladder repair classifies with `box.ProfileSignIn`, so a refused canonical account is named
  for re-login instead of dropped from a fan-out's advice. `profileIssue` (below) is gone.
- 2026-10-17 — the credentials listing's label is `Sign in again` now (`profileIssue` in
  internal/cli/profiles.go), and the linked card is renamed sign-in-again-is-actionable.
- 2026-10-15 — the wrappers' `grep -E` now renders from the Go pattern strings; its hand-kept copy
  lacked the single quote. The parity test holds shell and Go to one expected verdict per case.
- 2026-10-01 — a real closed-native-login recovery test retried Codex's rejected first account.
  Captured its workspace-routing terminal refusal and reproduced process_failure offline.
  Added the exact adapter signal and literal-regexp wrapper rendering; no decoder/rotation
  changes. The regression covers terminal refusal, wrapper parity and assistant-prose denial.
- 2026-09-19 — pinned-client refusal captures + signals for claude/codex/gemini; wrappers share them
- 2026-09-19 — Grok's structured 401 now reaches the auth trigger on the loop, ACP and consult paths
- 2026-09-18 — added the per-surface limit evidence and the pinned Grok client's captured quota
  shapes; Grok declares its 402 ACP signal, and its loop decoder and role wrappers rotate on it
- 2026-08-17 — changed rung membership to exclude adapter-inspectable re-login credentials before
  launch; moved provider prose matching behind the shared adapter-owned classifier used by loop and
  ACP notices; re-verified env/opaque fallbacks and replaced marker-only process fixtures
- 2026-08-09 — re-verified; the CURSOR (both maps, `free`/`live`, `selectTarget`,
  `AdvanceOnTimeout`, `OnAuthFailure`) is now `internal/ladder` — a pure leaf the loop, the ACP
  control, and the sessions API share. Rung MEMBERSHIP is unchanged and still cli's:
  `expandLadder` → `accountsFor` → `box.ProfileAuthed`, as is `iterationAuthentication`, so both
  traps below read exactly as before.
- 2026-07-31 — created: auth failures now rotate instead of stopping the loop; documents the two trigger lifetimes, presence-vs-validity rung membership, and the AuthSignals wording trap.
- 2026-08-10 — sources repointed for the loop-engine extraction: rotation is now SPLIT — ladder
  EXPANSION (`expandLadder`/`accountsFor`/`buildRotation`, the credential-presence half this card
  opens with) stays in `internal/cli/rotation.go`, while APPLYING a target and rotating on a limit
  (`applyTarget`/`rotateOnLimit`) moved to `internal/loop/rotation.go`. Advance triggers unchanged.
- 2026-10-05 — the README's detail moved to docs/agents.md, docs/loop.md (task 2026-10-05-rewrite-the-readme-and-markdown-docs-in-the-webs); sources follow it.
