---
name: audit-findings-need-practical-impact
description: check what co:op already does and show the practical difference each recommendation would make
scope: agent-workflow
sources: [AGENTS.md]
check: none
updated: 2026-12-21
---

# Require a realistic actor, reachable path, and meaningful impact for audit work

When asked for ideas, check the implementation and tests for the workflow the user means.
For each recommendation, name what co:op already does, what would change and who benefits.
If another mode already does it, name that mode and explain the difference. Drop suggestions
that repeat an existing control. Distinguish code you read from behavior you tested.

Show what the agent controls, the reachable operation, and what additional access or protected
data it gains. Do not assume prior host/root compromise to justify sandbox repairs. A deliberate
repeatable attack is not dismissed because it would be an unlikely accident. Keep real secret
and data-loss boundaries.

Withdraw disproportionate prescriptions for harmless narrow-window cache races and attacks on
data the actor can already delete. Reuse existing admission, read and mutation helpers before
proposing immutable workspaces, locks across human prompts, or a new approval framework. Review
additional access, not ordinary source-code edits.

Stay on one claimed task until it is finished or genuinely blocked. Do not claim a batch of tasks
to create the appearance of progress. For defect fixes, implement common real paths first and do
not add machinery for rare, low-impact cases whose failure is harmless.

A failed test establishes a failed test. Preserve safe evidence and find its cause before
prescribing provider rewrites, concurrency redesigns, or claiming repository corruption. Expired
test credentials are a validation prerequisite. User-approved CLI acceptance remains scope even
when cosmetic; do not replace it with the reviewer's taste.

**Why:** the user asked to remove overengineering and unlikely low-impact findings after the
audit overstated several claims and proposed approving script contents.

**How to apply:** retain a per-finding keep/narrow/withdraw/merge record. Remove withdrawn
implementation checkboxes without marking them fixed. State source/reproduction boundaries.
Broader proposals still need approval; pruning a task is not permission to weaken runtime checks.
Compatibility is practical impact too: before recommending an internal-only service topology,
check common runtime dependencies such as SaaS APIs, OIDC keys, object storage, email and webhooks.

When delegating a review, name every lens the human requested in the reviewer brief, including
clean code, realistic simplicity, redundant tests, formatting, product behavior and docs/site when
those are requested. Track file inspection separately from completion of those lenses; a read file
or a correctness-only report does not make the requested review complete. Ask what can be deleted
as well as what must be added.

When the human scopes a batch to fixing existing behavior, treat that as a maintenance boundary:
repair current integrations and measured performance without adding new runtimes, products or
configuration frameworks. Reuse existing queue tasks instead of duplicating them. Record explicit
exclusions in affected tasks and park excluded runnable work through the task CLI; preserve
unrelated prior authorizations. Task authoring is not implementation, and a speedup claim needs
matched before/after evidence without skipped features, safety checks or incomplete cleanup.

When the human asks to review or adopt every finding, apply practical judgment to the complete
inventory. Give every finding an explicit source-backed disposition; groups need named members
and a shared reason. A small set of useful fixes is progress, not evidence that the rest were
reviewed. Keep generated candidates, executed checks, actual failures and unreviewed work
separate. Reconcile counts before claiming completion, and carry every justified fix through the
requested verification. Neither a low change count nor a large one establishes completeness.

## Changelog

- 2026-12-21 — The owner said “we already do it” after sandbox advice recommended existing
  protections. Checked AGENTS.md and the spec, work, investigate and review-board skills.
  All five support checking existing behavior. Extended that expectation to advice after
  verifying isolated forks, request brokers and runtime tests. Whether a suggestion adds
  anything useful requires review.

- 2026-10-28 — the user rejected selected-example adoption of Crapper, Dryer and Mutator findings.
  Swept the existing spec/work/review instructions, pragmatic-design and requested-outcome rules,
  and quality-tool notes. The workflow already requires full approved outcomes; this card now
  requires complete finding dispositions and separate candidate/execution accounting. The local
  audit inventory reconciles 1,842 complexity findings, 343 duplicate pairs and 60,726 generated
  mutation candidates. Practical judgment remains review-only (`check: none`).

- 2026-09-28 — the user corrected a Fable campaign that reported 94/111 co:op commits inspected
  without asking Fable to assess all six requested review lenses. Swept the earlier review prompts
  and coverage ledger: those reports are source evidence, not six-lens acceptance. Added one fixed
  brief and a separate per-lens ledger; the first explicit review reported all six lenses and found
  redundant tests to delete. This judgment remains review-only (`check: none`).

- 2026-09-15 — applied the maintenance-only correction while sweeping the current 15 todo tasks
  and two backlog items. Reused nine provider tasks and the existing Podman-removal task, parked
  the Apple-controls task, removed Apple live-qualification scope from Docker preflight, and
  added six source-mapped lifecycle performance tasks. No microVM task was present or added;
  unrelated eval, quota and credential work was retained. Scope and performance-evidence
  judgments remain review-only, so check stays none.

- 2026-09-14 — re-read AGENTS after the user corrected broad in-progress task claiming and
  speculative edge-case machinery. Added the one-active-task/common-real-path rule; the current
  task queue contract and boring-first creed already enforce it, with no sibling source change.

- 2026-09-13 — added the service-compatibility correction: a security fix must preserve common
  approved outbound dependencies rather than assuming every sidecar is a database or cache.

- 2026-09-12 — swept AGENTS.md's boring-first/root-cause/verification rules and the 43-ID audit.
  Withdrew S7/S14/S16/F11, merged duplicate test work and corrected overstated scan/session/loop
  claims in 2026-09-11-fix-defects-found-by-the-full-coop-feature-audit. Practical threat/impact
  judgment remains review-only; check is none.
