---
name: acp-scripted-e2e
description: ACP state machines are exhaustive in the scripted runtime; real adapters get an isolated conformance layer
subsystem: acp
sources: [Makefile, internal/acpproxy/proxy.go, internal/acpproxy/proxy_test.go, internal/acpproxy/scripted_matrix_e2e_test.go, internal/acpproxy/scripted_startup_e2e_test.go, internal/acpproxy/scripted_cancel_e2e_test.go, internal/acpproxy/e2e_test.go, internal/acpproxy/rpcclient_test.go, internal/acpproxy/testdata/acpfixture/main.go, internal/testutil/liveprovider/credentials.go, internal/testutil/liveprovider/contract.go, internal/testutil/liveprovider/copytree.go, internal/testutil/liveprovider/cleanup.go]
updated: 2026-12-05
---

`COOP_RUNTIME` lets process tests drive the built outer supervisor, inner re-exec, controller,
proxy, target resolution, and stdio while a semantic JSON fixture owns provider replies. The
scripted matrix covers every directed provider pair and deterministic model, limit, replay, and
failure orderings (`TestScriptedACPDirectedProviderSwitchMatrix` and
`TestScriptedACPProviderRateLimitAutoRecovery` in internal/acpproxy/scripted_matrix_e2e_test.go).
Run it with `make acp-scripted-e2e`; it does not require provider credentials (the target's own
help line in the Makefile says so).

The startup script passes a literal `["acp"]` argv, never an empty positional argument. It proves
automatic choice stays switchable and selected providers survive SIGHUP. Cancellation scripts
hold a real prompt in flight, observe its first event, send a `session/cancel` notification, and
require a cancelled prompt response followed by a successful turn for every provider.

`make acp-e2e` is the smaller installed-adapter contract. It shares the safe live-provider copier:
access-token-only auth artifacts, new `0600` inodes, an allowlist-only
process environment, and source-integrity checks around each ACP process. A bare target contributes
its marked default; an explicit account ladder contributes every named account. Preset prerequisites
come from the loaded lead ladder, so changing Frontier's fallback providers or pinned accounts cannot
leave the live gate stale. Frontier itself enters the disposable repo through a bounded transactional
copy that rejects links and special files. The disposable repo stays writable because ACP tool-call
and replay behavior is under test; no source repository or source credential home is mounted through
the shared no-follow isolation boundary. It proves live prompt/model/SIGHUP behavior and
all twelve directed cross-provider carries. Per-provider conformance uses no-target startup with
only that provider projected. Never induce real quota exhaustion there; provider fault injection belongs in
the scripted layer.
The live ACP layer refuses a scenario whose projected access token cannot outlive the suite or whose
credential is host-bound. Its temp root is removed on every setup failure as well as normal exit.
Real ACP stderr, wire frames, and provider error text are bounded but never emitted in test failures.
The live client rejects oversized frames, transcripts, or frame counts before JSON decoding and
reports only phase, error class, numeric RPC code, frame/byte counts, and truncation. Controlled
scripted fixtures keep their exact transcript assertions because they contain no user credentials.
`make acp-e2e` sets strict prerequisite mode, so missing, host-bound, or near-expiry credentials
fail rather than allowing all scenarios to skip successfully. A direct tagged `go test` remains a
permissive diagnostic. Every started process gets a unique `coop.live-test` label; teardown always
polls that label across running and stopped containers after normal exit, SIGTERM, or SIGKILL.
Teardown closes the editor's stdin, so the supervisor stops its own generations; only one that does
not exit gets its whole process group signalled (TERM, then KILL). The harness then sweeps the
`coop.live-test` label until it stays quiet, and only after that deletes the projected
credentials (`acpproxy/e2e_test.go`). The sweep limits writes after deletion but does not prove
there are none: production gives each `docker run` client and each generation its own process group,
so a client still starting a container after the quiet window is outside the group kill. The
scripted `TestScriptedACP*` suite has no build tag and runs with the ordinary unit and race tests;
`make live-process-control` only compiles the `acpe2e` package, so its live tests keep building.
The installed-adapter prompts remain opt-in.

ACP reserves `-32000` for authentication required. The proxy's restart, switch-pending and no-box
responses use `-32603` (internal error), preserving their recovery messages. The proxy tests pin
those codes, request IDs and newline framing, and preserve upstream authentication errors with
their data. Protocol tests do not prove how a particular editor renders the response.

Related: [[acp-replay-publication]], [[acp-target-commit]], [[acp-carry-echo]].

## Changelog
- 2026-12-05 — Gemini CLI removed; dropped the Gemini host-keychain clause (no adapter has one now).
- 2026-11-29 — documented operational error codes and the boundary between protocol and editor UI proof.
- 2026-11-17 — the scripted suite runs with the ordinary unit and race tests; live-process-control only compiles acpe2e (audit K1-7; checked the Makefile target and the build tags in internal/acpproxy).
- 2026-11-04 — dropped the sentence on the removed `cooplivetest` registry, control descriptor and
  credential revocation; the 2026-10-15 entry below records the removal.
- 2026-10-17 — named the two matrix tests and the `acp-scripted-e2e` Makefile target instead of line
  numbers (the Makefile one pointed at `provider-live-e2e-all` even when written); both tests
  re-verified in internal/acpproxy/scripted_matrix_e2e_test.go.
- 2026-10-15 — the live ACP harness lost its cooplivetest process registry, control descriptor and
  pre-signal credential revocation; teardown is a group kill, config deletion and label sweep.
- 2026-09-12 - literal automatic startup, cancellation/continue coverage, twelve directed live switches, and post-teardown credential deletion retry; verified new scripted tests and repeated Codex live cleanup
- 2026-08-10 - source path only: `internal/cli/acp_process_live.go` → `internal/acpctl/process_live.go`
  (the ACP control plane's move to `internal/acpctl`, mechanical rename, no behavior change)
- 2026-07-15 - bound process records to the external cleanup nonce, kept control across authenticated SIGHUP reloads, and denied registry overflow or unverifiable quiescence
- 2026-07-15 - made tagged ACP generation admission and process-first teardown authoritative before label cleanup
- 2026-07-15 - made the Make target strict, staged exact target/preset accounts, bounded preset copies, and added authoritative post-process label cleanup
- 2026-07-15 - bounded live ACP frames/transcripts/stderr and reduced failures to structural diagnostics
- 2026-07-15 - derived live preset prerequisites from the loaded lead ladder
- 2026-07-15 - narrowed ACP to access-token-only/default-account credentials and per-scenario gates
- 2026-07-15 - refused ACP runs whose copied OAuth credentials could rotate remote refresh state
- 2026-07-15 - moved live ACP credentials and process env onto the shared no-follow isolation layer
- 2026-07-15 - split test-boundary fact from replay, target, and carry contracts; verified matrix and live drivers
- 2026-07-14 - created after replacing manual Zed reproduction with the scripted runtime driver
