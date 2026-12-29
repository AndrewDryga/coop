---
name: hidden-tracked-files-and-git
description: a hidden file that Git tracks breaks worktree Git checks in the box (exit 128 under eBPF protection, an emptied file under mount protection); every launch lists those paths in the agent's instructions with pathspec-scoped commands
subsystem: box
sources: [internal/box/tracked_share.go, internal/box/hidden_tracked.go, internal/forkctl/host_rebase.go, internal/cli/fork_cmd.go, internal/preset/wrapper.go, internal/box/run.go, internal/box/filesystem_snapshot.go, internal/loop/prompts.go, docs/secrets.md]
updated: 2026-12-29
---

A project can track a file that protection hides, such as `.npmrc`. What the box's Git does with it
depends on the backend:

- eBPF protection covers only Git-ignored hidden files with an empty file (`withHiddenFileCovers`),
  so a tracked one stays denied. The index was written on the host, the box sees other inode data,
  so Git reads the file again and gets `Permission denied`. `git status` shows ` M`, and
  `git diff HEAD`, `git diff --exit-code` and the box's `git diff --quiet HEAD` stop with
  `fatal: cannot hash <path>`, exit 128.
- Mount protection puts an empty read-only file over it, so Git shows it as modified and nothing
  fails.

A file a person approved (`coop approve --share-file`) is not hidden: under both protections the box
gets a read-only copy of the approved bytes, and `withoutApproved` takes it off the hidden list. An edit
to the file ends that until it is approved again.

`git diff --cached` compares the index with HEAD and reads no file, so it works under both.

`Run` lists the hidden paths Git tracks on the host (`trackedHiddenPaths`, one `git ls-files -z`
through the trusted view, which neither refreshes nor writes the index) and appends
`hiddenTrackedNote` to the box notes, so every agent's instruction file names them and gives
`git status` and `git diff` commands with one `:(top,exclude,literal)<path>` pathspec per path.
The note says those commands say nothing about the excluded paths. A name that is not safe on one
line, a name over 200 bytes, and the names past the first 20 are counted, not named. A listing Git
cannot give is said in the note and never stops the launch. `git rebase` refuses to start in such a
box ("You have unstaged changes", measured 2026-12-14 under eBPF), so the note tells an agent to
report that a rebase needs a host session. A fork's loop never sends such a fork to an agent rebase
pass: `box.TracksHiddenPath` (the launch's `NewShadowDecider` over the fork's index and the `onto`
commit's tree; a path it cannot judge counts as hidden) sends it to `forkctl.RebaseOnHost`, a plain
`git rebase onto name` under the trusted view (no hooks, no repository filter/merge drivers, no
signing), which aborts on a conflict and leaves the fork as it was for the person. The host writes
nothing the box can read beyond the fork's own checkout and object store, which it already reads;
eBPF protection keeps a hidden path hidden across the rebase's atomic replacement. The loop's work
and rebase prompts point at the note's heading; keep the heading text and those prompts in step.

Traps:

- Do not fix this by covering a tracked hidden file with an empty file under eBPF: an agent's
  `git add -A` would commit it as empty. Do not set `assume-unchanged` or `skip-worktree` either: the
  index is the host's.
- Git's `--quiet` differs by version. Apple Git 2.39 exits 1 for an unreadable tracked file, as if
  it had changed; the box's Git exits 128. A test that needs 128 on the host uses `--exit-code`.
- The delegate wrapper (`internal/preset/wrapper.go`) takes a `git status --porcelain` line for a
  dirty tree, so in a box with a hidden tracked path its fallback to the next target always stops.
  It fails closed, never open.
- A plain `coop run` mounts no agent home, so the note cannot be read in such a box. Check the
  commands in such a box, and the note's text in the unit tests.

**The delegate wrapper.** A launch also sets `COOP_HIDDEN_TRACKED` in the box: the same paths, one
on a line (`hiddenTrackedEnv`). It is not set when Git could not give the list or a path has a line
break in it. `coop-delegate` (`internal/preset/wrapper.go`) reads it in two places before a
fallback: `tree_status` adds a `:(top,exclude,literal)` pathspec per path, and `snapshot_tree`
adds a tar `--exclude` per path, because under eBPF protection tar cannot read the file (exit 2,
checked in a filtered box). A name tar would read as a pattern is not excluded, so the snapshot
fails there and the fallback stops.

## Changelog
- 2026-12-29 — a file a person approved is shown as a read-only copy and is not listed as hidden.
- 2026-12-14 — a fork's loop rebases such a fork on the host and sends a conflict to the person
  (task 2026-12-14-let-a-fork-s-rebase-pass-work-in-a-project-that).
- 2026-12-14 — `COOP_HIDDEN_TRACKED` and the delegate wrapper's use of it (task
  2026-12-14-let-coop-delegate-s-fallback-work-in-a-box-that).
- 2026-12-14 — created with the note; the Git behaviour was checked in a filtered box on Docker
  (OrbStack, eBPF protection) with a tracked `.npmrc`, and on the host with Apple Git 2.39.5
