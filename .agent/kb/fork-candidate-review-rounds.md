---
name: fork-candidate-review-rounds
description: immutable reviewed fork snapshots, the replayable current manifest, fresh candidate-wide signoff, and zero-ahead merge bookkeeping
subsystem: fork
sources: [internal/forkctl/candidate_drift.go, internal/tasks/candidate.go, internal/tasks/fork_feedback.go, internal/tasks/candidate_rounds.go, internal/tasks/candidate_rework.go, internal/tasks/projection.go, internal/cli/fork_cmd.go, internal/forkctl/merge.go, internal/forkctl/land.go, internal/loop/prompts.go, internal/loop/rebase.go, internal/box/rebase_checkout.go, internal/forkspace/check_copy.go, internal/tasks/candidate_rebase.go, internal/tasks/candidate_merges.go, internal/forkctl/candidate_merges.go, internal/forkctl/land_check.go, internal/loop/headcause.go, internal/forkctl/status.go, internal/forkctl/isolated_candidate.go, internal/forkctl/isolated_commands.go, internal/cli/fork_loop_report.go, internal/forkspace/gitcommand.go, internal/forkctl/review.go, internal/forkctl/host_rebase.go, internal/tasks/fork_own_base.go, internal/forkctl/own_range.go, internal/forkctl/automatic.go, internal/cli/fork_merge_conflict_test.go]
updated: 2026-12-29
---

A task fork's land authority is one exact candidate ID, HEAD, tree, assignment set and projection
digest set. The mutable generation manifest at the historical candidate path points at immutable
round records under `.coop/candidate-history/<name>.<generation>/`; normal reads follow the current
reference and its direct predecessor rather than scanning history. A candidate file of another
version is refused and left as it is, as is a land whose candidate pointer is gone.
Unknown, malformed, linked or inconsistent state refuses instead of falling back.

The live phases are `active`, `superseding`, `reviewing`, `reworking` and `publishing`. Supersession makes the
old round non-landable before returning its exact owners to review. The loop then freezes a pending
candidate and runs a separate read-only candidate-wide signoff; only a successful receipt for every
exact subject lets the host move it to publishing. Publication writes the immutable round, makes
each matching owner ready, and switches the manifest to active last. The round is written whole
under a temporary name and renamed (`publishRegistryRecord`): coop fork ls and coop tasks watch
read a publishing manifest's pending round without the fork lock. Every boundary is replayable,
but a changed HEAD, tree, assignment, projection, owner or candidate ID authorizes nothing. A new
HEAD must descend from the last reviewed round.

A failed candidate verdict journals its exact rejected snapshot, findings and audit-reopen
authority before touching projections. Only flagged assignments can resume while `reworking`;
new canonical tasks cannot join that frozen cohort. Reopening and canonical acceptance replay
under the lifecycle lock, recovering a durable blocking intent before changing its digest.
Records-only repair uses the existing audit authority without another commit, then requires a
fresh candidate ID and complete signoff. Unauthorizable rework or a repeated identical finding
after unchanged-HEAD repair blocks with the finding. Failure cleanup preserves blocked projections;
only an explicitly unblocked canonical owner can resume them.

A person's `coop fork rework` on a ready fork (`RequestForkCandidateChanges`, internal/tasks/fork_feedback.go)
enters the same `reworking` phase from `active`: it journals a fresh pending candidate at the same
HEAD with a `Person` intent (one finding per chosen task, `a person's feedback, round N`, audit
authority from `PrepareReviewReopen` carrying the feedback digest), then replay returns the active
round's owners to review before reopening anything, skipping an owner already past review (a replay
that stopped before recording `Applied`). The move writes the quoted feedback, never an untrusted
evidence block or a dispute decision. A stopped fork's task in progress instead takes the round in
both task.md copies with no reopen record (`AddFeedbackToForkTask`, which refuses while either lease
is held). The feedback record is kept for the projection root, the one the fork's loop leases.

Audit rewrites can invalidate another projection's audit authority; the loop parks that task
with recovery guidance rather than granting replacement authority. Rewrites before an already
published round still fail the ancestry fence: preserve the repair and restore the recorded
pre-rework history named by the refusal. The immutable round is never silently replaced.

`landed` and `discarded` are passive terminal phases that retain history without keeping workspace
cleanup active. An unreviewed pending attempt is not promoted into history on discard; an already
authorized publishing attempt is. Any land or discard intent fences new review work. In batch
merge, the zero-ahead decision happens under the same lifecycle lock after land-journal replay: a
fork is skipped only when it has neither commits nor active candidate/task bookkeeping.

A land journal in `preparing` restores the candidate before it rebases, which is right after a crash
mid-rebase but would also throw away anything a person committed in the fork. So a rebase git refuses
(a conflict, or signing) and co:op aborts back onto the exact candidate commit, tree and branch,
clean, retires the journal as a red gate does (`candidateWorkspaceIntact`, internal/forkctl/land.go);
any other failure keeps it for replay. Unmerged paths left by the refused rebase tell a conflict from
any other refusal (`rebaseFailedError.conflicts`); only a signing rebase's refusal says signing, and
a conflict's git hints never reach the terminal (`gitSignQuiet`). A conflict also records a rebase
request (`<name>.<generation>.candidate-rebase.json` beside the manifest, version 1: the active
candidate ID, the exact parent commit `onto` and the branch the merge used; host-written only,
internal/tasks/candidate_rebase.go), and the refusal names `coop fork <name> --loop`; a later
conflicting merge replaces it. `coop fork review --gate` writes the same request when its temporary
rebase conflicts (`forkctl.recordReviewConflict`, cause `review-conflict`): only for the active
candidate with the fork on its reviewed commit, and never over an open request. No merge refused
those commits, so `openForkCandidateRebase` reads it as none unless the fork is on the reviewed
commit and the parent's HEAD and the named branch are both on `onto` (`reviewConflictHolds`); the
fence admits nothing by it. The loop turns it into a plain conflict request under the lifecycle lock
(`ConfirmForkReviewConflict`) right before its rebase pass, which is what lets the pass move the
fork's branch. The loop, seeing the request and a rebase not finished
(`forkctl.CheckRebase`: own branch, clean, no rebase state, builds on `onto` with commits of its
own), first moves `onto` to where that branch is now (`RefreshForkCandidateRebase`, under the
lifecycle lock), fetches it into the fork and runs one task-less write pass (`loop.RunSpec.Rebase`,
`forkRebasePrompt`, with the work iteration's rotation and retries, `runRebasePass`). A fork whose
index or `onto` tracks a path its box hides (`box.TracksHiddenPath`) gets no pass, since Git in the
box refuses to rebase there: the host rebases it under the trusted view (`forkctl.RebaseOnHost`,
`rebaseForkOnHost`) and the next turn treats the result like a hand rebase (host checks, check-only
pass, review); a conflict is aborted, the fork stays on its reviewed commit with the request open,
and `HostRebaseConflictError` hands the person the `git rebase` to run. The host then
refuses an empty rebase (HEAD is `onto`; `droppedReviewedWork` tells "the branch already has the
work", which needs a person to close the tasks, from "the rebase dropped it", which a rebase from
the reviewed commit redoes; loop, merge and ls all say it through `emptyRebaseError`/`driftEmpty`)
and any change of Coop-Task bindings over `onto..HEAD` against `onto..candidate`
(`CopiedBindingProblems`, counted from raw objects with the audits' trailer parser, since `git log`
follows a box-written shallow file), and keeps the lines of the agent's final message that start
with `REBASE CHECK —` (the decoders' `finalMessage`, never tool output or stderr; lines naming the
report markers dropped) with the request, bound to the rebased tree
(`RecordForkCandidateRebaseVerification`): the tasks' handoffs predate the resolution, so without
them the reviewer failed every rebased round as stale. A finished rebase no pass reported on (a
person rebased by hand, often after the merge-commit refusal, or the pass reported nothing) gets one
check-only pass per request and rebased commit per run (`RebaseSpec.CheckOnly`, `forkRebaseCheckPrompt`,
`checkForkRebaseTree`): its agent runs the merge gate and `git diff --check` and changes nothing; the
agent works in a new disposable checkout on each attempt. Keep the original
fork as the execution and policy identity and mount read-only queue snapshots.
Copy the working bytes, index and reachable history separately. Omit hidden
files and their aliases before cloning changes file identities. Omit too the
folders co:op cannot read and the files that could be linked into one. Copy a
hidden file only when a person approved it, with the approved bytes. Only mark
the deliberately absent tracked files skipped in the private index. The
normal review status check still sees any file created there. Keep the
fork's approved private volumes. Exclude both source checkouts from extra
mounts and services. After service cleanup, the host checks both copies
for the branch, commit, staging, tracked contents, populated submodules
and operation markers. A hidden edit cannot qualify a check or trigger another
writable rebase. The host refuses the result if HEAD, the tree or a clean finished rebase moved (only dirty tracked files: the
refusal blames a gate that writes them, since every rerun ends the same), and keeps its lines bound
to that tree as above. Under the fork state lock, compare the exact request
including its creation time and prior report. Refresh returns its replacement
under that lock. A later request can name the same tree and target without
inheriting an earlier pass, including one that reported nothing.
co:op itself runs no gate on the host, so the check is an agent claim like the rebase
pass's, never "co:op ran it". The review prompt quotes each line inside untrusted markers and says the
agent claims them and co:op did not verify them. Then the usual supersession and review. The ancestry fence (`buildsOnReviewedRound`) accepts a HEAD that descends
from the reviewed round or, while the request names the current round, from `onto` but is not `onto`
itself; nothing else changes what may land, since the rebased HEAD is a new pending round that needs
a full candidate review, whose prompt says to review the whole diff from `onto`
(`CandidateReviewSpec.RebasedOnto`) and carries the pass's checks only for the tree they were run
on. The request is open only while the round it names is the manifest's current round in a live
phase, so it survives the supersede/review/rework phases and a crash anywhere resumes (a finished
rebase skips the pass but not the host's checks), while publishing the next round, a land or a
discard closes it without touching the file. It sits outside the manifest so the manifest's format,
and the builds that read it, stay as they were. It keys on `onto`, a parent commit, so re-signing
the fork's commits does not disturb it. A failed round keeps its number for its rework's review,
which the review heading names (`ForkCandidateReview.AfterRework`). Isolated forks have no such
path: the source holds every parent branch only as it was at creation (a `--no-local` clone of a
view copying all branches as `origin/*`, forkspace TestIsolatedForkHoldsHistoryUpToCreationAndNothingLater)
and nothing of the parent enters it later, through a conflicting merge or a land either
(forkctl TestIsolatedConflictNamesTheWaysOutAndShowsInLs). `RefuseDivergedFork` ignores the
isolated record off the reviewed commit (and refuses a skipped one), so a rewritten isolated fork is refused before a loop
starts. Their private rebase's conflict (`isolatedConflictError`, from unmerged paths;
signing and other failures keep the old guidance) names the two ways out (change the branch, or
discard and re-fork) and writes a request with the `isolated-conflict` cause only so ls shows
"conflicts" with those ways; a loop on the reviewed commit runs nothing for it and is refused with
exit 1, the same ways out and the person's restart commands (`IsolatedRefusalLoopError`, from
`RefuseDivergedFork` before any start and from the loop's pass), so `--loop && merge` stops; the
fence admits nothing by it, and a merge whose private rebase applies closes it. A changed land's
two-way refusal (`isolatedChangedError`) is recorded the same way with the `isolated-changed`
cause, which ls shows as `changed`; `tasks.IsolatedRebaseCause` is the one test every loop, fence and
drift site uses for both. ls reads either record only while the parent's HEAD is still its `onto`,
the commit that merge met, so a changed branch shows ready until the next merge decides; the loop
still refuses on the record alone (exit 1, no agent), but then says the branch changed since and
names `coop fork merge`. An isolated fork's review runs the same private rebase
(`captureIsolatedCandidate` with `review`), under the lifecycle lock, with or without `--gate`. On a
conflict it writes the same `isolated-conflict` record for the reviewed commit and the parent commit
it rebased onto (`recordIsolatedReviewConflict`, never the `review-conflict` cause, which a loop
confirms into a rebase), and leaves an identical record as it is. The copy comes back with the
rebase aborted, so the dossier, with or without `--gate`, is the fork's own commits against the
published boundary (`HEAD` at `upstream`, the ref at the source head), `checks.state` is `conflict`,
and the conflict block names merge and discard, never the loop; only `--open` returns the merge's
refusal, since an editor would get no merged files. Every isolated review lists the commits
`upstream..sourceHead`, the fork's own ids, never the copy's rebased ones. A clean private rebase
closes an `isolated-conflict` record (`closeIsolatedReviewedConflict`) and leaves `isolated-changed`.
The publish header names
the fork's own commit and the new commit it publishes as, rebased onto the branch.
The private rebase's join commits keep it from replaying published
source but not from skipping a source commit whose patch the parent gained since the boundary, so a
reviewed round's merge runs `isolatedLandedAsReviewed` in the private clone: when the parent's tree
is still the boundary's, the rebased tree must be the reviewed source tree (line edits drop
positions); then the parent-to-rebased line edits must equal the boundary-to-source ones, and when
commits dropped, `tasks.CopiedBindingProblems` (from..before against onto..after, raw) must find no
lost binding. The two-way refusal records `isolated-changed` (above); the unmoved-tree one records
nothing. All run before the merge's
confirmation question (they only read), the gate after it (forkctl
TestIsolatedLandRefusesAChangeTheRebaseWouldAlter, TestIsolatedLandRefusesASkippedTaskCommit,
TestIsolatedLandOnAnUnmovedBranchNeedsTheReviewedTree).

No round may hold a merge commit. A review reads the candidate's diff, but `git rebase` lands its
commits one by one, flattening a merge and replaying every commit beneath it, so a change a merge
resolution dropped lands unseen. `tasks.MergeCommitsOutside` finds merges from raw objects (a
box-written shallow file makes it fail, never report none). The fork loop refuses to freeze a round
over one (`forkctl.RefuseCandidateMergeCommits`: an ordinary fork's commits the parent's HEAD lacks,
fetched into the fork; an isolated fork's above its unpublished base); the fence refuses one above
the reviewed round or above `onto` (`tasks.ErrForkMergeCommits`, never a false "no longer
descends"), and `CheckRebase` reports such a rebase as `RebaseMerges`, which ends the loop where a
request's `onto` was already in a merged candidate's history and every rebase "finished" at once.
Every refusal is `forkctl.MergeCommitsError` with the `git rebase` onto the reviewed head (or onto
`onto` while a request is open): from the loop before supersession, from the rebase pass before any
agent runs and after one that kept a merge (another agent run would only keep it again), and from
merge and ls (`driftMerges`). The rebase prompt says rebase, never merge. A round reviewed before this check is refused at merge: an ordinary fork gets a rebase
request with the `merges` cause (`refuseReviewedMergeCommits`, which fetches the parent's commit into
the fork and names the `git rebase` onto it; ls shows `driftMerges`), since no agent pass straightens
a merge; once a person ran it, the loop's check pass and a full review follow. An isolated one can
only be discarded.
The land then checks it lands exactly the reviewed change (`landedAsReviewed`, land_check.go).
"The parent did not move" is decided from raw objects (`tasks.InRawHistory`); then the rebased tree
must be the reviewed tree. When it moved, the rebased change from the parent must make the same line
edits (`lineEdits`: `git diff -U0`, no line numbers or blob names) as the reviewed change from the
fork's own base (`tasks.ForkOwnBase`, raw): where the candidate's straight line of commits starts
(`tasks.ForkCommitsBase`), or, when the parent's unpushed commits were rewritten under the fork
(`git pull --rebase`, `coop sign`), the newest leading commit that is a copy of a parent commit.
A copy has one parent, binds none of the candidate's tasks, and one unused parent-side commit has
the same raw author line, message bytes and `-U3` line edits. Three readers must use the same base
or a crafted copy lands unreviewed: the review and policy ranges (`forkDiffRange`, `forkLogRange`,
own_range.go), the candidate rebase (`rebaseForkOntoParent` runs `rebase --onto <parent> <base>`,
so a commit set aside is never replayed; a base it cannot read stops the merge) and this check
(bindings are always compared when copies were set aside). A fork without tasks and an isolated
fork never get an own base: their merges replay everything. A mismatch retires
the journal and records a rebase request with a cause (`tasks.RebaseCause*`, `cause` in the request
file, omitted for a conflict). When the rebased commits lost a Coop-Task binding
(`CopiedBindingProblems` over the land's own rebased head, read only when the rebase dropped
commits, and checked before the line edits, since the parent having a change and its undoing leaves
them matching) the parent already has a task's commit:
a rebase pass could only skip it again or keep it empty, which review fails, so the cause is
`skipped` and merge, loop (before any agent, `SkippedCommitError`) and ls (`driftSkipped`) all stop
with "discard, or remove the branch's commit with that change from its history and merge again"
(titled "already in <branch>'s history", since that is true after a revert too). Its second way
out is a plain sentence row, then the go-back command alone, then "Then merge again:", so no long
label pads the commands past 100 columns (TestSkippedCommitRefusalRowsFitTheTerminal). A
revert is not enough: `git rebase` skips a commit whose patch-id matches any commit in
merge-base..branch (patch-id ignores whitespace, so a differing file can still match), a reverted one included (`--reapply-cherry-picks` would replay it, and the land's
line-edit check would still hold, but the land does not use it). The fence admits no rebase onto
such a request's `onto`. Otherwise the cause is `changed`, so the loop rebases and the result is
reviewed, and ls says `changed`, never "conflicts". A land that later gets past `landedAsReviewed`
closes any open request (`CloseForkCandidateRebaseLocked`), so a red merge gate after the person
fixed the branch leaves an ordinary reviewed round, not a stale refusal. A gated review whose
temporary rebase is clean closes an open conflict request too, before its checks run
(`forkctl.closeReviewedConflict`, `tasks.CloseForkCandidateConflictAfterReview`): under the lifecycle
lock, only the plain conflict cause, only with the fork on its reviewed commit, which is the tip the
copy fetched, and the parent's HEAD on the commit the copy cloned, and never while a box of the fork
is registered, whose loop may be about to rebase by the request. A clean rebase shows nothing about
a `changed`, `skipped` or `merges` request, so those stay for the merge. A conflict-caused rebase
(pass or by hand) that skipped a task's commit gets the same refusal from `checkForkRebase`, which
then marks the request `skipped` (`MarkForkCandidateRebaseSkipped`), so ls, merge and the next loop
agree without another agent run. Only a skipped commit whose own binding lost a commit counts
(`CopiedDroppedTaskCommits` over git's `--cherry-mark` matches, `SkippedTaskCommits` for wording);
an untrailered match beside another binding problem gets the ordinary binding refusal.
A plain
rebase skips a commit whose patch the parent has, and `--reapply-cherry-picks` still drops it as
"already upstream", so reviewed A (remove Z), B (add Z), C on a parent with A's patch landed Z
unseen; only the change comparison catches that. `git merge-tree --write-tree --merge-base` (git
2.40) would give the same guarantee but this Mac's git is 2.39 and merge-tree's own merge-base reads
the view. An honest moved-parent land whose change differs (the parent has part of it) costs a
rebase and a review, never a refusal. A shallow fork is refused before the merge fetches it (and,
for an ordinary fork, before the merge's commit-count header, `fetchForkForMerge`, which an isolated
merge never reaches), in the
land replay and by `CheckRebase` (`RebaseShallow`), and the trusted view sets `core.commitGraph=false`
so a box-written commit-graph cannot answer for the commit objects. An isolated fork's shallow file
cannot hide a commit from its merge or review: the scan, private rebase and landed-as-reviewed check
run in the host's private clone, which never becomes shallow (git rejects the shallow root with only
a warning, exit 0, and leaves the cut-off commits out, so the scan fails on a missing object).
`refuseIsolatedShallowCut` names the file up front when it names a commit that is not the published
boundary or its ancestor; a cut at or below it is a shallow parent's and is allowed. That only
passes the up-front check: the raw walks still refuse any commit the clone lacks, so an isolated
fork of a real shallow clone is never merged, reviewed or looped. Those failures now say so
(`isolatedShallowRefusal`, `tasks.ShallowCheckoutCause`, `loop.RefuseShallowHistory` at the loop's
start) instead of "resolve raw audit commit <sha>", and fork creation warns. A fork loop is refused
earlier still, in `forkCreate` (`refuseShallowForkLoop`), before `--fresh` destroys anything, the
fork is made or a task is assigned: `loop.RefuseShallowSource` on the checkout when the fork is
still to be made, `loop.RefuseShallowHistory` on a fork that exists, whose rows name the checkout
fetch and a new fork before `coop fork rm`. No refusal advises deleting `.git/shallow` or a line
of it: a fork of a shallow clone keeps that clone's lines, which stand in for commits it lacks.
`RefuseShallowFork` sends the person to `git fetch --unshallow` in the checkout and then to a new
fork, from a full clone if the checkout stays shallow; it never prints a fetch into the fork, which
would run the fork's transport programs ([[trusted-git-view]]). Which shallow lines a walk may
trust is an open decision (task 2026-11-21-let-a-loop-finish-a-task-in-a-shallow-clone-and). Write such a
file in a test to `<ws>/.git/shallow`: `rev-parse --absolute-git-dir` answers co:op's view, and a
file written there tests nothing.

A reviewed fork whose HEAD moved off its active candidate is not landable, so `coop fork ls` shows it
as `changed` ("changed after review") rather than `ready`, and one with an open conflict request whose
rebase is not finished as `conflict` ("conflicts with your branch"); a `changed` or `skipped`
request and a shallow repository (`driftShallow`, ls only) read as `changed`. For an isolated fork
ls asks `isolatedBoundaryDrift` the two questions merge asks before it fetches, in merge's order: a
merge boundary it cannot read (`isolatedSourceBoundary` against the branch's HEAD, shallow file or
not) is `driftBoundary` (ls only, naming `coop fork merge <name>` for the reason), then a shallow
file that cuts the fork's commits or cannot be read is `driftShallow`; both read only local refs and
files, so ls never calls ready a fork merge refuses. It counts its changes from where
it meets the branch, as merge does; otherwise `forkspace.WorkspaceChanges` counts from where HEAD
meets the fork's base (`origin/HEAD`), since a red-gate land restores the candidate after its rebase
moved that base to the newer parent, which counted the parent's own lines as the fork's removals. `forkCandidateDrift` tells the cases apart: new commits on top,
and a finished rebase onto an open request's `onto` (`driftRebased`), go back to review with the
fork's loop; with a request open, any other HEAD (`driftConflicts`, `driftRebasing`, even a rebase
stopped half way) is the loop's to finish, never a hand reset; without one, a HEAD that no longer
descends is refused by merge and, up front, by a loop start (`RefuseDivergedFork`), both naming the
ways on: reset the fork's branch to the candidate commit, or `coop fork rm <name> --force`. Every
go-back command comes from `forkctl.GoBackCommand` (hardened by `ForkGitCommand`, see
[[trusted-git-view]]), which starts with `git rebase --abort` while a
rebase is in progress (mid-rebase HEAD is detached, so a reset would leave the branch where it was);
`GoBackLabel` then warns on the row that the abort drops uncommitted conflict resolutions, which no
reflog keeps.

`coop fork review` reads the same records to say what was reviewed (`tasks.ReadForkReviewedRound`,
the dossier's "Reviewed commit" rows and `reviewed` in --json): the current round's commit and
number, and the fork's commit when it is another one. The request file holds one request and a later
one (a new conflict, or a gated review's `review-conflict` for the current round) replaces it, so a
round keeps the request it was published under: `publishingRoundRecord` copies the request naming
the superseded round (not an isolated cause) into the round record's optional `rebase` (`onto`,
`branch`, and `reported_checks` only when the request's `verified_tree` is the round's tree), at
publish and at a discard that keeps a publishing round. Every request writer needs an `active`
manifest, so a publish replay writes the same bytes. The review reads only the rounds, never the
request file: it walks back from the current round through the predecessor each round record names
(`supersedes`, round number minus one) to the first round whose `rebase` passes `rebasedRound` (its
commits build on `onto` and no longer on the superseded round's head, and the current round's build
on it); a round published under an open request that only added commits on top fails it and the walk
goes on. A later round with commits on top keeps the rows (`Round 2 is round 1 rebased…` under round
3; `reviewed.rebase.round` and `.commit` in --json). A task's notes are marked with the earliest
round its projection digest is unchanged since, when that round is before the rebase's
(`ForkRoundRebase.WrittenFor`, `notes[].written_for_round`), never from the log's text or a file
time; the walk goes on past the rebase only while a task's digest still matches. A rework after the
rebase changes that digest (co:op writes the finding into the log) and the tree, so both read as not
known. Rounds published before 2026-12-14 have no `rebase` and show no rebase rows; nothing
converts them. The field is optional at version 1, but a co:op build older than it refuses a round
that carries it (strict decoding).

With --auto-merge, a successful abort of a conflicting rebase can return
an autoConflict containing the exact durable request. The foreground command
releases both locks, checks the fork again with its controller reserved,
and runs the same private rebase and review path once. Each attempt takes
fresh configuration from the original inputs. The second Land needs a newly
published candidate with the original task instances. No resume restores
this consent.

## Changelog
- 2026-12-29 — the disposable checkout also leaves out folders co:op cannot read, and carries an approved hidden file as approved.
- 2026-12-27 — Followed a conflict through private resolution, repeat review,
  changed checkout, interruption and second conflict.


- 2026-12-24 — Give each check-only attempt a disposable checkout and keep writable rebases on the fork.
- 2026-12-24 — Keep rebase checks and skipped-commit reports with the exact request their pass read.

- 2026-12-24 — Recheck the finished rebase with the merge gate's tracked-file,
  submodule and operation checks. Keep pending edits out of automatic retries.
- 2026-12-19 — the fork's own base: copies of rewritten parent commits are set aside by the
  review ranges, the candidate rebase (`--onto`) and the land check together (task
  2026-12-19-keep-a-fork-reviewable-and-mergeable-after-its-p). `-U0` copies let a commit that
  edits another place land; the copy digest keeps context for that reason.
- 2026-12-14 — shallow-fork refusals print no fetch into the fork (task
  2026-12-14-give-fork-fetch-advice-that-cannot-run-an-agent).
- 2026-12-14 — go-back commands carry GitHardening through `ForkGitCommand` (task
  2026-12-14-stop-telling-a-person-to-run-plain-git-inside-an).
- 2026-12-14 — a fork that tracks a path its box hides is rebased on the host, a conflict goes to
  the person (task 2026-12-14-let-a-fork-s-rebase-pass-work-in-a-project-that).
- 2026-12-14 — the review read a rebase from the one-per-fork request file, so a later request (a
  gated review's conflict, or a merge's) hid the rebase rows and the notes mark; a round now keeps
  its request's facts in its own record, which the review reads instead (task
  2026-12-14-keep-a-fork-s-rebase-facts-when-a-later-request).
- 2026-12-14 — an isolated fork's clean review listed the private copy's rebased commit ids, and a
  plain review of a conflict printed only the refusal, so the desktop Review page got an error; it
  now lists the fork's own ids and prints the conflict summary without `--gate` too (task
  2026-12-14-show-an-isolated-fork-s-own-commit-ids-in-its-re).
- 2026-12-14 — the review read only the round before the current one, so a round 3 on top of a
  rebased round 2 lost the rebase rows and the mark on round-1 notes; it now walks the rounds'
  `supersedes` chain (task 2026-12-14-mark-earlier-notes-and-rebase-rows-for-review-ro).
- 2026-12-14 — an isolated fork's review whose private rebase conflicted failed with the merge's
  refusal and no dossier, recorded nothing (ls said "ready to merge"), and a clean one left a merge's
  conflict record for the loop to refuse on. It now records and closes the `isolated-conflict` record
  and, with `--gate`, prints the fork's own counts with ways on that work for an isolated fork (task
  2026-12-14-give-an-isolated-fork-s-gated-review-the-conflic).
- 2026-12-14 — a conflict a merge recorded stayed in ls after the branch changed and a gated review
  rebased the fork cleanly; that review now closes it for the exact pair it checked (task
  2026-12-14-close-a-stale-merge-recorded-conflict-when-a-gat).
- 2026-12-14 — after a conflict the review showed the worker's first notes ("no conflict") beside
  the rebased commit with nothing to tell them apart; it now names the reviewed commit and round,
  the rebase and its reported checks, and marks notes the records date before the rebase (task
  2026-12-13-distinguish-earlier-agent-notes-from-the-reviewe).
- 2026-12-14 — a gated review that found a conflict told nobody: only a refused merge wrote the
  rebase request, so ls and the loop still said "ready to merge". The review now writes it with the
  `review-conflict` cause, valid only for the exact fork and parent commits it rebased.
- 2026-12-13 — a fork loop in a shallow checkout made the fork, assigned the task and, detached,
  printed "Started fork" before its worker refused the history; `forkCreate` now refuses first
  (task 2026-12-13-reject-shallow-forks-before-assigning-work-or-an).
- 2026-12-12 — a person's `coop fork rework` reworks a ready round through the same journal
  (`Person` intent) and sends feedback to a stopped fork's task in progress (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop).
- 2026-11-27 — a round was created under its own name and written afterwards, so a status read
  beside a publication failed with "EOF"; it is renamed into place whole. The manifest and rebase
  request are read again when replaced during the read ([[canonical-fork-task-authority]]; task
  2026-11-27-task-registry-readers-report-a-file-replaced-or).
- 2026-11-21 — shallow forks: the ordinary refusal claimed a fork's clone is never shallow and told
  the person to delete `.git/shallow`, which breaks a fork of a shallow clone; an isolated fork of a
  shallow clone failed with "resolve raw audit commit". Same refusals, true reasons and safe ways on,
  a loop refused at its start and a warning at creation; what co:op accepts is unchanged (task
  2026-11-21-tell-the-truth-about-a-shallow-fork-and-never-ad).
- 2026-11-20 — the skipped-commit refusal's ways out fit about 100 columns: the long way is a
  sentence row and the go-back command its own row (task 2026-11-20-tidy-three-notes-from-the-15-2-live-pass-wide-re).
- 2026-11-20 — ls called an isolated fork with no shallow file ready when merge could not read its
  boundary and refused it; it now shows it as not ready (`driftBoundary`) and names the merge (task
  2026-11-20-show-an-isolated-fork-as-not-ready-in-coop-fork).
- 2026-11-20 — ls no longer calls an isolated fork with a shallow file ready when it cannot read the
  merge boundary (task 2026-11-20-make-the-fold-advice-for-a-task-s-bound-commit-s).
- 2026-11-20 — ls called any shallow isolated fork changed; it now asks `isolatedShallowCut`, as merge
  does, so a shallow clone's inherited file reads ready. A task pass stopped by a first Ctrl-C
  (exit 130, final review skipped) is restored to in progress and redone with the bound-rework fold
  on the rerun: checked, never accepted unreviewed, one work run, as after a crash. The isolated
  publish prompt stays [Y/n] by the destructive-confirm-gate rule's land-step exception (task
  2026-11-20-fix-four-rough-edges-found-by-the-live-isolated).
- 2026-11-20 — a first Ctrl-C during a rebase, check-only or candidate-review pass that succeeded did
  not stop the fork loop (each pass is its own engine run with its own soft stop), so it went on to a
  review or rework. The loop now shares `RunSpec.StopRequested` across passes and stops before the
  next pass, keeping the finished rebase and its checks; each pass's notice says that
  (`softStopWords`). Stopping before the review, not after it, spends no agent run the person asked
  not to start (task 2026-11-20-decide-what-a-first-ctrl-c-does-during-a-fork-s).
- 2026-11-20 — an isolated fork whose merge would land a changed change still showed ready in ls; the
  refusal now records the display-only `isolated-changed` cause, and ls reads isolated records only
  while the branch is where the merge met it (task 2026-11-20-show-in-coop-fork-ls-an-isolated-fork-whose-merg).
- 2026-11-20 — proved a box-written `.git/shallow` in an isolated fork hides nothing from the scan
  (the old test wrote it into co:op's view and tested nothing); a cut into the fork's commits now
  gets a refusal naming the file instead of git's bare exit status (task
  2026-11-20-check-whether-a-box-written-git-shallow-in-an-is).
- 2026-11-19 — wording from the live follow-up pass: merge of a shallow fork printed a "0 commits"
  header before its refusal; the skipped-commit title said "already on main" after a revert; a loop
  on a conflicted isolated fork listed a merge that is refused; the isolated publish header called
  the rebased commit the reviewed one; merge after a stopped final review named `--stop-after-review`
  where a plain rerun finishes it; ls counted a red-gate-restored task fork's base as removals. All
  fixed (task 2026-11-19-fix-seven-wording-and-consistency-notes-from-the).
- 2026-11-19 — the go-back advice for a fork whose branch left the reviewed commit was a bare
  `git reset --hard`, which mid-rebase moves the detached HEAD and not the branch; every go-back
  advice now aborts a rebase in progress first (task
  2026-11-19-name-git-rebase-abort-in-the-go-back-advice-for).
- 2026-11-19 — an isolated fork's merge had no landed-as-reviewed check and the join commits did not
  make one unnecessary: reviewed A (remove a line), B (add it back), C on a branch with A's patch
  landed the line unseen; the merge now compares line edits and bindings and refuses (task
  2026-11-19-confirm-an-isolated-fork-s-merge-lands-exactly-t).
- 2026-11-19 — an isolated fork's conflict said "rework" and ls did not show it, and the card said
  its source shares no history with the parent; the refusal names the two ways out, ls shows it, and
  the history boundary is stated and tested (task 2026-11-19-say-plainly-what-a-conflicted-isolated-fork-can).
- 2026-11-19 — a reviewed round with a merge commit read as "conflicts" and promised a loop that runs
  no agent; it now has the `merges` cause and names the git rebase. A skipped task commit whose
  edits still matched landed with its task commit-less; it is now refused as the other skipped case.
  The check pass's go-back advice names `git rebase --abort` when a rebase is in progress (task
  2026-11-19-tidy-three-leftovers-on-the-fork-rebase-path-mer).
- 2026-11-19 — a hand rebase had no REBASE CHECK lines, so its first review failed as stale and a
  rework run followed; a skipped task commit sent the loop into an empty-commit rework that ended in
  a decision; ls said "conflicts" for a changed land and showed nothing for a shallow fork; "Commit
  X, Y merges" and "The rebase kept it" with no rebase run. Now a check-only pass, a request cause
  (`changed`/`skipped`) that stops a skipped commit at once, and fixed wording (task
  2026-11-19-smooth-the-fork-rebase-path-after-a-hand-rebase).
- 2026-11-19 — a shallow fork could make the land replay a reviewed commit as a root and skip the
  tree check, and a rebase that skipped an already-applied commit could land a change no review saw;
  the land refuses a shallow fork and compares the landed change with the reviewed one (task
  2026-11-19-land-exactly-the-reviewed-content-when-a-fork-is).
- 2026-11-19 — a candidate holding a merge commit could land a change its review never saw (the
  merge's flattening rebase replayed a commit the merge resolution had dropped), and a rebase request
  whose `onto` was already in such a candidate's history looped; merge commits are now refused at
  freeze, in the fence and at merge, and the land checks the tree when the parent did not move (task
  2026-11-19-refuse-a-fork-candidate-whose-commits-include-a).
- 2026-11-19 — a reviewed fork whose commits conflicted with the branch at merge could only be
  redone or the branch changed; the owner chose "rebase and review again": the conflict records a
  rebase request, the fork's loop rebases and resolves, and the result is a new fully reviewed round
  (task 2026-11-19-decide-how-a-reviewed-fork-gets-merged-after-its). Two reviews and a live run
  with real Codex then found: `ls` said "ready to merge" after the conflict, a stopped rebase got
  the hand-reset advice, an empty rebase looped, the pass had no failover and no host binding check,
  it rebased onto the commit of the conflict rather than the branch's head, every rebased round
  failed review as "gate: stale", git's hints and an early "Rebasing onto" printed around refusals,
  and two reviews of one round read the same; all fixed in the same change.
- 2026-11-19 — a fork whose branch moved after review showed "ready to merge", merge said only that
  the candidate was stale, and `--loop -d` printed "Started" then died in its log; all three now say
  it changed and name the ways on (task 2026-11-19-say-how-to-get-out-when-a-fork-s-branch-no-longe).
- 2026-11-19 — a candidate whose rebase conflicted kept its `preparing` journal, so the fork stayed
  "merging", refused loop and `rm --force`, and every rerun reset the fork's branch to the candidate
  and hit the same conflict; a clean conflict now retires the journal (task
  2026-11-19-let-a-fork-merge-be-retried-after-its-conflict-i).
- 2026-11-05 — documented candidate rework/replay, records-only completion, dispute blocking and
  the retained audit-history fences; verified against candidate, scheduler and projection paths.
- 2026-11-04 — the version 1 candidate adoption and the land recovery that rebuilt round one are
  retired; both refuse by name (task 2026-11-04-drop-the-old-fork-and-task-record-readers).
- 2026-09-13 — created from the iterative review-round implementation and its migration,
  interruption, mutation, discard and zero-ahead replay tests.
