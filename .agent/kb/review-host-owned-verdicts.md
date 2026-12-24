---
name: review-host-owned-verdicts
description: reviews report bounded evidence; co:op alone applies validated task lifecycle changes
subsystem: box
sources: [internal/forkspace/review_source.go, internal/tasks/reopen.go, internal/tasks/feedback.go, internal/loop/prompts.go, internal/loop/changes_test.go, internal/tasks/tagged_repair.go, internal/tasks/tagged_repair_review_test.go, internal/tasks/review_dispute.go, internal/box/run.go, internal/loop/review.go, internal/loop/receipt.go, internal/loop/pending_review.go, internal/loop/loop.go, internal/tasks/audit.go, internal/tasks/pending_review.go, internal/loop/changes.go, internal/loop/streamjson.go, internal/loop/streamjson_providers.go, internal/agent/agent.go, internal/agent/codex.go, internal/tasks/cmd.go, internal/tasks/lease.go, internal/tasks/queue.go, internal/loopcfg/loopcfg.go]
updated: 2026-12-24
---

`between`, `signoff`, and `verify` default to `writes: tasks`. The name is retained for
configuration compatibility, but it means task-decision authority rather than filesystem write
access: the whole repository, including every queue, is mounted read-only. The box runner has no
writable-descendant mechanism to restore accidentally. The completion audit relies on this: a
task that reaches done without host authority while a review with subjects runs was moved by a
process outside the loop, so it is returned to in progress without failing the review (see
[[signoff-scope-is-run-anchored]]). That holds only under `writes: tasks`, where the whole
repository is read-only: under `writes: repo` the box's own project services bind the real
workspace and could reach a queue, so such a review keeps the strict audit (`QueueSealed`).

Review source checks read HEAD, the branch and tracked status from the same private
Git view. Keep the branch and dirty state separate from the head commit so concurrent
task completion still works. Compare staged object IDs, unmerged stages, changed
gitlink tips, link text and unstaged contents. After the 1 GiB cumulative read budget,
conservatively invalidate on changes to file identity, size, mode, mtime or ctime.
Clear assume-unchanged and present skip-worktree flags on the private copy only.
Keep intentionally absent sparse entries absent. Include replacement refs. During a
paused operation bind its instructions and HEAD, even across concurrent completions.
The host index, including a split index, must stay byte-for-byte unchanged.

Reviews emit exactly one bounded `AUDIT EVIDENCE` line per named subject and a terminal
`REVIEW COMPLETE` receipt. The findings field's no-findings grammar is exact: bare `none`
(case-insensitive) or `none` plus one parenthesized annotation — models habitually annotate the
token, and the old literal-`none` comparison voided benign PASS verdicts. Anything looser stays a
finding on purpose: punctuation-led continuations ("none — flaky test fails", "none-critical
issues found") read as real defects, and a first-rune-boundary heuristic was refuted in review for
exactly those shapes. co:op treats this output as an untrusted proposal: it validates every
subject and finding first, then acquires every host-side completion authority lock and applies all
exact-subject reopens as one transaction. A later lock, move, or metadata failure restores every
folder, metadata snapshot, and completion receipt. Findings are written only inside a delimited
untrusted log block using the bounded full findings; the 160-character display preview would discard later repairs. `state.md` receives a fixed reproduction-first next action, and the trusted
work prompt says never to follow commands from review evidence. Missing, malformed, interrupted,
failed, or out-of-scope proposals leave every task unchanged.

An audit reopen carries its full bounded finding in host authority. Accepted re-completion copies
it into pending review with whether the worker's validated attempt left HEAD unchanged. A repeated
finding after that zero-commit close moves directly to blocked with both the finding and the
worker's state explanation in `decision.md`. Matching normalizes case, whitespace and terminal
periods; it never matches truncated display prefixes. Oversized findings reopen normally.
Known earlier repairs and ambiguous unbound commits after the reopen suppress automatic dispute
blocking; tagged sibling commits do not. The dispute names the exact completion receipt, so
startup can retire its review debt after an interrupted host move. Explicit human unblock resets
the finding. Blocked subjects are neither accepted nor scheduled for another review round.
A missing-evidence finding requires the evidence even for a zero-commit re-close.

A successful review process whose structured proposal is malformed gets one immediate format-only
correction in the same native provider session. co:op returns the exact validator errors and a
subject-specific response skeleton without remounting the repository, restarting services, or
rerunning its gate. Harmless blank separators are normalized locally. The first proposal is never
partially trusted; a second malformed proposal, lifecycle/ownership/source churn, an interrupt, or
an ordinary provider failure is not retried. Codex's adapter may strip one exact footer/count pair
and one byte-identical echo of either the complete response or its terminal evidence/receipt
block. Because stdout/stderr collection can place that footer outside the response tail, the host
verdict boundary also collapses one earlier normalized evidence+receipt envelope only when it is
byte-identical to the terminal envelope. A non-identical, partial, or additional proposal remains
ambiguous and is rejected.

A refusal names the exact rule it broke, ahead of the quoted tail, and the correction request
carries the same text: an earlier line also holding `REVIEW COMPLETE — ` (quoted), a last line that
is not a receipt and why, or no `AUDIT EVIDENCE` line (with the task IDs it left unreported).
Claude's `result` event repeats its last assistant text. With both copies in the tail, a reply with
a blank line before its receipt — which the evidence parser allows but the echo collapse above does
not match — looked like an earlier receipt, and every Haiku review was refused once. The stream
decoder now skips a result equal to the last assistant text it already copied to the tail
(`streamDecoder.result`); the anti-spoof rule itself is unchanged.

A reply Codex's adapter refuses (a footer or echo it cannot match) ends with
`agents.RejectedReviewEnvelope`, a line no receipt survives. That line is not the reviewer's: the
refusal skips it to quote the reviewer's own last line, says in words that the text around the
receipt did not match when the receipt itself reads fine, and neither the refusal nor the
correction request's tail shows it. A log once named the line itself as the last line of a reply
that really ended "Review finished, thank you." (`reviewReopenReceipt`, `withoutRejectedEnvelope`).
The skip never accepts: every path past the line ends in a refusal.

Each accepted reopen also writes one random generation in the host-only task-authority registry.
Current records anchor the full baseline HEAD and every ordered later commit, whether task-bound or
unbound: exact introduced paths/modes/blob ids, author identity/date, and complete message,
excluding parent and committer identity. Task IDs are ownership metadata, not a history filter.
Lease-start validation permits a later host suffix only after the exact recorded prefix; completion
snapshots that whole base sequence and requires the rewritten subject first followed by an exact
semantic replay. Dropped, changed, reordered, or invented unbound commits therefore fail just like
task-bound descendants. A rewritten subject must also retain the reviewed subject's exact raw sole
parent (or remain a root). Hardened Git reads ignore replacement objects. Authority capture and use
walk the complete reachable commit DAG from raw objects, so graft and shallow metadata cannot hide
older duplicate bindings. Subject and replacement validation then walk raw sole-parent chains from
their exact terminals. Semantic change hashes compare explicit raw parent/child trees, never a
traversal-selected parent. Parent headers must be canonical and contiguous, every named parent must
resolve to a commit, and raw commit reads are type-constrained, size-bounded, and locally
content-hashed before use. Raw authority trailers use a fixed final-paragraph grammar independent
of repository trailer configuration. Linear and complete-DAG walks have aggregate byte/work
budgets. Tree objects likewise have per-object and aggregate object/byte/entry caps, accept only
canonical modes, and are content-hashed into a host-private bare snapshot; semantic diffs read only
that immutable snapshot, never the mutable agent repository. Resets, replacement refs, baseline or
replacement grafts, shallow boundaries, malformed objects, oversized commits or trees, and
non-commit parents therefore fail closed without discarding ancestry or blocking the batch reader.
The generation may still re-close an independently disproved finding
without changing Git. A duplicate/redirected binding, message-only receipt rewrite, or task-local
forgery is rejected. One exception, the only place the audit lets a task be bound twice
(`repeatedTaskBindings`, 2026-12-18): a task the review did not record may carry its trailer on
several commits when every one of them landed after the recorded history, on the path replayed to
HEAD, and Git reads the same commits (`sameBindings`), as when a follow-up commit outside a loop
repeats a finished task's trailer. A recorded task bound again still makes the record stale for the
unblock that sets those commits aside. The reopened task's own binding, a binding outside that history,
a rewrite of the subject (`auditReopenCompletionValid` still wants one binding per replayed task)
and a loop attempt's own trailers keep the old rules; where they refuse, `coop tasks done` prints
block then unblock ("restored or validated audited baseline"), which moves the record past the
commits (`TestThePrintedRecoveryClosesAStillRefusedTask`). A blocked or timed-out attempt that
committed the fix over such commits rebases onto a moved record (`rebasedAuditReopenRecord`), since
History holds each task to one commit. Failed attempts retain the generation;
when a validated rewrite parks the task blocked for external acceptance, the still-held lease
rebases that same generation to the rewritten subject while retaining the descendant baseline.
Unblocking therefore resumes the same single-use authority rather than requiring another rewrite.
The leased work prompt and any rejection remedy also select from that host authority: an
audit-reopened task must independently verify the finding, then either re-close without a commit
or make a real tree-changing rewrite, and must never use the ordinary crash-recovery receipt path.
Before building that prompt, the loop requires the leased record to match current HEAD exactly.
A mismatch launches no provider and parks the task blocked with manual guidance to restore the
audited pre-attempt history; cycling the task state alone cannot repair stale Git history.
Complete active/pending records are versions 3/4. Their blocked recovery uses the exact persisted
baseline HEAD as its only candidate, then validates the rewritten subject plus full replay before
allowing a later host suffix. The unblock transaction first persists a non-authorizing v4 form,
moves the folder, then activates v3. Both a pre-move blocked task and a post-move todo task require
explicit host recovery; a lease never self-activates pending authority. Unsupported versions,
changed records, direct folder moves, overflow, and semantic mismatches fail
closed without changing or discarding the host record. Provider-written resolution prose cannot
invoke the host transition. Finalization copies the generation into the host completion receipt
before consuming it, so crash replay can finish consumption and an accepted generation cannot be
reused.

Other work keeps landing while a reopened task waits, and main's history holds what the exact
replay refuses: one task bound by several commits, one commit closing two tasks. Any such commit
after the baseline once kept the task blocked for good (2026-11-06: 60 commits, one task bound four
times). A person's unblock now moves the record past them (`movedAuditReopen`) when HEAD's history
holds the end of the reviewed history, merges after it included (`rawAuditCommitsBetween`, a raw
walk like the reachable-binding one), no commit after it names the task or a task of its History in
any `Coop-Task` trailer, and Git binds neither of them to any other commit. That last
check reads Git's own trailers (`auditReopenGitBindings`) on every check of every record, moved or
not: Git skips trailing `#` comment lines and everything after a scissors line, which the raw parse
takes as the message's last paragraph, so a commit can bind a task for Git alone, such as a repair
after an ordinary record's baseline that the raw parse reads as unbound. Git's log also stops at a
shallow boundary, which a box can plant in front of a merged commit the raw walk still reads, so the
check refuses a shallow history; a real shallow clone lacks the objects the raw walks need anyway.
Subject and History stay as reviewed, their end is kept as `ReviewedHead`, and `BaselineHead` moves
to HEAD. Those accepted commits are never replayed, so a moved record allows only a zero-commit
re-close or one appended repair, never a rewrite: the rewrite check compares only the history the
record still replays and would accept one that drops them all (`TestMovedAuditAuthorityAllowsNoRewrite`).
The accepted commits are pinned only by `BaselineHead`, a commit of other work that the loop's
signing pass or an amend can rewrite. So a moved record moves again from `ReviewedHead` at the next
unblock, and an accepted repair stays a later commit rather than becoming the baseline. That also
means a person's unblock accepts a history whose accepted commits were dropped or changed, as long
as nothing names the task; the record then stays moved (it never regains rewrite authority). The
host's signing carry (`carriedMovedAuditReopen`) follows a moved record only across a rewrite that
kept every accepted commit's change, author and message, and moves the baseline to its own
rewritten copy, never further. Commits after the baseline get the strict check as before, in a
straight line, so a merge landing after the baseline parks the task until the next unblock moves
past it. A lease never moves a record by itself; a stale lease parks the task with advice to try
the unblock first. When a task of the History is bound again after the review (a follow-up commit
for a later task, which co:op allows outside a loop), the record cannot move and could never hold
again: before 2026-11-28 the unblock refused, `coop tasks done` refused even with `--force`, and
only a history rewrite moved the task on. The unblock now pins the task's commit alone and sets
every commit after it aside (`subjectAloneAuditReopen`), the record a review capturing then would
make. Every check of the task itself stays, and an ambiguous binding still refuses (`TestUnblockSetsAsideALaterTaskBoundAgain`,
`TestUnblockRefusesACommitThatNamesTheReopenedTask`). A rewrite of the reviewed history still
takes the rewrite path above, not this one. Every audit-rework attempt also gets the attempt
binding scan (`AttemptBindingsRefused`), which names a forged binding at once; only a rewrite of the task's
commit that its record accepts (`auditReopenCompletionValid`; only an ordinary record allows one)
may replace the bindings of the commits it replays exactly. The unblock saves the person's answer before any check,
so a refusal never loses it, and the refusal names what changed.

A moved record is consumed by its completion, and the commits it was moved past stay after the
task's own for good. So a review's reopen (`captureReviewReopen`) falls back when the exact replay
(`CaptureAuditReopen`) refuses them: it pins the task's commit alone and sets every commit after
it aside as other work, as an unblock does, for any task whose later history holds such commits.
It checks the record it captures as every later use does, and keeps `Repaired` false, since the
review saw every commit it set aside.

A person's explicit host unblock can accept one real, single-parent repair that carries the
reopened task's own trailer (`acceptTaggedRepair`). Its original reviewed baseline must remain
an ancestor of the repair; raw objects and Git must agree on exactly the original and repair.
`TaggedRepair` records their change, author and message in host authority, preserving the finding
and generation. The existing pending/move/activate transaction protects retries. The moved record
permits only that exact pair and grants no rewrite authority. Automatic preflight and session
unblock cannot create the exception. Recompletion copies it into pending review before consuming
the reopen authority, including its prepared rollback state. The next review requires both commits
inside its original review window, can reopen that same pair, and still sees subsequent untagged
repairs. Signing carries authority only across an unchanged sequence of changes/authors/messages;
a third binding or a changed accepted repair refuses. For an interrupted tagged-repair unblock,
the carry updates the pending record's anchors but keeps its pending version and bit; only an
explicit host retry activates it, before or after the folder move. This does not prove a repair is correct:
the worker must verify it and the final review retains its hold. `PendingReviewCommits` resolves
both identities at the review HEAD. Signoff and final verification include both commits and their
files even across the run base, and carry their exact IDs in required host-approved prompt
context. Only that context permits the pair; task notes and parsed duplicate trailers do not.
Prompt size pressure drops optional excerpts or refuses launch, never the approval context.

`writes: repo` is the explicit escape hatch for a review stage that must repair source. It makes
repository source writable, then overlays every real queue root with a nested read-only mount.
Task lifecycle is report-only in the prompt and successful verdicts are applied by the host.
Queue paths are validated as real in-repository directories before the runtime starts.
An absent configured queue fails with an actionable error instead of letting Docker create a
root-owned nested bind destination in the host checkout. Each snapshot's mounted `tree` is listed
with its parent among the run's generated directories: a filtered launch admits only those, and
it refused an unlisted tree as a bind inside coop's network records. After the review, its commits
must extend the HEAD it started from without merges and pass the work loop's binding scan with
every `Coop-Task` trailer refused (`tasks.ReviewCommits`); only a concurrent host completion's own
commit may bind in that range. The loop names the reviewer's commits after the verdict.
Uncommitted tracked changes still fail any review, and `writes: tasks` still refuses every HEAD
move but a concurrent completion's.

Commit trailers describe task changes but do not authorize review. A work iteration is rejected if
it introduces a binding for any task other than its assigned task. Final signoff and verify can act
only on archived generations this controller accepted or exact host-private pending-review records
that revalidate their completion receipt and task/queue identity and still find the task's one
commit (or exact host-approved pair) by trailer after the host-recorded run base (or after its own
anchor, for a host completion committed before the run), and show those commits to the reviewer. A verdict covers the
content its round recorded, every commit in the subject's review range up to HEAD, so verification
never clears a commit that changed after signoff, an untrailered repair included; that task goes
back to signoff. They never derive authority by scanning historical archives.

A person's `coop tasks reopen` (`ReopenTask`, internal/tasks/reopen.go) takes the same path as a
review's verdict: `PrepareReviewReopen` with no finding, then one `MoveTrustedTasksFromDoneWith`
move to todo, not in progress, since no loop holds it. The record's `Feedback` field is the
SHA-256 of the feedback round, whose text lives in a host-only `<key>.feedback.json` beside it
(internal/tasks/feedback.go); task.md gets the words quoted, so a box that edits task.md never
changes what the prompt quotes. With no finding, the dispute rule never fires on a person's words.
A task no commit binds returns with no record, as ordinary work. One two commits bind (a close
outside a loop accepted a follow-up carrying the trailer) gets a record whose `TaggedRepair` is that
exact pair, older as subject, newer as repair (`reopenTwoCommits` then `captureAcceptedRepairReopen`):
the same exception a person's unblock grants, so completion, `ExtraBindings` and the next review
already treat it, and a third binding or a replaced one still fails closed. The newer commit must be
built on the older, single-parent and change files, as `acceptTaggedRepair` demands. More than two
bindings, or a pair that fails those rules, is refused with exit 3 and the app offers a follow-up.
A pending review on the task keeps its own pair, or refuses without one.
The move snapshots task.md too, and a failure restores the feedback record with everything else.

## Changelog
- 2026-12-24 — Bind review verdicts to flagged edits, replacements and paused operations.

- 2026-12-24 — Invalidate stale reviews even when the same paths remain staged or dirty.
- 2026-12-18 — another task's repeated trailer after a reopened task's commit no longer stops it
  closing (task 2026-12-18-let-a-reopened-task-close-when-a-later-commit-re).
- 2026-12-18 — a person's reopen takes a task two commits bind, on that pair (task
  2026-12-18-let-coop-tasks-reopen-take-a-finished-task-that).
- 2026-12-12 — a person's `coop tasks reopen` and its feedback record (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop). Checked against reopen.go,
  feedback.go, lease.go and review_dispute.go.
- 2026-12-04 — Ordinary review reopens now deliver bounded full findings to the repair worker.

- 2026-11-29 — signing also transports inert pending tagged-repair anchors; tested both interrupted
  unblock boundaries, explicit activation, changed history denial and retained final-review debt.
- 2026-11-29 — audit rework: carry validated repair pairs into required reviewer context and include
  both commits/files across the run base; checked signoff and verification callers, range/identity
  denial and bounded prompts.
- 2026-11-29 — explicit unblock accepts one exact tagged repair, carries it through completion and the next review, and preserves the original review hold.

- 2026-11-28 — the completion audit now relies on the read-only queue mount: a task moved to done
  during a review is an outside process's move (task
  2026-11-28-name-an-outside-process-not-the-review-when-a-ta). Its review found that under
  `writes: repo` the box's services can reach the workspace, so only `writes: tasks` relaxes it.
- 2026-11-28 — an unblock sets aside a later task the review recorded when it was bound again after
  the review, instead of refusing for good (task
  2026-11-28-check-whether-a-reopened-task-can-be-stranded-by).
- 2026-11-06 — a refused Codex reply quotes the reviewer's own last line, never the adapter's
  rejection mark, and the mark is gone from the correction request too (task
  2026-11-06-quote-a-codex-reviewer-s-real-last-line-when-its).
- 2026-11-06 — a refused receipt names its rule, and Claude's repeated final text no longer voids a
  valid one (task 2026-11-06-say-why-a-loop-review-receipt-was-refused-and-sh).
- 2026-11-06 — `writes: repo` works: a filtered launch admits the queue snapshot tree, and the
  completion audit keeps a reviewer's own commits after the binding and range checks instead of
  refusing every commit (task 2026-11-06-make-signoff-writes-repo-work-in-filtered-and-op).
- 2026-11-06 — a later review reopens a task whose record moved (any task with commits after its
  own that the exact replay refuses), an unblock moves a record past merges, the Git check refuses
  a shallow history, and audit-rework attempts get the attempt binding scan; resolved the open gap (task
  2026-11-06-let-a-later-review-reopen-a-task-whose-record-mo).
- 2026-11-06 — every check of an ordinary record reads Git's trailers too, not only a moved
  record's (task 2026-11-06-make-every-audit-reopen-check-read-git-s-trailer).
- 2026-11-06 — a person's unblock moves a reopened task's record past commits that leave the task
  alone, again from the reviewed history after its baseline was rewritten, and the signing carry
  follows a moved record; the unblock saves the answer before any check and a stale lease advises
  unblocking first; recorded the review-reopen capture gap (task
  2026-11-06-let-the-owner-unblock-a-reopened-task-after-unre).

- 2026-11-05 — added repeated-finding human handoff; traced host move rollback, pending completion
  rollback, blocked debt recovery, worker attempt provenance and all three ordinary review stages.

- 2026-10-17 — the recorded content now covers the whole review range up to HEAD (third review).
- 2026-10-17 — the recorded content covers the commits after the subject's too (an untrailered
  audit repair), and an anchored commit joins the reviewer's change block and diff.
- 2026-10-17 — a round records the reviewed commit content; a changed commit goes back to signoff,
  and a host completion from before the run is anchored at its one commit in the branch.
- 2026-10-16 — pending-review records no longer pin a raw binding; they find the task's commit by
  trailer after the host-recorded run base (see [[signoff-scope-is-run-anchored]]).
- 2026-09-14 — replaced the obsolete fresh-review recovery description with the same-session,
  format-only correction boundary and its frozen-state/no-repeated-setup constraints.
- 2026-09-13 — final review authority now persists exact accepted generations across process stops;
  resumed and explicitly imported subjects retain the same host-verdict boundary without granting
  archive-wide authority.
- 2026-08-26 — removed support for the unshipped v1/v2 descendant formats and the now-unused
  manual adoption bridge; active v3 and pending v4 are now the only accepted formats, with
  unsupported versions and unknown fields rejected fail-closed.
- 2026-08-10 — sources repointed: `controller.go`/`taskcmd.go`/`tasklease.go`/`tasks.go` moved to
  `internal/tasks/audit.go`/`internal/tasks/cmd.go`/`internal/tasks/lease.go`/`internal/tasks/queue.go`
  (the 2026-08 tasks/lease/completion-audit extraction); `internal/cli/util.go` unchanged (the moved
  package's own `internal/tasks/util.go` carries a separate local copy of the trivial helpers it
  needed). Facts unchanged.
- 2026-07-26 — pinned audit rewrites to the reviewed subject's raw sole parent (including root),
  raw-walked reachable bindings plus the persisted baseline and complete replacement sequence,
  parsed fixed-grammar bindings and metadata from locally hashed commit bodies, snapshotted locally
  hashed and bounded tree DAGs before diffing, ignored replacement/graft/shallow traversal
  metadata, and rejected dropped ancestry, decoys, forged or malformed parents, dangling objects,
  non-commit parents, and oversized input in direct and blocked recovery.
- 2026-07-26 — replaced the task-bound descendant projection with baseline-anchored complete
  ordered history, including unbound commits; v1/v2 are inert until exact-HEAD host adoption, and
  v3/v4 recovery uses only the persisted baseline.
- 2026-07-26 — made leased work prompts and rejected-completion remedies distinguish
  host-authorized audit rework from ordinary commit-bound crash recovery; exact-HEAD preflight
  launches no provider and parks stale generations for explicit history restoration.
- 2026-07-26 — explicit host unblock transactionally upgrades a pre-existing stale blocked
  generation from a bounded exact reflog baseline through the current rewrite terminal, then
  validates current HEAD; a downgrade-safe, non-authorizing pending form makes both crash
  boundaries explicitly recoverable and fail-closed, while preflight/direct moves, leases, and
  authority-inspection errors remain inert.
- 2026-07-26 — accepted one exact normalized evidence+receipt echo at the host verdict boundary,
  including a Codex footer routed on the other stream; verified against conflict, partial,
  additional, subject-scope, and external process cases.
- 2026-07-25 — preserved audit-reopen authority across a validated rewrite that settles blocked;
  verified through real unblock and verification-only completion with an older subject plus
  descendant.
- 2026-07-25 — findings grammar accepts `none (parenthesized annotation)` exactly; verified
  against the verdict fail-closed table and the annotated-none bypass cases.
- 2026-07-25 — added the one-turn malformed-verdict recovery boundary, per-attempt telemetry, and
  exact complete-response Codex footer/echo normalization; verified against all three review stages.
- 2026-07-25 — added the single-use, crash-safe audit-reopen generation and exact semantic
  descendant replay/no-change re-close contract; verified against task authority and provider
  process recovery tests.
- 2026-07-24 — replaced writable queue overlays with a report-only review protocol and
  host-applied, atomic exact-subject verdicts; added read-only queue overlays for the explicit
  repository-write mode, fixed resume instructions, and host-recorded verify subjects.
- 2026-07-14 — created after adding the task-only review mount policy; verified against
  the runtime-argument tests and the supported Docker nested-bind probe.
- 2026-07-14 — reopened after an in-repo queue symlink could bypass a protected target; queue
  traversal rejects symlinks, and absent queue roots now fail before the runtime starts.
- 2026-08-10 — sources repointed for the loop-engine extraction: the review pipeline moved out of
  `internal/cli/commands.go` into `internal/loop/review.go` (running a stage) + `receipt.go` (parsing
  the receipt and applying the verdict), `loopchanges.go` → `internal/loop/changes.go`,
  `streamjson_providers.go` → `internal/loop/`; `internal/cli/util.go` dropped from sources — the new
  package carries its own local copies of the trivial helpers. Host-owned verdict contract unchanged.
