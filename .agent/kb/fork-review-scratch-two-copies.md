---
name: fork-review-scratch-two-copies
description: forkctl and sessionsvc share Git transport but review different inputs
subsystem: fork
sources: [internal/box/session_retention.go, internal/tasks/retention.go, internal/box/session_storage.go, internal/cli/acp_checkpoint.go, gui/src/brief.rs, internal/box/session_idle.go, internal/box/session_list.go, internal/box/editor_checkout.go, internal/box/session_checkout.go, internal/box/session_publication.go, internal/forkspace/gitindex.go, internal/forkspace/lfs.go, internal/loop/local_worker.go, internal/box/local_forward.go, internal/box/local_replay.go, internal/box/local_review.go, internal/box/local_publication.go, internal/box/local_publication_test.go, internal/box/source_edits.go, internal/box/source_merge.go, internal/box/session_follow.go, internal/box/source_watch.go, internal/box/source_edits_test.go, internal/box/gate_checkout_live_test.go, internal/forkspace/gitobserve.go, internal/box/hostfiles_policy.go, internal/hostsurface/codex.go, internal/hostsurface/claude.go, internal/loop/fork_worker.go, internal/forkctl/worker_install.go, internal/tasks/fork_worker_update.go, internal/box/worker_draft.go, internal/box/worker_checkout.go, internal/forkspace/check_copy.go, internal/loop/fork_review.go, internal/tasks/fork_review_update.go, internal/forkctl/review.go, internal/forkctl/checks.go, internal/forkctl/merge.go, internal/forkctl/land.go, internal/forkctl/worktree_clean.go, internal/sessionsvc/review.go, internal/forkspace/git.go, internal/forkspace/create.go, internal/forkspace/review_copy.go, internal/box/gate_checkout.go, internal/forkctl/isolated_parent.go, internal/forkctl/rebase_install.go, internal/loop/rebase.go, internal/box/rebase_checkout.go, internal/box/rebase_review.go, internal/box/session_review.go, internal/box/session_continuation.go, internal/cli/session_checkout.go]
updated: 2026-12-29
---

Both review paths own disposable scratch directories. Both use
`GitClonePinnedContext` and `GitFetchPinnedContext` to transfer exact objects
without hardlinking a parent's writable object files into a check. Neither
returns a directory on failed preparation.

An ordinary `coop fork review --gate` takes a fresh snapshot at request time.
It reads the parent commit and symbolic target together, captures the named fork
tip separately and checks both sources after preparing the rebase and before
saving results. The parent may have uncommitted files. A branch switch at the
same commit still invalidates the preview. A detached parent stays detached.
The checks receive the captured base. Save a pass only after the checked tree
and both sources still match. A changed check tree counts as failure. A stale
source requires another review and leaves the prior record alone.

Ordinary project checks get a second copy of the host-prepared preview. The observation
view supplies the pinned refs and safe settings. Only the preview's independent object
store is copied, with separate inodes even when the filesystem can share data blocks.
The gate uses the same host checkout conversions. It can edit its Git settings and
create ignored output between commands. None of that directory goes to the host viewer.
Retire its services before inspection. Check the index, operation state, working bytes,
untracked names and child modules against the rebased commit before recording success.
An empty gitlink is valid here. A populated child must own its store or point back to
its own private module store. Isolated publication keeps its separate path and child
requirements. Ordinary runtime flags and caches still apply. Both box and service
mounts must exclude the parent checkout and its Git directories.

Ordinary merge checks share a single disposable copy of the rebased fork.
Keep the existing work directory inside the box. Copy installed dependencies,
approved shares, working files, submodules and Git objects. Read box policy
from the parent, even when the fork has a session-parent ref. Pin the source
folder also for legacy forks with no generation record. Only the same gate,
project and runtime may reuse the service instances it started. Recheck their
identity and health before joining, and retire them before accepting results.

A private edit leaves a recovery folder. Never use the Git settings there on
the host. A failed gate restores the reviewed candidate only after verifying
the source generation and checkout. A concurrent outside change prevents
immediate restoration. Remember a red result through a paused operation so
the next attempt resumes restoration before running any more checks.

The controller's gate gets a separate working tree with the same frozen commit,
named session parent, default branch and independent Git objects. Use the controller's
checkout environment before hydrating LFS and recursive modules. Ordinary local
conversion settings can otherwise change bytes before the first command. Check
the gate tree and its parent ref again after the run. Scan, render and retain only
from the original, which stays outside the worker mounts.

Session review rebuilds an existing intent. It verifies the captured parent and
source commits and trees plus the creation base ancestry. The preview anchors
to current commits and cannot replace that verification.

Session review uses the captured parent as upstream when it contains the creation base. A task
may already have rebased onto updated main. Replaying shared commits can then cause conflicts
in files the task never touched. Patch equivalence alone cannot exclude a change that the parent
later reverted. If a force-push removed the creation base, keep it as the lower bound to exclude
discarded history through admission.

Keep the anchoring and replay decisions in each owner. Revisit that split if
both start accepting the same captured intent. See [[fork-lifecycle-state-file]].

### Rebase passes

Each conflict resolver and check-only retry gets an independent checkout. An
unreferenced parent commit needs an explicit pinned fetch. Finish the completion
window and retire service writers before accepting a resolution. Only the
selected commit closure and verified LFS payloads enter the fork. Keep operation
files and Git settings in the private copy.

The generation's rebase installation record holds the exact request, branch,
tree and index preconditions. A waiting record pins its commit across GC.
Approval records a decision. A new controller rechecks it on resume before
writing tracked files. A prepared record can resume a two-tree checkout or
finish publication from its exact endpoint. A moving record only recognizes an
already finished branch move. Replaying the move could undo a manual rollback.
A native paused rebase belongs to the person using the checkout.

A writable task review in an ordinary fork uses one private checkout across
provider attempts. Completion windows and projected task authority stay in
the original fork. Bind the pending record before starting. Keep its endpoint
intact during the review. Require the same assignment, projection, receipt,
review round, branch and original tip before importing audited descendants.
An approval covers the entire update. The controller checkpoints the review
endpoint before retiring its journal. On resume, an exact publication record
returns to the outstanding review without reopening the worker commit.
A format correction rechecks the installed tip and cannot add commits.
A final candidate review still has read-only access.

### Editable assignments

The worker checkout constructor gives an ordinary fork assignment an
independent index and Git history. Queue and proposal snapshots must come
from the assigned paths on the registered fork. Keep `.coop/` out of native
Git status, including after a retry. Seed working modules from the index and
their own HEAD, which can differ. Pinned review and rebase copies still use
the recorded commit. Neither kind accepts a redirected or missing marker
as permission to copy the parent into the module. The box constructor does
not itself authorize resuming or publishing a worker's changes.

The assignment record and stable read-only file covers belong beside
the checkout, never under it. A new snapshot inode on each launch stops
native rebase abort even when the bytes are identical. Keep the Git mode
and verify the policy on every launch. A process lock alone cannot prove a
daemon released a draft. Record its endpoint and identity before launch and
check for surviving writers there after an interruption.

The controller binds a private worker commit to the projected task's
completion receipt before installation. Recover the installation journal
and any receipted draft before refreshing the projection. Roll back an
unreceipted preparation under the task lock. Retire the exact draft pointer
after checkpointing, even on a no-change completion. Reopened work starts
from the installed head. Keep private refs and other local data until the
fork is removed. A retry can amend a private commit absent from the fork,
so measure the published range from the original fork base.

A custom command also has a completion receipt. Keep its command mode
through installation and signing. Its next run can finish an interrupted
handoff even when the current loop file names a different command. Retire
the receipt under the projected queue lock only after the canonical owner
records acceptance. The separate fork candidate review still applies.

For a fork update, scan existing settings as well as the changed files.
Resolve a command from the workspace and from its subproject before
checking directory bounds. A sibling script can be inside the workspace.
Bind the approval to the settings that selected a changed program. Count
every interpretation against the same budget, including aliases.

**Private checkout preparation.** Create directories, Git stores and links in
order. Only independent regular files can be copied concurrently. Finish
selecting the paths before reading the two sides of a new baseline. Sharing
rules cache answers, so keep the carry-over check under the same lock as the
baseline maps. Join all four workers before revalidation, saving or cleanup,
including on cancellation and failure.

**Local workers.** `OpenLocalWorker` uses the same private checkout machinery
with a different owner. Queue ID and task ID identify a host-only draft, every
selected queue remains rooted at the original workspace and only the leased
task receives writable outputs. `common.json` holds the last shared content
and mode for regular files. Host ignore rules and grants constrain both
directions. Recheck both versions on transfer and retain conflicts across
parking. An unchanged Git fingerprint can rule out some transitions, but
cannot certify that a write was an individual save. In particular a working
tree restore can change two files without moving HEAD or staging anything.
Keep the transaction that publishes commits and affected paths separate from
ordinary saves. Fork drafts never use this relay.

A local assignment records its checkout, branch, parent and staged paths before
the worker starts. Publication checks those again and updates just the paths
of the verified commit. The host records each attempted write before touching
the file. On retry, an already installed file can be skipped. A path restored
by the owner after that attempt needs reconciliation, even when its content
matches the original. Retain this journal until both the branch and index
reflect the commit.

For local task updates, `coop approve` records one answer against the private
draft, task instance and complete commit. The loop writes helpers before their
settings. On recovery, each changed path must still match its recorded state.
Recheck the rest of the program inputs, helper link chain and parent identities.
A declined or superseded proposal gets no authority over a revised commit.

Local loops bind one private checkout to the queue and task instance.
Keep a custom command’s failed commits in the same checkout. Check each
intermediate change and the final binding before publishing. Replay the
complete chain onto verified independent work. Debug shells reacquire
the assignment and its exact checkout. They see a read-only snapshot
including their own scratch files, with no task channel.
After the task server retires, keep its assignment in progress through
publication. Save the checked range and evidence before touching the host.
An installed update with a missing receipt must recheck the same range.
Restoring it with a rejection log would change the very evidence it needs.

A parked worker can import independent host commits into its existing
index and files. During an active task, only host closes with matching
receipts can advance the parent of a publication. Check the raw path delta
again on the new parent and leave both live indexes alone during replay.

A person's commit cannot advance that parent, so the task is not published.
The next open of its checkout undoes the private commits (`advanceLocal`),
leaves their changes staged on the project's new commit and names the undone
commit in `sourceEdits.Replayed`. It is saved before the undo and
lasts until the draft is retired, so a run that stops before the new commit
cannot lose it (`ReplayedCommit`). The agent must check and commit again: the prompt and
`log.md` say so, and a no-change close is refused. One run does this up to
three times for a task that finished too late. A file that both sides changed is
merged line by line (`mergeIncoming`), its staged and its working version each
for itself. Lines both changed get conflict markers, the file stays unstaged,
and `MarkedFiles` refuses the task's completion until the agent has resolved
them. Live saves run during the task, so the person's edit is often already in
the private file when they commit it. A draft that still has the version both
folders last shared takes the project's file as it is. Nothing moves when markers cannot
show the conflict (a binary file, or one that only one side deleted), when the
person has a further uncommitted edit in the file, or when the private history
does not descend from its base (`box.ParkedWork`). The loop
then sets the task aside with its commit kept and works on others. It prints
`git reset --soft` only where that lets the next run continue
(`box.ErrOwnCommits`), with the flags of `forkspace.PersonGitArgs`: the box
wrote that checkout's Git settings. Never print a command that writes files
there, such as `merge --abort`. It runs filter drivers from those settings, and
no flag turns them off. A checkout an agent left in the middle of a Git
operation (`box.ErrUnfinishedDraft`) opens at its old commit instead, so the
next agent ends the operation and its commit is then moved.

While approval is pending, keep the assignment in progress. Skip it for
this run, including when choosing an explicit list, and honor dependencies.
After independent tasks finish, rebuild the preview on their accepted commits.
A loop receipt binds the change and tree across host signing for this check.
It cannot authorize a concurrent host close. A changed base needs a fresh
answer. Never replay a decline or an interrupted install as a new proposal.

An index change can leave unrelated live saves safe. Check the branch,
exact commit and operation state on both sides. Keep previously staged,
currently staged and flagged paths pending, including their ancestors
and descendants. Recheck both full index fingerprints before the write.
Never replace the original publication baseline with this observation.

ACP exchanges ordinary saves even on a staged path. If the receiving
file still matches the last shared content and mode, a save can arrive
after either side commits on the same branch. The editor still holds
sparse and flagged paths. The Git checkpoint separately protects edits
from the owner. Report a saved file only after verifying both copies.
For concurrent text saves, the private starting index tree can supply a
base absent from HEAD. Carry its ID on open, continuation and branch
follow. A blob is usable only if its checked-out bytes match the last
shared digest. Both live indexes can already contain newer edits.
An unchanged held update skips automatic retries until the host Git
state, private proposal or pending task requests change. The final
publication check still runs on exit.

The session checkout owner has no assigned task. Its host checkpoint
binds one generation, execution kind, session and queue set. Close parks
the checkout even after successful publication. Stashes and unsubmitted
branches can remain. Find parked keys with `coop shell --list-checkouts`.
A recorded writer suppresses the path until the runtime confirms retirement.

A successful fresh local raw command or editor can opt into cleanup. Check every
file, directory and link, including ignored files and the full Git store.
Git can touch pack and loose object timestamps during write-tree. Verify
their bytes and identity anyway. Uncertain scans and interrupted saves keep
the draft. A clean index by itself proves nothing about private work.

The daily pass also considers stopped, published copies after seven days,
or after a day past a soft 1 GiB per project, newest first. It requires the
original stage and an installed publication with no changes. A full inventory
checks change times against the stage's creation. Fresh sessions prepare
private mount directories before that point. A later change to a parent
directory can mean a sibling was deleted, including at the root. Keep
the checkout when the timestamps tie. A refreshed Git object
must still match its name. Any new objects, private edits, references, pending
requests, offers or uncertain runtime keep the copy. While holding the key and
stage, rename the verified folder to `.retired-<key>` before recursive removal.
The next pass finishes an interrupted removal.

Before a session has a writer, an identity-bound preparation marker allows
the daily sweep to reclaim an interrupted copy after 24 hours under the key
lease. Remove the marker before writing the first draft. A missing draft alone
never proves abandonment. The desktop measures unlocked trees separately.
Its estimates can include shared APFS blocks.

A straight-line update checks each commit and
separates the working bytes from the tree that records staged changes.
After an interruption use the saved publication journal. An incomplete
index, an unresolved file or an overlapping outside save keeps the draft.
In an editor session a file the person also staged or edited still lands when both
folders hold the same bytes (`sharedEdit`), unless the person's own commit left part of it out.
A stopped session can leave a single invitation in `coop approve`. The
session digest covers the displayed changes, the exact commit and index
endpoints, file versions, parents and local programs. Approving applies it
immediately under the ref lock. The task worker instead consumes its
answer on resume. A decline needs only the untouched host journal.
Agent, preset, shell and command launches in local projects on a branch use the
session path. `--resume-checkout` selects a host record under the original
project. Refuse a different binding and never start a new command over a
pending update. An installed session advances to a fresh baseline by
atomically switching its host record to a new staging folder. Private
operation markers are distinct from the owner's paused Git operation.
Only the published branch and exact tip are eligible for exit signing.
Before changing that ref, record the signed replacement in the same host
stage. On resume check the installed tip and tree before advancing the
private branch. Leave tags, stashes and other branches alone. A fresh
writable Git store seeds a single HEAD reflog entry for delegate checks.

The editor checkout owner keeps the draft lease and a single file watcher.
Borrowing adapters prove the inherited lock and hold the stage shared.
They can use the same working copy but cannot publish or tear down shared
services. The owner stops the watcher, requires exclusive stage access and
checks the pinned runtime for surviving mounts before publication.
Each provider refreshes sealed completion requests before queue writes
and evidence flushes, including tasks submitted while it was parked.

Automatic editor checkpoints are optional. A new host commit can make
publication impossible, so check the base before retiring writers. Always
repeat the publication checks after stopping. The desktop updates files
under `.agent/tmp/app` after connection. Those files remain frozen and
excluded from publication. Their names have no bearing on sharing permissions.
An exact legacy policy digest retains its identity through approval. Update
it only after continuation, while the editor still owns the checkout alone.

## Changelog

- 2026-12-29 — Verified independent first edits to a staged addition on open and after a checkpoint.

- 2026-12-29 — Reproduced lost root and nested deletions beside a private mount. Checked both and a clean mount against the session sweep.

- 2026-12-29 — Documented the age and storage checks on parked sessions.

- 2026-12-29 — an editor commit of a file the person staged or edited can land when both folders hold the same bytes.
- 2026-12-28 — A file that the person and the task both changed is merged, with conflict markers for the agent.
- 2026-12-28 — An unfinished Git operation in a parked worker is left to its next agent. Printed commands turn off box-written settings.
- 2026-12-28 — A person's commit now moves the task's changes instead of stranding them.
- 2026-12-28 — Added what a run does when a person's commit strands a parked worker.

- 2026-12-27 — Traced a staged editor draft through a private commit, reopening and another save.
- 2026-12-27 — Checked fresh editor retirement, interrupted preparation and retained changes.
- 2026-12-27 — Checked editor refresh, host changes, brief writes and legacy review records.

- 2026-12-25 — Bound parallel file copies and baseline reads during checkout preparation.

- 2026-12-25 — Verified custom fork publication and interrupted projection handoff.

- 2026-12-25 — Checked offline recovery and cleanup of unchanged command checkouts.

- 2026-12-25 — Checked custom retries and debug shells against independent work, private Git settings and queue leases.

- 2026-12-24. Verified editor draft ownership, final scan, warm adapter handoff and supervisor reload.

- 2026-12-24. A recovery shell keeps the saved queue exclusions without receiving
  task tools. An agent must still present the original queue set. Keep the
  native conversation key separate from the private checkout key.

- 2026-12-24. Verified shell and command checkpoints, stash recovery and signing scope.

- 2026-12-24. Checked session approval, helper ordering and interrupted publication.

- 2026-12-24. Checked session recovery, partial staging and LFS payloads.

- 2026-12-24. Checked unrelated live saves during staging in both directions.

- 2026-12-24. Verified disjoint pending reviews, cold receipt checks and host declines.

- 2026-12-24. Checked parked updates, concurrent closes, receipt recovery and private audit rewrites.

- 2026-12-24 — Verified approval, refusal, amended requests and recovery when
  the approved settings change which files are protected.

- 2026-12-24 — Checked local publication against partial staging, branch switches,
  a new merge and interrupted saves.

- 2026-12-24 — Exercised bidirectional local saves and private Git state with both filesystem backends.

- 2026-12-24. Verified nested Claude, Codex and MCP helper-only updates.

- 2026-12-24. Verified worker installation, interrupted approval, signing and rework.

- 2026-12-24 — Kept assigned drafts through interrupted Git operations and rechecked the native merge, abort and continue paths.


- 2026-12-24 — Verified the worker copy and queue split with both Docker protections. Checked that a worktree can be removed on a later launch.


- 2026-12-24. Mapped writable task reviews and interrupted signoff after publication.

- 2026-12-24. Updated ordinary merge checks, service reuse and recovery ownership.

- 2026-12-24. Mapped private conflict resolution, approval and installation recovery.

- 2026-12-24 — Keep the frozen session review separate from its checker and services.

- 2026-12-24 — Bind ordinary merge results to the checked branch, parent and clean tracked tree.

- 2026-12-24 — Separate the ordinary check copy from the preview opened by host tools.

- 2026-12-24. Ordinary previews pin transfers, the parent branch and check results. Both paths keep separate replay rules.
- 2026-12-15 — documented session replay after a task refreshes its base and after a parent rewrite.
- 2026-11-06 — forkctl's candidate gained `tip` (the fork's own tip before the preview rebase), so a
  gated review lists the fork's real commits; the "genuinely identical" paragraph says so. Verified
  against internal/forkctl/review.go.
- 2026-11-04 — the shared-home paragraph no longer names forkctl's `gitRun` or `gitOut`: forkctl
  calls `forkspace.GitRun` and `forkspace.GitOut` now. It names `detachBase`, a helper forkctl keeps
  to itself, instead. Verified against internal/forkctl/review.go.
- 2026-10-17 — named the two `prepare*` functions, their deferred cleanup and
  `Service.executeReviewIntent` instead of review.go line numbers (the table cells now sit under
  their function); re-verified every table row against both functions in internal/forkctl/review.go
  and internal/sessionsvc/review.go. forkspace has had no `gitRun` since b30a22f6, so the
  shared-home paragraph no longer lists it among forkspace's primitives.
- 2026-09-27 — session scratch now uses exact, credential-free pinned clone/fetch with request
  cancellation. The separate anchoring contracts still apply; no shared review orchestration added.
- 2026-08-10 — the last accidental difference is gone: sessionsvc now zeroes its named result on a
  failed prepare like forkctl, pinned by `TestSessionReviewScratchIsZeroedOnFailedPrepare`. Every
  `internal/sessionsvc/review.go` line reference re-verified (the fix shifted them by one).
- 2026-08-10 — created: the assess-then-act ruling queued by fork Stage 1 (ruling 8) and the
  sessionsvc extraction's RISK-4 note. Verified against both files and `git log -S`; decision is
  KEEP TWO, with a pointer comment now at each site.
