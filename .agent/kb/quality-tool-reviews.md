---
name: quality-tool-reviews
description: measured complexity, duplication and mutation findings need coverage and ownership context
subsystem: development
sources: [internal/loop/loop.go, internal/loop/review.go, internal/loop/telemetry.go, internal/tasks/registry_file.go, internal/ladder/limit.go, internal/ladder/limit_test.go, internal/ladder/ladder_test.go, internal/agent/credential_file.go, internal/box/account_renewal.go, internal/box/filtered_mounts.go, internal/testutil/nativedocker/fixture.go, internal/ui/tty_darwin.go, internal/ui/tty_linux.go]
updated: 2026-12-28
---

The October 2026 Crapper/Dryer/Mutator trial produced useful review inputs, not a new gate.
Trial revisions were Crapper `6fd92c4`, Dryer `66ff6d2` and Mutator `a5a0cb8`.
Its full evidence lives in the local archived task `2026-10-28-trial-crapper-dryer-and-mutator-on-coop`.
Use [[design-for-real-requirements]] when deciding what to change.

Go coverage from ordinary package tests misses separately built subprocesses and some dependent
package execution. Missing coverage does not establish dead code. Crapper also scans inactive
platform files unless given native `go list` inputs; keep source and coverage scopes explicit.
Its pinned grammar did not parse Go `new(value)` initializers in the docs generator, so check
parser diagnostics before relying on a report. Failed coverage tests remain failures even when
they produce useful counters.

Mutator's trial revision could not match Go import-path profile keys to absolute source paths:
it skipped every mutation and exited zero until the module prefix was normalized. Preserve raw
coverage and statement/hit identity when adapting paths. Inspect test diagnostics: compilation
failures and timeouts count as kills upstream. A Go `--- FAIL:` header also accompanies a panic;
the trial had 45 assertion-only kills, 2 assertion-plus-panic kills and 6 panic-only kills. Include relevant consumer tests; a package-only
survivor can already be guarded by a caller. Equivalent clamp mutations in `LimitWait` cannot
change observable behavior; realistic retry timing and classification mutants can.

Dryer normalizes values and names, so exact structural matches include unrelated getters and
platform ioctl implementations. The native-Docker fixture parser intentionally interprets emitted
flags independently of production `networkMountPlan`; sharing those would weaken the test oracle.
Credential renewal lives in native custody (`internal/box/account_renewal.go`) with provider-owned
parsing; the profile-folder renewal wrappers the review weighed were removed on 2026-11-05.

The adopted boundaries instead share actual policy: `readForkRegistryFile` owns bounded,
no-follow, single-link bytes while callers retain typed validation (it is `forkspace.ReadRecordIn`,
and the candidate, rebase and discard readers go through it too); `decodeRunRecords` owns the
telemetry readers' best-effort recovery and caps; `resolveReviewRotations` owns ordered fallback
construction. Inherited review stages share rotation pointers, including cooldown and advancement.
Current and resumed-cohort ladders are built before the loop's frozen network admission and move
together only at the existing cohort handoff. A lower complexity number alone is not a redesign.

The follow-up task `2026-10-28-review-every-recorded-quality-tool-finding` inventories all 1,842
complexity findings and 343 duplicate pairs with explicit retain/fix/already-fixed dispositions.
Generated mutation candidates are a different population: 60,726 candidates across 58 packages
are not 60,726 executed tests or surviving bugs. Retain exact per-site execution evidence and
remap recorded sites when source edits move their byte offsets; never reuse stale overlay hashes.

## Changelog
- 2026-12-28 — the telemetry readers share `decodeRunRecords`.
- 2026-11-27 — `readForkRegistryFile` became forkspace's record reader, and the three readers that
  carried their own copy of its checks (candidate state, rebase request, discard intent) use it
  (task 2026-11-27-task-registry-readers-report-a-file-replaced-or).
- 2026-11-05 — the profile-folder renewal wrappers (`lockCredentialRefresh` and the per-adapter renew helpers) are gone; the live suite renews through native custody.
- 2026-10-28 — extended review to the complete recorded inventory; adopted shared semantic policy, real behavioral repairs and missing boundary tests while retaining simple dispatch and independent oracles.
- 2026-10-28 — recorded the measured tool limitations and deliberate retain/share decisions;
  adopted real rate-limit regressions and the three shared policy boundaries, preserving
  independent oracles, provider ownership, frozen admission and inherited rotation state.
