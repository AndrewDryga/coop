---
name: loop-completion-refusals-keep-work-moving
description: ordinary completion mistakes get immediate feedback and bounded safe repair without weakening task acceptance
scope: loop
sources: [internal/loop/loop.go, internal/loop/completion.go, internal/loop/prompts.go, internal/loop/wait_test.go, internal/loop/unconfirmed_completion_test.go, internal/taskmcp/tools.go, internal/tasks/completion_recovery.go, internal/tasks/completion_fingerprint.go, internal/tasks/checkout_snapshot.go, internal/tasks/completion_dependency_test.go, internal/tasks/completion_checklist.go, internal/tasks/cmd.go, internal/tasks/audit.go, internal/tasks/projection.go, internal/tasks/candidate.go, internal/tasks/pending_review.go, internal/tasks/pending_review_test.go, internal/cli/scripted_loop_completion_process_e2e_test.go]
check: "go test ./internal/tasks -run 'TestNoChangeCompletionDoesNotRefreshIndex|TestNoChangeCompletionAfterAcceptedDependency|TestUncommittedCompletionCanRetry|TestParkUncommittedCompletion|TestTrustedCompletionRequiresCurrentChecklist|TestIncompleteForkCompletionRefusesAcceptanceButCanResume|TestForkChecklistCheckedAgainAtPublicationAndLanding|TestPendingReviewKeepsEarlierDebtAcrossLaterTaskRework|TestCarryReopenedReviewsAcrossSiblingRework|TestPendingReviewResumesInterruptedReworkForItsSiblings|TestIncompleteChecklistNamesOpenItems|TestDoneRefusalShowsOpenItemsAndWhereToTickThem|TestDoneForceClosesAnUnfinishedChecklistAndRecordsIt|TestDoneForceNeedsATerminal|TestDoneForceKeepsEveryOtherRefusal|TestForcedCloseNoteWaitsForTheReceipt|TestDoneFromForkNeedsATerminal|TestDoneFromForkRefusesWithoutALandedCommit|TestNoChangeRefusalNamesTheChangedPaths'"
updated: 2026-12-28
---

# Recover ordinary completion mistakes without losing work or acceptance

An unattended loop is responsible for continuing across recoverable agent mistakes by default.
Return a completion refusal while the agent can still fix it, before moving the task to done.
Keep the post-exit host audit authoritative: feedback is not acceptance.

Completion requires a nonempty, fully checked current checklist. Check it before official
completion mutations, including captured fork acceptance and candidate landing; do not place the
guard on raw recovery moves or prevent an unfinished projection from resuming. Failed,
unavailable, and never-attempted required checks remain open. Recording pending verification is
not equivalent to passing it, including in proposed task acceptance. Checked boxes are a
structural prerequisite, not independent evidence that verification ran. A refusal names the open
items, and the host CLI also names the task.md that holds them, so the repair is obvious.
The one override is a person's `coop tasks done --force` at a terminal. It waives only the
checklist (a lease, fork ownership and audit authority still refuse), leaves the boxes as they
are, and appends a log.md note naming who forced it and what was open, after the receipt so the
note never outlives a failed close. Forcing an already-accepted task again adds no second note;
a plain repeat still refuses its open checklist and leaves the receipt alone. Without a terminal,
which is how agents run commands, --force is refused, and MCP and the loop use the strict
`CompleteTrustedTask`. An agent with a terminal tool is held only by its instructions, which
forbid the flag. The other person-only path, `coop tasks done --from-fork`, waives fork ownership
alone, and only for a stopped fork whose task's one `Coop-Task` commit is already on the branch;
the checklist and every other refusal still apply.

No-change completion and its one automatic repair share the first leased attempt's checkout
evidence for this queue/task in the controller run. Unchanged inherited work is allowed;
unfinished retries and waits never refresh that baseline over their own edits. A private commit
undone to follow the project's new commit starts a new baseline, and no no-change close is accepted
until those changes are committed again. Raw history must
have no binding to this task. When HEAD advances, every intervening commit must have a unique
other-task binding backed by a matching host completion receipt or this loop's exact accepted
commit. A box receipt or a done folder alone is insufficient. Refuse unbound, malformed,
duplicate, rewritten or non-ancestral history. Only successful host signing may carry an accepted
commit identity to a replacement with the same tree, author and message.

Compare actual checkout bytes, index flags, status records and existing permissions against the
original snapshot. New regular files must stay within `0644`/`0755`, reduced by umask; Git cannot
attest their exact creation mode, and newly added group-writable files conservatively refuse.
An accepted commit may consume inherited edits, but a changed committed path must finish clean
at the accepted tree; unchanged committed paths must retain their original state.
Inspect removed baseline paths directly, including tracked-but-ignored files Git no longer
lists. Refuse ambiguous remaining dirty overlaps, changed ignore rules (including case variants
on case-insensitive filesystems) or gitlinks, and changed
paths whose checkout bytes cannot be proved against raw blobs (such as CRLF/LFS conversions).
Disable optional Git index refreshes and do not run checkout filters to prove acceptance.
A refusal names the changed path, or the first three and a count, whether HEAD moved or not;
another session can edit the checkout during the attempt. A refused no-change outcome is reported,
in the loop's rejection or repair alert and in log.md, as that refusal, never as the missing
commit it never needed. The tool's refusal counts only while it is the worker's latest refused
terminal action: a later close refused before its claim was judged makes it stale.
A built-in worker that exits with its task still in progress gets its last refusal back in the
same session, at most twice. When that stops the loop, the stop and log.md name the cause and the
worker's last refused close with its reason (`terminalCorrectionStop`), never a bare stop. Every
loop stop of a task writes its cause to that task's log.md (`noteTaskStop`).
A task with its bound commit in its own private checkout but no confirmed completion is set aside:
it stays in progress, never lands or closes, the tasks that wait for it do not start, and the run
goes on to the others. A built-in worker that ends with no commit and no close leaves its task aside
the same way, but the third such task in a row stops the run (`maxIdleEnds`): then the worker, not
the task, is the likely cause. Audit rework, a resumed final review and a fork still stop the run.
Release the snapshot only after host acceptance, retaining the separate review base.
Park a repeated eligible refusal with an unanswered decision
and continue the remaining queue. A blocked task is unfinished, including in the final verdict.

Never advance the audit base over unbound code, hide dirty work from the next task, loosen task
ownership or raw-history checks, or accept failed/unrun required gates. An already-satisfied task
or an inconclusive investigation records an explicit no-change outcome with reason and evidence;
it never fabricates an empty commit or calls unfinished implementation complete. Human choices use
the existing blocked state. Audit rework retains its separate authority.
Remember a completion attempt even when its binding precheck passes: a later checklist refusal
must not disappear after provider exit. A safe stop for unfinished committed work includes the
current checklist count and required-check action, without claiming the task completed.

Final-review repair is cohort-aware. Rewriting one reopened subject must retain every sibling's
review debt; pending debt names tasks, not commits, so it survives the rewrite as is. A reopened
sibling's audit authority does record commits: carry it to the host-authorized replacement, letting
only the repaired task's own entry change and requiring every other recorded semantic entry to
remain unchanged. Do not reject the valid repair merely because that authorized entry changed, and
do not reset or silently clear the sibling's pending review.

On restart, explicit review-model selections in the current loop configuration replace the
stored models. Preserve the saved acceptance prompts, permissions, verification requirement,
and round limit; absent model selections still use the stored targets. A model change must not
discard pending review or silently resume an unwanted provider.

**Why:** on 2026-09-12 the human's overnight Emisar run stopped when an agent completed a permitted
log-only decision without a task-bound commit. “Run this command once and have agent work all
night” is a core product promise, not an optional recovery flag.

**How to apply:** use the assigned task's existing host lease and bounded recovery path, preserve
its evidence, and name the refusal, retry, or blocking action in readable terminal output. Test
same-session MCP repair, subprocess retry/parking/next-task progress, signoff and the blocked exit
code. The check above pins the conservative recovery boundary; the tagged scripted process suite
also runs in `make check` and proves continuation and both terminal modes.

## Changelog
- 2026-12-28 — a worker that ended with no commit and no close stopped the whole run; now it sets its
  task aside, up to two in a row. Pinned by TestAgentThatDoesNothingLeavesOnlyItsTaskAside (task
  2026-12-28-a-built-in-agent-that-ends-with-no-commit-and-no).
- 2026-12-28 — a task whose commit was moved onto the project's new commit gets a new baseline
  (task 2026-12-28-decide-whether-the-loop-resumes-a-task-stranded).
- 2026-12-28 — the owner chose to set an unconfirmed commit aside instead of stopping the run (task
  2026-12-28-decide-whether-a-commit-without-a-confirmed-comp), since it cannot leave its private
  checkout. Both stops that see it do so: the terminal-correction stop and the unconfirmed
  completion. Pinned by TestUnconfirmedCompletionIsSetAside.
- 2026-12-12 — the unconfirmed-completion stop now logs its cause, open checklist and next commands
  to log.md too, then pinned by TestUnconfirmedCompletionStopIsLogged (task
  2026-12-12-write-the-task-completion-was-not-confirmed-loop).
- 2026-12-12 — the terminal-correction stop named no cause and wrote nothing to log.md; it now
  names the correction's error and the worker's last refused close, bounded to one line, in both.
  Swept the loop's other task stops: the failed-attempts stop, the stop before the agent started
  and the binding rejection already name their cause and log it; the unconfirmed-completion stop
  names its checklist and logs nothing, left as is. Pinned by
  TestTerminalCorrectionStopNamesTheRefusedClose and TestLoopCompletionMCPRepair's correction-cap
  and unsupported-session cases (task 2026-12-11-say-why-the-loop-stopped-when-a-built-in-agent-s).
- 2026-12-11 — another session edited an untracked file while a worker closed its task as
  already satisfied; the refusal was right, but the loop said no commit bound the task and log.md
  got the missing-commit advice. Swept the no-change refusal sites: the tool's precheck and the
  post-exit recheck now keep the refusal, and the rejection report and `RestoreRejectedNoChange`
  name it, as does the repair alert; a tool refusal is reported only while it is the latest
  refused terminal action; both checkout branches name the changed paths. The
  terminal-correction stop, which a built-in worker reaches after a refused tool call, still
  names no cause. Pinned by
  TestNoChangeRefusalNamesTheChangedPaths and TestRejectedNoChangeCloseNamesTheChangedFile (task
  2026-12-11-say-which-file-changed-when-a-no-change-close-is).
- 2026-11-28 — a task waited for a prerequisite whose accepted commit supplied its work, then
  could not close without a fabricated commit. Swept MCP precheck, post-exit acceptance and retry:
  all use one raw-history and immutable-checkout proof. Added receipt/loop-identity, hidden-edit,
  permission, staged-rollback and deleted-file denials, plus real task-tool wait/resume coverage
  with and without host signing. The scripted case must fail when the old HEAD-equality guard
  is restored; accepted prerequisites never justify refreshing an unfinished task's baseline.
  Swept the ignore guard: uppercase and mixed-case names also refuse, since Git can read them
  as `.gitignore` on a case-insensitive filesystem and hide otherwise untracked worker edits.
- 2026-11-06 — named the second person-only path, `coop tasks done --from-fork`, and added its
  terminal and no-landed-commit refusals to the check (task
  2026-11-05-let-the-owner-complete-a-fork-held-task-whose-co).
- 2026-11-03 — the owner asked for a person's override: `coop tasks done --force` (task
  2026-11-03-let-a-person-force-close-a-task-with-open-checkl). Swept the completion boundaries:
  only the host CLI passes force (`completeTrustedTask` options), and only with a terminal; MCP
  `tasks_complete`, queued finalization, fork acceptance and landing keep the strict check. An
  independent review found the first draft let any host agent pass the flag and could leave or
  repeat the note around a failed close; both fixed and pinned by tests. AGENTS.md and the
  scaffold tell agents never to pass it, and the plain refusal does not mention it.
- 2026-11-03 — refusals say what is open, not only how much: `IncompleteChecklistError` carries the
  open labels, parsed beside `Item.Subtasks` (fork projections included), and the host CLI draws
  them with the task.md path and the retry command (task
  2026-11-03-name-the-open-checklist-items-when-coop-tasks-do). Swept every
  `RequireCompletedChecklist` caller: assigned and host MCP, host CLI, trusted and queued
  finalization, fork acceptance and landing, the loop safe stop. All get the labels from one parse.
- 2026-10-16 — pending review finds commits by trailer and keeps no commit IDs (task
  2026-10-15-find-a-task-s-commits-by-its-coop-task-trailer-i), so the sibling-debt half holds by
  construction; the audit-authority half moved to `tasks.CarryReopenedReviews`, which also runs when
  a load recovers rework a stopped controller left. The check names the replacement tests. Swept
  loop.go's rework and signing call sites: one rework carry, signing carries inside `signUnpushed`.
- 2026-09-22 — swept every no-change precheck/post-exit call and repair predicate. Automatic
  retries formerly adopted earlier edits, including hidden-index changes after a successful MCP
  call. Retained first-task evidence and one canonical content/history proof; unchanged inherited
  work and ordinary implementation recovery remain supported. Controller and task-helper
  regressions cover denial plus exact restoration and separate later-task baselines.
- 2026-09-15 — replaced fake decision commits with explicit evidence-backed already-satisfied,
  could-not-reproduce and won't-fix completion outcomes. The host requires unchanged iteration
  history and checkout state; normal implementation still requires one task-bound commit.
- 2026-09-14 — a user-requested Opus-only drain restored Codex from an older pending review
  despite explicit Opus stage configuration. Swept signoff and verify resume selection; the
  focused `TestPendingReviewHonorsConfiguredModelsWithoutChangingAcceptance` regression covers
  replacement, absent selections, and preservation of the saved acceptance contract.
- 2026-09-14 — a real Emisar Frontier review repaired the later task in a two-task pending cohort,
  then co:op rejected the earlier task's still-valid review debt because its recorded descendant was
  required to remain unchanged. Swept the audit-rewrite rebind path and pinned the exact authorized
  descendant replacement while retaining all other semantic checks.
- 2026-09-12 — live Emisar tasks completed with explicit open runtime checks. Swept assigned MCP,
  trusted host/CLI, queued finalization, and fork acceptance/publication/landing; added the shared
  fresh-checklist prerequisite. Recovery still reopens unfinished projections. Also observed
  generated tasks offering pending verification as success; tightened guidance without claiming
  to attest test execution or interpreting arbitrary prose as authority. Controller regression
  retains post-binding refusals, and the terminal safe stop reports their count and repair.
- 2026-09-12 — swept the six source surfaces: completion feedback arrived only after provider exit,
  ordinary no-code acceptance lacked a commit recipe, and every binding refusal stopped the run.
  Fixed here; raw-DAG and dirty-tree refusal tests remain fail-closed. Process tests prove one
  repair, honest parking, next-task completion, final review, and static versus live terminal UI.
