---
name: requested-outcome-controls-stopping
description: full implementation requests continue past verified slices through the requested final acceptance criteria
scope: agent-workflow
sources: [AGENTS.md, .agent/skills/work/SKILL.md, .agent/skills/spec/SKILL.md, .agent/skills/sweep/SKILL.md, internal/scaffold/templates/skills/work/SKILL.md, internal/scaffold/templates/skills/spec/SKILL.md, internal/scaffold/templates/skills/sweep/SKILL.md]
check: none
updated: 2026-12-24
---

# Let the requested outcome control when work stops

When the human asks for a feature to be fully implemented and verified, keep working through its
approved acceptance criteria, including requested review, end-to-end tests, integration and docs.
A green internal slice is a progress checkpoint, not a final handoff. Do not silently convert
the request into a smaller delivery or describe unfinished acceptance criteria as optional next steps.

The task title, context and the human's requested outcome bound acceptance. Acceptance criteria may
sequence a first slice, but may not redefine that broader outcome as complete. If work is split into
children, keep the broad parent open until every child and its final verification are complete. A
completed child is not evidence that the umbrella is complete, and a later ledger with open required
checks is direct evidence that it is not.

An additive request during a full-queue campaign joins that outcome; it does not replace the queue's
stop condition. Finish the added request, then continue the remaining authorized tasks without a
final handoff. Only an explicit scope replacement or a genuine authority blocker changes that duty.

On a continuation, reconcile the latest user direction with the task's state, log, claim and current
worktree before deciding that someone else owns the assignment. A different or long-lived process ID
alone does not establish a separate worker: the claim may belong to this continuing campaign. When
the user explicitly confirms that ownership, resume the same task and reconcile its claim through
the lifecycle command; do not ask again for authority already supplied. This never authorizes taking
over a genuinely separate active task, stopping another worker, overwriting its changes, or ignoring
the single-writer rule. Coordinate those workers while continuing independent authorized work.

When a user asks for continuity across interruptions, record the next concrete action,
pending checks and current writer in the task. A tracker state or a scheduled retry
is not a reason to stop local work. On resumption, check for a live writer before
editing and continue the first actionable item, even if a different task is blocked.

A request to finish faster changes execution, not the approved scope or verification bar. Optimize
delegation, dependency ordering and feedback latency; do not substitute a smaller first release for
full implementation. Staged delivery is a sequencing tool, not permission to drop later stages.

**Why:** after an internal networking slice was verified but public integration and authenticated
qualification were unfinished, the human corrected: "You should not stop untill the full feature
is fully done".

**How to apply:** track the complete requested outcome in the task state. Gate each step and fix
red gates before proceeding. Continue into the next authorized step after green. Preserve scope
and authority boundaries: a genuine blocker requiring human input still warrants a concise question;
persistence never authorizes unrelated work, deployment, or destructive actions.

A deferred final gate and an unavailable release reviewer do not block local implementation.
Track the missing proof separately and continue work that can be checked independently.

When the owner requires existing workflows to keep working, a prototype that breaks one
fails acceptance. Try another design within the agreed scope and continue independent work.
Do not ask the owner to choose which part of the requirement to give up.

A blocker question must be answerable without reconstructing prior chat or decoding engineering
jargon. State the user-visible problem, why progress stopped, the available options and their
consequences, and the recommended choice with its reason. Explain what approval changes and what
safety, cost or permission boundaries stay unchanged. Never hand back only "approve A" or a
technical label. When two blocked tasks depend on the same choice, explain that dependency instead
of presenting duplicate questions as independent decisions. A dependent investigation is not fixed
merely because its prerequisite is approved or repaired.

The owner corrected an opaque blocker handoff on 2026-10-13: "List me reasons why tasks blocked
and options using simple language and show recommended one". The final answer must contain those
choices itself; a linked spec is supporting detail, not a substitute for an understandable question.

## Changelog

- 2026-12-24 — the owner reported another premature stop. Checked AGENTS.md and
  both copies of work, spec and sweep. None makes a retry a substitute for doing
  the work. A live writer and a stale claim still require different handling.

- 2026-12-23 — the owner asked why work stopped with authorized fixes still open. Checked
  AGENTS.md and both copies of work, spec and sweep. All seven support continuing after
  checkpoints. Matching an external dependency to the affected work requires review.

- 2026-12-23 — a Git prototype broke normal branch changes and the agent asked the owner
  to choose between two regressions. Checked AGENTS.md and both copies of work, spec and
  sweep. All seven sources allow continued implementation within existing authority.
  Deciding whether a prototype meets the requested behavior still needs review.
- 2026-10-13 — recorded the plain-language blocker correction. Swept all seven listed instruction
  sources: they already require explicit decisions and preserved authority, with no requirement
  to ask a bare letter-only question. Inspected both current blocked notes: one prerequisite and
  its dependent investigation were obscured by technical language; clarified their shared choice
  in the owner handoff. Comprehensibility and real dependencies remain review judgments, so check
  is none.
- 2026-10-08 — the owner corrected a premature handoff after an added website rename while three
  tasks remained: "I told to finish all tasks". Swept all seven listed instruction sources:
  they already preserve full requested outcomes and independent authority boundaries, 0 conflicting
  instructions. Clarified additive follow-ups here; a focused commit is a checkpoint, not permission
  to stop the campaign. This stopping judgment remains review-enforced (`check: none`).
- 2026-09-22 — after an audit continuation stopped on its own older process-bound claim, the human
  clarified "You are running the audit". Swept the six listed instruction sources and the embedded
  sweep copy: both sweep copies treated every in-progress task as a resumable prior attempt without
  reconciling current ownership. Clarified both; the other five sources need no change. Claim
  identity and current user authority require judgment, so no mechanical ownership shortcut added.
- 2026-09-15 — corrected a provider-credential task that kept a broad promise while narrowing
  acceptance to one Claude path, and an audit umbrella archived with two final ledger items open.
  Swept current completed tasks: newer checklists are structurally complete, while older unchecked
  boxes are legacy metadata and require scope/evidence review rather than automatic reopening.
- 2026-09-10 — tightened the wording of all four surfaces and re-synced both scaffold template
  copies, which a mid-task reset had left behind (`go test ./internal/scaffold` green again).
  Re-swept the six sources: 0 violations.
- 2026-09-09 — the operator clarified "shortest path to full implementation that is correct and
  tested". Swept all six source files; spec's unqualified instruction to move work to "later"
  could be misapplied after scope approval. Clarified both spec copies. Other four sources already
  preserve full completion. Task qualification/state now distinguish sequencing from completion.
- 2026-09-08 — swept the five source files; clarified AGENTS and both copies of work's premature handback language.
  Spec's pre-implementation approval and sweep's queue completion already have distinct legitimate
  stop conditions. The scaffold equality test caught the initially missed embedded skill; synced
  it and retained that regression gate. No further violations found. Whether a user outcome is
  met requires review.
