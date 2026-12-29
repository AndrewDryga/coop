---
name: batch-slow-gates-when-requested
description: validation matches the changed surface; unrelated slow suites run only when the requested outcome needs them
scope: agent-workflow
sources: [AGENTS.md, internal/loop/prompts.go, .agent/loop.yaml, .agent/skills/work/SKILL.md, .agent/skills/sweep/SKILL.md, .agent/skills/review-board/SKILL.md, Makefile]
check: none
updated: 2026-12-29
---

# Match validation to the changed surface and honor focused verification requests

Run the smallest check that can actually fail because of the files changed. Do not run a broad
behavioral or provider matrix for prose or metadata it cannot exercise:

- `.agent/kb/**` or `.agent/kb/rules/**` only → `make rules-check`;
- local `.agent/tasks/**` only → `coop tasks lint --tasks .agent/tasks`;
- generated docs only → the owning docs check;
- executable source → focused tests and `make check-local SCOPE=<owner>` while iterating,
  then broad free proof once on the completed candidate; shared/build/workflow or unknown
  inputs fall back to broad checks. In `coop loop` the completed candidate is the run: a task's
  worker stops at `make check-local`, and the final review sends the last task back once for
  `make check` (`.agent/loop.yaml`).

A copied task-template line saying `make check` does not override this rule. Correct the task to
name the relevant validation instead of spending time on unrelated tests. Run the full gate for a
rules-only or docs-only change only when that change also alters the gate itself, executable source,
or a broader requested outcome explicitly requires the full repository result.

By default, run focused behavioral tests
and quick compile/static checks after each slice. At final qualification, run the smallest native
or slow checks that prove the changed boundaries; do not run unrelated provider matrices merely
because they exist. Prose-only work uses its actual docs/rules checks. Keep product CI and
required safety proof; the scoped local default is not permission to omit them or call an
unrun check green. Live-provider evidence is optional, never release permission.

An explicit instruction to stop review agents or broad reviews also controls execution: stop those
workers and repair the demonstrated failures directly. Do not schedule another board or multi-role
review under a different name. Existing product CI and missing publication authority stay explicit.

Source review does not require a green slow gate. Review the implementation while checks run,
or with their failures and missing evidence explicitly recorded. A failure may block readiness;
it does not make review useless or require the human to perform qualification before review.

For a new feature, prove its changed boundaries and concrete failure paths. Do not grow that into
certifying every mode of an upstream client, a multi-day soak, or a production migration exercise
unless the requested deliverable or a demonstrated risk requires that evidence. Unshipped internal
designs need no compatibility layer; actual pre-existing user data still needs safe handling.
Separate implementation readiness, upstream client-release qualification, and real-data activation.
Reuse evidence for unchanged inputs and rerun the smallest affected checks after a fix. Do not turn
unknown upstream behavior unrelated to the feature into an ever-expanding acceptance requirement.

Keep a durable final-verification ledger before closing the first affected task. Record
each task/commit, its focused evidence and its still-required slow or native checks.
Task closure while batching means the reviewed slice is finished, not that
deferred verification passed. The overall requested outcome remains open until final
qualification passes; failures still need repair and relevant rechecks.

**Why:** the user corrected repeated whole-repository gate runs during a sweep — "skip all slow
gates to the final check after all tasks are closed" — and later made the same boundary explicit
for defect iteration: "do not run very long tests in the coop itself ... we want to iterate quickly".

On 2026-09-15 a KB-only rule edit unnecessarily started the complete provider, loop, fork, and
package matrices because its generated task text named `make check`. The user corrected this
directly: do not run lengthy tests when the edited files cannot affect them.

On 2026-09-27 a cleanup repeatedly reran both repositories' full gates after narrow deletions and
comment/test-fixture corrections. The user corrected the same mistake directly: "you do not need
to run long running tests for things your changes could not affect allowing us to move faster."
For cleanup batches, list the changed boundaries first, run their owning tests and structural
checks, and add a slow suite only when those files can affect the behavior it proves.

Follow [[static-bounded-supervision]] for logs and [[requested-outcome-controls-stopping]]
for the final stop condition. Batching never supplies missing access, review or destructive
operation approval. CI stays Make-owned and preserves its complete free acceptance checks;
do not change runtime acceptance to speed supervision.

## Changelog
- 2026-12-29 — The owner asked for parallel work and fewer slow checks during
  release review. Overlap independent investigation, focused checks and builds.
  Keep checkout writes serialized. Reuse the batch result and repeat affected
  checks for late changes. Checked the workflow, loop and gate instructions.
- 2026-11-28 — the owner asked loops to run the full gate once per run, not per task: every task
  in a long run spent 30-40 minutes on `make check` in its box. Workers stop at
  `make check-local`; the final review asks the last task for `make check` once.
- 2026-11-07 — loop worker prompts follow this rule: a task runs the checks its project requires
  ("run the gate, then commit" and "Run the final gate" made every small task run the full gate);
  a broad gate a project defers to final signoff is run by the reopened latest task, which may
  finish with no new commit. Sibling sweep: this repo's loop.yaml, AGENTS.md, the scaffold AGENTS
  template and loop.yaml, and the work/sweep skills already said so; no other contradiction found.
- 2026-10-14 — user approved scoped iteration as the default, proportional review and one broad
  proof on the final executable candidate. Swept AGENTS, project gate, task template and
  work/spec/sweep/review/release skills. Preserved broad fork landing and explicit pending-proof
  ledger; routine two-file edits no longer require another plan approval or heavyweight board.
- 2026-10-08 — owner corrected multi-day validation blocking review of two new features. Swept
  AGENTS.md, work/sweep/review-board skills, Makefile and both active task plans. Removed three
  gate-before-review/each-step blanket constraints and superseded the auth plan's exhaustive
  pre-implementation certification requirement. Existing CI, known safety failures, retained
  histories and truthful gate results remain required; scope relevance remains a review judgment.
- 2026-10-01 — recorded the explicit correction against repeated review-agent and unrelated-test
  scheduling. Stopped both active advisors; swept the current release repair plan and supervisor:
  only exact failing receipt, restricted-launch, pinned-summary and Gemini-smoke checks are run.
  The strict client-qualification blocker remains visible; no CI acceptance was weakened.
- 2026-09-27 — recorded the cleanup-specific correction above. Swept the active cleanup plan and
  four queued cleanup tasks: their copied blanket canonical-gate requirements are being replaced
  by impact-scoped verification; the final ledger retains the already-run relevant provider and
  repository evidence without scheduling unrelated slow suites again. `check: none` remains honest
  because deciding which suites a diff can affect requires review.
- 2026-09-15 — required validation to match the changed surface and made KB/rule-only, task-only,
  docs-only, and executable-source examples explicit. Swept AGENTS.md plus the work and sweep skill
  references: their full-gate language remains correct for executable implementation work, but none
  requires unrelated provider matrices for a standalone rule card. The unnecessary broad gate was
  interrupted; `make rules-check` is the complete validation for this rules-only change.
- 2026-09-14 — extended the existing explicit batching exception from queue sweeps to a focused
  implementation/qualification loop. Re-read AGENTS, work/sweep skills and Makefile: the normal
  gate remains authoritative, while the user's explicit direction permits focused iteration and
  the smallest relevant final native proof; unrelated live provider matrices stay in the ledger.
- 2026-09-13 — swept AGENTS, work/sweep skills, Makefile and both linked workflow rules:
  six surfaces retain ordinary gating/final verification and need no default change.
  Recorded the explicit scheduling exception and durable deferred-proof obligation;
  whether the human authorized batching is a review judgment, so check is none.
