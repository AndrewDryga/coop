---
name: structured-output-is-runtime-enforced
description: "a structured-output schema is durable execution control, validated before completion, never prompt-only advice"
scope: architecture
sources: [internal/session/output_contract.go, internal/session/store.go, internal/session/operation_result.go, internal/sessionsvc/acp.go, internal/sessionsvc/service.go, internal/sessionsvc/http.go, docs/session-api.md]
check: "go test ./internal/sessionsvc -run 'TestStructuredResponsesDoNotRequireRedundantModelToolValidation|TestPublicTurnHidesItsCandidateAfterValidation|TestInvalidStructuredResultIsRepairedBeforeTheTurnCompletes|TestRepeatedInvalidStructuredResultNeverCompletes|TestSchemaValidSemanticResultWaitsForCallerAcceptance|TestRejectedSemanticResultRepromptsTheSameNativeTurn|TestSchemaRepairDoesNotSpendASemanticCandidateAttempt|TestSessionTurnRunnerPublishesSemanticCandidateWhenCleanupFails|TestSessionServiceStartupReapsAwaitingValidationRuntimeWithoutChangingCandidate|TestSessionServiceCandidateDecisionsReapRuntimeBeforeTransition|TestSessionServiceAwaitingCancelRequiresFreshKeyAfterCleanupFailure|TestSessionServiceDoesNotRestartRejectedCandidateWhenRuntimeReapFails'"
updated: 2026-12-18
---

# Enforce structured output at the runtime completion boundary

Persist the caller's exact JSON Schema on the turn, show it to the model, validate the final bytes
inside co:op, and retry a rejected candidate in the same native session. When the caller owns
semantic rules over frozen external state, keep a schema-valid result unpublished until the caller
accepts its exact digest. Never mark an invalid or unaccepted candidate complete or rely on a prompt
saying that the model should validate itself.

Do not require the model to write schema/candidate files or invoke a validator tool merely to
return structured output. Host validation is mandatory; model-side tool work is not its authority
and adds avoidable latency. Preserve tools needed for the actual task, exact schema/digest guidance,
and bounded correction feedback in both initial and repair prompts.
Explicitly distinguish redundant JSON Schema checks from mandatory caller-owned semantic
tools. Send the full bounded list of caller corrections on a semantic retry. The shorter
schema-error preview is for schema repair. Semantic repairs keep the logical turn's first start
timestamp. Per-attempt start events remain the detailed timeline, never reclassify execution as queue wait.

**Why:** Responder gave models its result schema and asked them to self-check, but malformed JSON
still completed in co:op and consumed Responder correction rounds. The operator's correction was:
"Model should ALWAYS validate output" and "co:op can validate and retry too, not letting model to
finish its turn unless it's valid."

**How to apply:** A structured caller submits a bounded `output_contract` with the exact schema
bytes and SHA-256 digest. Admission compiles it, the turn persists it, and the ACP runner checks it
before `CompleteTurn`. With `require_semantic_validation`, co:op stages an `awaiting_validation`
candidate, exposes its digest, and accepts or rejects only that digest through an idempotent
operation. Rejections are visible as events and resume the same logical/native turn. Semantic
review permits three schema-valid candidates; each semantic round has its own three-response schema
repair bound, so malformed JSON never spends a caller-review attempt. A restart preserves the
candidate and reaps its now-disposable provider runtime before serving. Teardown failures after
staging are retryable janitor work, never a validation decision. Acceptance returns a durable
receipt only after exact runtime cleanup succeeds; reject and cancel use the same barrier so a
durable transition never erases the last cleanup signal.

## Changelog
- 2026-12-04 — A fresh provider receives the task, prior candidate when available, and complete semantic feedback after failover. The prior answer remains private repair input.
- 2026-12-04 — the ACP repair prompt preserves the full bounded caller feedback. The schema-error preview had silently cut later semantic corrections before they reached the model.
- 2026-11-04 — `check:` follows the rename of TestPublicTurnHidesItsCandidateAfterValidation.
- 2026-10-14 — retired a copied receipt-filter test after the session-owned encoder/replay
  keeper failed a real filter mutation and passed restoration. This rule's service check
  retains the separate historical public-DTO filter; storage and HTTP owners remain intact.
- 2026-09-05 — narrowed schema advice to preserve mandatory caller tools and retained first
  start across semantic repair after a live run mislabeled 26 seconds as queue time.
- 2026-09-05 — removed mandatory file/jv instructions from both ACP prompt builders after a
  recorded Responder greeting took 136 seconds with millisecond queue waits. Host validation,
  bounded repair, semantic acceptance and cleanup are unchanged; prompt regression fails on the
  old instructions and the existing invalid-result and semantic lifecycle tests remain the gate.
- 2026-09-03 — accepted candidates now move their message into the published assistant field and
  clear the staging copy in the same transaction. Retry receipts and the public DTO expose
  candidate text only while the turn is actually `awaiting_validation`; the digest and validation
  receipt remain available for reconciliation.
- 2026-08-26 — separated durable candidate authority from provider-runtime ownership: startup and
  periodic recovery now reap awaiting-validation runtimes without changing the candidate, and a
  post-staging teardown failure no longer hides the published candidate.
- 2026-08-26 — added the public API guide to the rule's sources and corrected its stale 128/64 KiB
  limits plus the omitted contract shape, schema bound, digest, turn-body exception, and validation
  endpoint. Also gated the separate schema/semantic counters after review caught prose collapsing
  them into one budget. Runtime behavior was already enforced; the published caller contract had
  drifted.
- 2026-08-25 — extended the completion boundary to caller-owned semantic validation; swept the
  session store, ACP runner, HTTP DTO/route, restart state and cancellation path. Focused tests cover
  accept, stale digest, rejection/resume, exhaustion, HTTP delivery and same-native-session repair.
- 2026-08-21 — created after sweeping the session admission, persistence, HTTP, and ACP completion
  path. The one violation was prompt-only schema guidance; the durable contract and repair loop fix
  it. The focused tests failed against the old behavior before the fix and now cover persistence,
  repair, and bounded exhaustion.
