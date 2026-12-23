---
name: gate-source-protection
description: Built-in gate files plus a frozen project-owned exact-path list decide which loop changes require protected review; a change list Git cannot read stops the run
subsystem: loop
sources: [internal/project/project.go, internal/tasks/audit.go, internal/tasks/gate_uncommitted.go, internal/loop/gate_uncommitted.go, internal/loop/gate_uncommitted_test.go, internal/loop/pending_review.go, internal/loop/review.go, internal/loop/loop.go, internal/loop/changes.go, internal/loop/review_packet.go, internal/forkctl/checks.go, internal/forkctl/merge.go, internal/forkctl/isolated_commands.go, internal/scaffold/projectfile.go]
updated: 2026-12-23
---

co:op always protects its fixed Makefile, CI, hook, and agent-config paths (`gateGuardGlobs`;
`.agent/presets/` is one, since it holds the prompts and models of the lead and the roles). A project can add the
exact wrapper scripts or source files that implement its checker with top-level `gate_sources` in
`.agent/project.yaml`. Matching is exact: the project owns this finite source-closure statement;
co:op does not guess dependencies from names or imports.

The loop loads and validates the list once after taking the checkout lock, before any worker runs.
That same frozen list drives iteration telemetry, the mandatory protected audit, and later review
context. Editing or removing the declaration cannot erase protection during the current run;
`.agent/project.yaml` is itself a built-in protected file. A legitimate declaration change takes
effect when the loop restarts. A missing list preserves the prior built-in-only behavior.

Which files a task changed is read with Git from a repository the box can write, so a box can make
that read fail: delete an object, damage a ref. The sharp case is the run base's tree — `git log`
and `git status` still work without it, only diffs against it fail. The readers therefore fail
closed: `tasks.ProtectedGateChanges` and the loop's `loopChanges`, `rangeFiles` and `commitFiles`
return an error, never an empty list, and an empty range end is an error too. When a completed
task's files cannot be listed, the loop stops ("Could not list the files this task changed", with
the continue command) rather than audit: a reviewer reading the same repository can hit the same
failure, so its pass would prove little. The task stays done with its final-review debt. Its
continue command settles that review before it claims another task, and while the history stays
unreadable the review refuses at its round start (`record final-review round N: …`). The debt is
keyed by queue and workspace: a loop over other queues (`--tasks`) or in a fork does not see it.
Don't print raw `git` advice here: a box-written `.git/config` (say `core.fsmonitor`) would run on
the host; co:op's own reads go through the trusted view and `forkspace` fsck.
`signoffChanges` stops a round whose change read fails later ("Could not read this run's changes"),
and final verification reports the run unverified. Display-only reads (the diffstat, the review
packet's patch) stay best-effort.

The commit range does not hold a gate file a work box left changed with no commit, and the next
task's checks read the working tree. `tasks.UncommittedGate` covers that (owner decision
2026-12-23, option C: narrow, no new stop, no settings freeze). `Begin` runs right before the work
box and records a digest of every gate-defining file; `End` runs right after it and charges a file
whose digest differs from that record and whose bytes are not what HEAD holds. The record is the
yardstick, not HEAD, because several sessions edit one checkout: an edit already there at `Begin`
is never charged. Charged files join `auditGateFiles`, so they get the existing protected audit
with its existing outcomes (pass, reopen, or the stop when the reviewer cannot run), and the
prompt gets a `NOT COMMITTED` note and the working-tree diff (`uncommittedGateBlock`). A charged
file stays owed across attempts and tasks until an audit passes with nothing reopened or blocked
(`Passed`), the file returns to its recorded digest, or a commit holds it. So a failed attempt's
edit is audited when the task closes, and a blocked task's edit with the next task that completes.

Traps:
- The loop cannot tell the box's edit from another session's edit to the same file during the
  attempt. Both are charged. The audit judges content, as it would for a commit of that content.
- The files are listed with `git ls-files --cached --others --exclude-standard` and filtered by
  `ProtectedGateFiles`, the filter the commit range uses. Ignore rules apply (that is what keeps
  `Begin` and `End` near 30 ms each in a clean worktree of this repository, 21 files watched;
  without them the listing took 1.3 to 2 s in the main checkout), so an ignored gate file is
  watched only when `gate_sources` names it. Nested repositories are not entered.
- Digests come from the bytes on disk, so skip-worktree and assume-unchanged hide nothing. A link
  is compared as a link. A file over 8 MiB is compared by size and modification time.
- Nothing here returns an error that stops the run. An unreadable file has a fixed digest; a
  listing Git cannot give prints one row, and `End` then compares the files `Begin` saw.
- `hostFileGuard` (internal/loop) skips the paths `hostsurface.HostFile` names (the Claude Code
  and Codex settings, hooks and rules at the project's root) only when every work box of the
  attempt reported kernel protection (`FilesystemReport.Backend == "bpf"`) and the checkout is not
  a fork: those are the conditions under which `box.claudeHostFiles` makes them read-only. No
  report counts as unprotected. Scripts that the settings name, and files Git's host settings
  lead to, are read-only too but are not skipped: the loop does not know that list.
- A review box still reads `.agent/project.yaml` as it is at its launch (`box.Run`), so a work
  box's edit to `box.env` reaches the box that reviews it. That edit is now named to the reviewer.
  Freezing the settings was rejected: a task that raises `box.memory` must be reviewed with it.

`coop fork merge` reads `gate:` from the parent's working tree (`forkctl.gateFor`). The merge
refuses a checkout with uncommitted changes, but skip-worktree and assume-unchanged hide an edit
from that check for an ordinary fork. `noteUncommittedGate` then prints one line when the commands
differ from the ones HEAD's project file gives (`committedGate`); it refuses nothing, compares
commands and not check names, and says nothing when HEAD does not track the file. An isolated
fork's merge refuses files with those flags, so it never calls it.

One review or merge selects its ordered checks once before image preparation. A `gatePlan`
carries them through the check boxes and result records. The same lazy selection serves every
member of a mixed batch, so a pending isolated landing can still recover without a runtime.
A later command reads the project again. Check commands are fixed for this operation, while
the implementation under test remains the rebased candidate.

Loop review packets list startup rule paths before current additions. If one rule was renamed,
the other existing includes survive. Rule contents, resource limits and environment remain
live. A fresh invocation loads the current routes, including after a process restart.

The loop resolves its audit reviewer, including a preset's lead targets, when the run starts.
A work edit to `.agent/loop.yaml` or the preset appears in the audit diff. The reviewer,
instructions and write scope that judge that edit still come from the start of the run.
A new invocation loads the new settings for fresh work. Resuming a pending final review
restores its prompts, write scope, rounds and verification requirement. A configured reviewer
can replace an unavailable model. The terminal can explicitly substitute a shorter prompt
when the stored one does not fit. The record of uncommitted gate edits lasts only for the
running process. The host stores the pending final review separately.

## Changelog
- 2026-12-23 — distinguish edits in the current audit, the next launch and a pending final review.
- 2026-12-23 — per-command gate plans and additive review routes. See
  `TestForkMergeAllKeepsTheSameChecksAcrossKindsOfFork` and
  `TestReviewPacketKeepsStartupRulesAndAddsLiveOnes`.
- 2026-12-23 — the loop audits gate files a work attempt left changed with no commit
  (`UncommittedGate`, `TestUncommittedGateChargesOnlyWhatAnAttemptLeftChanged`,
  `TestWorkThatLeavesAGateFileChangedWithoutACommitIsAudited`); the settings freeze stays unbuilt.
- 2026-12-23 — `.agent/presets/` is a built-in guard; a merge says when its commands are not the
  committed ones (`TestProtectedGateChanges`, `TestForkMergeSaysWhenItsChecksAreNotTheCommittedOnes`);
  recorded the two open gaps.
- 2026-10-17 — the changed-file readers fail closed; an unreadable range stops the run, and its
  continue command reviews that task first (task 2026-10-17-fail-closed-when-the-protected-gate-audit-cannot).
- 2026-09-15 — added the explicit project source list and startup snapshot contract.
