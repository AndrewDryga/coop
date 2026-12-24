---
name: host-signing-starts-at-first-unsigned
description: Host signing preserves ordered parents and signs only unsigned commits and their descendants inside the requested range.
subsystem: loop
sources: [internal/cli/sign.go, internal/loop/loop.go, internal/loop/host.go, internal/loop/review_packet.go, internal/forkspace/git.go, internal/cli/commands.go, internal/tasks/pending_review.go, internal/cli/loop_cmd.go]
updated: 2026-12-24
---

Four host signing passes use `signRange` in `internal/cli/sign.go`. Review's Sign and
Sign and push use `coop sign` with the upstream as the base. The CLI also accepts
`--from`. The three automatic passes use `signUnpushed` after a successful loop
iteration, at loop exit and at box exit. Each supplies its own starting HEAD.

`planSigning` reads the original range in parent-first order. An unsigned commit or
a changed parent requires a signed copy. Other signed commits retain their IDs.
Advancing the base to the last signed commit could put already-published commits
back in the range when the upstream came in through a second parent.

Traps:
- **No checkout.** `resignCommit` passes each ordered parent to `commit-tree -S`,
  substituting just the IDs copied in this pass. Git uses the host committer.
  Keep the message in a host Git snapshot outside the checkout so a shared
  temporary folder never exposes the signing scratch. Remove it before the ref update.
  Verify each tree, author, encoding, message, signature header and ordered
  parent list on readback. Verify the total count to catch identical copies
  of two different commits. Commit dates can change the order of parallel
  histories, so comparing two date-sorted lists of trees is unreliable.
- **Merges.** Explicit signing can rewrite a merge. Automatic signing stops
  before rewriting one. A merge with a `mergetag` header cannot be copied by
  `commit-tree` without losing the embedded tag, so leave the branch alone.
- **Pushed means reachable from `<branch>@{upstream}`**. Check every independent
  unsigned root before signing and under the ref lock just before the swap.
  A push could land on either side of a merge while waiting for the key.
  Without a tracking ref the requested range stands. Use the short branch
  name because `refs/heads/main@{upstream}` does not resolve.
- **Signed means a `gpgsig` or `gpgsig-sha256` header** (`commitSigned`), read from the header only
  and never verified: `%G?` reads a signed SSH commit as unsigned without an allowedSignersFile,
  so a box can supply its own signature or a forged header. Either silences the unsigned-commit
  marker in `coop prompt` and avoids re-signing if the parents stay unchanged.
  A box cannot split a `--header` record to invent a commit. Git stops printing a message at an
  embedded NUL (probed with a `hash-object --literally` commit), so every record starts with the ID
  rev-list printed.
- The tree-equality check and the old-SHA compare-and-swap guard the rewritten tail unchanged.
  Pending final review records no commit IDs (it finds each task's commit by trailer), and the
  reviewed content a round records (each covered commit's change, author and message) survives
  re-signing, so an accepted task is not reviewed again. After the swap the pass only carries a
  reopened task's audit authority to the signed copies (`CarryReopenedReviewsAfterSigning`; a
  failure is a warning, the signing stands). See [[signoff-scope-is-run-anchored]], and
  [[loop-range-rejects-outside-commits]] for the ref-authority lock the compare-and-swap takes.
- **Evidence recorded at an unsigned ID still holds, by tree.** The swap's reflog message is
  `forkspace.ResignReflogMessage`; the review packet (`resignedCommits` in
  `internal/loop/review_packet.go`) reads those reflog entries back, pairs each replaced commit with
  its signed copy, and lists the pair only when both trees match, so a worker's "tested at <old id>"
  is recognized. A box can write the reflog too, so the tree check, not the message, is what makes a
  pair true; the review footer tells reviewers to compare `<id>^{tree}` for anything older.

Regressions: `TestSignUnpushedStartsAtTheFirstUnsignedCommit`, `TestSignUnpushedSignsAroundASignedMerge`,
`TestSignUnpushedNeverRewritesPushedCommits` (including a push made while the pass holds the lock),
`TestSignUnpushed` (no-op second pass, key-failure and compare-and-swap paths) and
`TestCommitSigned`, all in `internal/cli`.

## Changelog

- 2026-12-24. Kept the signing message under the Git view root and checked cleanup on interruption.
- 2026-12-16 — Reproduced Review's sole unsigned merge in the 40 commits of
  `21ba8c048..87e87f647`. Explicit signing preserves all parents. Covered by
  `TestCmdSignPreservesMerges`, `TestCmdSignChecksBothParentsBeforeUpdating`
  and `TestCmdSignRefusesToStripMergeTag`.
- 2026-11-17 — signing writes no files: `commit-tree -S` per commit replaced the linked worktree and
  `rebase -f` (task 2026-11-17-re-sign-box-commits-without-writing-the-whole-tr). Committer handling
  is unchanged. Regressions: `TestSignUnpushedWritesNoTrackedFiles`, `TestSignUnpushedKeepsAuthorAndMessage`.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K2-6; checked with grep).
- 2026-11-06 — the review packet maps re-signed commits old → new when their trees match, read
  from the swap's reflog message (task 2026-11-05-keep-gate-evidence-valid-when-coop-re-signs-a-ta).
- 2026-10-17 — a final-review round now records the reviewed commit content; noted that re-signing
  keeps it, so signing never sends an accepted task back to review.
- 2026-10-16 — the signing journal is gone: pending review finds commits by trailer, and the pass
  carries a reopened task's audit authority after the swap instead (task
  2026-10-15-find-a-task-s-commits-by-its-coop-task-trailer-i). Regression:
  `TestSignUnpushedCarriesAReopenedTaskAuthority`.
- 2026-10-15 — merges are refused only where the pass rewrites; a signed merge below the first
  unsigned commit no longer stops it (task 2026-10-15-sign-around-a-signed-merge-instead-of-refusing-t).
- 2026-10-15 — created with the fix for task 2026-10-15-stop-signing-passes-from-rewriting-signed-and-pu.
  Checked every pass against `signUnpushed`: per-cycle, end-of-run and box exit all route through it,
  so the one fix covers them; fork landing (`internal/forkctl/merge.go`) is separate and replays
  only the fork's own commits onto the parent, which it must rewrite anyway.
- 2026-10-15 — review fixes: the pushed check runs again under the ref-authority lock (a push made
  during the rebase was still rewritten); corrected the forged-signature note, since a box can also
  sign with its own key and either way silences the prompt's unsigned-commit marker.
