---
name: session-awaiting-validation-runtime-cleanup
description: every started turn retains its exact runtime receipt through teardown; awaiting-validation owns durable candidate authority but no live provider runtime
subsystem: sessions
sources: [internal/session/store.go, internal/sessionsvc/acp.go, internal/sessionsvc/service.go, internal/sessionsvc/cancellation_settlement_test.go, internal/forkspace/generation.go, internal/forkspace/reservation.go]
updated: 2026-11-29
---

# Awaiting validation is durable authority, not runtime authority

A schema-valid semantic candidate stays `awaiting_validation` with the session activity `running`
and its turn active. That deliberately blocks the FIFO until the caller accepts or rejects the exact
digest. It does not authorize the ACP child, run-labeled container, projected credentials, or
services to remain alive.

The ACP runner stages the candidate before deferred teardown. Once staging succeeds, a teardown
error is a warning: it cannot hide or fail the durable candidate. Startup lists
`starting`/`running`/`awaiting_validation` turns and reaps their exact runtime before serving;
reconciliation still terminalizes only interrupted `starting`/`running` turns. The bounded idle
runtime janitor retries awaiting-candidate cleanup under the per-session runtime lock and records a
successful proof against session revision/update plus turn/digest. Acceptance, rejection,
cancellation, or replacement therefore invalidates the proof naturally.

Acceptance, rejection, and awaiting-turn cancellation take the same runtime lock and require an
exact successful reap (or that matching proof) before changing durable state. A cleanup failure
leaves the candidate awaiting and terminally fails that idempotent operation; after runtime
recovery the caller rereads the candidate and submits its still-current decision with a fresh key.

Successful accept/reject operations wake the session FIFO after releasing runtime and operation
locks, including successful receipt replay. The candidate worker may already have exited, so its
old drain loop is not a wakeup guarantee. When MaxTurns is reached, final rejection exhausts queued
turns and their inputs, queue counters and session budget in the same transaction as the failed
turn before scheduling.

Input attachments remain durable while a candidate awaits validation or the same logical turn
repairs a rejection. Successful semantic acceptance deletes only that turn's input rows in the
completion transaction, just like ordinary completion; candidate outputs and validation receipts
remain available after reopen and acceptance replay. Runtime teardown never owns this cleanup.

Cleanup is host-runtime work only. It must not call the validation operation, change the candidate,
publish the assistant message, alter usage/cost or artifacts, or clear the native session binding.

Schema v15 stores `turns.runtime_run_id` before an ordinary or borrowed-warm child starts. The
receipt survives terminal success and candidate staging until exact process/box cleanup succeeds;
the terminal turn therefore remains discoverable by cleanup even though it has left the ordinary
running-turn query. A cleanup failure is warned and retained—it never rewrites a successful answer
or semantic candidate into provider failure. Cleanup clears only the same exact runtime ID, so a
replacement child cannot lose its ownership evidence.

Recording that receipt is startup work and uses the active turn's context. It must not use
the shorter best-effort cleanup deadline: ordinary SQLite contention can outlast two seconds
before any provider starts. Cancellation or an ownership conflict refuses launch; the same
compare-and-swap still guards both cold and borrowed-warm runtimes.

A generationless bound session from an older schema is not enough authority to clean anything.
Startup may adopt it only when the current generation already has an exact remote-session
reservation for that session ID, proving a partial upgrade rather than path reuse. Without that
proof the session is quarantined: interrupted-turn reconciliation and ordinary workspace-dependent
cleanup exclude it, workers do not run it, and workspace/destructive APIs fail before touching the
fork. A separate janitor pass may prove only exact session-owned run labels and private projected
credentials; that releases runtime capacity, not workspace authority. Read-only durable session and
turn history remains available for manual recovery.

Active and warm children share the service's four runtime permits. Cleanup errors retain a permit
even when the answer succeeds. A failed host-process stop retains its process identity separately
from the warm pool; successful Docker cleanup cannot release it. Preparation invalidates the idle
cleanup stamp before starting, including failed attempts. Warm expiry/eviction and subsequent
turn admission share the session lock. Quarantined history, even record-only retirement, is not
proof that old runtime resources stopped; capacity stays busy until the separate narrow runtime
proof succeeds. Provider-native private history remains intact, and every restart repeats proof.

A never-used read-only warm session whose exact foreign execution cannot be reaped may be
quarantined under final-admission synchronization. Its current store reservation, fork generation,
workspace, warm source and role must agree; any turns, mixed activity or uncertain evidence keeps
it held. Quarantine denies reuse and ordinary workspace/discard operations. The execution record
and workspace remain protected: successful exact session-run cleanup releases capacity without
claiming the foreign supervisor dead. A fresh session replaces the unused prepared one.

Warm idle time starts when the completed or prepared child is parked, not before startup or its
preceding turn. The projection contains public selectors, not a portable grant. Canonical broker
renewal continues while parked; short lease expiry and revocation independently stop protected
traffic. Startup readiness retains its existing bounded admission horizon.

Native-session binding and prompt send intent use that same active-turn budget. Once a
prompt write succeeds, its sent receipt uses the detached ten-second completion budget:
caller cancellation cannot erase evidence of delivery. If the sent receipt remains uncertain,
the durable intent survives and restart interrupts the turn rather than queuing it again.

The sent-checkpoint contention regression calls that checkpoint directly. Prompt-log recording
has its own two-second budget before the checkpoint, so a whole-turn three-second delay alone
cannot detect a two-second sent-receipt timeout. Keep the external SQLite writer below its
five-second busy timeout; matching that boundary made the fixture fail on Linux. Whole-turn
cancellation coverage separately proves that a cancelled caller still retains the sent receipt.

Caller cancellation can stop waiting before teardown finishes. Its exact operation stays
`uncertain` until the cleanup owner calls `CompleteTurnCancellation`, which can settle that same
request without changing its hash. Ordinary `CancelTurn` calls cannot turn an uncertain receipt
into success. A terminal turn alone is insufficient proof: the service also checks retained
cleanup ownership and unsettled usage, including cleanup failures nested in joined errors.
Successful settlement clears the earlier uncertainty diagnostic. A natural completion remains
completed while the cancellation receipt records the observed terminal result.

The cancellation-settlement fake waits for the accepted cancel request before it finishes:
`ctx.Done()` also closes for an expired deadline, which can otherwise let `FailTurn` run before
cancellation admission. The recorded-cleanup path marks cleanup failure before the terminal
failure, matching the ACP runner's ordering.

A quarantined idle session may close after exact private-runtime proof under the session runtime
lock. The runner must support unproven-session cleanup; ordinary workspace cleanup is never a
fallback. The current revision, parked activity and empty active/queued turn set are required,
and the store rechecks revision and turns transactionally after proof. Closing retains quarantine,
workspace, services and history. Replaying a saved successful close reads its immutable receipt
before validating the workspace's later identity; a fresh key cannot close a terminal session.

## Changelog

- 2026-11-29 — added deadline cases to cancellation-settlement coverage and matched cleanup recording before terminal failure.
- 2026-11-04 — preserved unused foreign warm receipts after container restarts while fencing reuse; exact runtime proof releases capacity, and busy/crossed/mixed evidence stays held.
- 2026-10-29 — separated quarantined close from workspace authority and preserved closed receipt replay after later workspace loss; covered missing/failed proof, stale state, queued turns and racing admission.
- 2026-10-28 — tied uncertain cancellation settlement to completed runtime/usage cleanup; verified delayed teardown, caller cancellation, natural completion, and retained cleanup failures.
- 2026-10-28 — isolated the delivered-receipt checkpoint's regression from prompt-log timing;
  three-second contention still fails the old two-second budget without racing SQLite's busy timeout.
- 2026-10-28 — extended startup custody to native binding and send intent, and detached
  post-send receipt persistence. Real single-connection contention failed all three checks
  with the previous two-second cleanup deadline; restart tests retain uncertain intent.
- 2026-10-20 — runtime binding now follows the live turn budget. External writer contention
  reproduced the two-second startup failure on cold and warm paths; cancellation and conflicting
  ownership retain the no-launch boundary.
- 2026-10-12 — removed the obsolete synthetic portable-credential cap that consumed warm idle
  time during startup/turns. Controlled delayed startup failed before the repair; real projection
  removal now proves idle cleanup instead of an auth file already absent at preparation.
- 2026-10-11 — generalized the verified workspace mutation fence to initial controller-task
  projection; both preparation and checkpoint restore refuse racing turn admission.
- 2026-09-30 — narrowed the quarantine capacity statement: exact run-label/private-credential
  proof can release capacity without adopting the workspace. Rechecked startup exclusions,
  runtime receipt retention and native-history preservation against service/runner sources.
- 2026-09-27 — added runtime capacity ownership and failure-path proof; reviewed active/warm,
  expiry, Prepare failure, surviving host process and retained quarantine paths.
- 2026-09-06 — a checkpoint restore holds the session runtime (`beginWorkspaceMutation`, `internal/sessionsvc/service.go`) from validation through the task binding and marks the session restoring; `SubmitTurn` refuses with `invalid_session_state` while the mark is set (no receipt journaled, same key retries), so a restore and a first turn never interleave.
- 2026-09-05 — semantic acceptance removes terminal input bytes while preserving repair input
  custody, candidate outputs and idempotent validation proof across database reopen.
- 2026-09-05 — verified semantic decision wakeups with exited/unwinding workers and replay;
  final rejection now preserves normal transactional MaxTurns exhaustion and queued-input cleanup.
- 2026-08-28 — made legacy generation adoption require an exact pre-existing session reservation;
  unproven sessions remain byte-stable and quarantined from runtime and workspace operations.
- 2026-08-28 — persisted exact ordinary and borrowed-warm runtime IDs through terminal transitions;
  successful answers remain successful while session cleanup retries the exact leftover runtime.
- 2026-08-26 — made candidate decisions themselves a cleanup barrier so an immediate accept,
  reject, or cancel cannot erase the janitor's only ownership signal or race a replacement worker.
- 2026-08-26 — created after closing the gap where a crash or teardown failure after candidate
  staging could leave a credential-bearing runtime outside both startup recovery and the parked
  session janitor.
